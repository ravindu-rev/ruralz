// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
)

var (
	// errBody is a read of the Body of a live, whose events its Source has.
	errBody = errors.New("graphql: the events of a subscription are no bytes to read")
	// errFault is the end of a subscription that has panicked.
	errFault = errors.New("graphql: the subscription has panicked")
)

// live is the response to a request with a subscription, whose client takes the results
// as the events of GraphQL over Server-Sent Events, in the distinct connections mode
// (docs/architecture/07-multi-protocol.md "Subscriptions"). It is the taker of the
// subscription, which runs on a goroutine of its own, and it is the Source and the Body
// of the response, which are the request's.
//
// The two goroutines take turns. A result stays where it is until the request asks for the
// next one, and no event is read before that, so a client that takes its events slowly
// holds back its own service and nobody else.
type live struct {
	of *feeds
	// cancel ends the context of the subscription, and gone is closed at the end of that
	// of the request.
	cancel context.CancelCauseFunc
	gone   <-chan struct{}

	// opened is closed once a service has the subscription, by the response from. ended is
	// closed once it is known how the subscription ended, which is why, and done once
	// nothing of it runs any more: answer is the response of a service that has opened none
	// then, and fault what the subscription has panicked with.
	opened, ended, done chan struct{}
	from, answer        *snapshot.UpstreamResponse
	why                 error
	fault               *snapshot.Fault

	// turns has the way to the client each time that the request asks for a result, which
	// comes on results. quit is closed once it asks for none any more, and free once a
	// stream that has to go away waits for no message of a service.
	turns      chan *stream.Half
	results    chan []byte
	quit, free chan struct{}
	closing    sync.Once

	// half is that way, for the goroutine whose turn it is, and given the last result, for
	// that of the request.
	half  *stream.Half
	given []byte

	// mu guards whether the stream has to go away, whether the Node has a message of a
	// service in hand, for which a stream that has to waits, and the end of that wait.
	mu           sync.Mutex
	away, inHand bool
	limit        clock.Timer
}

var (
	_ taker              = (*live)(nil)
	_ stream.Source      = (*live)(nil)
	_ stream.Framer      = (*live)(nil)
	_ stream.Resumer     = (*live)(nil)
	_ stream.Interrupter = (*live)(nil)
	_ io.ReadCloser      = (*live)(nil)
)

// respond has subscribe run the subscription of a request, whose context is ctx, for the
// taker that it gets, and returns the response: the events once a service has the
// subscription, or the answer of a service that has opened none. Its error is why there is
// neither, and nothing of the subscription is left then.
func (f *feeds) respond(ctx context.Context, subscribe func(ctx context.Context, t taker)) (*snapshot.UpstreamResponse, error) {
	work, cancel := context.WithCancelCause(ctx)
	l := &live{
		of: f, cancel: cancel, gone: ctx.Done(), opened: make(chan struct{}), ended: make(chan struct{}), done: make(chan struct{}),
		turns: make(chan *stream.Half), results: make(chan []byte), quit: make(chan struct{}), free: make(chan struct{}),
	}
	go l.run(work, subscribe)
	select {
	case <-l.opened:
		return l.response(), nil
	case <-l.done:
	}
	switch {
	case l.fault != nil:
		panic(*l.fault)
	case l.answer != nil:
		// Its body is read under the context of the subscription, which ends with that of
		// the request.
		return l.answer, nil
	default:
		return nil, l.why
	}
}

// response returns the response with the events. Its header section is the Node's: that of
// the service speaks of a connection that is none of the client's.
func (l *live) response() *snapshot.UpstreamResponse {
	return &snapshot.UpstreamResponse{
		Status: http.StatusOK,
		Header: http.Header{"Content-Type": {gql.MediaTypeEvents}, "Cache-Control": {notStored}, "Vary": {"Accept"}},
		Body:   l, Source: l, Leg: snapshot.NewLegStream(nil, l.finish), Live: true,
		Upstream: l.from.Upstream, Endpoint: l.from.Endpoint, Attempts: l.from.Attempts,
	}
}

// run runs the subscription, whose context is ctx.
func (l *live) run(ctx context.Context, subscribe func(ctx context.Context, t taker)) {
	defer close(l.done)
	defer func() {
		if v := recover(); v != nil {
			fault := faultOf(v)
			l.fault = &fault
			l.end(errFault)
		}
	}()
	subscribe(ctx, l)
}

// enter implements holder: a stream that has to go away waits for the message.
func (l *live) enter() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inHand = l.inHand || !l.away
	return l.inHand
}

// leave implements holder.
func (l *live) leave() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inHand = false; l.away {
		l.part()
	}
}

// part ends the subscription of a stream that has to go away, once that waits for no
// message. mu is held.
func (l *live) part() {
	l.cancel(errLeft)
	select {
	case <-l.free:
	default:
		close(l.free)
	}
}

// open implements taker.
func (l *live) open(_ context.Context, u *snapshot.UpstreamResponse) (*stream.Half, error) {
	l.from = u
	close(l.opened)
	err := l.turn()
	return l.half, err
}

// next implements taker.
func (l *live) next(_ context.Context, result []byte) error {
	select {
	case l.results <- result:
		return l.turn()
	case <-l.quit:
		return errLeft
	}
}

// turn waits until the request asks for a result, when nothing of the last one is in use
// any more, or for none. The end of the context is no reason to go on before that: the
// client may still be taking what it got.
func (l *live) turn() error {
	select {
	case l.half = <-l.turns:
		return nil
	case <-l.quit:
		return errLeft
	}
}

// failed implements taker: the errors are the last result.
func (l *live) failed(ctx context.Context, list []byte) error {
	result, err := errorsOnly(l.half, list)
	if err != nil {
		return err
	}
	return l.next(ctx, result)
}

// answered implements taker: the answer is that to the request, which ends it.
func (l *live) answered(_ context.Context, u *snapshot.UpstreamResponse) error {
	l.answer = u
	return nil
}

// over implements taker. The log has why a subscription failed, but nothing of a client that
// left.
func (l *live) over(ctx context.Context, err error) {
	if err != nil && !errors.Is(err, errLeft) && !errors.Is(err, context.Canceled) {
		at := ""
		if l.from != nil {
			at = l.from.Upstream
		}
		l.of.failed(ctx, at, err)
	}
	l.end(err)
}

// end has the request know why the subscription ended, unless it does already.
func (l *live) end(why error) {
	select {
	case <-l.ended:
	default:
		l.why = why
		close(l.ended)
	}
}

// Next implements stream.Source.
func (l *live) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	select {
	case l.turns <- h:
	case <-l.ended:
		return stream.Piece{}, l.outcome()
	}
	for over := ctx.Done(); ; {
		select {
		case l.given = <-l.results:
			return stream.Piece{Data: l.given}, nil
		case <-l.ended:
			return stream.Piece{}, l.outcome()
		case <-over:
			// Whatever has ended ctx, the message in hand has its time, unless that of the
			// request is over.
			l.Interrupt()
			over = nil
		case <-l.free:
			return stream.Piece{}, parted(ctx)
		case <-l.gone:
			return stream.Piece{}, parted(ctx)
		}
	}
}

// parted returns why nobody waits for a result of ctx any more.
func parted(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return errLeft
}

// outcome returns why there is no result any more, io.EOF for a subscription that is
// complete. A fault is raised here.
func (l *live) outcome() error {
	switch {
	case l.why == nil:
		return io.EOF
	case errors.Is(l.why, errFault):
		<-l.done
		panic(*l.fault)
	default:
		return coded(l.why)
	}
}

// Sent implements stream.Source. What the client got is free with the next turn.
func (*live) Sent([]byte) {}

// Value implements stream.Codec: a Filter reads the bytes of a result.
func (*live) Value(stream.Direction, []byte) any { return nil }

// Tail implements stream.Codec: a result has its end in itself.
func (*live) Tail(stream.Direction, []byte) string { return "" }

// Frame implements stream.Framer: b, what the Policies have left of the last result, is a
// result still, and one line of data.
func (l *live) Frame(b []byte) (before, behind []byte, err error) {
	if err := spoiled(l.given, b, &memory{half: l.half}); err != nil {
		return nil, nil, err
	}
	oneLine(b)
	return []byte("event: " + eventNext + "\ndata: "), []byte("\n\n"), nil
}

// oneLine puts a space in the place of each line break of the JSON text b, which has them
// between its tokens alone.
func oneLine(b []byte) {
	for _, end := range [...]byte{'\n', '\r'} {
		rest := b
		for i := bytes.IndexByte(rest, end); i >= 0; i = bytes.IndexByte(rest, end) {
			rest[i] = ' '
			rest = rest[i+1:]
		}
	}
}

// Last implements stream.Framer. A client drops an event without data.
func (*live) Last() []byte { return []byte("event: " + eventComplete + "\ndata:\n\n") }

// End implements stream.Source.
func (*live) End(e stream.End) []byte {
	if e.Retry > 0 {
		return (&sse.Position{}).AppendRetry(nil, e.Retry)
	}
	return sse.AppendError(nil, e.Problem)
}

// Resumable implements stream.Resumer: the client subscribes again.
func (*live) Resumable() {}

// Read implements io.Reader. Nobody reads the events so.
func (*live) Read([]byte) (int, error) { return 0, errBody }

// Interrupt implements stream.Interrupter: the subscription ends, behind the message of a
// service that is in hand, which has a while for that.
func (l *live) Interrupt() {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.away:
	case l.inHand:
		l.away, l.limit = true, l.of.clk.AfterFunc(websocket.CloseTimeout, func() { l.cancel(errLeft) })
	default:
		l.away = true
		l.part()
	}
}

// Close implements io.Closer: it ends the subscription, unless that is over, and returns
// once nothing of it runs any more.
func (l *live) Close() error {
	l.closing.Do(func() {
		l.mu.Lock()
		l.away = true
		if l.limit != nil {
			l.limit.Stop()
		}
		l.mu.Unlock()
		l.cancel(errLeft)
		close(l.quit)
	})
	<-l.done
	return nil
}

// finish is Close for the end of the leg, where a fault is raised that the subscription had
// after the client knew its end.
func (l *live) finish() {
	_ = l.Close()
	if l.fault != nil {
		panic(*l.fault)
	}
}
