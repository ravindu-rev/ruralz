// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// historyCases run random histories of scripts and settlements and compare
// every answer, and on a fake clock every counter, with the Model. Every
// driver runs the same histories, so two drivers that agree with the Model
// agree with each other, operation by operation.
func historyCases() []conformanceCase {
	const seeds, steps = 8, 150
	var cs []conformanceCase
	for seed := range uint64(seeds) {
		cs = append(cs, conformanceCase{name: "budget/history-" + strconv.FormatUint(seed, 10), run: func(s *suite) {
			h := &history{
				s: s, r: rand.New(rand.NewPCG(seed, 8)), //nolint:gosec // G404: reproducible test inputs, not secrets
				charged: map[ModelWindow]limitOf{},
			}
			for range steps {
				h.step()
			}
			h.end()
		}})
	}
	return cs
}

// history is one random history: a few counters on two digests, so that
// scripts and settlements meet on them.
type history struct {
	s *suite
	r *rand.Rand
	// made are the budgets that reserved, settled ones included, and open
	// those that wait for their settlement.
	made, open []*statestore.Budget
	ids        int
	// charged are the counters the history charged, each by a limit that
	// charged it.
	charged map[ModelWindow]limitOf
}

// limitOf is limit i of budget b.
type limitOf struct {
	b *statestore.Budget
	i int
}

// budgets are the counters of a history: windows that roll during it and
// windows that do not, a calendar month, and a Consumer quota that Quota
// calls charge too.
func (h *history) budgets() []statestore.BudgetCounter {
	return []statestore.BudgetCounter{
		{Policy: "p", Unit: "tokens", Window: time.Second * h.s.unit},
		{Policy: "p", Unit: "tokens", Window: time.Hour},
		{Policy: "p", Unit: "USD", Month: true},
		{Policy: "q", Unit: "tokens", Window: time.Minute * h.s.unit},
		{Quota: "plan", Window: time.Hour},
	}
}

// step runs a script or a settlement or, on a fake clock, moves the store's
// time or the Node clock's distance from it.
func (h *history) step() {
	h.s.t.Helper()
	switch n := h.r.IntN(12); {
	case n == 0 && h.s.h.Exact:
		h.s.advance(time.Duration(h.r.Int64N(int64(90 * time.Second))))
	case n == 1 && h.s.h.Exact && h.s.h.SkewNode != nil:
		h.s.skew = time.Duration(h.r.Int64N(1400)-700) * time.Millisecond
		h.s.h.SkewNode(h.s.t, h.s.d, h.s.skew)
	case n < 6 && len(h.made) > 0:
		h.settle(h.made[h.r.IntN(len(h.made))])
	default:
		h.script()
	}
}

// script runs one to three consumptive calls on one digest.
func (h *history) script() {
	h.s.t.Helper()
	d := h.s.digest("d" + strconv.Itoa(h.r.IntN(2)))
	var calls []*statestore.Call
	for range 1 + h.r.IntN(3) {
		switch h.r.IntN(8) {
		case 0:
			calls = append(calls, gcraCall(h.s.name("rl"), d, statestore.GCRALimit{Requests: 20, Window: time.Second * h.s.unit, Burst: 20}))
		case 1:
			calls = append(calls, quotaCostCall("plan", time.Hour, false, 60, h.r.Int64N(3), d))
		default:
			calls = append(calls, h.budget(d))
		}
	}
	h.s.script("script", calls...)
	for _, c := range calls {
		b := &c.Budget
		if !b.Reserved {
			continue
		}
		// An ID names one reservation, so a budget whose ID another took
		// over once it expired is never settled again.
		taken := func(o *statestore.Budget) bool { return o.ID == b.ID && o.Digest == b.Digest }
		h.made = append(slices.DeleteFunc(h.made, taken), b)
		h.open = append(slices.DeleteFunc(h.open, taken), b)
		for i := range b.Limits {
			l := &b.Limits[i]
			h.charged[modelCounter(l.BudgetCounter, l.WindowStart.UnixMilli(), b.Digest)] = limitOf{b, i}
		}
	}
	h.compare()
}

// budget returns a call on one to three counters, whose limits a few
// reservations fill. On a fake clock some take the ID of one that waits,
// an error unless that one expired.
func (h *history) budget(d statestore.Digest) *statestore.Call {
	budgets := h.budgets()
	var limits []statestore.BudgetLimit
	for _, i := range h.r.Perm(len(budgets))[:1+h.r.IntN(3)] {
		limits = append(limits, statestore.BudgetLimit{BudgetCounter: budgets[i], Limit: h.r.Int64N(61), Amount: h.r.Int64N(16)})
	}
	h.ids++
	c := h.s.budgetCall("h"+strconv.Itoa(h.ids), d, limits...)
	if h.s.h.Exact && len(h.open) > 0 && h.r.IntN(10) == 0 {
		c.Budget.ID = h.open[h.r.IntN(len(h.open))].ID
	}
	return c
}

// settle settles b's reservation, again or for the first time, at random
// charges, nothing and more than was reserved included.
func (h *history) settle(b *statestore.Budget) {
	h.s.t.Helper()
	h.s.settle("settlement", b.Settle(func(int) int64 { return h.r.Int64N(25) }))
	h.open = slices.DeleteFunc(h.open, func(o *statestore.Budget) bool { return o == b })
	h.compare()
}

// compare checks, on a fake clock, every counter the history charged
// against the model.
func (h *history) compare() {
	h.s.t.Helper()
	if h.s.h.Exact {
		h.counters(func(ModelWindow) bool { return true })
	}
}

// counters checks the counters the history charged and pick picks against
// the model: their counts, or that they expired.
func (h *history) counters(pick func(w ModelWindow) bool) {
	h.s.t.Helper()
	if h.s.h.Inspect == nil {
		return
	}
	now := h.s.serverNow()
	for w, l := range h.charged {
		if !pick(w) {
			continue
		}
		limit := &l.b.Limits[l.i]
		n, held := h.s.model.Counter(now, limit.BudgetCounter, limit.WindowStart, l.b.Digest)
		if !held {
			n = -1
		}
		h.s.counter("history", l.b, l.i, n)
	}
}

// end settles what still waits, after which no reservation is left, and
// checks the counters that live on, on real time only those of windows far
// longer than the history.
func (h *history) end() {
	h.s.t.Helper()
	for len(h.open) > 0 {
		h.settle(h.open[0])
	}
	h.counters(func(w ModelWindow) bool { return h.s.h.Exact || w.Month || w.Window >= time.Hour })
	for _, b := range h.made {
		h.s.waiting("the end of the history", b, false)
	}
}
