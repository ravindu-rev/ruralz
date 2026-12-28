// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// codeFault is an internal error.
const codeFault = "RZ-RT-025"

// Errors of the legs whose sessions share connections.
var (
	// errNoShares is a leg to an Upstream in multiplex mode for a caller that has
	// no connections to share (snapshot.Outbound.Shares).
	errNoShares = errors.New("upstream: a leg without shared connections to an Upstream in multiplex mode")
	// errNoShared is an answer to the handshake of a shared connection that makes
	// none.
	errNoShared = errors.New("upstream: the handshake of the shared connection made none")
)

// dialFailure is why the dial of a shared connection made none, for the legs that
// waited for it: each goes on as after an attempt of its own that ended so.
type dialFailure struct {
	// gate kept the attempt from being sent; GateNone for one that was.
	gate resilience.Gate
	// gen is what a Policy of the Upstream answered with in the connection's place.
	gen *filter.Response
	// kind and err are the end of the attempt, and resp the answer to its handshake,
	// without its body, when there was one.
	kind resilience.Kind
	err  error
	resp *http.Response
	// in is what the attempt had to say about another one, but for retryOn, which is
	// up to the request of each leg.
	in resilience.RetryInput
}

// Error implements error.
func (f *dialFailure) Error() string {
	switch {
	case f.gate != resilience.GateNone:
		return f.gate.Err().Error()
	case f.gen != nil:
		return "upstream: a Policy answered in the place of the shared connection"
	default:
		return fmt.Sprintf("upstream: the shared connection failed: %v", f.err)
	}
}

// Unwrap returns the end of the attempt.
func (f *dialFailure) Unwrap() error { return f.err }

// join runs one attempt of a leg to an Upstream whose sessions share connections
// (docs/architecture/07-multi-protocol.md "Multiplexing"). Balancing picks the
// Endpoint of the session, which gets its place on the connection there; the leg that
// finds none opens it, and those that come meanwhile wait for that one's attempt. A
// leg that finds its place sends nothing: it takes no bulkhead slot and counts no
// attempt. Nor does one that gets no place at all (snapshot.Sharer.Admit).
func (ls *legState) join(ctx context.Context, a *resilience.Attempt, end *attemptEnd) (step, *snapshot.UpstreamResponse, error) {
	*end = ls.begin(ctx, a)
	ch, ep, ok := ls.choose()
	if !ok {
		end.finish()
		ls.leg.AbandonAttempt(resilience.GateNoEndpoint)
		return stepStop, nil, nil
	}
	if err := ls.o.Shares.Admit(ctx, ls.u.name, ep); err != nil {
		end.finish()
		return ls.unserved(ctx, err)
	}
	// The wait for a dial is one for the Upstream, out of gateway-added time.
	ex := ls.o.Excluder
	if ex != nil {
		ex.Enter(ls.now())
	}
	place, d, err := ls.o.Shares.Join(end.rec, ls.u.name, ep) //nolint:contextcheck // end.rec is a context derived from ctx by begin.
	if ex != nil {
		ex.Leave(ls.now())
	}
	switch {
	case err != nil:
		return ls.unjoined(ctx, a, end, ep, err)
	case d != nil:
		return ls.dial(ctx, a, end, ch, ep, d)
	}
	end.finish()
	ls.failed = false
	o := ls.leg.Outcome(true, resilience.KindNone)
	ls.leg.End(resilience.BreakerResult(false, o, 0, 0))
	return stepDone, ls.seated(place, ep, o.Attempts), nil
}

// seated returns the 101 of a session with its place on the connection to ep, which is
// the Node's own. It has no header field: those the Endpoint sent are about the
// connection, which is of no one client.
func (ls *legState) seated(place io.ReadCloser, ep *epState, attempts int) *snapshot.UpstreamResponse {
	if r := ls.o.Reached; r != nil {
		r.Store(true)
	}
	return &snapshot.UpstreamResponse{
		Status:   http.StatusSwitchingProtocols,
		Header:   http.Header{},
		Body:     place,
		Upstream: ls.u.name,
		Endpoint: ep.identity,
		Attempts: attempts,
		Live:     true,
	}
}

// dial opens the connection to ep, which ch chose, as the attempt a of the leg: the
// breaker, the retry budget and the bulkhead admit it, and the request it sends is not
// the client's but one of the Node's own, on which the Policies of the Upstream run
// this once. The connection has the slot until it closes. d tells everybody who waits
// for the connection how it went.
func (ls *legState) dial(ctx context.Context, a *resilience.Attempt, end *attemptEnd, ch balance.Choice, ep *epState, d snapshot.SharedDial) (step, *snapshot.UpstreamResponse, error) {
	// why is none while the reason is this leg's alone, such as its deadline or a
	// fault: one of the others dials in its place then.
	var why error
	var opened *switchedBody
	defer func() {
		if opened == nil {
			d.Fail(why)
		}
	}()
	switch ls.leg.Admit() {
	case resilience.ReasonRetry:
	case resilience.ReasonBudget:
		ls.u.metrics.RetryBudgetExhausted.Add(ls.o.Stripe, 1)
		end.finish()
		return stepStop, nil, nil
	default:
		end.finish()
		why = &dialFailure{gate: resilience.GateBreaker}
		return stepStop, nil, nil
	}
	if next, full := ls.slot(ctx, a, end); next != stepDone {
		if full {
			why = &dialFailure{gate: resilience.GateBulkhead}
		}
		return next, nil, nil
	}
	o, err := d.Outbound(ctx)
	if err != nil {
		end.finish()
		why = err
		return ls.unserved(ctx, err)
	}
	f, own := &dialFailure{}, ls.o
	ls.dialing = f
	ls.aim(o)
	next, resp, err := ls.send(ctx, a, end, ch, ep)
	// The Policies of the leg are over with the request that they ran on.
	ls.endHooks(ctx)
	*ls.fleg = filter.Leg{}
	ls.aim(own)
	ls.dialing = nil
	switch {
	case next != stepDone:
		if !ls.canceled && ls.kind != resilience.KindTimeout {
			f.kind, f.err = ls.kind, ls.cause
			why = f
		}
		return next, nil, err
	case resp.Generated != nil:
		f.gen = replica(resp.Generated)
		why = f
		return next, resp, nil
	}
	opened, _ = resp.Body.(*switchedBody)
	opened.detach()
	place, err := d.Open(ctx, opened)
	if err != nil {
		return stepDone, nil, &LegError{Upstream: ls.u.name, Endpoint: ep.identity, Attempts: resp.Attempts, Err: err}
	}
	return stepDone, ls.seated(place, ep, resp.Attempts), nil
}

// onAnswer settles the answer resp to the handshake of a shared connection, v being
// the activation and in the retry input of the attempt. A 101 is the connection,
// unless a Policy asked for another attempt. Any other answer is about the connection
// too, and for no client: the attempt then failed, and retryOn says over the answer
// whether there is another one.
func (ls *legState) onAnswer(ctx context.Context, resp *http.Response, end *attemptEnd, v *expr.Vars, in resilience.RetryInput) (step, *snapshot.UpstreamResponse, error) {
	switched := resp.StatusCode == http.StatusSwitchingProtocols
	in.RetryOn = !in.FilterRetry && !switched && ls.retryOn(v)
	next := ls.decide(in)
	if switched && next != stepRetry {
		// No Policy of the leg waits for the messages, which are those of others.
		ls.endHooks(ctx)
		return stepDone, ls.final(ctx, resp, end.hand()), nil
	}
	_ = resp.Body.Close()
	end.finish()
	end.recycle()
	ls.dialing.resp = resp
	ls.responded, ls.kind = false, resilience.KindReset
	ls.cause = fmt.Errorf("%w: the Endpoint answered %d", errNoShared, resp.StatusCode)
	return next, nil, nil
}

// unjoined ends the attempt a of a leg that got no place on the connection to ep,
// because of err: the leg's own deadline or client, or what the dial that it waited
// for came to. The leg that dialed counted that for the Upstream.
func (ls *legState) unjoined(ctx context.Context, a *resilience.Attempt, end *attemptEnd, ep *epState, err error) (step, *snapshot.UpstreamResponse, error) {
	var f *dialFailure
	if !errors.As(err, &f) {
		if end.rec.Err() != nil {
			return ls.onError(ctx, end.rec, a, err, end, false, "")
		}
		end.finish()
		return ls.unserved(ctx, err)
	}
	end.finish()
	switch {
	case f.gate != resilience.GateNone:
		ls.leg.AbandonAttempt(f.gate)
		return stepStop, nil, nil
	case f.gen != nil:
		ls.endpoint = ep.identity
		return stepDone, ls.generated(ctx, replica(f.gen), resilience.LegNotCounted), nil
	}
	v := ls.legVars(a.Number, f.resp, f.kind, ep.identity)
	ls.endpoint, ls.kind, ls.failed, ls.responded, ls.cause = ep.identity, f.kind, ls.failureWhen(v), false, f.err
	in := f.in
	in.RetryOn = !in.FilterRetry && ls.retryOn(v)
	return ls.decide(in), nil, nil
}

// unserved ends the attempt of a leg that the Node itself could not serve, for the
// reason err, which has the RZ code: the leg ends as the attempt before did, if there
// was one, and with err otherwise.
func (ls *legState) unserved(ctx context.Context, err error) (step, *snapshot.UpstreamResponse, error) {
	ls.leg.AbandonAttempt(resilience.GateNone)
	if ls.leg.Attempts() > 0 {
		return stepStop, nil, nil
	}
	ls.leg.End(resilience.LegNotCounted)
	ls.endHooks(ctx)
	return stepDone, nil, &LegError{Upstream: ls.u.name, Err: err}
}

// replica returns a copy of r whose header is its own: many requests end with the
// same answer, and each has its response Policies.
func replica(r *filter.Response) *filter.Response {
	c := *r
	c.Header = r.Header.Clone()
	return &c
}

// detach has the connection of b outlast the request whose leg opened it, with nothing
// of that request: the span of the attempt ends with the handshake, and its context,
// deadline and trace go. The bulkhead slot and the connection's duration last until
// Close, while the balancer counts the sessions on the connection in its place.
func (b *switchedBody) detach() {
	e := &b.end
	e.endSpan()
	e.trace, e.connOpts = nil, nil
	e.dl.Cancel()
	e.dl, e.rec = nil, nil
	e.ep.shared.Add(1)
	e.shared = true
}
