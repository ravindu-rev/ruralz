// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// taker is who a subscription is for: the response to a request, or an operation of a
// session. One goroutine calls it, refused or over at the last, whatever became of the
// subscription.
type taker interface {
	holder
	// open says that the service has the subscription, whose response is u. It returns
	// the way to the client, whose memory holds what the client gets, once that can take
	// the first event.
	open(ctx context.Context, u *snapshot.UpstreamResponse) (*stream.Half, error)
	// next gives the client a result, and returns once nothing of it is in use any more.
	next(ctx context.Context, result []byte) error
	// failed gives the client the errors with which the service has ended the
	// subscription that it had, a JSON list of one or more.
	failed(ctx context.Context, list []byte) error
	// answered gives the client the answer u of a service that has opened no
	// subscription, and sees to the end of u.
	answered(ctx context.Context, u *snapshot.UpstreamResponse) error
	// refused says why no leg of the subscription begins.
	refused(ctx context.Context, err error)
	// over says how the subscription ended, nil for one that is complete, as soon as that
	// is known: the service may have a goodbye to take still.
	over(ctx context.Context, err error)
}

// end tells t how its subscription ended with err, that of the feed.
func end(ctx context.Context, t taker, err error) {
	if last := (*planner.Errors)(nil); errors.As(err, &last) {
		err = t.failed(ctx, last.List)
	}
	t.over(ctx, err)
}

// errorsOnly returns the GraphQL result that has the errors in list, a JSON list of one or
// more, and no data. Its bytes are taken from half until Done.
func errorsOnly(half *stream.Half, list []byte) ([]byte, error) {
	const head = `{"errors":`
	n := len(head) + len(list) + len(gql.MessageTail)
	if !half.Grab(jsonval.AllocSize(int64(n), false)) {
		return nil, errRoom
	}
	return append(append(append(make([]byte, 0, n), head...), list...), gql.MessageTail...), nil
}

// worded returns the Outbound of a request with text that the Node words itself for the
// client's request of o. Of that the service gets the header fields that say nothing of
// the body, and accept in the place of the Accept field.
func worded(o *snapshot.Outbound, text []byte, accept string) *snapshot.Outbound {
	own := *o
	own.X = &outgoing{Exchange: o.X, header: outgoingHeader(o.X.Header(), len(text), accept)}
	own.Body, own.Own, own.Readable = ownBody(text), true, true
	// Only the one leg of a request on a Route with upstreams has a use for these.
	own.Trailer, own.Hints, own.Mirror, own.Admit, own.Gates = nil, nil, nil, nil, nil
	return &own
}

// opening returns the Target of a leg to t that opens a subscription, whatever the client
// has asked for it with.
func opening(t upstream.Target) upstream.Target {
	t.Method, t.Subscription = http.MethodPost, true
	return t
}

// bodiless returns the error of a subscription that a Policy of the client chain refuses,
// since it reads the body of a response, and a subscription gets none
// (snapshot.LegHooks.BeginSubscription).
func bodiless(ctx context.Context, o *snapshot.Outbound) error {
	if o.Hooks == nil {
		return nil
	}
	if gen := o.Hooks.BeginSubscription(ctx); gen != nil {
		return errcode.Errorf(gen.Code, "a Policy that reads the body of a response has none to read")
	}
	return nil
}

// subscribe runs the subscription of the request of o at one of the Route's Upstreams for
// t, and returns once nothing of it is left.
func (p *PassThrough) subscribe(ctx context.Context, o *snapshot.Outbound, t taker) {
	err := p.settle(ctx, o)
	if err == nil {
		err = bodiless(ctx, o)
	}
	var text []byte
	if err == nil {
		text, err = o.X.Message().Body(ctx)
	}
	if err != nil {
		t.refused(ctx, err)
		return
	}
	var f *feed
	f = &feed{
		feeds: p.feeds, o: worded(o, text, gql.MediaTypeEvents), hold: t, open: t.open,
		send: func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			return p.forward.ForwardTo(ctx, o, opening(upstream.Target{}))
		},
		next: func(ctx context.Context, event []byte) error {
			// The service has the schema, so an event is its own to answer for, but its
			// client gets nothing that is no result.
			if _, err := gql.ReadOutcome(event, &memory{half: f.half}); err != nil {
				return err
			}
			return t.next(ctx, event)
		},
		answered: func(ctx context.Context, f *feed) error {
			u := f.u
			f.u = nil
			return t.answered(ctx, u)
		},
	}
	defer f.close(ctx)
	end(ctx, t, f.run(ctx))
}

// subscribe runs the subscription of the request of o on the supergraph of the Route for
// t, and returns once nothing of it is left.
func (f *Federated) subscribe(ctx context.Context, o *snapshot.Outbound, t taker) {
	graph, call, err := f.ready(ctx, o)
	if err != nil {
		t.refused(ctx, err)
		return
	}
	// The plan has the values of the variables, for the requests of each event.
	defer graph.free()
	f.on.subscribe(ctx, o, call, t)
}

// subscribe runs call, a subscription that the request of o has, for t: the subgraph that
// has its events is asked for them on the leg of its own Upstream, and each event is one
// result that others may add to (docs/architecture/07-multi-protocol.md
// "Subscriptions"). No request to a subgraph is left between two events, and no in-flight
// unit but that of the operation.
func (s *Supergraph) subscribe(ctx context.Context, o *snapshot.Outbound, call *planner.Call, t taker) {
	defer rethrow()
	if err := bodiless(ctx, o); err != nil {
		t.refused(ctx, err)
		return
	}
	of := &run{o: o, fetches: make([]fetch, call.Requests), hold: t}
	defer of.close(ctx)
	held := &memory{}
	of.open = func(ctx context.Context, u *snapshot.UpstreamResponse) (half *stream.Half, err error) {
		held.half, err = t.open(ctx, u)
		return held.half, err
	}
	b := gql.NewEventBudget(s.limits.MaxChunkBytes, held)
	err := call.Subscribe(context.WithValue(ctx, runKey{}, of), s.engine.places(), b, func(r *planner.Result) error {
		if attrs := s.feeds.behind(ctx, "", r.Causes...); attrs != nil {
			s.feeds.log.LogAttrs(ctx, slog.LevelDebug, "a GraphQL event has errors", attrs...)
		}
		of.reset()
		return t.next(ctx, r.Text)
	})
	// What the engine returns of a ctx that is over says nothing of why.
	err = overtime(ctx, err, of.events != nil, of.events != nil && of.events.opened)
	end(ctx, t, err)
	b.Free()
}

// subscribe opens the subscription with the request text at g and hands its events on
// (planner.Leg.Subscribe). It takes no in-flight unit, since its operation has one that
// lasts as long.
func (g *subgraph) subscribe(ctx context.Context, text []byte, next func(event []byte) error) error {
	of, _ := ctx.Value(runKey{}).(*run)
	if of == nil || of.open == nil {
		return errNoRun
	}
	of.events = &feed{
		feeds: g.of.feeds, o: worded(of.o, text, gql.MediaTypeEvents), hold: of.hold, open: of.open,
		send: func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
			return g.leg.Leg(ctx, o, opening(upstream.Target{Step: g.name, Path: g.path, MaxBodyBytes: g.most}))
		},
		next:     func(_ context.Context, event []byte) error { return next(event) },
		answered: oneResult,
	}
	return of.events.run(ctx)
}

// oneResult takes the answer of a service that has opened no subscription for f: a result
// with data is the one event of it, and one with errors alone ends it. An answer that is no
// GraphQL result fails with RZ-UP-011 for a status other than 2xx, and with RZ-RT-015 for any
// other (docs/architecture/07-multi-protocol.md "Results").
func oneResult(ctx context.Context, f *feed) error {
	text, err := f.whole(ctx)
	if err != nil {
		return err
	}
	acct := f.beside()
	defer acct.ReleaseAll()
	o, err := outcome(f.u.Status, text, acct)
	if err != nil {
		return err
	}
	if err := f.begin(ctx); err != nil {
		return err
	}
	if !o.Data {
		return &planner.Errors{List: o.Errors}
	}
	if !f.hold.enter() {
		return errLeft
	}
	return f.next(ctx, text)
}

// outcome reads text, the answer of a service with this status, with the memory of m.
func outcome(status int, text []byte, m gql.Memory) (gql.Outcome, error) {
	o, err := gql.ReadOutcome(text, m)
	switch none := (*gql.Error)(nil); {
	case err == nil && (o.Data || o.Errors != nil):
		return o, nil
	case err != nil && !errors.As(err, &none):
		return o, errRoom
	case status/100 != 2:
		return o, &gql.Error{Code: gql.CodeUpstream, Message: "the service answered with an error status and no result", Cause: err}
	case err == nil:
		return o, &gql.Error{Code: gql.CodeResult, Message: "the service answered with no data and no errors"}
	default:
		return o, err
	}
}
