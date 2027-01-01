// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package resilience

import (
	"errors"
	"testing"
	"time"
)

// Tests for the bookkeeping of a hedge, the second attempt beside a leg's first one
// (docs/architecture/09-traffic-management-and-resilience.md "Hedging").

// hedged starts a leg with attempts retries whose first attempt runs.
func (f *legFixture) hedged(t *testing.T, attempts int) *Leg {
	t.Helper()
	f.cfg.Retry.Attempts = attempts
	f.cfg.Retry.HedgeDelay = time.Millisecond
	l := f.begin(t)
	mustStart(t, l)
	return l
}

// TestStartHedgeCountsAsARetry: a hedge is attempt 2, takes a unit of the retry
// budget until the leg ends, and has an attempt timeout of its own: the leg time left
// at its start, divided by the retries that are left after it plus one.
func TestStartHedgeCountsAsARetry(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	l := f.hedged(t, 2)
	f.clk.Advance(3 * time.Second)
	a, r := l.StartHedge()
	if r != ReasonRetry {
		t.Fatalf("StartHedge = %v, want a hedge", r)
	}
	if want := f.clk.Now(); a.Number != 2 || !a.Start.Equal(want) || a.PerTry != 6*time.Second ||
		!a.Deadline.Equal(want.Add(6*time.Second)) || !errors.Is(a.Cause, ErrAttemptTimeout) {
		t.Errorf("hedge = %+v, want attempt 2 that starts now and has half of the 12 s left", a)
	}
	if o, n := f.rt.Budget().InFlight(); o != 1 || n != 1 || l.Retries() != 1 || l.Attempts() != 2 {
		t.Errorf("%d legs and %d retries in flight, the leg made %d retries and %d attempts, want 1, 1, 1 and 2", o, n, l.Retries(), l.Attempts())
	}
	l.End(LegSuccess)
	if o, n := f.rt.Budget().InFlight(); o != 0 || n != 0 {
		t.Errorf("%d legs and %d retries in flight after the end, want none", o, n)
	}
}

// TestStartHedgeWithThePerTryTimeout: retries.perTryTimeout bounds a hedge as it
// bounds any attempt, and the leg deadline does where it comes first.
func TestStartHedgeWithThePerTryTimeout(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	f.cfg.Retry.PerTryTimeout = 4 * time.Second
	l := f.hedged(t, 2)
	if a, r := l.StartHedge(); r != ReasonRetry || a.PerTry != 4*time.Second || !errors.Is(a.Cause, ErrAttemptTimeout) {
		t.Errorf("hedge = %+v, %v, want 4 s of its own", a, r)
	}
	l.End(LegSuccess)

	late := f.hedged(t, 2)
	f.clk.Advance(13 * time.Second)
	if a, r := late.StartHedge(); r != ReasonRetry || !a.Deadline.Equal(late.Deadline()) || !errors.Is(a.Cause, ErrLegTimeout) {
		t.Errorf("hedge = %+v, %v, want one that the leg deadline ends", a, r)
	}
	late.End(LegSuccess)
}

// TestStartHedgeRefused: a hedge needs what a retry needs, and a refused one takes
// nothing of the budget and leaves the attempt that runs as it was.
func TestStartHedgeRefused(t *testing.T) {
	tests := []struct {
		name string
		leg  func(t *testing.T, f *legFixture) *Leg
		want Reason
		// attempts and retries are those of the Upstream in flight after it.
		attempts, retries int
	}{
		{"attempts: 0", func(t *testing.T, f *legFixture) *Leg { return f.hedged(t, 0) }, ReasonAttempts, 1, 0},
		{"no retry left", func(t *testing.T, f *legFixture) *Leg {
			l := f.hedged(t, 1)
			if _, r := l.StartHedge(); r != ReasonRetry {
				t.Fatalf("the first hedge: %v", r)
			}
			return l
		}, ReasonAttempts, 2, 1},
		{"the leg deadline has passed", func(t *testing.T, f *legFixture) *Leg {
			l := f.hedged(t, 1)
			f.clk.Advance(DefaultRouteTimeout)
			return l
		}, ReasonDeadline, 1, 0},
		{"an open breaker", func(t *testing.T, f *legFixture) *Leg {
			l := f.hedged(t, 1)
			openBreaker(t, f)
			return l
		}, ReasonBreakerOpen, 1, 0},
		{"an empty budget", func(t *testing.T, f *legFixture) *Leg {
			f.cfg.Retry.Budget = BudgetConfig{Percent: 99}
			return f.hedged(t, 1)
		}, ReasonBudget, 1, 0},
		{"a shared connection", func(t *testing.T, f *legFixture) *Leg {
			f.cfg.Retry.Attempts = 1
			l := f.beginShared(t)
			mustStart(t, l)
			return l
		}, ReasonNotWanted, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newLegFixture(fixedSource{0})
			l := tt.leg(t, f)
			if a, r := l.StartHedge(); r != tt.want || a != (Attempt{}) {
				t.Errorf("StartHedge = %+v, %v, want none for %v", a, r, tt.want)
			}
			if _, n := f.rt.Budget().InFlight(); n != tt.retries || l.Attempts() != tt.attempts {
				t.Errorf("%d retries in flight and %d attempts, want %d and %d", n, l.Attempts(), tt.retries, tt.attempts)
			}
			l.AbandonHedge() // one that was refused has nothing to give back
			if tt.retries == 0 && l.Attempts() != tt.attempts {
				t.Errorf("%d attempts after abandoning no hedge, want %d", l.Attempts(), tt.attempts)
			}
			l.End(LegNotCounted)
		})
	}
	if _, r := new(Leg).StartHedge(); r != ReasonNotWanted {
		t.Errorf("StartHedge of an idle leg = %v, want none", r)
	}
}

// TestStartHedgeOfTheProbe: the leg that probes a half-open breaker may hedge, as it
// may retry, and no other leg may.
func TestStartHedgeOfTheProbe(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	old := f.hedged(t, 1)
	openBreaker(t, f)
	f.clk.Advance(DefaultOpenDuration * 6 / 5)
	f.cfg.Timeout = time.Hour
	probe := f.hedged(t, 1)
	if !probe.Probe() {
		t.Fatal("the leg is not the probe")
	}
	if _, r := probe.StartHedge(); r != ReasonRetry {
		t.Errorf("StartHedge of the probe = %v, want a hedge", r)
	}
	if _, r := old.StartHedge(); r == ReasonRetry {
		t.Error("a leg that is not the probe hedged while the breaker is half-open")
	}
	probe.End(LegSuccess)
	old.End(LegNotCounted)
}

// TestAbandonHedge: a hedge that was not sent is no attempt and no retry, its unit of
// the budget is free at once, and the leg may still retry as often as before.
func TestAbandonHedge(t *testing.T) {
	f := newLegFixture(fixedSource{0})
	l := f.hedged(t, 1)
	if _, r := l.StartHedge(); r != ReasonRetry {
		t.Fatalf("StartHedge = %v", r)
	}
	l.AbandonHedge()
	l.AbandonHedge() // a second time it changes nothing
	if o, n := f.rt.Budget().InFlight(); o != 1 || n != 0 || l.Attempts() != 1 || l.Retries() != 0 {
		t.Fatalf("%d legs and %d retries in flight, %d attempts and %d retries of the leg, want 1, 0, 1 and 0", o, n, l.Attempts(), l.Retries())
	}
	if d := l.Decide(wantRetry()); !d.Retry {
		t.Fatalf("Decide after an abandoned hedge = %v, want the retry it has", d.Reason)
	}
	if a := mustStart(t, l); a.Number != 2 {
		t.Errorf("the retry is attempt %d, want 2", a.Number)
	}
	l.AbandonHedge() // the attempt that runs now is no hedge
	if l.Attempts() != 2 || l.Retries() != 1 {
		t.Errorf("%d attempts and %d retries after abandoning no hedge, want 2 and 1", l.Attempts(), l.Retries())
	}
	l.End(LegSuccess)
}

// TestDecideAfterAHedge: when both attempts came to nothing, the leg goes on as after
// its second one. The next retry backs off as the second, takes a unit of its own and
// is attempt 3, and the hedge counts for retries.attempts.
func TestDecideAfterAHedge(t *testing.T) {
	f := newLegFixture(fixedSource{^uint64(0)})
	l := f.hedged(t, 2)
	if _, r := l.StartHedge(); r != ReasonRetry {
		t.Fatalf("StartHedge = %v", r)
	}
	d := l.Decide(wantRetry())
	if !d.Retry || d.Delay != 2*DefaultBackoffBase {
		t.Fatalf("Decide = %+v, want a retry after the longest second backoff", d)
	}
	l.AbandonHedge() // it ran, so it stays counted
	if a := mustStart(t, l); a.Number != 3 || l.Retries() != 2 {
		t.Errorf("the retry is attempt %d of a leg with %d retries, want 3 and 2", a.Number, l.Retries())
	}
	if d := l.Decide(wantRetry()); d.Reason != ReasonAttempts {
		t.Errorf("Decide after attempt 3 = %v, want no attempts left", d.Reason)
	}
	l.End(LegFailure)
}

// TestRepeatableMethod: GET, HEAD, OPTIONS, PUT and DELETE, as they are spelled.
func TestRepeatableMethod(t *testing.T) {
	want := map[string]bool{
		"GET": true, "HEAD": true, "OPTIONS": true, "PUT": true, "DELETE": true,
		"POST": false, "PATCH": false, "CONNECT": false, "TRACE": false, "QUERY": false, "get": false, "": false,
	}
	for m, ok := range want {
		if got := RepeatableMethod(m); got != ok {
			t.Errorf("RepeatableMethod(%q) = %v, want %v", m, got, ok)
		}
	}
}
