// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// budgetCases cover the Token Budget operations
// (docs/architecture/06-ai-llm-gateway.md "Token Budget" and "Shared and
// currency budgets"): reservations against one or several counters, all or
// nothing, in the window of the store's clock, and settlements, which move
// the charge of a reservation once.
func budgetCases() []conformanceCase {
	return slices.Concat(reserveCases(), budgetWindowCases(), budgetScriptCases(), settleCases(), historyCases())
}

// tokens is an entry of config.limits in tokens per window.
func tokens(policy string, window time.Duration, limit, amount int64) statestore.BudgetLimit {
	return statestore.BudgetLimit{
		BudgetCounter: statestore.BudgetCounter{Policy: policy, Unit: "tokens", Window: window},
		Limit:         limit, Amount: amount,
	}
}

// monthly is an entry of config.limits of the Policy p in currency per calendar
// month.
func monthly(currency string, limit, amount int64) statestore.BudgetLimit {
	return statestore.BudgetLimit{
		BudgetCounter: statestore.BudgetCounter{Policy: "p", Unit: currency, Month: true},
		Limit:         limit, Amount: amount,
	}
}

// consumerQuota is the budget of a Consumer quota.
func consumerQuota(name string, window time.Duration, limit, amount int64) statestore.BudgetLimit {
	return statestore.BudgetLimit{
		BudgetCounter: statestore.BudgetCounter{Quota: name, Window: window},
		Limit:         limit, Amount: amount,
	}
}

// reservation returns the case's ReservationID named name.
func (s *suite) reservation(name string) statestore.ReservationID {
	d := s.digest("reservation/" + name)
	return statestore.ReservationID(d[:len(statestore.ReservationID{})])
}

// budgetCall returns a call reserving limits on digest d under the
// reservation named id.
func (s *suite) budgetCall(id string, d statestore.Digest, limits ...statestore.BudgetLimit) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpBudget, Timeout: callTimeout, Budget: statestore.Budget{
		ID: s.reservation(id), Digest: d, Limits: limits,
	}}
}

// reserve runs one budget as its own script and checks it against the
// model.
func (s *suite) reserve(id string, d statestore.Digest, limits ...statestore.BudgetLimit) *statestore.Budget {
	s.t.Helper()
	c := s.budgetCall(id, d, limits...)
	s.script(id, c)
	return &c.Budget
}

// script runs calls on one digest as one script and checks every outcome
// against the model.
func (s *suite) script(what string, calls ...*statestore.Call) {
	s.t.Helper()
	if n := s.consume(calls...); n != len(calls) {
		s.t.Fatalf("%s: Consume took %d calls, want %d", what, n, len(calls))
	}
	s.checkScript(what, calls)
}

// checkScript compares the calls of one script with the model, run at the
// store time their answers report with the Node clock s.skew ahead of it.
func (s *suite) checkScript(what string, calls []*statestore.Call) {
	s.t.Helper()
	now := s.scriptTime(what, calls)
	wants := make([]*statestore.Call, len(calls))
	for i, c := range calls {
		wants[i] = question(c)
	}
	ok := s.model.Consume(now.Add(s.skew), now, wants)
	for i, c := range calls {
		at := fmt.Sprintf("%s, call %d", what, i+1)
		if !ok {
			if c.Done || c.Err != statestore.ErrFailed {
				s.t.Fatalf("%s: Done %v Err %v, want RZ-STS-002", at, c.Done, c.Err)
			}
			wants[i] = question(c)
		} else if c.Err != nil || c.Done != wants[i].Done {
			s.t.Fatalf("%s: Done %v Err %v, model done %v", at, c.Done, c.Err, wants[i].Done)
		}
		switch {
		case c.Kind == statestore.OpBudget:
			// A budget no script decided holds no answer.
			s.checkBudget(at, &c.Budget, &wants[i].Budget)
		case !c.Done:
		case c.Kind == statestore.OpGCRA:
			g, w := &c.GCRA, &wants[i].GCRA
			if g.Allowed != w.Allowed || g.Denied != w.Denied || g.RetryAfter != w.RetryAfter || !g.ServerNow.Equal(w.ServerNow) || !slices.Equal(g.Out, w.Out) {
				s.t.Fatalf("%s: GCRA %+v, model %+v", at, *g, *w)
			}
		case c.Kind == statestore.OpQuota:
			q, w := &c.Quota, &wants[i].Quota
			if q.Allowed != w.Allowed || q.Used != w.Used || q.RetryAfter != w.RetryAfter ||
				!q.WindowStart.Equal(w.WindowStart) || !q.WindowEnd.Equal(w.WindowEnd) || !q.ServerNow.Equal(w.ServerNow) {
				s.t.Fatalf("%s: Quota %+v, model %+v", at, *q, *w)
			}
		}
	}
}

// scriptTime returns the store time of a script: the fake clock's, or the
// one its answers report, to the microsecond if a GCRA call decided.
func (s *suite) scriptTime(what string, calls []*statestore.Call) time.Time {
	s.t.Helper()
	if s.h.Exact {
		return s.now()
	}
	s.answered(what, calls[0])
	var now time.Time
	for _, c := range calls {
		switch {
		case !c.Done:
		case c.Kind == statestore.OpGCRA:
			return c.GCRA.ServerNow
		case c.Kind == statestore.OpQuota:
			now = c.Quota.ServerNow
		case c.Kind == statestore.OpBudget:
			now = c.Budget.ServerNow
		}
	}
	return now
}

// question returns c without an outcome.
func question(c *statestore.Call) *statestore.Call {
	q := &statestore.Call{Kind: c.Kind, Timeout: c.Timeout}
	switch c.Kind {
	case statestore.OpGCRA:
		g := c.GCRA
		q.GCRA = statestore.GCRA{Policy: g.Policy, Digest: g.Digest, Limits: g.Limits, Cost: g.Cost, Out: make([]statestore.GCRAOutcome, len(g.Limits))}
	case statestore.OpQuota:
		u := c.Quota
		q.Quota = statestore.Quota{Name: u.Name, Window: u.Window, Month: u.Month, Limit: u.Limit, Cost: u.Cost, Digest: u.Digest}
	case statestore.OpBudget:
		b := c.Budget
		q.Budget = statestore.Budget{ID: b.ID, Digest: b.Digest, Limits: slices.Clone(b.Limits)}
		q.Budget.Reset()
	default:
		q.Plugin = c.Plugin
	}
	return q
}

// checkBudget compares a budget's outcome with the model's.
func (s *suite) checkBudget(what string, got, want *statestore.Budget) {
	s.t.Helper()
	if got.Allowed != want.Allowed || got.Reserved != want.Reserved || got.Denied != want.Denied ||
		got.RetryAfter != want.RetryAfter || !got.ServerNow.Equal(want.ServerNow) {
		s.t.Fatalf("%s: allowed %v reserved %v denied %d retry %v at %v; model allowed %v reserved %v denied %d retry %v at %v", what,
			got.Allowed, got.Reserved, got.Denied, got.RetryAfter, got.ServerNow,
			want.Allowed, want.Reserved, want.Denied, want.RetryAfter, want.ServerNow)
	}
	for i := range want.Limits {
		g, w := &got.Limits[i], &want.Limits[i]
		if g.Used != w.Used || !g.WindowStart.Equal(w.WindowStart) || !g.WindowEnd.Equal(w.WindowEnd) {
			s.t.Fatalf("%s: limit %d used %d in [%v, %v); model used %d in [%v, %v)", what, i,
				g.Used, g.WindowStart, g.WindowEnd, w.Used, w.WindowStart, w.WindowEnd)
		}
	}
	// On real time the Node's clock runs on between its reading and the
	// store's, so only its candidates are checked.
	if got.Offered.IsZero() != want.Offered.IsZero() || s.h.Exact && !got.Offered.Equal(want.Offered) {
		s.t.Fatalf("%s: offered at %v, model %v", what, got.Offered, want.Offered)
	}
	if got.Offered.IsZero() {
		return
	}
	for i := range got.Limits {
		l := &got.Limits[i]
		if a, b := QuotaWindows(got.Offered, l.Window, l.Month); l.WindowStart.UnixMilli() != a && l.WindowStart.UnixMilli() != b {
			s.t.Fatalf("%s: limit %d charged the window of %v, no candidate of the Node clock %v", what, i, l.WindowStart, got.Offered)
		}
	}
}

// refused checks calls of one script that the library answers with an
// error, RZ-STS-002, leaving every budget as before the call.
func (s *suite) refused(what string, calls ...*statestore.Call) {
	s.t.Helper()
	if n := s.consume(calls...); n != len(calls) {
		s.t.Fatalf("%s: Consume took %d calls, want %d", what, n, len(calls))
	}
	for i, c := range calls {
		if c.Done || c.Err != statestore.ErrFailed {
			s.t.Fatalf("%s: call %d Done %v Err %v, want RZ-STS-002", what, i+1, c.Done, c.Err)
		}
		if c.Kind == statestore.OpBudget {
			s.checkBudget(what, &c.Budget, &question(c).Budget)
		}
	}
}

// settle sends one settlement and checks against the model whether a
// reservation waited for it.
func (s *suite) settle(what string, st *statestore.Settlement) bool {
	s.t.Helper()
	w := &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: st}
	s.write(w)
	if w.Err != nil {
		s.t.Fatalf("%s: settlement failed: %v", what, w.Err)
	}
	want, ok := s.model.Settle(s.serverNow(), st)
	if !ok {
		s.t.Fatalf("%s: the model refuses the settlement", what)
	}
	if w.Applied != want {
		s.t.Fatalf("%s: applied %v, model %v", what, w.Applied, want)
	}
	return w.Applied
}

// charges settles limit i of a reservation at amounts[i].
func charges(amounts ...int64) func(int) int64 {
	return func(limit int) int64 { return amounts[limit] }
}

// counter checks the stored count of limit i of b: want, or an absent
// counter for a negative want. A harness without Inspect checks nothing.
func (s *suite) counter(what string, b *statestore.Budget, i int, want int64) {
	s.t.Helper()
	if s.h.Inspect == nil {
		return
	}
	l := &b.Limits[i]
	st, held := s.inspect(Key{Kind: KeyBudget, Counter: l.BudgetCounter, WindowStart: l.WindowStart, Digest: b.Digest})
	switch {
	case want < 0 && held:
		s.t.Fatalf("%s: counter %d holds %q, want none", what, i, st.Value)
	case want >= 0 && (!held || st.Value != strconv.FormatInt(want, 10)):
		s.t.Fatalf("%s: counter %d holds %q (held %v), want %d", what, i, st.Value, held, want)
	}
	if n, modeled := s.model.Counter(s.serverNow(), l.BudgetCounter, l.WindowStart, b.Digest); modeled != held || held && n != want {
		s.t.Fatalf("%s: counter %d holds %q (held %v), the model %d (held %v)", what, i, st.Value, held, n, modeled)
	}
}

// waiting checks whether b's reservation waits for its settlement.
func (s *suite) waiting(what string, b *statestore.Budget, want bool) {
	s.t.Helper()
	if s.h.Inspect == nil {
		return
	}
	if _, held := s.inspect(Key{Kind: KeyReservation, ID: b.ID, Digest: b.Digest}); held != want {
		s.t.Fatalf("%s: reservation record held %v, want %v", what, held, want)
	}
}

// oneWindow reports whether every budget found each of its counters in the
// window the first one did: budgets name the same windows in the same
// order.
func oneWindow(bs ...*statestore.Budget) bool {
	for _, b := range bs[1:] {
		for i := range b.Limits {
			if !b.Limits[i].WindowStart.Equal(bs[0].Limits[i].WindowStart) {
				return false
			}
		}
	}
	return true
}

// reserveCases cover the decision of one budget.
func reserveCases() []conformanceCase {
	return []conformanceCase{
		{name: "budget/limit", run: func(s *suite) {
			// R is reserved only if the remaining budget covers it: 60 of
			// 100, then 50 denied with the count unchanged and RetryAfter to
			// the window's end, then the 40 left, then 1 denied; a raised
			// limit admits at once. The calls must charge one window.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				var bs []*statestore.Budget
				for i, r := range []struct{ limit, amount int64 }{{100, 60}, {100, 50}, {100, 40}, {100, 1}, {101, 1}} {
					bs = append(bs, s.reserve("r"+strconv.Itoa(i)+tryTag(try), d, tokens("p", time.Hour, r.limit, r.amount)))
				}
				return func() {
					for i, want := range []struct {
						allowed bool
						used    int64
					}{{true, 60}, {false, 60}, {true, 100}, {false, 100}, {true, 101}} {
						b := bs[i]
						if b.Allowed != want.allowed || b.Reserved != want.allowed || b.Limits[0].Used != want.used {
							s.t.Fatalf("budget %d: allowed %v reserved %v used %d, want %v and %d", i, b.Allowed, b.Reserved, b.Limits[0].Used, want.allowed, want.used)
						}
						if left := b.Limits[0].WindowEnd.Sub(b.ServerNow); !b.Allowed && (b.Denied != 0 || b.RetryAfter != left) {
							s.t.Fatalf("budget %d: denied by %d with RetryAfter %v, want 0 and %v to the window's end", i, b.Denied, b.RetryAfter, left)
						}
						if (b.Release() != nil) != want.allowed {
							s.t.Fatalf("budget %d: Release %v, want a settlement only for a reservation", i, b.Release())
						}
					}
					s.counter("after the last budget", bs[4], 0, 101)
				}, oneWindow(bs...)
			})
		}},
		{name: "budget/all-or-nothing", run: func(s *suite) {
			// 100 tokens per hour and 5 USD per month: a call one of them
			// does not cover moves neither counter and leaves no
			// reservation, whichever comes first.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				call := func(id string, tok, usd int64) *statestore.Budget {
					return s.reserve(id+tryTag(try), d, tokens("p", time.Hour, 100, tok), monthly("USD", 5_000_000, usd))
				}
				first := call("first", 40, 4_000_000)
				byMonth := call("month exhausted", 10, 1_000_001)
				byHour := call("hour exhausted", 61, 1)
				rest := call("the rest", 60, 1_000_000)
				return func() {
					if !first.Reserved || !rest.Reserved {
						s.t.Fatalf("reserved %v, %v; want both covered calls", first.Reserved, rest.Reserved)
					}
					if byMonth.Allowed || byMonth.Denied != 1 || byHour.Allowed || byHour.Denied != 0 {
						s.t.Fatalf("denied by %d and %d, want the month (1), then the hour (0)", byMonth.Denied, byHour.Denied)
					}
					for _, b := range []*statestore.Budget{byMonth, byHour} {
						if b.Limits[0].Used != 40 || b.Limits[1].Used != 4_000_000 {
							s.t.Fatalf("a denied call found %d and %d, want 40 and 4,000,000", b.Limits[0].Used, b.Limits[1].Used)
						}
						s.waiting("denied", b, false)
					}
					s.waiting("reserved", first, true)
					s.counter("hour", rest, 0, 100)
					s.counter("month", rest, 1, 5_000_000)
				}, oneWindow(first, byMonth, byHour, rest)
			})
		}},
		{name: "budget/denying-limit", run: func(s *suite) {
			// Of several exhausted limits the one whose window closes last
			// denies, wherever it stands, since no earlier retry passes; of
			// those that close together, the first.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				hour := tokens("p", time.Hour, 1, 1)
				day := tokens("p", 24*time.Hour, 1, 1)
				two := tokens("p", 48*time.Hour, 1, 1)
				spend := hour
				spend.Unit = "USD"
				first := s.reserve("fill"+tryTag(try), d, hour, day, two, spend)
				last := s.reserve("last"+tryTag(try), d, hour, day, two, spend)
				mid := s.reserve("first"+tryTag(try), d, two, hour, day)
				tie := s.reserve("tie"+tryTag(try), d, spend, hour)
				return func() {
					if !first.Reserved || last.Allowed || mid.Allowed || tie.Allowed {
						s.t.Fatalf("allowed %v, %v, %v, %v; want the first alone", first.Allowed, last.Allowed, mid.Allowed, tie.Allowed)
					}
					for _, b := range []*statestore.Budget{last, mid, tie} {
						for i := range b.Limits {
							if b.Limits[i].WindowEnd.After(b.Limits[b.Denied].WindowEnd) {
								s.t.Fatalf("limit %d denied, but %d closes later", b.Denied, i)
							}
						}
						if b.RetryAfter != b.Limits[b.Denied].WindowEnd.Sub(b.ServerNow) {
							s.t.Fatalf("RetryAfter %v, want the close of limit %d", b.RetryAfter, b.Denied)
						}
					}
					if tie.Denied != 0 {
						s.t.Fatalf("of two limits that close together, %d denied; want the first", tie.Denied)
					}
					if s.h.Exact && (last.Denied != 2 || mid.Denied != 0) {
						s.t.Fatalf("denied by %d and %d; want the 48 h limits, 2 and 0", last.Denied, mid.Denied)
					}
				}, oneWindow(first, last)
			})
		}},
		{name: "budget/zero-amount", run: func(s *suite) {
			// Every remaining budget covers 0, even that of a zero limit;
			// a zero limit covers nothing else.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				zero := s.reserve("zero"+tryTag(try), d, tokens("p", time.Hour, 0, 0))
				one := s.reserve("one"+tryTag(try), d, tokens("p", time.Hour, 0, 1))
				both := s.reserve("both"+tryTag(try), d, tokens("p", time.Hour, 0, 0), tokens("q", time.Hour, 5, 5))
				return func() {
					if !zero.Reserved || one.Allowed || !both.Reserved {
						s.t.Fatalf("limit 0: amount 0 reserved %v, 1 allowed %v, 0 beside another limit reserved %v", zero.Reserved, one.Allowed, both.Reserved)
					}
					s.counter("zero", zero, 0, 0)
					s.counter("the other limit", both, 1, 5)
				}, oneWindow(zero, one) && both.Limits[0].WindowStart.Equal(zero.Limits[0].WindowStart)
			})
		}},
		{name: "budget/largest-numbers", run: func(s *suite) {
			// A counter holds at most MaxBudgetCount: a larger limit counts
			// as that, and an amount above it is denied, however large.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				call := func(id string, limit, amount int64) *statestore.Budget {
					return s.reserve(id+tryTag(try), d, tokens("p", time.Hour, limit, amount))
				}
				above := call("above every limit", math.MaxInt64, statestore.MaxBudgetCount+1)
				largest := call("the largest amount", 5, math.MaxInt64)
				all := call("all of it", math.MaxInt64, statestore.MaxBudgetCount)
				more := call("one more", math.MaxInt64, 1)
				return func() {
					if above.Allowed || largest.Allowed || !all.Reserved || more.Allowed {
						s.t.Fatalf("allowed %v, %v, %v, %v; want %d of the largest limit alone",
							above.Allowed, largest.Allowed, all.Allowed, more.Allowed, int64(statestore.MaxBudgetCount))
					}
					s.counter("full", all, 0, statestore.MaxBudgetCount)
				}, oneWindow(above, largest, all, more)
			})
		}},
		{name: "budget/eight-limits", run: func(s *suite) {
			// The most limits of one config.limits: each keeps its own
			// counter, in tokens, in currencies, per window and per month.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				limits := func(amount int64) []statestore.BudgetLimit {
					return []statestore.BudgetLimit{
						tokens("p", time.Hour, 80, amount), tokens("p", 24*time.Hour, 80, amount+1), tokens("p", 48*time.Hour, 80, amount+2),
						monthly("tokens", 80, amount+3), monthly("USD", 80, amount+4), monthly("EUR", 80, amount+5),
						tokens("other", time.Hour, 80, amount+6), consumerQuota("plan", time.Hour, 80, amount+7),
					}
				}
				b := s.reserve("eight"+tryTag(try), d, limits(1)...)
				over := s.reserve("over"+tryTag(try), d, limits(73)...)
				settled := s.settle("settle", b.Settle(func(i int) int64 { return int64(10 * i) }))
				after := s.reserve("after"+tryTag(try), d, limits(0)...)
				return func() {
					if !b.Reserved || over.Allowed || !settled || !after.Reserved {
						s.t.Fatalf("reserved %v, over allowed %v, settled %v, after reserved %v", b.Reserved, over.Allowed, settled, after.Reserved)
					}
					for i := range b.Limits {
						if b.Limits[i].Used != int64(i+1) || after.Limits[i].Used != int64(10*i+i) {
							s.t.Fatalf("limit %d used %d, then %d after settling at %d", i, b.Limits[i].Used, after.Limits[i].Used, 10*i)
						}
						s.counter("after", after, i, int64(11*i))
					}
				}, oneWindow(b, over, after)
			})
		}},
		{name: "budget/invalid", run: func(s *suite) {
			// Every call no reservation can come from is an error reply
			// (RZ-STS-002) that charges nothing.
			d := s.digest("k")
			valid := tokens("p", time.Hour, 10, 1)
			with := func(edit func(l *statestore.BudgetLimit)) statestore.BudgetLimit {
				l := valid
				edit(&l)
				return l
			}
			nine := make([]statestore.BudgetLimit, statestore.MaxBudgetLimits+1)
			for i := range nine {
				nine[i] = with(func(l *statestore.BudgetLimit) { l.Unit = "U" + strconv.Itoa(i) })
			}
			month := with(func(l *statestore.BudgetLimit) { l.Month = true })
			for _, c := range []struct {
				what   string
				limits []statestore.BudgetLimit
			}{
				{"no limit", nil},
				{"nine limits", nine},
				{"a negative limit", []statestore.BudgetLimit{with(func(l *statestore.BudgetLimit) { l.Limit = -1 })}},
				{"a negative amount", []statestore.BudgetLimit{with(func(l *statestore.BudgetLimit) { l.Amount = -1 })}},
				{"a negative amount in the second limit", []statestore.BudgetLimit{valid, with(func(l *statestore.BudgetLimit) { l.Unit, l.Amount = "USD", -1 })}},
				{"no counter name", []statestore.BudgetLimit{with(func(l *statestore.BudgetLimit) { l.Policy, l.Unit = "", "" })}},
				{"no unit", []statestore.BudgetLimit{with(func(l *statestore.BudgetLimit) { l.Unit = "" })}},
				{"a quota with a Policy", []statestore.BudgetLimit{with(func(l *statestore.BudgetLimit) { l.Quota = "q" })}},
				{"a window under 1 ms", []statestore.BudgetLimit{with(func(l *statestore.BudgetLimit) { l.Window = time.Microsecond })}},
				{"one counter twice", []statestore.BudgetLimit{valid, valid}},
				{"one month twice", []statestore.BudgetLimit{month, with(func(l *statestore.BudgetLimit) { l.Window, l.Month = 0, true })}},
			} {
				s.refused(c.what, s.budgetCall(c.what, d, c.limits...))
			}
			none := s.budgetCall("zero ID", d, valid)
			none.Budget.ID = statestore.ReservationID{}
			s.refused("a zero ID", none)
			if b := s.reserve("after", d, valid, month); !b.Reserved || b.Limits[0].Used != 1 || b.Limits[1].Used != 1 {
				s.t.Fatalf("after the refused calls: reserved %v used %d, %d; want 1 and 1", b.Reserved, b.Limits[0].Used, b.Limits[1].Used)
			}
		}},
		{name: "budget/used-id", run: func(s *suite) {
			// A reservation keeps its ID until it is settled: a second
			// budget under it is an error reply (RZ-STS-002) that charges
			// nothing, in a later script or in the same one. An ID belongs
			// to its digest.
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				d, other := s.digest("k"+tag), s.digest("other"+tag)
				l := tokens("p", time.Hour, 100, 10)
				first := s.reserve("id"+tag, d, l)
				s.refused("the ID again", s.budgetCall("id"+tag, d, l))
				s.refused("one ID twice in a script", s.budgetCall("twice"+tag, d, l), s.budgetCall("twice"+tag, d, tokens("q", time.Hour, 100, 10)))
				elsewhere := s.reserve("id"+tag, other, l)
				settled := s.settle("settle", first.Settle(charges(4)))
				again := s.reserve("id"+tag, d, l)
				return func() {
					if !first.Reserved || !elsewhere.Reserved || !settled || !again.Reserved || again.Limits[0].Used != 14 {
						s.t.Fatalf("reserved %v, other digest %v, settled %v, again %v with %d used; want 14",
							first.Reserved, elsewhere.Reserved, settled, again.Reserved, again.Limits[0].Used)
					}
				}, oneWindow(first, again)
			})
		}},
		{name: "budget/unattempted", run: func(s *suite) {
			// A call that never reached the store holds no answer, not even
			// that of an earlier call, and nothing to settle.
			d := s.digest("k")
			l := tokens("p", time.Hour, 100, 10)
			c := s.budgetCall("r", d, l)
			s.script("first", c)
			if !c.Budget.Reserved {
				s.t.Fatalf("first: %+v", c.Budget)
			}
			c.Budget.ID, c.Timeout = s.reservation("s"), 0
			if n := s.consume(c); n != 1 || c.Done || c.Err != statestore.ErrNotAttempted {
				s.t.Fatalf("zero timeout: took %d, Done %v Err %v; want RZ-STS-004", n, c.Done, c.Err)
			}
			s.checkBudget("zero timeout", &c.Budget, &question(c).Budget)
			if c.Budget.Release() != nil {
				s.t.Fatal("a call never sent has a settlement")
			}
			s.waiting("zero timeout", &c.Budget, false)
		}},
		{name: "budget/concurrent", run: func(s *suite) {
			// Calls at the same time reserve exactly what the budget covers,
			// and settling them at once leaves exactly what was used.
			s.timed(func(try int) (func(), bool) {
				const callers, limit, amount, used = 32, 100, 9, 4
				d := s.digest("k" + tryTag(try))
				calls := make([]*statestore.Call, callers)
				var wg sync.WaitGroup
				var reserved, settled atomic.Int64
				for i := range calls {
					calls[i] = s.budgetCall(strconv.Itoa(i)+tryTag(try), d, tokens("p", time.Hour, limit, amount))
					wg.Go(func() {
						s.consume(calls[i])
						if calls[i].Budget.Reserved {
							reserved.Add(1)
						}
					})
				}
				wg.Wait()
				bs := make([]*statestore.Budget, callers)
				for i, c := range calls {
					s.answered("caller "+strconv.Itoa(i), c)
					bs[i] = &c.Budget
					if st := c.Budget.Settle(charges(used)); st != nil {
						wg.Go(func() {
							// A settlement that arrives twice counts once.
							for range 2 {
								w := &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: st}
								s.write(w)
								if w.Err != nil {
									s.t.Errorf("settlement: %v", w.Err)
								}
								if w.Applied {
									settled.Add(1)
								}
							}
						})
					}
				}
				wg.Wait()
				after := s.budgetCall("after"+tryTag(try), d, tokens("p", time.Hour, limit, 0))
				s.consume(after)
				s.answered("after", after)
				return func() {
					if n := reserved.Load(); n != limit/amount {
						s.t.Fatalf("%d of %d calls reserved %d of %d, want %d", n, callers, amount, limit, limit/amount)
					}
					if n := settled.Load(); n != reserved.Load() {
						s.t.Fatalf("%d settlements applied for %d reservations", n, reserved.Load())
					}
					if n := after.Budget.Limits[0].Used; n != limit/amount*used {
						s.t.Fatalf("%d used once settled, want %d", n, limit/amount*used)
					}
				}, oneWindow(append(bs, &after.Budget)...)
			})
		}},
	}
}

// budgetWindowCases cover the windows a budget charges and how long its
// keys live.
func budgetWindowCases() []conformanceCase {
	return []conformanceCase{
		{name: "budget/window-rolls", run: func(s *suite) {
			// Each window has its own budget: RetryAfter past a denial, the
			// next window covers the same amount.
			w := time.Second * s.unit
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				l := tokens("p", w, 10, 10)
				first := s.reserve("first"+tryTag(try), d, l)
				denied := s.reserve("denied"+tryTag(try), d, l)
				return func() {
					if !first.Reserved || denied.Allowed {
						s.t.Fatalf("allowed %v, %v; want the first alone", first.Allowed, denied.Allowed)
					}
					s.advancePast(denied.RetryAfter)
					next := s.reserve("next"+tryTag(try), d, l)
					if !next.Reserved || next.Limits[0].Used != 10 || !next.Limits[0].WindowStart.After(first.Limits[0].WindowStart) {
						s.t.Fatalf("in the next window: %+v", *next)
					}
				}, oneWindow(first, denied)
			})
		}},
		{name: "budget/month", run: func(s *suite) {
			// A calendar month runs from 00:00 UTC on its first day to the
			// next month's; its counter is apart from a window's of the same
			// Policy and unit, and Window beside Month means nothing.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				month := monthly("tokens", 100, 30)
				win := tokens("p", 720*time.Hour, 100, 5)
				b := s.reserve("month"+tryTag(try), d, month, win)
				month.Window = time.Hour
				again := s.reserve("again"+tryTag(try), d, month, win)
				over := s.reserve("over"+tryTag(try), d, monthly("tokens", 100, 41), win)
				ws, we := b.Limits[0].WindowStart.UTC(), b.Limits[0].WindowEnd.UTC()
				return func() {
					if ws.Day() != 1 || !ws.Equal(ws.Truncate(24*time.Hour)) || !we.Equal(ws.AddDate(0, 1, 0)) ||
						b.ServerNow.Before(ws) || !b.ServerNow.Before(we) {
						s.t.Fatalf("month [%v, %v) for store time %v", ws, we, b.ServerNow)
					}
					if again.Limits[0].Used != 60 || again.Limits[1].Used != 10 {
						s.t.Fatalf("used %d of the month and %d of the window; want 60 and 10", again.Limits[0].Used, again.Limits[1].Used)
					}
					if over.Allowed || over.Denied != 0 || over.RetryAfter != we.Sub(over.ServerNow) {
						s.t.Fatalf("41 of the 40 left: allowed %v, denied by %d, RetryAfter %v", over.Allowed, over.Denied, over.RetryAfter)
					}
				}, oneWindow(b, again, over)
			})
		}},
		{name: "budget/skew", skip: needSkew, run: func(s *suite) {
			// A Node clock 0.6 of a window ahead near the end of the server's
			// window offers neither candidate that holds it: RZ-STS-002,
			// charging nothing, not even the limits before it. 0.4 ahead, the
			// server's window is charged, and the settlement finds it from
			// the candidates that Node offered. The calls must reach the
			// store before its window ends.
			w := time.Second * s.unit
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				d := s.digest("k" + tag)
				s.h.SkewNode(s.t, s.d, 0)
				probe := s.quota("probe", s.name("probe"+tag), w, 1000, s.digest("probe"+tag))
				pos := probe.ServerNow.Sub(probe.WindowStart)
				end := probe.WindowStart.Add(w)
				if pos > w*95/100 {
					end = end.Add(w)
				}
				s.advance((w + w*95/100 - pos) % w)
				s.h.SkewNode(s.t, s.d, w*6/10)
				bad := s.budgetCall("ahead"+tag, d, tokens("p", 1000*w, 10, 1), tokens("p", w, 10, 1))
				s.consume(bad)
				if bad.Done && bad.Err == nil {
					// Too late: the server's window rolled over. Keep the
					// model in step with the charge.
					s.checkScript("0.6 of a window ahead", []*statestore.Call{bad})
				}
				s.h.SkewNode(s.t, s.d, w*4/10)
				good := s.budgetCall("near"+tag, d, tokens("p", 1000*w, 10, 1), tokens("p", w, 10, 1))
				s.consume(good)
				held := s.serverNow().Before(end)
				s.h.SkewNode(s.t, s.d, 0)
				settled := &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: good.Budget.Settle(charges(3, 4))}
				s.write(settled)
				return func() {
					if bad.Err != statestore.ErrFailed || bad.Done {
						s.t.Fatalf("0.6 of a window ahead: Done %v Err %v, want RZ-STS-002", bad.Done, bad.Err)
					}
					s.checkBudget("0.6 of a window ahead", &bad.Budget, &question(bad).Budget)
					s.answered("0.4 of a window ahead", good)
					b := &good.Budget
					if !b.Reserved || b.Limits[0].Used != 1 || b.Limits[1].Used != 1 || !b.Limits[1].WindowEnd.Equal(end) {
						s.t.Fatalf("0.4 of a window ahead: %+v, want the window ending %v", *b, end)
					}
					if settled.Err != nil || !settled.Applied {
						s.t.Fatalf("settlement by a skewed Node: applied %v, Err %v", settled.Applied, settled.Err)
					}
					if s.h.Inspect == nil {
						return
					}
					for i, want := range []string{"3", "4"} {
						l := &b.Limits[i]
						if st, ok := s.inspect(Key{Kind: KeyBudget, Counter: l.BudgetCounter, WindowStart: l.WindowStart, Digest: d}); !ok || st.Value != want {
							s.t.Fatalf("counter %d holds %q (held %v) once settled, want %s", i, st.Value, ok, want)
						}
					}
				}, held
			})
		}},
		{name: "budget/month-skew", skip: needSkew, run: func(s *suite) {
			// A Node clock 70 days ahead offers two months without the
			// store's time: RZ-STS-002, charging nothing.
			d := s.digest("k")
			s.h.SkewNode(s.t, s.d, 70*24*time.Hour)
			s.refused("70 days ahead", s.budgetCall("ahead", d, monthly("USD", 10, 1)))
			s.h.SkewNode(s.t, s.d, 0)
			if !s.h.Exact {
				return
			}
			// A minute before the store's month ends, a Node clock two
			// minutes ahead lies early in the next month, whose nearer
			// neighbor is the store's: that month is charged and settled.
			now := s.now()
			_, end := QuotaWindowAt(now, 0, true)
			s.advance(time.UnixMilli(end).Sub(now) - time.Minute)
			s.h.SkewNode(s.t, s.d, 2*time.Minute)
			c := s.budgetCall("near", d, monthly("USD", 10, 2))
			s.consume(c)
			s.answered("two minutes ahead", c)
			b := &c.Budget
			if !b.Reserved || !b.Limits[0].WindowEnd.Equal(time.UnixMilli(end)) || !b.Offered.Equal(s.now().Add(2*time.Minute).Truncate(time.Millisecond)) {
				s.t.Fatalf("Node in the next month: %+v, want the store's month ending %v", *b, time.UnixMilli(end).UTC())
			}
			// The settlement arrives once the store's month rolled over too.
			s.advance(2 * time.Minute)
			w := &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: b.Settle(charges(7))}
			s.write(w)
			if w.Err != nil || !w.Applied {
				s.t.Fatalf("settlement: applied %v, Err %v", w.Applied, w.Err)
			}
			if s.h.Inspect != nil {
				l := &b.Limits[0]
				if st, ok := s.inspect(Key{Kind: KeyBudget, Counter: l.BudgetCounter, WindowStart: l.WindowStart, Digest: d}); !ok || st.Value != "7" {
					s.t.Fatalf("the store's month holds %q (held %v), want 7", st.Value, ok)
				}
			}
		}},
		{name: "budget/consumer-quota", run: func(s *suite) {
			// config.consumerQuota charges the Consumer quota's own counter,
			// the one a Quota call of that name and window charges, apart
			// from a config.limits counter.
			s.timed(func(try int) (func(), bool) {
				n, d := s.name("plan"+tryTag(try)), s.digest("k"+tryTag(try))
				q := s.quotaCost("quota", n, time.Hour, false, 100, 7, d)
				b := s.reserve("budget"+tryTag(try), d, consumerQuota(n, time.Hour, 100, 50), tokens(n, time.Hour, 100, 50))
				after := s.quotaCost("quota after", n, time.Hour, false, 100, 1, d)
				var st Stored
				var held bool
				if s.h.Inspect != nil {
					st, held = s.inspect(Key{Kind: KeyQuota, Name: n, Window: time.Hour, WindowStart: q.WindowStart, Digest: d})
				}
				return func() {
					if b.Limits[0].Used != 57 || b.Limits[1].Used != 50 || after.Used != 58 {
						s.t.Fatalf("used %d of the quota, %d of the limit, then %d; want 57, 50 and 58", b.Limits[0].Used, b.Limits[1].Used, after.Used)
					}
					if s.h.Inspect != nil && (!held || st.Value != "58") {
						s.t.Fatalf("the quota's counter holds %q (held %v), want 58", st.Value, held)
					}
				}, sameWindow(q, after) && b.Limits[0].WindowStart.Equal(q.WindowStart)
			})
		}},
		{name: "budget/ttl", skip: needInspect, run: func(s *suite) {
			// A counter expires as long after its window closes as the
			// window lasts, set when it is created and never moved. The
			// record of a reservation lives as long as its last counter, at
			// most 24 h.
			ttl := func(what string, k Key, want time.Duration, ref time.Time) {
				s.t.Helper()
				st, held := s.inspect(k)
				if !held {
					s.t.Fatalf("%s: no key", what)
				}
				s.ttlNear(what, st.TTL, want, ref)
			}
			d := s.digest("k")
			b := s.reserve("first", d, tokens("p", time.Hour, 100, 1), monthly("USD", 100, 1))
			for i := range b.Limits {
				l := &b.Limits[i]
				ttl("counter "+strconv.Itoa(i), Key{Kind: KeyBudget, Counter: l.BudgetCounter, WindowStart: l.WindowStart, Digest: d},
					l.WindowEnd.Add(l.WindowEnd.Sub(l.WindowStart)).Sub(b.ServerNow), b.ServerNow)
			}
			ttl("record of a month", Key{Kind: KeyReservation, ID: b.ID, Digest: d}, statestore.ReservationTTL, b.ServerNow)
			w := time.Minute * s.unit
			short := s.reserve("short", d, tokens("q", w, 100, 1), tokens("r", w/2, 100, 1))
			long := &short.Limits[0]
			dies := long.WindowEnd.Add(w).Sub(short.ServerNow)
			ttl("record of two short windows", Key{Kind: KeyReservation, ID: short.ID, Digest: d}, dies, short.ServerNow)
			// A second reservation and a settlement keep the expiry.
			s.advance(time.Second)
			s.reserve("second", d, tokens("q", w, 100, 1))
			s.settle("settle", short.Settle(charges(5, 5)))
			ttl("counter of a second reservation", Key{Kind: KeyBudget, Counter: long.BudgetCounter, WindowStart: long.WindowStart, Digest: d}, dies-time.Second, short.ServerNow.Add(time.Second))
		}},
	}
}

// budgetScriptCases cover budgets that share a script with other calls.
func budgetScriptCases() []conformanceCase {
	never := func(s *suite) statestore.GCRALimit {
		return statestore.GCRALimit{Requests: 1, Window: time.Hour * s.unit, Burst: 0}
	}
	return []conformanceCase{
		{name: "budget/one-script", run: func(s *suite) {
			// Two Policies' budgets on one digest are one round trip and
			// reserve together or not at all: a deny by the second leaves the
			// first allowed but unreserved, one by the first leaves the
			// second undecided.
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				d := s.digest("k" + tag)
				pair := func(id string, a, b int64) (*statestore.Budget, *statestore.Budget) {
					ca := s.budgetCall(id+"a"+tag, d, tokens("p", time.Hour, 100, a))
					cb := s.budgetCall(id+"b"+tag, d, tokens("q", time.Hour, 50, b))
					s.script(id, ca, cb)
					for _, c := range []*statestore.Call{ca, cb} {
						if c.Trip != statestore.TripScriptMulti || c.Batch != 0 {
							s.t.Fatalf("%s: merged call labeled trip %d batch %d", id, c.Trip, c.Batch)
						}
					}
					return &ca.Budget, &cb.Budget
				}
				a1, b1 := pair("second denies", 60, 51)
				a2, b2 := pair("first denies", 101, 1)
				a3, b3 := pair("both", 100, 50)
				return func() {
					if !a1.Allowed || a1.Reserved || b1.Allowed || a1.Release() != nil {
						s.t.Fatalf("the second denied: first %+v, second %+v", *a1, *b1)
					}
					if a2.Allowed || b2.Allowed || !b2.ServerNow.IsZero() {
						s.t.Fatalf("the first denied: first %+v, second %+v", *a2, *b2)
					}
					if !a3.Reserved || !b3.Reserved || a3.Limits[0].Used != 100 || b3.Limits[0].Used != 50 {
						s.t.Fatalf("both covered: first %+v, second %+v; want nothing charged before", *a3, *b3)
					}
					s.waiting("the first of a denied pair", a1, false)
					s.waiting("the first of a covered pair", a3, true)
				}, oneWindow(a1, a2, a3) && oneWindow(b1, b3)
			})
		}},
		{name: "budget/shared-counter", run: func(s *suite) {
			// Two budgets of one script on one counter count each other,
			// and each settles its own part.
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				d := s.digest("k" + tag)
				pair := func(id string, a, b int64) (*statestore.Budget, *statestore.Budget) {
					ca := s.budgetCall(id+"a"+tag, d, tokens("p", time.Hour, 10, a))
					cb := s.budgetCall(id+"b"+tag, d, tokens("q", time.Hour, 10, b), tokens("p", time.Hour, 10, b))
					s.script(id, ca, cb)
					return &ca.Budget, &cb.Budget
				}
				a1, b1 := pair("over", 6, 5)
				a2, b2 := pair("covered", 6, 4)
				settledA := s.settle("the first", a2.Settle(charges(1)))
				settledB := s.settle("the second", b2.Release())
				after := s.reserve("after"+tag, d, tokens("p", time.Hour, 10, 0))
				return func() {
					if !a1.Allowed || b1.Allowed || b1.Denied != 1 || b1.Limits[1].Used != 6 {
						s.t.Fatalf("6 and 5 of 10: first %+v, second %+v; want the shared counter to deny at 6", *a1, *b1)
					}
					if !a2.Reserved || !b2.Reserved || a2.Limits[0].Used != 6 || b2.Limits[1].Used != 10 {
						s.t.Fatalf("6 and 4 of 10: first %+v, second %+v", *a2, *b2)
					}
					if !settledA || !settledB || after.Limits[0].Used != 1 {
						s.t.Fatalf("settled %v, %v, then %d used; want 1", settledA, settledB, after.Limits[0].Used)
					}
				}, oneWindow(a1, a2, after) && oneWindow(b1, b2)
			})
		}},
		{name: "budget/merged", run: func(s *suite) {
			// A budget shares its script with GCRA, Quota and Plugin calls:
			// it reserves only if the calls after it allow too. The calls
			// before a deny keep their own charge.
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				d := s.digest("k" + tag)
				rl, qn := s.name("rl"+tag), s.name("q"+tag)
				budget := func(id string, amount int64) *statestore.Call {
					return s.budgetCall(id+tag, d, tokens("p", time.Hour, 10, amount))
				}
				all := budget("all allow", 4)
				s.script("all allow", quotaCall(qn, time.Hour, 5, d), all, gcraCall(rl, d, never(s)))
				gcraDenies := budget("GCRA denies", 4)
				before := quotaCall(qn, time.Hour, 5, d)
				s.script("GCRA denies", before, gcraDenies, gcraCall(rl, d, never(s)))
				denies := budget("the budget denies", 7)
				skipped := quotaCall(qn, time.Hour, 5, d)
				s.script("the budget denies", denies, skipped)
				rest := budget("the rest", 6)
				s.script("the rest", rest, quotaCall(qn, time.Hour, 5, d))
				return func() {
					if !all.Budget.Reserved || !gcraDenies.Budget.Allowed || gcraDenies.Budget.Reserved {
						s.t.Fatalf("all allow: %+v; GCRA denies: %+v", all.Budget, gcraDenies.Budget)
					}
					if denies.Budget.Allowed || denies.Budget.Limits[0].Used != 4 || skipped.Done {
						s.t.Fatalf("the budget denies: %+v, the call after it done %v", denies.Budget, skipped.Done)
					}
					if !rest.Budget.Reserved || rest.Budget.Limits[0].Used != 10 {
						s.t.Fatalf("the rest: %+v, want 10 used", rest.Budget)
					}
				}, oneWindow(&all.Budget, &gcraDenies.Budget, &denies.Budget, &rest.Budget)
			})
		}},
		{name: "budget/merged-failure", run: func(s *suite) {
			// An error anywhere in the script fails every call of it, and
			// its budgets reserve nothing.
			d := s.digest("k")
			l := tokens("p", time.Hour, 10, 4)
			s.refused("a bad GCRA limit", s.budgetCall("a", d, l), gcraCall(s.name("rl"), d, statestore.GCRALimit{Window: time.Second}))
			s.refused("a bad budget", s.budgetCall("b", d, l), s.budgetCall("c", d))
			if after := s.reserve("a", d, l); !after.Reserved || after.Limits[0].Used != 4 {
				s.t.Fatalf("after the failed scripts: %+v, want 4 used", *after)
			}
		}},
		{name: "budget/other-slot", skip: needDigestSlot, run: func(s *suite) {
			// Budgets in different slots are a round trip each: the first
			// reserves whatever the second decides, and is released.
			d1 := s.digest("k1")
			var d2 statestore.Digest
			for i := 0; ; i++ {
				if d2 = s.digest("k2-" + strconv.Itoa(i)); s.h.DigestSlot(d2) != s.h.DigestSlot(d1) {
					break
				}
			}
			first := s.budgetCall("first", d1, tokens("p", time.Hour, 10, 10))
			second := s.budgetCall("second", d2, tokens("q", time.Hour, 10, 11))
			calls := []*statestore.Call{first, second}
			if n := s.consume(calls...); n != 1 || second.Done {
				s.t.Fatalf("Consume took %d calls, the second done %v; want 1 and false", n, second.Done)
			}
			s.checkScript("first", calls[:1])
			if n := s.consume(calls[1:]...); n != 1 {
				s.t.Fatalf("second Consume took %d calls, want 1", n)
			}
			s.checkScript("second", calls[1:])
			if !first.Budget.Reserved || second.Budget.Allowed {
				s.t.Fatalf("first reserved %v, second allowed %v; want true and false", first.Budget.Reserved, second.Budget.Allowed)
			}
			if !s.settle("release", first.Budget.Release()) {
				s.t.Fatal("the release of the first did not apply")
			}
			s.counter("released", &first.Budget, 0, 0)
		}},
	}
}

// settleCases cover settlements.
func settleCases() []conformanceCase {
	return []conformanceCase{
		{name: "settle/charge", run: func(s *suite) {
			// A settlement moves the counter from R to what was used: below
			// R, R itself, nothing, and above R, past the limit even, where
			// only an amount of 0 is still covered. The calls must charge
			// one window.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				call := func(id string, amount int64) *statestore.Budget {
					return s.reserve(id+tryTag(try), d, tokens("p", time.Hour, 100, amount))
				}
				type step struct {
					charge int64
					after  *statestore.Budget
				}
				var steps []step
				var bs []*statestore.Budget
				for i, charge := range []int64{25, 60, 0, 130} {
					b := call("r"+strconv.Itoa(i), []int64{60, 60, 10, 15}[i])
					if !b.Reserved {
						s.t.Fatalf("reservation %d denied: %+v", i, *b)
					}
					if !s.settle("settlement "+strconv.Itoa(i), b.Settle(charges(charge))) {
						s.t.Fatalf("settlement %d did not apply", i)
					}
					s.waiting("settled", b, false)
					after := call("zero"+strconv.Itoa(i), 0)
					steps, bs = append(steps, step{charge, after}), append(bs, b, after)
				}
				over := call("over", 1)
				return func() {
					for i, want := range []int64{25, 85, 85, 215} {
						if got := steps[i].after.Limits[0].Used; got != want {
							s.t.Fatalf("%d used after settling %d, want %d", got, steps[i].charge, want)
						}
					}
					if over.Allowed || over.Limits[0].Used != 215 {
						s.t.Fatalf("1 past the limit: %+v, want denied at 215", *over)
					}
				}, oneWindow(append(bs, over)...)
			})
		}},
		{name: "settle/once", run: func(s *suite) {
			// However often a settlement arrives, it counts once, whatever a
			// later copy charges; a release returns R whole.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				kept := s.reserve("kept"+tryTag(try), d, tokens("p", time.Hour, 100, 5))
				b := s.reserve("r"+tryTag(try), d, tokens("p", time.Hour, 100, 60))
				var applied []bool
				for _, charge := range []int64{25, 25, 0, 90} {
					applied = append(applied, s.settle("copy", b.Settle(charges(charge))))
				}
				released := s.reserve("s"+tryTag(try), d, tokens("p", time.Hour, 100, 70))
				for range 2 {
					applied = append(applied, s.settle("release", released.Release()))
				}
				after := s.reserve("after"+tryTag(try), d, tokens("p", time.Hour, 100, 0))
				return func() {
					if want := []bool{true, false, false, false, true, false}; !slices.Equal(applied, want) {
						s.t.Fatalf("applied %v, want %v", applied, want)
					}
					if n := after.Limits[0].Used; n != 30 {
						s.t.Fatalf("%d used, want 5 kept and 25 settled", n)
					}
				}, oneWindow(kept, b, released, after)
			})
		}},
		{name: "settle/several-limits", run: func(s *suite) {
			// Each counter of a reservation moves by its own difference, in
			// its own unit.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				limits := func(tok, usd, quota int64) []statestore.BudgetLimit {
					return []statestore.BudgetLimit{
						tokens("p", time.Hour, 1000, tok), monthly("USD", 1_000_000, usd), consumerQuota("plan", 24*time.Hour, 1000, quota),
					}
				}
				b := s.reserve("r"+tryTag(try), d, limits(600, 90_000, 600)...)
				settled := s.settle("settle", b.Settle(charges(450, 120_001, 0)))
				after := s.reserve("after"+tryTag(try), d, limits(0, 0, 0)...)
				return func() {
					if !settled {
						s.t.Fatal("the settlement did not apply")
					}
					for i, want := range []int64{450, 120_001, 0} {
						if after.Limits[i].Used != want {
							s.t.Fatalf("limit %d: %d used, want %d", i, after.Limits[i].Used, want)
						}
					}
				}, oneWindow(b, after)
			})
		}},
		{name: "settle/unknown", run: func(s *suite) {
			// A settlement for a reservation never made, or made on another
			// digest, applies nothing and creates no counter.
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				d, other := s.digest("k"+tag), s.digest("other"+tag)
				b := s.reserve("r"+tag, d, tokens("p", time.Hour, 100, 60))
				never := b.Settle(charges(5))
				never.ID = s.reservation("never" + tag)
				elsewhere := b.Settle(charges(5))
				elsewhere.Digest = other
				applied := []bool{s.settle("never made", never), s.settle("on another digest", elsewhere)}
				if s.h.Inspect != nil {
					l := &b.Limits[0]
					if _, held := s.inspect(Key{Kind: KeyBudget, Counter: l.BudgetCounter, WindowStart: l.WindowStart, Digest: other}); held {
						s.t.Fatal("a settlement without a reservation created a counter")
					}
				}
				after := s.reserve("after"+tag, d, tokens("p", time.Hour, 100, 0))
				return func() {
					if applied[0] || applied[1] || after.Limits[0].Used != 60 {
						s.t.Fatalf("applied %v, then %d used; want neither and 60", applied, after.Limits[0].Used)
					}
				}, oneWindow(b, after)
			})
		}},
		{name: "settle/window-that-reserved", run: func(s *suite) {
			// A request that outlives its window settles in the window that
			// reserved it, not in the running one.
			w := time.Second * s.unit
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				b := s.reserve("r"+tryTag(try), d, tokens("p", w, 100, 60))
				s.advance(b.Limits[0].WindowEnd.Sub(b.ServerNow))
				next := s.reserve("next"+tryTag(try), d, tokens("p", w, 100, 10))
				applied := s.settle("settle", b.Settle(charges(75)))
				l := &b.Limits[0]
				var st Stored
				if s.h.Inspect != nil {
					st, _ = s.inspect(Key{Kind: KeyBudget, Counter: l.BudgetCounter, WindowStart: l.WindowStart, Digest: d})
				}
				after := s.reserve("after"+tryTag(try), d, tokens("p", w, 100, 0))
				return func() {
					if !applied || after.Limits[0].Used != 10 {
						s.t.Fatalf("applied %v, then %d used in the next window; want 10", applied, after.Limits[0].Used)
					}
					if s.h.Inspect != nil && st.Value != "75" {
						s.t.Fatalf("the window that reserved holds %q, want 75", st.Value)
					}
				}, oneWindow(next, after) && next.Limits[0].WindowStart.Equal(l.WindowEnd)
			})
		}},
		{name: "settle/expired", skip: needInspect, run: func(s *suite) {
			// A settlement after a counter expired leaves it gone and still
			// settles the others; after the reservation expired with its last
			// counter, it applies nothing.
			w := time.Second * s.unit
			d := s.digest("k")
			b := s.reserve("r", d, tokens("p", w, 100, 60), tokens("p", 1000*w, 100, 60))
			short := s.reserve("short", d, tokens("q", w, 100, 60))
			s.advance(short.Limits[0].WindowEnd.Add(w).Sub(short.ServerNow) + 50*time.Millisecond*s.unit)
			if s.settle("after every counter expired", short.Settle(charges(75))) {
				s.t.Fatal("a settlement applied after its reservation expired")
			}
			s.counter("after every counter expired", short, 0, -1)
			if !s.settle("after one counter expired", b.Settle(charges(75, 80))) {
				s.t.Fatal("a settlement with one live counter did not apply")
			}
			s.counter("the expired counter", b, 0, -1)
			s.counter("the live counter", b, 1, 80)
		}},
		{name: "settle/reservation-expires", skip: needExact, run: func(s *suite) {
			// The State Store keeps a reservation at most 24 h: a later
			// settlement applies nothing and leaves R charged; one at that
			// moment still settles.
			d := s.digest("k")
			late := s.reserve("late", d, monthly("USD", 1000, 100))
			s.advance(time.Millisecond)
			last := s.reserve("last", d, monthly("USD", 1000, 100))
			s.advance(statestore.ReservationTTL)
			if s.settle("a millisecond late", late.Settle(charges(1))) {
				s.t.Fatal("a settlement applied after 24 h")
			}
			if !s.settle("at 24 h", last.Settle(charges(1))) {
				s.t.Fatal("a settlement at 24 h did not apply")
			}
			if after := s.reserve("after", d, monthly("USD", 1000, 0)); after.Limits[0].Used != 101 {
				s.t.Fatalf("%d used, want 100 left charged and 1 settled", after.Limits[0].Used)
			}
		}},
		{name: "settle/bounds", run: func(s *suite) {
			// A counter stays within 0 and MaxBudgetCount: charges past the
			// top stop there, and what is returned after that stops at 0.
			s.timed(func(try int) (func(), bool) {
				d := s.digest("k" + tryTag(try))
				const top = statestore.MaxBudgetCount
				call := func(id string, amount int64) *statestore.Budget {
					return s.reserve(id+tryTag(try), d, tokens("p", time.Hour, top, amount))
				}
				a, b, c := call("a", 1000), call("b", 1000), call("c", top-2000)
				s.settle("to the top", a.Settle(charges(top)))
				full := call("full", 0)
				s.settle("above the top", b.Settle(charges(math.MaxInt64)))
				again := call("again", 0)
				s.settle("back", c.Release())
				rest := call("rest", 0)
				return func() {
					if full.Limits[0].Used != top || again.Limits[0].Used != top {
						s.t.Fatalf("%d and %d used past the top, want %d", full.Limits[0].Used, again.Limits[0].Used, int64(top))
					}
					if rest.Limits[0].Used != 2000 {
						s.t.Fatalf("%d used, want the top less what was returned", rest.Limits[0].Used)
					}
				}, oneWindow(a, b, c, full, again, rest)
			})
		}},
		{name: "settle/invalid", run: func(s *suite) {
			// A settlement no reservation can have is an error reply
			// (RZ-STS-002) that leaves the reservation waiting.
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				d := s.digest("k" + tag)
				b := s.reserve("r"+tag, d, tokens("p", time.Hour, 100, 60), tokens("q", time.Hour, 100, 60))
				for _, c := range []struct {
					what string
					edit func(st *statestore.Settlement) *statestore.Settlement
				}{
					{"none", func(*statestore.Settlement) *statestore.Settlement { return nil }},
					{"no ID", func(st *statestore.Settlement) *statestore.Settlement { st.ID = statestore.ReservationID{}; return st }},
					{"no Offered", func(st *statestore.Settlement) *statestore.Settlement { st.Offered = time.Time{}; return st }},
					{"no charge", func(st *statestore.Settlement) *statestore.Settlement { st.Charges = nil; return st }},
					{"a negative charge", func(st *statestore.Settlement) *statestore.Settlement { st.Charges[1].Amount = -1; return st }},
					{"a charge above the largest", func(st *statestore.Settlement) *statestore.Settlement {
						st.Charges[1].Amount = statestore.MaxBudgetCount + 1
						return st
					}},
					{"one counter twice", func(st *statestore.Settlement) *statestore.Settlement { st.Charges[1] = st.Charges[0]; return st }},
					{"fewer charges than limits", func(st *statestore.Settlement) *statestore.Settlement { st.Charges = st.Charges[:1]; return st }},
					{"more charges than limits", func(st *statestore.Settlement) *statestore.Settlement {
						st.Charges = append(st.Charges, statestore.BudgetCharge{BudgetCounter: tokens("s", time.Hour, 0, 0).BudgetCounter})
						return st
					}},
				} {
					w := &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: c.edit(b.Settle(charges(1, 1)))}
					s.write(w)
					if w.Err != statestore.ErrFailed || w.Applied {
						s.t.Fatalf("%s: Err %v Applied %v, want RZ-STS-002", c.what, w.Err, w.Applied)
					}
				}
				s.waiting("after the refused settlements", b, true)
				applied := s.settle("settle", b.Settle(charges(1, 2)))
				after := s.reserve("after"+tag, d, tokens("p", time.Hour, 100, 0), tokens("q", time.Hour, 100, 0))
				return func() {
					if !applied || after.Limits[0].Used != 1 || after.Limits[1].Used != 2 {
						s.t.Fatalf("applied %v, then %d and %d used; want 1 and 2", applied, after.Limits[0].Used, after.Limits[1].Used)
					}
				}, oneWindow(b, after)
			})
		}},
		{name: "settle/batch", run: func(s *suite) {
			// The settlements of one batch apply each on its own, one that
			// is refused or never sent beside them included.
			s.timed(func(try int) (func(), bool) {
				tag := tryTag(try)
				var ws []*statestore.Write
				var bs []*statestore.Budget
				for i := range 4 {
					b := s.reserve("r"+strconv.Itoa(i)+tag, s.digest("k"+strconv.Itoa(i)+tag), tokens("p", time.Hour, 100, 60))
					bs = append(bs, b)
					ws = append(ws, &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: b.Settle(charges(int64(i)))})
				}
				ws[1].Settle.Charges[0].Amount = -1
				ws[2].Timeout = 0
				ws = append(ws, &statestore.Write{Kind: statestore.OpSettle, Timeout: callTimeout, Settle: bs[0].Settle(charges(50))})
				s.write(ws...)
				var after []*statestore.Budget
				for i, b := range bs {
					c := s.budgetCall("after"+strconv.Itoa(i)+tag, b.Digest, tokens("p", time.Hour, 100, 0))
					s.consume(c)
					s.answered("after", c)
					after = append(after, &c.Budget)
				}
				return func() {
					for i, want := range []struct {
						err     *statestore.Error
						applied bool
					}{{nil, true}, {statestore.ErrFailed, false}, {statestore.ErrNotAttempted, false}, {nil, true}, {nil, false}} {
						if ws[i].Err != want.err || ws[i].Applied != want.applied {
							s.t.Fatalf("settlement %d: Err %v Applied %v, want %v and %v", i, ws[i].Err, ws[i].Applied, want.err, want.applied)
						}
					}
					for i, want := range []int64{0, 60, 60, 3} {
						if n := after[i].Limits[0].Used; n != want {
							s.t.Fatalf("digest %d: %d used, want %d", i, n, want)
						}
					}
				}, oneWindow(append(bs, after...)...)
			})
		}},
	}
}
