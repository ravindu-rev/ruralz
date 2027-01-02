// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
)

// codeSpoiled ends a subscription of which a Policy has made something else than a
// GraphQL result, the one thing that its client reads.
const codeSpoiled = "RZ-PLG-007"

var (
	// errLeft is the cause that ends a subscription whose client has let go of it.
	errLeft = errors.New("graphql: nobody waits for the events any more")
	// errSpoiled is why codeSpoiled ends a subscription.
	errSpoiled = errors.New("graphql: a Policy has made something of a result that is no GraphQL result")
	// errRoom is a message or a result that the Node has no memory for.
	errRoom = errcode.Wrap(body.CodeBudget, filter.ErrBudget)
)

// feeds is what the subscriptions of a Route take from its Node and its snapshot.
type feeds struct {
	journal
	sockets *websocket.Engine
	clk     clock.Clock
	budget  *body.Budget
	// statuses is that of the Engine.
	statuses map[string]int
	// most is limits.maxChunkBytes, the most bytes that a message of a service may have.
	most int64
}

// feedsOf returns the feeds of the Route with this name in a snapshot with these limits. e
// is nil for a Node that serves no GraphQL.
func feedsOf(e *Engine, route string, sockets *websocket.Engine, l *snapshot.Limits) feeds {
	f := feeds{journal: journal{slog.New(slog.DiscardHandler), route}, sockets: sockets, clk: clock.Real(), most: l.MaxChunkBytes}
	if e != nil {
		f.log, f.clk, f.budget, f.statuses = e.log, e.clk, e.budget, e.statuses
	}
	return f
}

// statusOf returns the status of a response with code, 500 for one that is not
// registered.
func (f *feeds) statusOf(code string) int {
	if s, ok := f.statuses[code]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// sending is how the request that opens a subscription goes out: on the leg of the
// Route or on that of a subgraph.
type sending func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error)

// Forward implements snapshot.Forwarder.
func (f sending) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	return f(ctx, o)
}

// holder is told of each message of a service that the Node has in hand: a client that
// the Node asks to go away waits for what comes of it.
type holder interface {
	// enter says that there is a message in hand, whatever it says. It reports false for
	// a client that is going away, to whom nothing more goes.
	enter() bool
	// leave says that the client has what came of the message.
	leave()
}

// feed is one subscription at a service, for one operation of one client: the leg
// that opens it, and the events that come on that
// (docs/architecture/07-multi-protocol.md "Subscriptions"). One goroutine runs it and
// closes it.
//
// It reads the next event once the client has taken the one before, so a slow client
// holds back its own service and nobody else. All that it reads is reserved: before the
// service has the subscription, beside the streams of the Node, and then in the way to
// the client, or in the stream on which the Policies of the leg see the events.
type feed struct {
	feeds
	// o has the request, which the Node has worded, and send sends it.
	o    *snapshot.Outbound
	send sending
	// hold has the client wait for what comes of a message of the service.
	hold holder
	// open is called once the service has the subscription, by the response u. It
	// returns the way to the client, once that can take the first event.
	open func(ctx context.Context, u *snapshot.UpstreamResponse) (*stream.Half, error)
	// next takes an event, which it reads as the GraphQL result that it has to be, and
	// returns once nothing of the event is in use any more.
	next func(ctx context.Context, event []byte) error
	// answered says how the subscription ends that the service did not open, whose
	// answer is u of the feed. Whoever takes that leaves none.
	answered func(ctx context.Context, f *feed) error

	// u is the response of the leg, with its connection or its event stream.
	u      *snapshot.UpstreamResponse
	opened bool
	// events passes the messages through the onChunk Policies of the leg, nil where
	// none waits for them, and half is the direction that they are read in.
	events *stream.Stream
	half   *stream.Half
	// hop is the connection to a service with WebSockets, and held the answer of one
	// that opened no subscription.
	hop  *socket
	held *body.Buffer
}

// run opens the subscription and hands its events on until it is over, and returns why
// it is: nil where the service has completed it, or a Policy ended it on purpose, and a
// *planner.Errors where the service ended it with errors, which stand in the memory of
// the feed until close. Any other error has its RZ code, or is a *graphql.Error or the
// cause of ctx.
func (f *feed) run(ctx context.Context) error {
	err := f.follow(ctx)
	if errors.Is(err, stream.ErrEnd) {
		return nil
	}
	if err = overtime(ctx, err, true, f.opened); err == nil || f.opened || f.u == nil {
		return err
	}
	// The access record names the leg, whose error this is.
	return &upstream.LegError{Upstream: f.u.Upstream, Endpoint: f.u.Endpoint, Attempts: f.u.Attempts, Err: err}
}

// follow is run with the errors as they come.
func (f *feed) follow(ctx context.Context) error {
	conn, u, err := f.sockets.Dial(ctx, f.send, f.o, func(string) websocket.Settings {
		return websocket.Settings{WriteTimeout: websocket.DefaultWriteTimeout}
	})
	if err != nil {
		return err
	}
	f.u = u
	switch {
	case conn != nil:
		return f.overSocket(ctx, conn)
	case u.Generated == nil && u.Status/100 == 2 && sse.Is(u.Header):
		return f.overEvents(ctx)
	default:
		return f.answered(ctx, f)
	}
}

// overtime returns why a subscription of ctx has ended with err: whatever has ended ctx,
// unless err says more than that. The end of its time has the code of a request that ran a
// leg, or none yet, and of one whose client has the subscription, or not.
func overtime(ctx context.Context, err error, ran, opened bool) error {
	var (
		own  *gql.Error
		last *planner.Errors
	)
	if _, coded := errcode.CodeOf(err); err == nil || coded || ctx.Err() == nil || errors.As(err, &own) || errors.As(err, &last) {
		return err
	}
	if err = context.Cause(ctx); errors.Is(err, context.DeadlineExceeded) {
		return errcode.Wrap(resilience.ExpiryCode(ran, opened), errOver)
	}
	return err
}

// listen readies the way of the events past the Policies of the leg, before the service
// is asked for any: a Node without room for them costs nobody an event.
func (f *feed) listen() error {
	if f.o.Hooks == nil {
		return nil
	}
	events, err := f.o.Hooks.Events(f.u.Leg, nil)
	f.events = events
	return err
}

// begin says that the service has the subscription, once.
func (f *feed) begin(ctx context.Context) error {
	if f.opened {
		return nil
	}
	half, err := f.open(ctx, f.u)
	if err != nil {
		return err
	}
	if f.events != nil {
		half = f.events.Half(stream.ToClient)
	}
	f.half, f.opened = half, true
	return nil
}

// event hands b on, an event of the service, as the Policies of the leg leave it. They
// see a GraphQL result alone, and leave one, or nothing.
func (f *feed) event(ctx context.Context, b []byte) error {
	if f.events == nil {
		return f.next(ctx, b)
	}
	m := &memory{half: f.half}
	if _, err := gql.ReadOutcome(b, m); err != nil {
		return err
	}
	out, end := f.half.Run(ctx, stream.Piece{Data: b})
	if err := spoiled(b, out, m); err != nil {
		return err
	}
	if len(out) > 0 {
		if err := f.next(ctx, out); err != nil {
			return err
		}
	}
	return end
}

// spoiled returns the error of out, which the Policies have made of the result b, where
// that is something else than a result or nothing, or that of m, the memory to read it with.
func spoiled(b, out []byte, m gql.Memory) error {
	if len(out) == 0 || same(b, out) {
		return nil
	}
	_, err := gql.ReadOutcome(out, m)
	if none := (*gql.Error)(nil); errors.As(err, &none) {
		return errcode.Wrap(codeSpoiled, errSpoiled)
	}
	return err
}

// same reports whether a and b are the same bytes in memory.
func same(a, b []byte) bool { return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0]) }

// whole returns the body of the answer of a service that opened no subscription, or of a
// Policy of the leg, held until close.
func (f *feed) whole(ctx context.Context) ([]byte, error) {
	if made := f.u.Generated; made != nil {
		if made.Code != "" {
			return nil, errcode.Errorf(made.Code, "a Policy of the leg answered with the status %d", made.Status)
		}
		return made.Body, nil
	}
	if f.o.Hooks != nil {
		f.o.Hooks.Whole(ctx, f.u)
	}
	if made := f.u.Generated; made != nil {
		return nil, errcode.Errorf(made.Code, "the answer is a stream that nobody can read")
	}
	if f.u.Body == nil {
		return nil, nil
	}
	held, err := body.ReadGate(ctx, &stream.Gated{R: f.u.Body}, -1, f.most, f.budget, f.o.Stripe)
	switch {
	case err == nil:
		f.held = held
		return held.Bytes(), nil
	case errors.Is(err, filter.ErrTooLarge):
		if _, coded := errcode.CodeOf(err); !coded {
			err = errcode.Wrap(stream.CodeTooLarge, err)
		}
		return nil, err
	default:
		return nil, readError(ctx, err)
	}
}

// beside returns an account for what the Node reads of the service before a stream has room
// for that, which takes nothing yet.
func (f *feed) beside() *body.Account {
	a := &body.Account{}
	a.Bind(f.budget, body.Gate, f.o.Stripe)
	return a
}

// close ends what is left of the subscription, once nothing is in use any more that the
// service has sent: it waits for the end of the connection, and ends the leg. ctx is that
// of the operation, which may be over.
func (f *feed) close(ctx context.Context) {
	if f.hop != nil {
		<-f.hop.over
	}
	if f.events != nil {
		f.events.Close()
	}
	if f.held != nil {
		f.held.Release()
	}
	if u := f.u; u != nil {
		if u.Body != nil {
			_ = u.Body.Close()
		}
		u.Leg.End(context.WithoutCancel(ctx))
	}
	if f.hop != nil && f.hop.fault != nil {
		f.hop.fault.Raise()
	}
}

// memory is the graphql.Memory of what is made of an event on its way to the client:
// that of the stream of the messages to it. It never waits, since what it holds may be
// what others wait for.
type memory struct{ half *stream.Half }

var _ gql.Memory = (*memory)(nil)

// Reserve implements gql.Memory.
func (m *memory) Reserve(n int64) error {
	if !m.half.Grab(n) {
		return errRoom
	}
	return nil
}

// Release implements gql.Memory.
func (m *memory) Release(n int64) { m.half.Free(n) }
