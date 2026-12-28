// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Token Budget calls on the wire (docs/architecture/06-ai-llm-gateway.md
// "Token Budget"): one script per slot, what a lost or a failed reply
// leaves to settle, and the replies the driver refuses. What budgets
// decide is the conformance suite's.

// budgetCall is a call of reservation id for amount tokens of a 100-token
// hourly entry of config.limits of Policy tb.
func budgetCall(id byte, amount int64, d statestore.Digest) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpBudget, Timeout: callTO, Budget: statestore.Budget{
		ID: statestore.ReservationID{id}, Digest: d, Limits: []statestore.BudgetLimit{{
			BudgetCounter: statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Window: time.Hour}, Limit: 100, Amount: amount,
		}},
	}}
}

// settleWrite is the post-commit write of st.
func settleWrite(st *statestore.Settlement) *statestore.Write {
	return &statestore.Write{Kind: statestore.OpSettle, Timeout: callTO, Settle: st}
}

// budgetUsed returns the server's count for budgetCall's counter on d,
// "" for none, and whether reservation id waits there.
func (f *fixture) budgetUsed(id byte, d statestore.Digest) (used string, waiting bool) {
	f.t.Helper()
	c := budgetCall(id, 0, d).Budget
	f.srv.mu.Lock()
	defer f.srv.mu.Unlock()
	used, _ = f.srv.get(string(keys.AppendBudgetCounter(nil, c.Limits[0].BudgetCounter, f.clk.Now().Truncate(time.Hour), d)))
	return used, f.srv.exists(string(keys.AppendReservation(nil, c.ID, d)))
}

// TestBudgetsOneEvalsha checks that the budgets of one digest run as one
// EVALSHA, labeled script_multi with one budget op each, and that a single
// budget and a settlement count under their own labels.
func TestBudgetsOneEvalsha(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.ready()
	d := statestore.DigestOf("k")
	a, b := budgetCall(1, 10, d), budgetCall(2, 20, d)
	b.Budget.Limits[0].Policy = "other"
	if n := f.consume(a, b); n != 2 || !a.Budget.Reserved || !b.Budget.Reserved {
		t.Fatalf("Consume took %d calls, reserved %v and %v; want 2, both", n, a.Budget.Reserved, b.Budget.Reserved)
	}
	single := budgetCall(3, 5, d)
	f.consume(single)
	w := settleWrite(single.Budget.Release())
	f.write(w)
	if !w.Applied || w.Err != nil {
		t.Fatalf("release: applied %v, Err %v", w.Applied, w.Err)
	}
	if n := f.srv.count("EVALSHA"); n != 3 {
		t.Fatalf("%d EVALSHA for a merged group, a budget and a settlement, want 3", n)
	}
	for _, c := range []struct {
		what string
		got  uint64
		want uint64
	}{
		{"script_multi calls", f.m.call(emit.StateOpScriptMulti, statestore.ResultOK), 1},
		{"budget calls", f.m.call(emit.StateOpBudget, statestore.ResultOK), 1},
		{"settle calls", f.m.call(emit.StateOpSettle, statestore.ResultOK), 1},
		{"budget ops", f.m.ops[emit.StateOpBudget].n.Load(), 3},
		{"settle ops", f.m.ops[emit.StateOpSettle].n.Load(), 1},
		{"budget durations", f.m.durs(emit.StateOpBudget), 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.what, c.got, c.want)
		}
	}
}

// TestBudgetLostReply checks a budget whose reply never came in time: the
// server may hold its reservation, so the call keeps the windows it
// offered, and its release returns R whole if the script ran and changes
// nothing if it did not.
func TestBudgetLostReply(t *testing.T) {
	d := statestore.DigestOf("k")
	for _, tc := range []struct {
		name string
		f    *fault
		err  *statestore.Error
		ran  bool
	}{
		{"the script ran", &fault{cmd: "EVALSHA", hold: make(chan struct{}), times: 1}, statestore.ErrTimeout, true},
		{"the script never ran", &fault{cmd: "EVALSHA", drop: true, times: 1}, statestore.ErrFailed, false},
		{"an unparsable reply", &fault{cmd: "EVALSHA", raw: "+OK\r\n", times: 1}, statestore.ErrFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.ready()
			kept := budgetCall(1, 7, d)
			if f.consume(kept); !kept.Budget.Reserved {
				t.Fatalf("first budget: %+v, Err %v", kept.Budget, kept.Err)
			}
			f.srv.inject(tc.f)
			sent, evals := f.clk.Now(), f.srv.count("EVALSHA")
			c := budgetCall(2, 30, d)
			done := background(func() { f.consume(c) })
			waitFor(t, "the call to be sent", func() bool { return f.srv.count("EVALSHA") > evals })
			var step time.Duration
			if tc.err == statestore.ErrTimeout {
				step = 10 * time.Millisecond
			}
			f.advanceUntil(done, step)
			b := &c.Budget
			if c.Err != tc.err || c.Done || b.Allowed || b.Reserved || b.Denied != -1 {
				t.Fatalf("Done %v Err %v budget %+v, want %v and no answer", c.Done, c.Err, *b, tc.err)
			}
			if !b.Offered.Equal(sent.Truncate(time.Millisecond)) {
				t.Fatalf("offered at %v, want the call's own reading %v", b.Offered, sent)
			}
			if tc.f.hold != nil {
				close(tc.f.hold)
				waitFor(t, "the late reply", func() bool { return f.gate.Len() == 0 })
			}
			want := "7"
			if tc.ran {
				want = "37"
			}
			if used, waiting := f.budgetUsed(2, d); used != want || waiting != tc.ran {
				t.Fatalf("the server counts %s and holds the reservation %v, want %s and %v", used, waiting, want, tc.ran)
			}
			w := settleWrite(b.Release())
			waitFor(t, "a write over a live connection", func() bool {
				f.write(w)
				return w.Err == nil
			})
			if w.Applied != tc.ran {
				t.Fatalf("release applied %v, want %v", w.Applied, tc.ran)
			}
			if used, waiting := f.budgetUsed(2, d); used != "7" || waiting {
				t.Fatalf("after the release the server counts %s and holds the reservation %v, want 7 and false", used, waiting)
			}
		})
	}
}

// TestBudgetErrorReplyLeavesNothing checks that a call the server answered
// with an error, or that was never sent, has nothing to settle: the
// library reserves nothing before an error reply.
func TestBudgetErrorReplyLeavesNothing(t *testing.T) {
	d := statestore.DigestOf("k")
	answered := func(t *testing.T, f *fixture, want *statestore.Error) {
		t.Helper()
		c := budgetCall(9, 30, d)
		// The outcome of an earlier use of the call must not survive.
		c.Budget.Allowed, c.Budget.Reserved, c.Budget.Offered = true, true, f.clk.Now()
		f.consume(c)
		if c.Err != want || c.Done || c.Budget.Allowed || c.Budget.Reserved || c.Budget.Release() != nil {
			t.Fatalf("Done %v Err %v budget %+v; want %v and nothing to settle", c.Done, c.Err, c.Budget, want)
		}
	}
	t.Run("error reply", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		f.ready()
		f.srv.inject(&fault{cmd: "EVALSHA", err: "OOM command not allowed when used memory > 'maxmemory'.", times: 1})
		answered(t, f, statestore.ErrFailed)
	})
	t.Run("a counter that is no count", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		f.ready()
		l := budgetCall(9, 0, d).Budget.Limits[0]
		k := string(keys.AppendBudgetCounter(nil, l.BudgetCounter, f.clk.Now().Truncate(time.Hour), d))
		for _, v := range []string{"-1", "1.5", "", "x", "01", strconv.Itoa(statestore.MaxBudgetCount + 1)} {
			f.srv.mu.Lock()
			f.srv.set(k, v, 1000)
			f.srv.mu.Unlock()
			answered(t, f, statestore.ErrFailed)
		}
	})
	t.Run("breaker open", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		f.ready()
		f.openBreaker()
		answered(t, f, statestore.ErrBreakerOpen)
	})
	t.Run("invalid", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{})
		f.ready()
		for _, edit := range []func(b *statestore.Budget){
			func(b *statestore.Budget) { b.ID = statestore.ReservationID{} },
			func(b *statestore.Budget) { b.Limits = nil },
			func(b *statestore.Budget) { b.Limits[0].Amount = -1 },
			func(b *statestore.Budget) { b.Limits = append(b.Limits, b.Limits[0]) },
		} {
			c := budgetCall(1, 1, d)
			edit(&c.Budget)
			if f.consume(c); c.Err != statestore.ErrFailed || c.Done || c.Budget.Release() != nil {
				t.Fatalf("invalid budget %+v: Done %v Err %v, want RZ-STS-002", c.Budget, c.Done, c.Err)
			}
		}
		good := budgetCall(1, 1, d)
		f.consume(good)
		evals := f.srv.count("EVALSHA")
		for _, st := range []*statestore.Settlement{nil, {}, func() *statestore.Settlement {
			st := good.Budget.Release()
			st.Charges[0].Amount = -1
			return st
		}()} {
			w := settleWrite(st)
			if f.write(w); w.Err != statestore.ErrFailed || w.Applied {
				t.Fatalf("invalid settlement %+v: Err %v Applied %v, want RZ-STS-002", st, w.Err, w.Applied)
			}
		}
		if n := f.srv.count("EVALSHA"); evals != 1 || n != evals {
			t.Fatalf("%d EVALSHA after one valid budget and the invalid ones, want 1", n)
		}
	})
}

// TestBudgetRepliesRefused checks that a reply whose windows, counts or
// decision cannot be the library's fails the call with RZ-STS-002.
func TestBudgetRepliesRefused(t *testing.T) {
	d := statestore.DigestOf("k")
	now := start()
	ws := now.Truncate(time.Hour).UnixMilli()
	reply := func(entries ...string) string {
		return array(append([]string{bulk(strconv.FormatInt(now.Unix(), 10)), bulk("0")}, entries...)...)
	}
	for _, tc := range []struct {
		name, raw string
	}{
		{"no count", reply(array(integer(1)))},
		{"a count without its window", reply(array(integer(1), integer(0)))},
		{"two counters for one limit", reply(array(integer(1), integer(0), integer(ws), integer(0), integer(ws)))},
		{"another window", reply(array(integer(1), integer(0), integer(ws-1)))},
		{"a negative count", reply(array(integer(1), integer(-1), integer(ws)))},
		{"text for a count", reply(array(integer(1), bulk("x"), integer(ws)))},
		{"allowed past the limit", reply(array(integer(1), integer(91), integer(ws)))},
		{"denied within the limit", reply(array(integer(0), integer(90), integer(ws)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.ready()
			f.srv.inject(&fault{cmd: "EVALSHA", raw: tc.raw, times: 1})
			c := budgetCall(1, 10, d)
			f.consume(c)
			if c.Err != statestore.ErrFailed || c.Done || c.Budget.Reserved {
				t.Fatalf("Done %v Err %v budget %+v, want RZ-STS-002", c.Done, c.Err, c.Budget)
			}
			if c.Budget.Offered.IsZero() {
				t.Fatal("a reply that proves nothing left nothing to settle")
			}
		})
	}
	// The same shape with the library's own numbers is an answer.
	f := newFixture(t, fixtureOptions{})
	f.ready()
	f.srv.inject(&fault{cmd: "EVALSHA", raw: reply(array(integer(1), integer(90), integer(ws))), times: 1})
	c := budgetCall(1, 10, d)
	if f.consume(c); c.Err != nil || !c.Budget.Reserved || c.Budget.Limits[0].Used != 100 {
		t.Fatalf("Err %v budget %+v, want 100 used", c.Err, c.Budget)
	}
}

// TestSettlementRefusesABrokenRecord checks that a settlement moves no
// counter when its record or a counter is not one the library wrote, and
// leaves the record waiting.
func TestSettlementRefusesABrokenRecord(t *testing.T) {
	d := statestore.DigestOf("k")
	for _, tc := range []struct{ name, record, counter string }{
		{"an empty record", "", "30"},
		{"another record", "x", "30"},
		{"two amounts for one counter", "a30a1", "30"},
		{"an amount past the largest", "a9007199254740992", "30"},
		{"a counter that is no count", "a30", "3e1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.ready()
			c := budgetCall(1, 30, d)
			f.consume(c)
			l := &c.Budget.Limits[0]
			f.srv.mu.Lock()
			f.srv.set(string(keys.AppendReservation(nil, c.Budget.ID, d)), tc.record, 10_000)
			f.srv.set(string(keys.AppendBudgetCounter(nil, l.BudgetCounter, l.WindowStart, d)), tc.counter, 10_000)
			f.srv.mu.Unlock()
			w := settleWrite(c.Budget.Settle(func(int) int64 { return 5 }))
			f.write(w)
			if w.Err != statestore.ErrFailed || w.Applied {
				t.Fatalf("Err %v Applied %v, want RZ-STS-002", w.Err, w.Applied)
			}
			if used, waiting := f.budgetUsed(1, d); used != tc.counter || !waiting {
				t.Fatalf("the server counts %q and holds the record %v, want %q and true", used, waiting, tc.counter)
			}
		})
	}
}

// behind sets the server's clock behind the Node's.
func (f *fixture) behind(by time.Duration) {
	clk := &skewClock{base: f.clk}
	clk.off.Store(int64(-by))
	f.srv.mu.Lock()
	defer f.srv.mu.Unlock()
	f.srv.clk = clk
}

// TestBudgetSkewLog checks the warning of a budget no candidate window of
// which holds the server's clock: once per interval, with the counter that
// failed, the Consumer quota's name or the Policy, its unit and window.
func TestBudgetSkewLog(t *testing.T) {
	d := statestore.DigestOf("k")
	long := statestore.BudgetLimit{BudgetCounter: statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Window: 1000 * time.Hour}, Limit: 10, Amount: 1}
	for _, tc := range []struct {
		name string
		c    statestore.BudgetCounter
		want string
	}{
		{"an entry of config.limits", statestore.BudgetCounter{Policy: "tb", Unit: "USD", Window: time.Hour}, "policy=tb unit=USD window=1h0m0s"},
		{"a month of config.limits", statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Month: true}, "policy=tb unit=tokens window=month"},
		{"a Consumer quota", statestore.BudgetCounter{Quota: "plan", Window: time.Hour}, "quota=plan window=1h0m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{})
			f.ready()
			f.behind(70 * 24 * time.Hour)
			for range 2 {
				first := budgetCall(1, 1, d)
				first.Budget.Limits = []statestore.BudgetLimit{{BudgetCounter: tc.c, Limit: 10, Amount: 1}}
				f.consume(first)
				if first.Err != statestore.ErrFailed || first.Budget.Release() != nil {
					t.Fatalf("Err %v, %+v; want RZ-STS-002 and nothing to settle", first.Err, first.Budget)
				}
			}
			text := f.logs.text()
			if n := strings.Count(text, "state store clock skew"); n != 1 || !strings.Contains(text, tc.want) {
				t.Fatalf("%d skew warnings, want 1 with %q:\n%s", n, tc.want, text)
			}
		})
	}
	// The second limit of the second call is the one that fails.
	f := newFixture(t, fixtureOptions{})
	f.ready()
	f.behind(2 * time.Hour)
	a, b := budgetCall(1, 1, d), budgetCall(2, 1, d)
	a.Budget.Limits = []statestore.BudgetLimit{long}
	hour := long
	hour.Policy, hour.Window = "second", time.Hour
	b.Budget.Limits = []statestore.BudgetLimit{long, hour}
	f.consume(a, b)
	if a.Err != statestore.ErrFailed || b.Err != statestore.ErrFailed || a.Budget.Release() != nil {
		t.Fatalf("Err %v and %v, want RZ-STS-002 for both", a.Err, b.Err)
	}
	if text := f.logs.text(); !strings.Contains(text, "policy=second unit=tokens window=1h0m0s") {
		t.Fatalf("the warning names no failing counter:\n%s", text)
	}
}

// TestSettlementLostReply checks that a settlement whose reply came too
// late fails with RZ-STS-001 and, sent again, applies nothing: it settled
// once.
func TestSettlementLostReply(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.ready()
	d := statestore.DigestOf("k")
	c := budgetCall(1, 30, d)
	f.consume(c)
	st := c.Budget.Settle(func(int) int64 { return 12 })
	hold := f.srv.inject(&fault{cmd: "EVALSHA", hold: make(chan struct{}), times: 1})
	first := settleWrite(st)
	f.advanceUntil(background(func() { f.write(first) }), 10*time.Millisecond)
	if first.Err != statestore.ErrTimeout || first.Applied {
		t.Fatalf("held settlement: Err %v Applied %v, want RZ-STS-001", first.Err, first.Applied)
	}
	close(hold.hold)
	waitFor(t, "the late reply", func() bool { return f.gate.Len() == 0 })
	second := settleWrite(st)
	f.write(second)
	if second.Err != nil || second.Applied {
		t.Fatalf("the settlement again: Err %v Applied %v, want an answer that applied nothing", second.Err, second.Applied)
	}
	if used, waiting := f.budgetUsed(1, d); used != "12" || waiting {
		t.Fatalf("the server counts %s and holds the reservation %v, want 12 and false", used, waiting)
	}
}
