// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// BeginLeg starts one upstream leg (snapshot.LegHooks): an Upstream leg of
// plain upstreams (step "") or one composition step. The leg runs its
// Upstream's leg chain on its own leg state (RequestState.Leg: its own
// Leg, Message, Vars copy, PolicyState slots and when decisions), so
// concurrent legs of an aggregate composition share nothing mutable; the
// client request is read-only meanwhile. BeginLeg is safe for concurrent
// use. An Upstream without leg Policies gets a LegRun that does nothing.
func (r *Run) BeginLeg(_ context.Context, upstream, step string) snapshot.LegRun {
	lc := r.legs[upstream]
	if lc == nil || !hasLegPolicies(lc) {
		return noLeg{}
	}
	r.legMu.Lock()
	ls := r.rs.Leg(upstream, step)
	r.legMu.Unlock()
	l, _ := r.e.legs.Get().(*legRun)
	if l == nil {
		l = new(legRun)
	}
	l.bind(r.e, ls)
	l.step, l.track = step != "", true
	l.chain, l.run = lc, r
	return l
}

// hasLegPolicies reports whether any leg Phase of lc has a subscriber.
func hasLegPolicies(lc *snapshot.LegChain) bool {
	for ph := range lc.Phases {
		if len(lc.Phases[ph]) > 0 {
			return true
		}
	}
	return false
}

// legRun runs one leg's Phases on its leg state; its methods are called
// from one goroutine at a time (snapshot.LegRun).
type legRun struct {
	cursor
	run   *Run
	chain *snapshot.LegChain
	// kept is set once Keep kept the leg for its stream, and joined once an
	// attempt joined one that was open before: last is then its final attempt, or
	// the one that joined, and the onChunk spans start under attempt.
	kept, joined bool
	last         filter.Leg
	attempt      emit.Span
}

var _ snapshot.LegRun = (*legRun)(nil)

// Bodiless implements snapshot.LegRun.
func (l *legRun) Bodiless(ctx context.Context, leg *filter.Leg) *filter.Response {
	const ph = phase.OnUpstreamResponseBody
	l.rs.SetLeg(leg)
	return l.bodiless(ctx, l.chain.Phases[ph], ph)
}

// OnUpstreamRequest runs onUpstreamRequest for one attempt, from the client's
// input each time: a request that was never sent leaves its number to the next
// one, and nothing of what the Policies made of it. A non-nil response ends the
// leg without retry: a Filter's Respond, or a closed failure (503 RZ-RT-011,
// 401 RZ-AUTH-020 for upstream-auth).
func (l *legRun) OnUpstreamRequest(ctx context.Context, leg *filter.Leg) *filter.Response {
	const ph = phase.OnUpstreamRequest
	l.rs.SetLeg(nil)
	l.rs.SetLeg(leg)
	for _, p := range l.chain.Phases[ph] {
		run, whenErr := l.admit(ctx, p, ph)
		if !run {
			continue
		}
		if v, resp := l.invoke(ctx, p, ph, false, whenErr); v == respond {
			return resp
		}
	}
	return nil
}

// Sign runs the transport-time signing hook of one attempt (foundation pack
// section 8.12 rule 6), which the Upstream layer calls once
// OnUpstreamRequest returned without a response, as the last step before
// leg.Request is sent. Every onUpstreamRequest Policy of the leg whose
// Filter is a filter.Signer and that runs on the leg (its spec.when let it
// run and it did not fail open) signs leg.Request in place, in chain
// order, as one more call of the Policy in onUpstreamRequest: entered for
// it, under a ruralz.filter.<name> span of its own, timed and recovered
// from a panic like Handle. Its Continue lets the next signer run; its
// cannot decide applies the Policy's failureMode as a failure in
// onUpstreamRequest, so a closed upstream-auth Policy ends the leg with
// 401 RZ-AUTH-020; any other outcome is ErrInvalidResult.
func (l *legRun) Sign(ctx context.Context, leg *filter.Leg) *filter.Response {
	const ph = phase.OnUpstreamRequest
	l.rs.SetLeg(leg)
	for _, p := range l.chain.Phases[ph] {
		s, ok := p.Filter.(filter.Signer)
		if !ok {
			continue
		}
		if decided, skip := l.rs.When(p); !decided || skip || (len(l.failed) > 0 && l.isFailed(p)) {
			continue
		}
		if v, resp := l.sign(ctx, p, s); v == respond {
			return resp
		}
	}
	return nil
}

// sign runs one signing Policy's Sign for the attempt and settles its
// Result as a call in onUpstreamRequest. A Result other than Continue or
// cannot decide is ErrInvalidResult: the hook signs, it never responds.
func (l *legRun) sign(ctx context.Context, p *snapshot.Policy, s filter.Signer) (verdict, *filter.Response) {
	const ph = phase.OnUpstreamRequest
	sctx, span := l.e.startSpan(ctx, p, ph)
	l.rs.Enter(p, ph, span)
	t0 := l.e.clock.Now()
	r := l.e.signCall(sctx, p, s, l.x)
	if r.Outcome != filter.Continue && r.Outcome != filter.CannotDecide {
		r = filter.Undecided(r.Code, ErrInvalidResult)
	}
	return l.settle(ctx, p, ph, r, span, l.e.clock.Since(t0), false, "")
}

// Drop implements snapshot.LegRun: the access record names no Policy for a
// response that went to nobody, and no Quota is given back for it.
func (l *legRun) Drop() { l.rs.DropShortCircuit() }

// OnUpstreamResponseHeaders runs onUpstreamResponseHeaders for one attempt,
// in the compiled (reverse) order. A Filter's Retry skips the rest of the
// Phase for this attempt and returns retry true; the Upstream layer still
// applies every other retry condition. A Filter's Respond or a closed failure
// (502 RZ-RT-012) returns the leg's replacement response, which is final and
// triggers no retry.
func (l *legRun) OnUpstreamResponseHeaders(ctx context.Context, leg *filter.Leg) (retryAttempt bool, replacement *filter.Response) {
	const ph = phase.OnUpstreamResponseHeaders
	l.rs.SetLeg(leg)
	for _, p := range l.chain.Phases[ph] {
		run, whenErr := l.admit(ctx, p, ph)
		if !run {
			continue
		}
		switch v, resp := l.invoke(ctx, p, ph, false, whenErr); v {
		case retry:
			return true, nil
		case replace:
			return false, resp
		case next, respond:
		}
	}
	return false, nil
}

// OnUpstreamResponseBody runs onUpstreamResponseBody once per leg; a
// Filter's Respond or a closed failure returns the leg's replacement response,
// and so does a response body that could not be read to its end.
func (l *legRun) OnUpstreamResponseBody(ctx context.Context, leg *filter.Leg) *filter.Response {
	const ph = phase.OnUpstreamResponseBody
	l.rs.SetLeg(leg)
	for _, p := range l.chain.Phases[ph] {
		if run, whenErr := l.admit(ctx, p, ph); run {
			if v, resp := l.invoke(ctx, p, ph, false, whenErr); v == replace {
				return resp
			}
		}
		if resp := l.unread(); resp != nil {
			return resp
		}
	}
	return nil
}

// unread returns what takes the place of a response whose body a Policy of the
// leg, or its spec.when, could not read to its end, nil for any other: what is
// left of the body starts somewhere in the middle, so it goes to nobody,
// whatever the Policy made of the failure.
func (l *legRun) unread() *filter.Response {
	code := l.rs.Unread()
	if code == "" {
		return nil
	}
	return &filter.Response{Status: statusOf(code, http.StatusBadGateway), Code: code}
}

// Keep readies the leg for the onChunk calls of its response's stream, when
// it has a subscriber: they see leg, the final attempt, which Keep copies,
// and their spans start under attempt.
func (l *legRun) Keep(leg *filter.Leg, attempt emit.Span) bool {
	if len(l.chain.Phases[phase.OnChunk]) == 0 {
		return false
	}
	mu := &l.run.chunkMu
	mu.Lock()
	defer mu.Unlock()
	l.kept = true
	l.remain(leg, attempt)
	return true
}

// Join has the messages of the stream that EarlyChunks opened pass the leg's
// onChunk Policies from now on, which see leg, the attempt that is about to send
// them, and whose spans start under attempt.
func (l *legRun) Join(leg *filter.Leg, attempt emit.Span) {
	mu := &l.run.chunkMu
	mu.Lock()
	defer mu.Unlock()
	s := l.run.early
	if s == nil || len(l.chain.Phases[phase.OnChunk]) == 0 {
		return
	}
	l.joined = true
	l.remain(leg, attempt)
	s.join(l)
}

// remain makes a copy of leg the attempt that the leg's onChunk Policies see.
func (l *legRun) remain(leg *filter.Leg, attempt emit.Span) {
	l.last, l.attempt = *leg, attempt
	l.rs.SetLeg(&l.last)
}

// End finishes the leg: Finish on every leg Policy that ran and implements
// filter.Finisher, in request order (class, scope, position), then the leg
// state is released and the LegRun returned to its pool. End must be called
// exactly once, after the leg's last attempt or, for one that Keep kept,
// when its stream is over: it waits for an onChunk call in progress, and the
// Chain calls none after it (LegStream.Ended).
func (l *legRun) End(ctx context.Context) {
	if l.rs == nil {
		return
	}
	if l.kept || l.joined {
		mu := &l.run.chunkMu
		mu.Lock()
		defer mu.Unlock()
	}
	if l.joined {
		l.run.early.leave()
		l.run.early.over = true
	}
	slices.SortStableFunc(l.ran, requestOrder)
	l.finishRan(ctx, l.ran, false)
	l.rs.Release()
	e := l.e
	l.reset()
	l.run, l.chain, l.kept, l.joined, l.last, l.attempt = nil, nil, false, false, filter.Leg{}, nil
	e.legs.Put(l)
}

// requestOrder orders Policies as a request Phase runs them: Filter class,
// then scope, then list position (FP 8.12).
func requestOrder(a, b *snapshot.Policy) int {
	switch {
	case a.Class != b.Class:
		return int(a.Class) - int(b.Class)
	case a.Scope != b.Scope:
		return int(a.Scope) - int(b.Scope)
	default:
		return a.Position - b.Position
	}
}

// noLeg is the LegRun of an Upstream without leg Policies.
type noLeg struct{}

// Bodiless does nothing: no Policy reads a body.
func (noLeg) Bodiless(context.Context, *filter.Leg) *filter.Response { return nil }

// OnUpstreamRequest does nothing.
func (noLeg) OnUpstreamRequest(context.Context, *filter.Leg) *filter.Response { return nil }

// Sign does nothing: no Policy signs.
func (noLeg) Sign(context.Context, *filter.Leg) *filter.Response { return nil }

// Drop does nothing: no Policy made a response.
func (noLeg) Drop() {}

// OnUpstreamResponseHeaders does nothing.
func (noLeg) OnUpstreamResponseHeaders(context.Context, *filter.Leg) (bool, *filter.Response) {
	return false, nil
}

// OnUpstreamResponseBody does nothing.
func (noLeg) OnUpstreamResponseBody(context.Context, *filter.Leg) *filter.Response { return nil }

// Keep keeps nothing: no Policy subscribes to onChunk.
func (noLeg) Keep(*filter.Leg, emit.Span) bool { return false }

// Join adds nothing: no Policy subscribes to onChunk.
func (noLeg) Join(*filter.Leg, emit.Span) {}

// End does nothing.
func (noLeg) End(context.Context) {}
