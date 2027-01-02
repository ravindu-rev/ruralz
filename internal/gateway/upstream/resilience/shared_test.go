// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package resilience

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Tests for the legs of sessions that share a connection: one of them opens it and
// the others wait for that or find it there
// (docs/architecture/07-multi-protocol.md "Multiplexing").

// beginShared starts such a leg with the default 15 s Route timeout.
func (f *legFixture) beginShared(t *testing.T) *Leg {
	t.Helper()
	var l Leg
	if g := l.BeginShared(f.rt, &f.cfg, RouteDeadline(f.clk.Now(), 0), 1); g != GateNone {
		t.Fatalf("BeginShared: gate %d", g)
	}
	return &l
}

// TestSharedLegPassesAnOpenBreaker: a leg that finds a connection sends nothing, so an
// open breaker lets it pass, and so does a half-open one beside its probe. Neither
// counts it, however it ends.
func TestSharedLegPassesAnOpenBreaker(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	openBreaker(t, f)
	for _, r := range []LegResult{LegSuccess, LegFailure} {
		l := f.beginShared(t)
		mustStart(t, l)
		if o := l.Outcome(true, KindNone); o.Attempts != 1 || o.Gate != GateNone {
			t.Errorf("outcome = %+v, want one attempt that no gate refused", o)
		}
		l.End(r)
	}
	f.clk.Advance(DefaultOpenDuration * 6 / 5)
	probe := f.begin(t)
	mustStart(t, probe)
	l := f.beginShared(t)
	mustStart(t, l)
	l.End(LegFailure)
	if s := f.rt.Breaker().State(); s != StateHalfOpen {
		t.Errorf("state = %v after a leg that sent nothing, want half_open as before", s)
	}
	probe.End(LegNotCounted)
	if n := f.beginShared(t); n.BeginShared(f.rt, &f.cfg, time.Time{}, 0) != GateNoEndpoint {
		t.Error("a leg to no Endpoint began")
	}
}

// TestSharedLegAdmit: the leg that opens the connection asks the breaker, as any other
// leg does when it begins, and an attempt the breaker refuses is none.
func TestSharedLegAdmit(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	early := f.beginShared(t)
	mustStart(t, early)
	if r := early.Admit(); r != ReasonRetry || early.Probe() {
		t.Fatalf("Admit = %v with a closed breaker, want %v", r, ReasonRetry)
	}
	openBreaker(t, f)

	refused := f.beginShared(t)
	mustStart(t, refused)
	if r := refused.Admit(); r != ReasonBreakerOpen || refused.Attempts() != 0 {
		t.Fatalf("Admit = %v with an open breaker, %d attempts counted, want %v and none", r, refused.Attempts(), ReasonBreakerOpen)
	}
	if code, _ := errcode.CodeOf(refused.Outcome(false, KindNone).Err(nil)); code != CodeBreakerOpen {
		t.Errorf("the refused leg ends with %s, want %s", code, CodeBreakerOpen)
	}
	refused.End(LegNotCounted)

	if d := early.Decide(wantRetry()); !d.Retry {
		t.Fatalf("Decide = %v, want a retry, which may find a connection", d.Reason)
	}
	mustStart(t, early)
	if r := early.Admit(); r != ReasonBreakerOpen || early.Attempts() != 1 {
		t.Errorf("Admit = %v for a retry with the breaker open since, %d attempts counted, want %v and 1", r, early.Attempts(), ReasonBreakerOpen)
	}
	early.End(LegFailure)

	f.clk.Advance(DefaultOpenDuration * 6 / 5)
	probe, other := f.beginShared(t), f.beginShared(t)
	mustStart(t, probe)
	mustStart(t, other)
	if r := probe.Admit(); r != ReasonRetry || !probe.Probe() {
		t.Fatalf("Admit = %v, probe %t, after openDuration, want the half-open probe", r, probe.Probe())
	}
	if r := other.Admit(); r != ReasonBreakerOpen {
		t.Errorf("Admit = %v beside the probe, want %v", r, ReasonBreakerOpen)
	}
	other.End(LegNotCounted)
	probe.Decide(wantRetry())
	mustStart(t, probe)
	if r := probe.Admit(); r != ReasonRetry {
		t.Errorf("Admit = %v for a retry of the probe, want %v", r, ReasonRetry)
	}
	probe.End(LegFailure)
	if s := f.rt.Breaker().State(); s != StateOpen {
		t.Errorf("state = %v after the probe failed, want open", s)
	}
}

// TestSharedLegCountsWhatItSent: many wait for one dial, and the breaker counts it
// once, with how the leg that sent it ends.
func TestSharedLegCountsWhatItSent(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	counted := func(legs, failures int) {
		t.Helper()
		if s := f.rt.Breaker().Stats(); s.WindowLegs != legs || s.WindowFailures != failures {
			t.Fatalf("the breaker counts %d failures of %d legs, want %d of %d", s.WindowFailures, s.WindowLegs, failures, legs)
		}
	}
	for range 50 {
		l := f.beginShared(t)
		mustStart(t, l)
		l.Decide(RetryInput{})
		l.End(LegFailure)
	}
	counted(0, 0)
	dialer := f.beginShared(t)
	mustStart(t, dialer)
	dialer.Admit()
	dialer.Decide(wantRetry())
	mustStart(t, dialer) // and waits for somebody else this time
	dialer.Decide(RetryInput{})
	dialer.End(LegFailure)
	counted(1, 1)
	luckier := f.beginShared(t)
	mustStart(t, luckier)
	luckier.Admit()
	luckier.Decide(wantRetry())
	mustStart(t, luckier)
	luckier.End(LegSuccess)
	counted(2, 1)
}

// TestSharedLegFreesTheProbe: a leg that took the half-open probe's slot and then sent
// nothing, since the bulkhead was full, gives it back and does not reopen the breaker
// with what an earlier attempt waited for in vain.
func TestSharedLegFreesTheProbe(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	openBreaker(t, f)
	f.clk.Advance(DefaultOpenDuration * 6 / 5)
	full := f.beginShared(t)
	mustStart(t, full)
	full.Decide(wantRetry()) // the first attempt waited in vain
	mustStart(t, full)
	if r := full.Admit(); r != ReasonRetry || !full.Probe() {
		t.Fatalf("Admit = %v, want the half-open probe", r)
	}
	full.AbandonAttempt(GateBulkhead)
	full.End(LegFailure)
	if s := f.rt.Breaker().State(); s != StateHalfOpen {
		t.Fatalf("state = %v after a probe that sent nothing, want half_open", s)
	}
	if next := f.begin(t); !next.Probe() {
		t.Error("the probe slot is still taken")
	}
}

// TestSharedLegRetryBudget: a retry that finds a connection, or waits for one, costs
// the Upstream nothing and takes nothing of the retry budget. One that opens the
// connection takes a unit, and without one it is no attempt.
func TestSharedLegRetryBudget(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	legs := make([]*Leg, 10)
	for i := range legs {
		legs[i] = f.beginShared(t)
		mustStart(t, legs[i])
		if d := legs[i].Decide(wantRetry()); !d.Retry {
			t.Fatalf("leg %d: Decide = %v, want a retry for everybody who waited", i, d.Reason)
		}
		mustStart(t, legs[i])
	}
	if _, n := f.rt.Budget().InFlight(); n != 0 {
		t.Fatalf("%d retries in flight, want none before anybody sends", n)
	}
	for i, l := range legs {
		want, attempts := ReasonRetry, 2
		if i >= DefaultBudgetMin {
			want, attempts = ReasonBudget, 1
		}
		if r := l.Admit(); r != want || l.Attempts() != attempts {
			t.Errorf("leg %d: Admit = %v with %d attempts, want %v and %d", i, r, l.Attempts(), want, attempts)
		}
	}
	for _, l := range legs {
		l.End(LegFailure)
	}
	if o, n := f.rt.Budget().InFlight(); o != 0 || n != 0 {
		t.Errorf("budget holds %d legs and %d retries after the end, want none", o, n)
	}
}
