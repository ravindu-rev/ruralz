// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestore

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"
)

// Tests for the Token Budget contract: which calls and settlements a driver
// can run, what a Budget answers from the counts a driver found, and the
// settlement a Budget turns into.

// tokenLimit is one entry of config.limits of Policy tb in tokens.
func tokenLimit(window time.Duration, limit, amount int64) BudgetLimit {
	return BudgetLimit{BudgetCounter: BudgetCounter{Policy: "tb", Unit: "tokens", Window: window}, Limit: limit, Amount: amount}
}

// monthOf is a calendar-month entry of config.limits of Policy tb in unit.
func monthOf(unit string, limit, amount int64) BudgetLimit {
	return BudgetLimit{BudgetCounter: BudgetCounter{Policy: "tb", Unit: unit, Month: true}, Limit: limit, Amount: amount}
}

// TestBudgetValid covers the calls a driver can decide: one that names its
// reservation, with 1 to MaxBudgetLimits distinct counters, each of a
// Consumer quota or of a Policy's entry, over at least 1 ms or a month, and
// no negative limit or amount.
func TestBudgetValid(t *testing.T) {
	hourly := tokenLimit(time.Hour, 100, 5)
	with := func(change func(*BudgetLimit)) []BudgetLimit {
		l := hourly
		change(&l)
		return []BudgetLimit{l}
	}
	windows := func(n int) []BudgetLimit {
		ls := make([]BudgetLimit, n)
		for i := range ls {
			ls[i] = tokenLimit(time.Duration(i+1)*time.Hour, 100, 5)
		}
		return ls
	}
	dollars := hourly
	dollars.Unit = "USD"
	otherPolicy := hourly
	otherPolicy.Policy = "other"
	windowedMonth := monthOf("tokens", 100, 5)
	windowedMonth.Window = time.Hour
	quota := BudgetLimit{BudgetCounter: BudgetCounter{Quota: "plan", Window: time.Hour}, Limit: 100, Amount: 5}
	id := ReservationID{1}
	for _, tc := range []struct {
		name   string
		id     ReservationID
		limits []BudgetLimit
		want   bool
	}{
		{"one entry", id, []BudgetLimit{hourly}, true},
		{"a Consumer quota", id, []BudgetLimit{quota}, true},
		{"a calendar month", id, []BudgetLimit{monthOf("USD", 100, 5)}, true},
		{"a budget of nothing", id, with(func(l *BudgetLimit) { l.Limit, l.Amount = 0, 0 }), true},
		{"the largest numbers", id, with(func(l *BudgetLimit) { l.Limit, l.Amount = math.MaxInt64, math.MaxInt64 }), true},
		{"one window in two units", id, []BudgetLimit{hourly, dollars}, true},
		{"one window of two Policies", id, []BudgetLimit{hourly, otherPolicy}, true},
		{"an hour and a month", id, []BudgetLimit{hourly, monthOf("tokens", 100, 5)}, true},
		{"the most entries", id, windows(MaxBudgetLimits), true},
		{"the shortest window", id, with(func(l *BudgetLimit) { l.Window = time.Millisecond }), true},

		{"no reservation ID", ReservationID{}, []BudgetLimit{hourly}, false},
		{"no entry", id, nil, false},
		{"one entry too many", id, windows(MaxBudgetLimits + 1), false},
		{"a negative limit", id, with(func(l *BudgetLimit) { l.Limit = -1 }), false},
		{"a negative amount", id, with(func(l *BudgetLimit) { l.Amount = -1 }), false},
		{"a window under a millisecond", id, with(func(l *BudgetLimit) { l.Window = time.Millisecond - 1 }), false},
		{"no window", id, with(func(l *BudgetLimit) { l.Window = 0 }), false},
		{"no counter", id, with(func(l *BudgetLimit) { l.Policy, l.Unit = "", "" }), false},
		{"no unit", id, with(func(l *BudgetLimit) { l.Unit = "" }), false},
		{"no Policy", id, with(func(l *BudgetLimit) { l.Policy = "" }), false},
		{"a quota and a Policy", id, with(func(l *BudgetLimit) { l.Quota = "plan" }), false},
		{"a quota and a unit", id, with(func(l *BudgetLimit) { l.Quota, l.Policy = "plan", "" }), false},
		{"one counter twice", id, []BudgetLimit{hourly, dollars, hourly}, false},
		{"one month twice, once with a window", id, []BudgetLimit{monthOf("tokens", 100, 5), windowedMonth}, false},
	} {
		b := Budget{ID: tc.id, Limits: tc.limits}
		if got := b.Valid(); got != tc.want {
			t.Errorf("%s: Valid() = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !(ReservationID{}).IsZero() || (ReservationID{15: 1}).IsZero() {
		t.Error("IsZero is not that of the zero ID alone")
	}
}

// TestBudgetAsked covers the numbers a driver decides with: a limit above
// what a counter holds counts as that most, and an amount no limit covers
// as one above the limit.
func TestBudgetAsked(t *testing.T) {
	for _, tc := range []struct{ limit, amount, wantLimit, wantAmount int64 }{
		{100, 5, 100, 5},
		{100, 100, 100, 100},
		{100, 101, 100, 101},
		{100, math.MaxInt64, 100, 101},
		{0, 0, 0, 0},
		{0, 7, 0, 1},
		{MaxBudgetCount, MaxBudgetCount, MaxBudgetCount, MaxBudgetCount},
		{math.MaxInt64, MaxBudgetCount, MaxBudgetCount, MaxBudgetCount},
		{math.MaxInt64, math.MaxInt64, MaxBudgetCount, MaxBudgetCount + 1},
	} {
		l := tokenLimit(time.Hour, tc.limit, tc.amount)
		if limit, amount := l.Asked(); limit != tc.wantLimit || amount != tc.wantAmount {
			t.Errorf("Asked() of %d of %d = %d of %d, want %d of %d", tc.amount, tc.limit, amount, limit, tc.wantAmount, tc.wantLimit)
		}
	}
}

// TestBudgetDecide covers the answer: R is reserved only if the remaining
// budget of every limit covers it, nothing always covered, and a denial
// names the limit whose window closes last, the first of those that close
// together, and the time to that close.
func TestBudgetDecide(t *testing.T) {
	now := t0().Add(20 * time.Minute)
	minute, hour := now.Add(time.Minute), now.Add(40*time.Minute)
	type counter struct {
		used, limit, amount int64
		end                 time.Time
	}
	for _, tc := range []struct {
		name     string
		counters []counter
		denied   int // -1 allows
	}{
		{"an unused budget", []counter{{0, 100, 60, hour}}, -1},
		{"exactly what is left", []counter{{40, 100, 60, hour}}, -1},
		{"one above what is left", []counter{{41, 100, 60, hour}}, 0},
		{"a budget of nothing", []counter{{0, 0, 1, hour}}, 0},
		{"nothing of a budget of nothing", []counter{{0, 0, 0, hour}}, -1},
		{"nothing of a budget settled past its limit", []counter{{130, 100, 0, hour}}, -1},
		{"something of a budget settled past its limit", []counter{{130, 100, 1, hour}}, 0},
		{"the largest numbers", []counter{{0, MaxBudgetCount, MaxBudgetCount, hour}}, -1},
		{"one past the largest numbers", []counter{{1, MaxBudgetCount, MaxBudgetCount, hour}}, 0},
		{"a limit no counter reaches", []counter{{MaxBudgetCount, math.MaxInt64, 1, hour}}, 0},
		{"the second of two", []counter{{0, 100, 60, minute}, {50, 100, 60, hour}}, 1},
		{"both, the later close second", []counter{{50, 100, 60, minute}, {50, 100, 60, hour}}, 1},
		{"both, the later close first", []counter{{50, 100, 60, hour}, {50, 100, 60, minute}}, 0},
		{"both, closing together", []counter{{50, 100, 60, hour}, {50, 100, 60, hour}}, 0},
		{"every one covered", []counter{{0, 100, 60, minute}, {0, 60, 60, hour}, {7, 8, 1, hour}}, -1},
	} {
		b := Budget{Limits: make([]BudgetLimit, len(tc.counters)), Denied: 7, RetryAfter: time.Second}
		for i, c := range tc.counters {
			b.Limits[i] = tokenLimit(time.Hour, c.limit, c.amount)
			b.Limits[i].Used, b.Limits[i].WindowEnd = c.used, c.end
		}
		var retry time.Duration
		if tc.denied >= 0 {
			retry = tc.counters[tc.denied].end.Sub(now)
		}
		allowed := b.Decide(now)
		if allowed != (tc.denied < 0) || b.Allowed != allowed || b.Denied != tc.denied || b.RetryAfter != retry || !b.ServerNow.Equal(now) {
			t.Errorf("%s: Decide() = %v with %+v, want Denied %d and RetryAfter %v", tc.name, allowed, b, tc.denied, retry)
		}
		for i, c := range tc.counters {
			if b.Limits[i].Used != c.used {
				t.Errorf("%s: deciding moved limit %d from %d to %d used", tc.name, i, c.used, b.Limits[i].Used)
			}
		}
		if b.Reserved || !b.Offered.IsZero() || b.Release() != nil {
			t.Errorf("%s: deciding reserved: %+v", tc.name, b)
		}
	}
}

// TestBudgetReset checks that nothing of an earlier answer stays, and that
// what the call asks does.
func TestBudgetReset(t *testing.T) {
	asked := []BudgetLimit{tokenLimit(time.Hour, 100, 60), monthOf("USD", 9, 4)}
	b := Budget{ID: ReservationID{1}, Digest: DigestOf("k"), Limits: slices.Clone(asked)}
	for i := range b.Limits {
		b.Limits[i].WindowStart, b.Limits[i].WindowEnd, b.Limits[i].Used = t0(), t0().Add(time.Hour), 40
	}
	b.Decide(t0())
	b.Confirm()
	b.Offered, b.RetryAfter = t0(), time.Minute
	b.Reset()
	if b.Allowed || b.Reserved || b.Denied != -1 || b.RetryAfter != 0 || !b.ServerNow.IsZero() || !b.Offered.IsZero() {
		t.Errorf("Reset left %+v", b)
	}
	if b.ID != (ReservationID{1}) || b.Digest != DigestOf("k") || !slices.Equal(b.Limits, asked) {
		t.Errorf("Reset changed what the call asks: %+v", b)
	}
}

// TestBudgetSettle covers the settlement of a reservation: one charge per
// limit in its unit, in the limits' order, at most what a counter holds;
// none without a reservation; and one, too, when a lost reply leaves open
// whether the State Store reserved.
func TestBudgetSettle(t *testing.T) {
	d := DigestOf("k")
	b := Budget{ID: ReservationID{1}, Digest: d, Limits: []BudgetLimit{tokenLimit(time.Hour, 100, 60), monthOf("USD", 9, 4)}}
	b.Reset()
	used := []int64{55, 3}
	charge := func(i int) int64 { return used[i] }
	if st := b.Settle(charge); st != nil {
		t.Errorf("Settle() without a reservation = %+v, want nil", st)
	}
	if st := b.Release(); st != nil {
		t.Errorf("Release() without a reservation = %+v, want nil", st)
	}
	// The reply was lost: Offered alone is set.
	b.Offered = t0()
	if st := b.Release(); !st.Valid() || st.Charges[0].Amount != 0 || st.Charges[1].Amount != 0 {
		t.Errorf("Release() after a lost reply = %+v, want both counters charged nothing", st)
	}

	b.Decide(t0())
	b.Confirm()
	if !b.Reserved || b.Limits[0].Used != 60 || b.Limits[1].Used != 4 {
		t.Errorf("Confirm() left %+v, want 60 and 4 used", b)
	}
	st := b.Settle(charge)
	want := []BudgetCharge{{b.Limits[0].BudgetCounter, 55}, {b.Limits[1].BudgetCounter, 3}}
	if !st.Valid() || st.ID != b.ID || st.Digest != d || !st.Offered.Equal(t0()) || !slices.Equal(st.Charges, want) {
		t.Errorf("Settle() = %+v, want charges %v", st, want)
	}
	b.Limits[0].Policy, b.Limits[0].Window = "changed", time.Minute
	if !slices.Equal(st.Charges, want) {
		t.Errorf("the settlement follows the Budget: %+v", st.Charges)
	}
	used = []int64{math.MaxInt64, MaxBudgetCount}
	if st := b.Settle(charge); !st.Valid() || st.Charges[0].Amount != MaxBudgetCount || st.Charges[1].Amount != MaxBudgetCount {
		t.Errorf("Settle() of the largest charges = %+v, want %d each", st, int64(MaxBudgetCount))
	}
}

// TestSettlementValid covers the settlements a driver can apply.
func TestSettlementValid(t *testing.T) {
	hourly := BudgetCharge{BudgetCounter{Policy: "tb", Unit: "tokens", Window: time.Hour}, 5}
	monthly := BudgetCharge{BudgetCounter{Policy: "tb", Unit: "tokens", Month: true}, 5}
	windowedMonth := monthly
	windowedMonth.Window = time.Hour
	charged := func(n int64) []BudgetCharge {
		c := hourly
		c.Amount = n
		return []BudgetCharge{c}
	}
	windows := func(n int) []BudgetCharge {
		cs := make([]BudgetCharge, n)
		for i := range cs {
			cs[i] = hourly
			cs[i].Window = time.Duration(i+1) * time.Hour
		}
		return cs
	}
	id := ReservationID{1}
	for _, tc := range []struct {
		name string
		st   *Settlement
		want bool
	}{
		{"one charge", &Settlement{ID: id, Offered: t0(), Charges: []BudgetCharge{hourly}}, true},
		{"two windows of one unit", &Settlement{ID: id, Offered: t0(), Charges: []BudgetCharge{hourly, monthly}}, true},
		{"a charge of nothing", &Settlement{ID: id, Offered: t0(), Charges: charged(0)}, true},
		{"the largest charge", &Settlement{ID: id, Offered: t0(), Charges: charged(MaxBudgetCount)}, true},
		{"the most charges", &Settlement{ID: id, Offered: t0(), Charges: windows(MaxBudgetLimits)}, true},

		{"none", nil, false},
		{"no reservation ID", &Settlement{Offered: t0(), Charges: []BudgetCharge{hourly}}, false},
		{"no Offered", &Settlement{ID: id, Charges: []BudgetCharge{hourly}}, false},
		{"no charge", &Settlement{ID: id, Offered: t0()}, false},
		{"one charge too many", &Settlement{ID: id, Offered: t0(), Charges: windows(MaxBudgetLimits + 1)}, false},
		{"a negative charge", &Settlement{ID: id, Offered: t0(), Charges: charged(-1)}, false},
		{"a charge no counter holds", &Settlement{ID: id, Offered: t0(), Charges: charged(MaxBudgetCount + 1)}, false},
		{"no counter", &Settlement{ID: id, Offered: t0(), Charges: []BudgetCharge{{Amount: 1}}}, false},
		{"one counter twice", &Settlement{ID: id, Offered: t0(), Charges: []BudgetCharge{hourly, monthly, hourly}}, false},
		{"one month twice, once with a window", &Settlement{ID: id, Offered: t0(), Charges: []BudgetCharge{monthly, windowedMonth}}, false},
	} {
		if got := tc.st.Valid(); got != tc.want {
			t.Errorf("%s: Valid() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestBudgetCounterLogAttrs covers how a log record names a counter.
func TestBudgetCounterLogAttrs(t *testing.T) {
	for _, tc := range []struct {
		c    BudgetCounter
		want string
	}{
		{BudgetCounter{Policy: "tb", Unit: "tokens", Window: 24 * time.Hour}, "[policy tb unit tokens window 24h0m0s]"},
		{BudgetCounter{Policy: "tb", Unit: "EUR", Month: true, Window: time.Hour}, "[policy tb unit EUR window month]"},
		{BudgetCounter{Quota: "plan", Window: time.Hour}, "[quota plan window 1h0m0s]"},
		{BudgetCounter{Quota: "plan", Month: true}, "[quota plan window month]"},
	} {
		if got := fmt.Sprint(tc.c.LogAttrs()); got != tc.want {
			t.Errorf("LogAttrs() of %+v = %s, want %s", tc.c, got, tc.want)
		}
	}
}
