// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// Tests of the reference Model's Token Budgets against literal numbers, and
// of the Fake's answers to them.

// tokens is an entry of config.limits of Policy tb: limit tokens per
// window, of which the call reserves amount.
func tokens(window time.Duration, limit, amount int64) statestore.BudgetLimit {
	return statestore.BudgetLimit{
		BudgetCounter: statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Window: window}, Limit: limit, Amount: amount,
	}
}

// budgetCall is the call of reservation id for the key "k".
func budgetCall(id byte, limits ...statestore.BudgetLimit) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpBudget, Timeout: 50 * time.Millisecond, Budget: statestore.Budget{
		ID: statestore.ReservationID{id}, Digest: statestore.DigestOf("k"), Limits: limits,
	}}
}

// charging settles every limit of b at n.
func charging(b *statestore.Budget, n int64) *statestore.Settlement {
	return b.Settle(func(int) int64 { return n })
}

// TestModelBudget covers one budget: reserved while what is left covers it,
// denied whole with the count unchanged otherwise, by the counter that
// closes last; nothing always covered; and the calls the library refuses.
func TestModelBudget(t *testing.T) {
	m := statestoretest.NewModel()
	now := start().Add(20 * time.Minute)
	run := func(c *statestore.Call) statestore.Budget {
		t.Helper()
		if !m.Consume(now, now, []*statestore.Call{c}) || !c.Done {
			t.Fatalf("the model refused %+v", c.Budget)
		}
		return c.Budget
	}
	first := run(budgetCall(1, tokens(time.Hour, 100, 60), tokens(24*time.Hour, 1000, 60)))
	hour, day := first.Limits[0], first.Limits[1]
	if !first.Allowed || !first.Reserved || first.Denied != -1 || !first.Offered.Equal(now) || !first.ServerNow.Equal(now) || hour.Used != 60 || day.Used != 60 {
		t.Fatalf("first: %+v", first)
	}
	if !hour.WindowStart.Equal(start()) || !hour.WindowEnd.Equal(start().Add(time.Hour)) || !day.WindowEnd.Equal(start().Add(12*time.Hour)) {
		t.Fatalf("windows: %+v", first.Limits)
	}
	deny := run(budgetCall(2, tokens(time.Hour, 100, 41), tokens(24*time.Hour, 1000, 41)))
	if deny.Allowed || deny.Reserved || deny.Denied != 0 || deny.RetryAfter != 40*time.Minute || deny.Limits[0].Used != 60 || !deny.Offered.IsZero() {
		t.Fatalf("one above what is left: %+v", deny)
	}
	both := run(budgetCall(2, tokens(time.Hour, 100, 41), tokens(24*time.Hour, 100, 41)))
	if both.Denied != 1 || both.RetryAfter != 11*time.Hour+40*time.Minute {
		t.Fatalf("both counters: %+v", both)
	}
	if last := run(budgetCall(3, tokens(time.Hour, 100, 40))); !last.Reserved || last.Limits[0].Used != 100 {
		t.Fatalf("exactly what is left: %+v", last)
	}
	if none := run(budgetCall(4, tokens(time.Hour, 50, 0))); !none.Reserved || none.Limits[0].Used != 100 {
		t.Fatalf("nothing of a spent budget: %+v", none)
	}
	if n, held := m.Counter(now, tokens(24*time.Hour, 0, 0).BudgetCounter, start().Add(-12*time.Hour), statestore.DigestOf("k")); n != 60 || !held {
		t.Fatalf("the day's counter = %d, %v; want 60", n, held)
	}
	// 2^53-1 is the most a counter holds, whatever its limit.
	if huge := run(budgetCall(5, tokens(time.Minute, math.MaxInt64, math.MaxInt64))); huge.Allowed {
		t.Fatalf("more than a counter holds: %+v", huge)
	}
	if most := run(budgetCall(5, tokens(time.Minute, math.MaxInt64, statestore.MaxBudgetCount))); !most.Reserved {
		t.Fatalf("what a counter holds: %+v", most)
	}

	for name, c := range map[string]*statestore.Call{
		"an ID a reservation holds": budgetCall(1, tokens(time.Hour, 100, 0)),
		"no ID":                     budgetCall(0, tokens(time.Hour, 100, 0)),
		"no limit":                  budgetCall(9),
		"a negative amount":         budgetCall(9, tokens(time.Hour, 100, -1)),
	} {
		if m.Consume(now, now, []*statestore.Call{c}) || c.Done {
			t.Errorf("%s: accepted", name)
		}
	}
	// The Node's clock 80 minutes ahead offers neither the server's window.
	skewed := budgetCall(9, tokens(time.Hour, 100, 0))
	if m.Consume(now.Add(80*time.Minute), now, []*statestore.Call{skewed}) || skewed.Done {
		t.Error("skew beyond the nearer window: accepted")
	}
}

// TestModelBudgetMonth covers a calendar month, whose counter is apart from
// any window's, and the reservation record's end: a day after the
// reservation, or with the last of its counters when that is sooner.
func TestModelBudgetMonth(t *testing.T) {
	m := statestoretest.NewModel()
	now := time.Date(2026, 2, 14, 8, 0, 0, 0, time.UTC)
	month := statestore.BudgetLimit{BudgetCounter: statestore.BudgetCounter{Policy: "tb", Unit: "USD", Month: true}, Limit: 5_000_000, Amount: 1_250_000}
	first, second := budgetCall(1, month), budgetCall(2, tokens(time.Hour, 100, 60))
	for _, c := range []*statestore.Call{first, second} {
		if !m.Consume(now, now, []*statestore.Call{c}) || !c.Budget.Reserved {
			t.Fatalf("reserve: %+v", c.Budget)
		}
	}
	feb, march := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if l := first.Budget.Limits[0]; !l.WindowStart.Equal(feb) || !l.WindowEnd.Equal(march) || l.Used != 1_250_000 {
		t.Fatalf("the month: %+v", l)
	}
	over := month
	over.Amount = 3_750_001
	deny := budgetCall(3, over)
	if !m.Consume(now, now, []*statestore.Call{deny}) || deny.Budget.Allowed || deny.Budget.RetryAfter != march.Sub(now) {
		t.Fatalf("one millionth above the month: %+v", deny.Budget)
	}
	// The hour's counter expires an hour after it closed, 10:00, and the
	// reservation with it; the month's reservation a day after it was made.
	if applied, ok := m.Settle(now.Add(2*time.Hour+time.Millisecond), charging(&second.Budget, 1)); applied || !ok {
		t.Errorf("settling past the counter: applied %v, ok %v; want neither applied nor refused", applied, ok)
	}
	if applied, ok := m.Settle(now.Add(24*time.Hour+time.Millisecond), charging(&first.Budget, 1)); applied || !ok {
		t.Errorf("settling a day late: applied %v, ok %v; want neither applied nor refused", applied, ok)
	}
	if applied, ok := m.Settle(now.Add(24*time.Hour), charging(&first.Budget, 1)); !applied || !ok {
		t.Errorf("settling after a day: applied %v, ok %v", applied, ok)
	}
	if n, _ := m.Counter(now.Add(24*time.Hour), month.BudgetCounter, feb, statestore.DigestOf("k")); n != 1 {
		t.Errorf("the month holds %d, want 1", n)
	}
	// March holds nothing, and February's counter is gone at the end of it.
	if _, held := m.Counter(march, month.BudgetCounter, march, statestore.DigestOf("k")); held {
		t.Error("a counter of March nobody charged")
	}
	if _, held := m.Counter(march.AddDate(0, 0, 28).Add(time.Millisecond), month.BudgetCounter, feb, statestore.DigestOf("k")); held {
		t.Error("February's counter outlives a month after its close")
	}
}

// TestModelScript covers the calls of one script: budgets reserve together
// or not at all, count each other on a shared counter, and end the script
// at the first deny; the GCRA and Quota calls before a deny keep their
// charge.
func TestModelScript(t *testing.T) {
	m := statestoretest.NewModel()
	now, d := start(), statestore.DigestOf("k")
	hourly := tokens(time.Hour, 100, 0).BudgetCounter
	used := func() int64 {
		n, _ := m.Counter(now, hourly, start(), d)
		return n
	}
	a, b, c := budgetCall(1, tokens(time.Hour, 100, 60)), budgetCall(2, tokens(time.Hour, 100, 41)), quota(d)
	if !m.Consume(now, now, []*statestore.Call{c, a, b, quota(d)}) {
		t.Fatal("the model refused the script")
	}
	if !a.Budget.Allowed || a.Budget.Reserved || a.Budget.Limits[0].Used != 0 || b.Budget.Allowed || b.Budget.Limits[0].Used != 60 {
		t.Fatalf("two budgets of one counter: %+v, %+v", a.Budget, b.Budget)
	}
	if n := m.Count("q", time.Hour, false, start(), d); used() != 0 || n != 1 || !c.Done {
		t.Fatalf("after the deny: %d tokens and %d of the quota used, want 0 and 1", used(), n)
	}
	a, b = budgetCall(1, tokens(time.Hour, 100, 60)), budgetCall(2, tokens(time.Hour, 100, 40))
	if !m.Consume(now, now, []*statestore.Call{a, b}) || !a.Budget.Reserved || !b.Budget.Reserved || used() != 100 {
		t.Fatalf("two budgets that fit: %+v, %+v, %d used", a.Budget, b.Budget, used())
	}
	if a.Budget.Limits[0].Used != 60 || b.Budget.Limits[0].Used != 100 {
		t.Fatalf("used %d and %d, want 60 and 100", a.Budget.Limits[0].Used, b.Budget.Limits[0].Used)
	}
	// A deny or a refusal after a budget reserves nothing of it.
	full := &statestore.Call{Kind: statestore.OpQuota, Quota: statestore.Quota{Name: "none", Window: time.Hour, Digest: d}}
	month := statestore.BudgetLimit{BudgetCounter: statestore.BudgetCounter{Policy: "tb", Unit: "tokens", Month: true}, Limit: 100, Amount: 1}
	for name, tc := range map[string]struct {
		last *statestore.Call
		ok   bool
	}{
		"a full quota":             {full, true},
		"the same ID again":        {budgetCall(3, tokens(time.Minute, 100, 1)), false},
		"a lookup":                 {lookup(), false},
		"an ID that already waits": {budgetCall(1, month), false},
	} {
		first := budgetCall(3, month)
		if ok := m.Consume(now, now, []*statestore.Call{first, tc.last}); ok != tc.ok || first.Budget.Reserved {
			t.Errorf("a budget before %s: ok %v, %+v; want ok %v and nothing reserved", name, ok, first.Budget, tc.ok)
		}
		if _, held := m.Counter(now, month.BudgetCounter, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), d); held {
			t.Errorf("a budget before %s left a charge", name)
		}
	}
}

// TestModelSettle covers settlements: the charge moves to what was used, up
// or down and past the limit, once, within 0 and 2^53-1.
func TestModelSettle(t *testing.T) {
	m := statestoretest.NewModel()
	now, d := start(), statestore.DigestOf("k")
	hourly := tokens(time.Hour, 100, 0).BudgetCounter
	id := byte(0)
	reserve := func(amount int64) *statestore.Budget {
		t.Helper()
		id++
		c := budgetCall(id, tokens(time.Hour, 100, amount))
		if !m.Consume(now, now, []*statestore.Call{c}) || !c.Budget.Reserved {
			t.Fatalf("reserve %d: %+v", amount, c.Budget)
		}
		return &c.Budget
	}
	settle := func(st *statestore.Settlement, applied bool, used int64) {
		t.Helper()
		if got, ok := m.Settle(now, st); !ok || got != applied {
			t.Errorf("Settle() = %v, %v; want applied %v", got, ok, applied)
		}
		if n, _ := m.Counter(now, hourly, start(), d); n != used {
			t.Errorf("%d used, want %d", n, used)
		}
	}
	first, second := reserve(60), reserve(30)
	settle(charging(first, 25), true, 55)
	settle(charging(first, 25), false, 55)
	settle(second.Release(), true, 25)
	third := reserve(75)
	settle(charging(third, 180), true, 205)
	settle(charging(reserve(0), statestore.MaxBudgetCount), true, statestore.MaxBudgetCount)

	// Refused: nothing to settle, and a settlement of other counters.
	fourth := reserve(0)
	other := charging(fourth, 1)
	other.Charges = append(other.Charges, statestore.BudgetCharge{BudgetCounter: tokens(time.Minute, 0, 0).BudgetCounter})
	for name, st := range map[string]*statestore.Settlement{"none": nil, "another number of counters": other} {
		if applied, ok := m.Settle(now, st); applied || ok {
			t.Errorf("%s: applied %v, ok %v; want refused", name, applied, ok)
		}
	}
	settle(fourth.Release(), true, statestore.MaxBudgetCount)
}

// TestFakeBudgets covers the Fake's answers to Token Budgets: every valid
// one is reserved whatever its limits and settles, an invalid one fails
// with RZ-STS-002, and a call that is not attempted keeps no earlier
// answer.
func TestFakeBudgets(t *testing.T) {
	f := &statestoretest.Fake{}
	ctx := context.Background()
	before := time.Now()
	c, bad := budgetCall(1, tokens(time.Hour, 0, 60)), budgetCall(2)
	if n := f.Consume(ctx, budget(), []*statestore.Call{quota(statestore.DigestOf("k")), c, bad}); n != 3 {
		t.Fatalf("merged %d calls of one digest, want 3", n)
	}
	b := &c.Budget
	l := b.Limits[0]
	if !c.Done || c.Err != nil || c.Trip != statestore.TripScriptMulti || !b.Allowed || !b.Reserved || b.Denied != -1 || l.Used != 60 {
		t.Fatalf("default answer: %+v", c)
	}
	if l.WindowStart.Before(before.Truncate(time.Hour)) || l.WindowStart.After(b.ServerNow) || !l.WindowEnd.Equal(l.WindowStart.Add(time.Hour)) || !b.ServerNow.Before(l.WindowEnd) {
		t.Fatalf("window [%v, %v) for server time %v", l.WindowStart, l.WindowEnd, b.ServerNow)
	}
	if bad.Done || bad.Err != statestore.ErrFailed || bad.Budget.Allowed || bad.Budget.Release() != nil {
		t.Fatalf("a budget without a limit: %+v", bad)
	}
	w := &statestore.Write{Kind: statestore.OpSettle, Timeout: time.Second, Settle: b.Release()}
	if f.Write(ctx, []*statestore.Write{w}); w.Settle == nil || !w.Applied || w.Err != nil {
		t.Fatalf("settlement: %+v", w)
	}
	if err := f.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if f.Consume(ctx, budget(), []*statestore.Call{c}); c.Err != statestore.ErrFailed || c.Done || b.Allowed || b.Reserved || b.Release() != nil {
		t.Fatalf("after Close: %+v", c)
	}
}
