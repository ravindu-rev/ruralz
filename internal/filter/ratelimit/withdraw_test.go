// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ratelimit

import (
	"context"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// attempt begins an attempt of a message on f, which goes on until withdraw.
func (fx *fixture) attempt(tb testing.TB, f *Filter, v *expr.Vars) (x *filtertest.Exchange, r filter.Result) {
	tb.Helper()
	rb := statestore.NewRequestBudget(time.Second, 0)
	x = &filtertest.Exchange{VarsV: v, StateDeadline: &rb}
	call := statestore.Call{Batch: -1}
	r, done := f.Prepare(context.Background(), x, &call)
	if !done {
		fx.store.Consume(context.Background(), &rb, []*statestore.Call{&call})
		if !call.Done && call.Err == nil {
			call.Err = statestore.ErrNotAttempted
		}
		r = f.Complete(context.Background(), x, &call)
	}
	return x, r
}

// withdraw ends the attempt of x without a trace.
func withdraw(f *Filter, x filter.Exchange) {
	f.Withdraw(context.Background(), x)
	f.Finish(context.Background(), x)
}

// TestWithdraw checks what an attempt that leaves no trace gives back: the tokens of
// every applied limit, once, and no more than each bucket had room for since.
func TestWithdraw(t *testing.T) {
	for _, tc := range []struct {
		name string
		// spent is taken before the attempt, and used by others while it runs, after it
		// went on for lasts.
		spent, cost, used int64
		lasts             time.Duration
		// left is what the bucket of 10 per second holds in the end.
		left int64
	}{
		{name: "at once, from a full bucket", cost: 4, left: 10},
		{name: "at once, from a bucket in use", spent: 5, cost: 4, left: 5},
		{name: "the last tokens", spent: 6, cost: 4, left: 4},
		{name: "a bucket that never was full since", spent: 6, cost: 4, lasts: 200 * time.Millisecond, left: 6},
		{name: "a bucket that others empty", spent: 2, cost: 4, used: 4, left: 4},
		// Without the attempt the bucket had been full, and the refill of 2 lost.
		{name: "what the refill has replaced", cost: 4, lasts: 200 * time.Millisecond, left: 10},
		{name: "what the refill has replaced, and others took", cost: 4, lasts: 200 * time.Millisecond, used: 8, left: 2},
		{name: "after the bucket was full again", cost: 4, lasts: time.Minute, used: 10, left: 0},
		// The part of a token that has come counts as a whole one.
		{name: "a part of a token", cost: 1, lasts: 50 * time.Millisecond, used: 1, left: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture(t, nil)
			cfg := keyed(limit(10, time.Second))
			cfg.Cost = ptr(`int(request.headers["x-cost"])`)
			cfg.LocalOnly = ptr(true)
			f, _ := fx.build(t, "rl", cfg)
			costs := func(n int64) *expr.Vars {
				v := vars("a", "")
				v.Request.Header.Set("X-Cost", strconv.FormatInt(n, 10))
				return v
			}
			take := func(n int64) {
				for range n {
					if o := fx.request(t, f, costs(1)); o.r.Outcome != filter.Continue {
						t.Fatalf("another request gets %+v", o.r)
					}
				}
			}
			take(tc.spent)
			x, r := fx.attempt(t, f, costs(tc.cost))
			if r.Outcome != filter.Continue {
				t.Fatalf("the attempt gets %+v", r)
			}
			fx.clk.Advance(tc.lasts)
			take(tc.used)
			f.Withdraw(context.Background(), x)
			withdraw(f, x)
			if n, _ := fx.tokens(f, "a", 0); n != tc.left {
				t.Errorf("the bucket holds %d tokens, want %d", n, tc.left)
			}
			if x.State != nil {
				t.Error("Finish left the request state in the slot")
			}
		})
	}
}

// TestWithdrawFromEveryLimit checks a Policy with several limits over the State Store:
// each bucket gets its tokens back by its own refill, also where GCRA denied the
// attempt, and an attempt that took none or gave them back already gives nothing.
func TestWithdrawFromEveryLimit(t *testing.T) {
	fx := newFixture(t, nil)
	cfg := keyed(limit(10, time.Second), limit(5, time.Minute))
	cfg.Cost = ptr("2")
	f, _ := fx.build(t, "rl", cfg)
	left := func(what string, want ...int64) {
		t.Helper()
		for i, n := range want {
			if got, _ := fx.tokens(f, "a", i); got != n {
				t.Errorf("%s: bucket %d holds %d, want %d", what, i, got, n)
			}
		}
	}
	x, r := fx.attempt(t, f, vars("a", ""))
	if r.Outcome != filter.Continue {
		t.Fatalf("the attempt gets %+v", r)
	}
	left("after the attempt took 2 of each", 8, 3)
	fx.clk.Advance(100 * time.Millisecond)
	withdraw(f, x)
	left("after 100 ms, which refill one of them by 1", 10, 4)

	undone := &filtertest.Exchange{VarsV: vars("a", "")}
	var call statestore.Call
	if _, done := f.Prepare(context.Background(), undone, &call); done {
		t.Fatal("Prepare decided; want a pending GCRA call")
	}
	f.Undo(undone)
	withdraw(f, undone)
	left("after an attempt that Undo took back", 10, 4)
	withdraw(f, &filtertest.Exchange{VarsV: vars("a", "")})
	left("after an attempt that the Policy had no part in", 10, 4)

	// What GCRA has counted stays counted, so the State Store denies an attempt in the
	// end, which gives back the tokens that it took before.
	denied := false
	for range 10 {
		x, r := fx.attempt(t, f, vars("a", ""))
		withdraw(f, x)
		left("after an attempt at the limit", 10, 4)
		if denied = r.Outcome == filter.Respond; denied {
			if r.Response.Code != CodeGlobalDeny {
				t.Errorf("the attempt is denied with %s, want %s", r.Response.Code, CodeGlobalDeny)
			}
			break
		}
	}
	if !denied {
		t.Error("the State Store denied no attempt")
	}
}

// TestWithdrawFailingOpen checks the tokens of the fail-open refill, which each window
// brings anew: an attempt gives them back in the window it took them from, and in no
// later one. One that took the tokens of the continuous refill gives none back to the
// other, which goes on with what the bucket held.
func TestWithdrawFailingOpen(t *testing.T) {
	fx := newFixture(t, nil)
	f, _ := fx.build(t, "rl", keyed(limit(4, time.Second)))
	fx.store.failWith(statestore.ErrTimeout)
	left := func(what string, want int64) {
		t.Helper()
		if n, _ := fx.tokens(f, "a", 0); n != want {
			t.Errorf("%s: the bucket holds %d, want %d", what, n, want)
		}
	}
	x, _ := fx.attempt(t, f, vars("a", ""))
	if !fx.failingOpen(f) {
		t.Fatal("the bucket is not on the fail-open refill")
	}
	withdraw(f, x)
	left("after the attempt that switched the refill", 3)
	x, _ = fx.attempt(t, f, vars("a", ""))
	left("with an attempt in the window", 2)
	withdraw(f, x)
	left("after it in the same window", 3)
	x, _ = fx.attempt(t, f, vars("a", ""))
	fx.clk.Advance(time.Second)
	fx.request(t, f, vars("a", ""))
	withdraw(f, x)
	left("after it in the next window, with another request", 3)
}

// FuzzWithdrawnAttempts runs requests of one key among attempts that leave no trace, of
// which one is under way at a time, and checks that the requests are admitted as if
// there were no such attempts at most: a bucket and its refill, or while failing open
// the allowance of each window.
func FuzzWithdrawnAttempts(f *testing.F) {
	// The refill replaces the token of the attempt, a request takes the whole bucket, and
	// the attempt ends.
	f.Add(uint8(3), uint16(1500), false, []byte{0x02, 0x4c, 0x03, 0x00})
	f.Add(uint8(4), uint16(1000), false, []byte{0, 2, 0, 0, 3, 0, 0, 66, 3, 0, 0, 0, 0, 2, 130, 0, 0, 3, 0})
	f.Add(uint8(9), uint16(400), false, []byte{2, 70, 11, 0, 4, 8, 3, 0, 4, 8, 0, 4, 8, 0, 2, 200, 3, 0, 0, 0})
	f.Add(uint8(3), uint16(700), true, []byte{0, 2, 0, 3, 0, 0, 2, 67, 0, 0, 0, 2, 131, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, reqRaw uint8, windowRaw uint16, failing bool, events []byte) {
		requests := int64(reqRaw%20) + 1
		window := time.Duration(windowRaw%2000+100) * time.Millisecond
		if len(events) > 300 {
			events = events[:300]
		}
		start := time.Date(2026, 10, 29, 9, 0, 0, 0, time.UTC)
		clk := clocktest.New(start)
		mem, err := memory.New(context.Background(), statestore.Config{Driver: statestore.DriverMemory},
			statestore.Deps{Clock: clk, Logger: slog.New(slog.DiscardHandler)}, memory.Options{Shards: 4, MaxEntries: 4096})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = mem.Close(context.Background()) }()
		fx := &fixture{clk: clk, table: smallTable(t, clk, nil), store: &countingStore{Store: mem}, cel: celtest.Compiler(t)}
		if failing {
			fx.store.failWith(statestore.ErrTimeout)
		}
		flt, _ := fx.build(t, "rl", &v1alpha1.RateLimitConfig{
			Key: `request.headers["x-key"]`, Cost: ptr(`int(request.headers["x-cost"])`),
			Limits: []v1alpha1.RateLimit{{Requests: requests, Window: v1alpha1.Duration(window)}}, LocalOnly: ptr(!failing),
		})
		admitted := func(r filter.Result) bool {
			return r.Outcome == filter.Continue || failing && r.Outcome == filter.CannotDecide
		}
		var (
			out     []admission
			attempt *filtertest.Exchange
		)
		// An event moves the time by up to 15 steps of a sixteenth of the window, and is a
		// request of a cost up to 4, or begins or ends an attempt.
		for _, b := range events {
			clk.Advance(time.Duration(b>>4) * window / 16)
			cost := int64(b>>2&3) + 1
			v := vars("client", "")
			v.Request.Header.Set("X-Cost", strconv.FormatInt(cost, 10))
			switch {
			case b&3 < 2:
				if admitted(fx.request(t, flt, v).r) {
					out = append(out, admission{at: clk.Now().Sub(start), cost: cost})
				}
			case attempt == nil:
				attempt, _ = fx.attempt(t, flt, v)
			default:
				withdraw(flt, attempt)
				attempt = nil
			}
		}
		if failing {
			checkAligned(t, out, window, requests)
			return
		}
		checkBucket(t, out, window, requests, 1)
	})
}
