// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// Token Budgets on the memory driver: its key bound, its warnings and what
// it keeps of a call. What budgets decide is the conformance suite's.

// budgetCall is a call of reservation id for amount tokens of a 100-token
// entry of config.limits of Policy tb per window.
func budgetCall(id byte, window time.Duration, amount int64, d statestore.Digest) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpBudget, Timeout: 50 * time.Millisecond, Budget: statestore.Budget{
		ID: statestore.ReservationID{id}, Digest: d, Limits: []statestore.BudgetLimit{{
			BudgetCounter: statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Window: window}, Limit: 100, Amount: amount,
		}},
	}}
}

// settle settles b at charge on its one limit.
func settleWrite(b *statestore.Budget, charge int64) *statestore.Write {
	return &statestore.Write{Kind: statestore.OpSettle, Timeout: time.Second, Settle: b.Settle(func(int) int64 { return charge })}
}

// used returns the live count of c's first counter.
func (f *fixture) used(c *statestore.Call) string {
	l := &c.Budget.Limits[0]
	ws := l.WindowStart
	if ws.IsZero() {
		ws = f.clk.Now().Truncate(l.Window)
	}
	st, _ := inspect(f.d, statestoretest.Key{Kind: statestoretest.KeyBudget, Counter: l.BudgetCounter, WindowStart: ws, Digest: c.Budget.Digest})
	return st.Value
}

// TestBudgetFullShard checks that a full shard refuses a reservation
// whole, with RZ-STS-002: neither its record nor a charge stays. A denial
// and a settlement need no room, and a settlement gives its record's back.
func TestBudgetFullShard(t *testing.T) {
	f := newFixture(t, Options{Shards: 1, MaxEntries: 4, SweepInterval: time.Hour}, nil)
	d := statestore.DigestOf("k")
	first, second := budgetCall(1, time.Hour, 10, d), budgetCall(2, time.Hour, 20, d)
	f.consume(first)
	f.consume(second)
	if !first.Budget.Reserved || !second.Budget.Reserved || f.keys() != 3 {
		t.Fatalf("reserved %v, %v with %d keys; want both on 3 keys, one counter and two records", first.Budget.Reserved, second.Budget.Reserved, f.keys())
	}
	// A record and a new counter do not fit in the one key left, nor do
	// two records beside each other.
	for _, group := range [][]*statestore.Call{
		{budgetCall(3, time.Minute, 5, d)},
		{budgetCall(3, time.Hour, 5, d), budgetCall(4, time.Hour, 5, d)},
	} {
		f.consume(group...)
		for i, c := range group {
			if c.Err != statestore.ErrFailed || c.Done || c.Budget.Allowed || c.Budget.Release() != nil {
				t.Fatalf("budget %d of %d on a full shard: Done %v Err %v %+v, want RZ-STS-002", i+1, len(group), c.Done, c.Err, c.Budget)
			}
		}
	}
	if n, used := f.keys(), f.used(first); n != 3 || used != "30" {
		t.Fatalf("%d keys and %s used after the refusals, want 3 and 30", n, used)
	}
	third := budgetCall(3, time.Hour, 5, d)
	if f.consume(third); !third.Budget.Reserved || f.keys() != 4 {
		t.Fatalf("the last key: %+v, Err %v", third.Budget, third.Err)
	}
	over := budgetCall(5, time.Hour, 66, d)
	if f.consume(over); over.Err != nil || over.Budget.Allowed || over.Budget.Limits[0].Used != 35 {
		t.Fatalf("a denial on a full shard: Err %v %+v, want denied at 35", over.Err, over.Budget)
	}
	w := settleWrite(&first.Budget, 4)
	if f.write(w); w.Err != nil || !w.Applied || f.keys() != 3 {
		t.Fatalf("a settlement on a full shard: Err %v Applied %v, %d keys left; want 3", w.Err, w.Applied, f.keys())
	}
	again := budgetCall(6, time.Hour, 71, d)
	if f.consume(again); !again.Budget.Reserved || f.used(again) != "100" {
		t.Fatalf("in the room of the settled record: Err %v %+v", again.Err, again.Budget)
	}
}

// TestBudgetKeepsNothingOfTheCall checks that a reservation holds its own
// copy: what the caller writes into the call or the settlement's budget
// afterwards changes no settlement.
func TestBudgetKeepsNothingOfTheCall(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	d := statestore.DigestOf("k")
	c := budgetCall(1, time.Hour, 60, d)
	f.consume(c)
	w := settleWrite(&c.Budget, 25)
	c.Budget.Limits[0].Amount, c.Budget.Limits[0].Policy, c.Budget.Digest = 1, "other", statestore.DigestOf("other")
	if f.write(w); w.Err != nil || !w.Applied {
		t.Fatalf("settlement: Err %v Applied %v", w.Err, w.Applied)
	}
	after := budgetCall(2, time.Hour, 0, d)
	if f.consume(after); after.Budget.Limits[0].Used != 25 {
		t.Fatalf("%d used, want 25", after.Budget.Limits[0].Used)
	}
}

// TestBudgetSkewLog checks the warning of a budget no candidate window of
// which holds the store's clock: once per interval, with the counter that
// failed, the Consumer quota's name or the Policy, its unit and window.
func TestBudgetSkewLog(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    statestore.BudgetCounter
		want map[string]string
	}{
		{"an entry of config.limits", statestore.BudgetCounter{Policy: "tb", Unit: "USD", Window: time.Hour}, map[string]string{"policy": "tb", "unit": "USD", "window": "1h0m0s"}},
		{"a month of config.limits", statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Month: true}, map[string]string{"policy": "tb", "unit": "tokens", "window": "month"}},
		{"a Consumer quota", statestore.BudgetCounter{Quota: "plan", Window: time.Hour}, map[string]string{"quota": "plan", "window": "1h0m0s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := clocktest.New(start())
			node := &skewClock{base: server}
			node.off.Store(int64(70 * 24 * time.Hour))
			logs := &logRecorder{}
			d, err := New(context.Background(), statestore.Config{}, statestore.Deps{Clock: node, Logger: newLogger(logs)}, Options{ServerClock: server})
			if err != nil {
				t.Fatal(err)
			}
			defer closeDriver(t, d)
			for range 2 {
				// The first limit's window holds both clocks.
				c := budgetCall(1, 100_000*time.Hour, 1, statestore.DigestOf("k"))
				c.Budget.Limits = append(c.Budget.Limits, statestore.BudgetLimit{BudgetCounter: tc.c, Limit: 10, Amount: 1})
				d.Consume(context.Background(), budget(0), []*statestore.Call{c})
				if c.Err != statestore.ErrFailed || c.Budget.Release() != nil {
					t.Fatalf("Err %v %+v, want RZ-STS-002 and nothing to settle", c.Err, c.Budget)
				}
			}
			recs := logs.records()
			if len(recs) != 1 || !strings.Contains(recs[0].Message, "clock skew") || attr(recs[0], "code") != statestore.ErrFailed.Code() {
				t.Fatalf("records %v, want one skew warning", recs)
			}
			for k, v := range tc.want {
				if got := attr(recs[0], k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
			if n := attr(recs[0], "quota"); tc.c.Quota == "" && n != "" {
				t.Errorf("quota = %q for an entry of config.limits", n)
			}
		})
	}
}
