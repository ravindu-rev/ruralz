// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"encoding/binary"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// tbBudget is one budget: the counter of what its window has used, and what the
// window allows, in tokens or in millionths of a USD.
type tbBudget struct {
	counter statestore.BudgetCounter
	unit    string
	limit   int64
}

// authored returns the budget as an entry of config.limits, which a Consumer quota
// has the fields of.
func (b tbBudget) authored() v1alpha1.TokenBudgetLimit {
	l := v1alpha1.TokenBudgetLimit{Tokens: &b.limit}
	if b.unit != tbTokens {
		amount := v1alpha1.Decimal(fmt.Sprintf("%d.%06d", b.limit/1_000_000, b.limit%1_000_000))
		l = v1alpha1.TokenBudgetLimit{Amount: &amount, Currency: b.unit}
	}
	if b.counter.Month {
		l.Calendar = v1alpha1.QuotaCalendarMonth
	} else {
		l.Window = new(v1alpha1.Duration(b.counter.Window))
	}
	return l
}

// tbAsk is one reservation that a Policy has to ask the State Store for: R in every
// one of the budgets, whose counters belong to key.
type tbAsk struct {
	policy  *tbPolicy
	key     string
	budgets []tbBudget
}

// tbState is what the State Store has of a reservation.
type tbState uint8

const (
	// tbNone: nothing, and the Node knows.
	tbNone tbState = iota
	// tbNever: nothing, though the Node cannot know.
	tbNever
	// tbWaiting: R, until its settlement arrives.
	tbWaiting
	// tbSettled: what the request came to.
	tbSettled
	// tbLeft: R for good, its settlement lost or late.
	tbLeft
)

// tbHold is one reservation that a request has asked for.
type tbHold struct {
	req *tbRequest
	ask *tbAsk
	// lost says that the reply never came: whatever the request does then, these
	// budgets do not pay for it.
	lost  bool
	state tbState
	// until is when the State Store forgets the reservation, and ends are the ends
	// of its windows.
	until time.Time
	ends  []time.Time
	// sent says that the Filter has settled it, and write is the settlement,
	// unless the post-commit queue dropped it.
	sent  bool
	write *statestore.Write
}

// part returns what of an amount of its request falls to the budgets of h.
func (h *tbHold) part(a tbAmounts, unit string) int64 {
	if h.lost {
		return 0
	}
	return a.of(unit)
}

// tbCounter names the counter of one window: that which starts at start.
type tbCounter struct {
	statestore.BudgetCounter
	key   string
	start time.Time
}

// tbLedger is what one counter has to hold.
type tbLedger struct {
	budget int64
	unit   string
	// closes is the end of the window, gone when its counter expires.
	closes, gone time.Time
	holds        []tbShare
	// underWay are the reservations that waited for their settlement when the
	// counter last admitted something, that one included.
	underWay map[*tbHold]bool
}

// tbShare is the part of a reservation that one counter holds.
type tbShare struct {
	*tbHold
	amount int64
}

// used returns what the counter has to hold: the charge of each settled request, and
// the R of every other one.
func (l *tbLedger) used() int64 {
	var n int64
	for _, s := range l.holds {
		if s.state == tbSettled {
			n += s.part(s.req.charge, l.unit)
		} else {
			n += s.amount
		}
	}
	return n
}

// ledger returns the ledger of a budget of a, in the window that holds now.
func (w *tbWorld) ledger(a *tbAsk, b tbBudget, now time.Time) *tbLedger {
	start, end := tbWindow(b.counter, now)
	k := tbCounter{b.counter, a.key, start}
	l, ok := w.ledgers[k]
	if !ok {
		l = &tbLedger{budget: b.limit, unit: b.unit, closes: end, gone: end.Add(end.Sub(start)), underWay: map[*tbHold]bool{}}
		w.ledgers[k] = l
		w.order = append(w.order, k)
	}
	return l
}

// tbWindow returns the window of c that holds now: a UTC calendar month, or one
// aligned to the Unix epoch.
func tbWindow(c statestore.BudgetCounter, now time.Time) (start, end time.Time) {
	if c.Month {
		start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0)
	}
	ms := now.UnixMilli()
	start = time.UnixMilli(ms - ms%c.Window.Milliseconds()).UTC()
	return start, start.Add(c.Window)
}

// tbScript returns how many of calls run in the first script: those that follow each
// other with one hash tag.
func tbScript(calls []*statestore.Call) int {
	n := 1
	for n < len(calls) && calls[n].Budget.Digest == calls[0].Budget.Digest {
		n++
	}
	return n
}

// take runs the first script of rest, which has to be script.
func (w *tbWorld) take(rb *statestore.RequestBudget, script, rest []*statestore.Call) {
	w.t.Helper()
	if n := w.store.Consume(w.t.Context(), rb, rest); n != len(script) {
		w.t.Fatalf("one script took %d budgets, want the %d that share a hash tag", n, len(script))
	}
}

// judge holds the answers of one script, whose calls are those of holds, against the
// ledgers, and enters what it reserved. It returns how long the request has to wait
// where a budget denied it, and 0 where the script reserved.
func (w *tbWorld) judge(holds []*tbHold, script []*statestore.Call) time.Duration {
	w.t.Helper()
	now := w.clk.Now()
	denied, by := -1, -1
	var closes time.Time
	for i, h := range holds {
		for j, b := range h.ask.budgets {
			l := w.ledger(h.ask, b, now)
			amount := script[i].Budget.Limits[j].Amount //nolint:gosec // G602: the script has the calls of holds.
			if amount == 0 || l.used()+amount <= l.budget {
				continue
			}
			if by < 0 || l.closes.After(closes) {
				denied, by, closes = i, j, l.closes
			}
		}
		if denied >= 0 {
			break
		}
	}
	for i, c := range script {
		name, b := holds[i].ask.policy.name, &c.Budget
		switch {
		case denied >= 0 && i > denied:
			if c.Done || c.Err != nil || b.Allowed || b.Reserved {
				w.t.Fatalf("Policy %s, after a denial in its script: done %v, %v, %+v", name, c.Done, c.Err, *b)
			}
			continue
		case i == denied:
			if b.Allowed || b.Reserved || b.Denied != by || b.RetryAfter != closes.Sub(now) {
				w.t.Fatalf("Policy %s: %+v, want a denial by limit %d until %v", name, *b, by, closes)
			}
		case !b.Allowed || b.Denied != -1 || b.Reserved != (denied < 0):
			w.t.Fatalf("Policy %s: %+v, want allowed and reserved %v", name, *b, denied < 0)
		}
		if !c.Done || c.Err != nil {
			w.t.Fatalf("Policy %s: done %v, %v, want an answer", name, c.Done, c.Err)
		}
		for j, o := range holds[i].ask.budgets {
			l, got := w.ledger(holds[i].ask, o, now), &b.Limits[j] //nolint:gosec // G602: as above.
			want := l.used()
			if b.Reserved {
				want += got.Amount
			}
			if got.Used != want || !got.WindowEnd.Equal(l.closes) {
				w.t.Fatalf("Policy %s, limit %d: %d used in the window to %v, want %d to %v", name, j, got.Used, got.WindowEnd, want, l.closes)
			}
		}
	}
	if denied >= 0 {
		w.saw["a denial"] = true
		w.note(denied > 0, "a denial that kept the whole script")
		return closes.Sub(now)
	}
	for i, h := range holds {
		h.state = tbWaiting
		for j, b := range h.ask.budgets {
			l := w.ledger(h.ask, b, now)
			s := tbShare{h, script[i].Budget.Limits[j].Amount} //nolint:gosec // G602: as above.
			if s.amount > 0 {
				clear(l.underWay)
				for _, o := range l.holds {
					if o.state == tbWaiting {
						l.underWay[o.tbHold] = true
					}
				}
			}
			l.holds = append(l.holds, s)
			l.underWay[h] = true
			h.ends = append(h.ends, l.closes)
			if l.gone.After(h.until) {
				h.until = l.gone
			}
		}
		if most := now.Add(statestore.ReservationTTL); h.until.After(most) {
			h.until = most
		}
	}
	return 0
}

// settleOne settles a queued reservation, not always the oldest.
func (w *tbWorld) settleOne() {
	w.t.Helper()
	if len(w.queue) == 0 {
		return
	}
	i := w.r.IntN(min(len(w.queue), 4))
	h := w.queue[i]
	w.queue = slices.Delete(w.queue, i, i+1)
	w.settle(h)
}

// settle delivers the settlement of a reservation, which has to apply once, and only
// while the State Store still knows the reservation.
func (w *tbWorld) settle(h *tbHold) {
	w.t.Helper()
	w.store.Write(w.t.Context(), []*statestore.Write{h.write})
	now := w.clk.Now()
	applies := h.state == tbWaiting && !now.After(h.until)
	if h.write.Err != nil || h.write.Applied != applies {
		w.t.Fatalf("Policy %s: the settlement of a reservation in state %d: applied %v, %v; want applied %v",
			h.ask.policy.name, h.state, h.write.Applied, h.write.Err, applies)
	}
	if h.state != tbWaiting {
		return
	}
	h.state = tbSettled
	if !applies {
		h.state = tbLeft
		w.saw["a settlement after its reservation expired"] = true
	}
	for _, end := range h.ends {
		w.note(applies && !now.Before(end), "a settlement in a later window")
	}
}

// check holds every live counter against its ledger, and its overshoot against the
// bound.
func (w *tbWorld) check() {
	w.t.Helper()
	now, order := w.clk.Now(), w.order
	w.order = w.order[:0]
	for _, k := range order {
		l := w.ledgers[k]
		if now.After(l.gone) {
			w.saw["a window that rolled"] = true
			w.note(k.Month, "a month that rolled")
			delete(w.ledgers, k)
			continue
		}
		w.order = append(w.order, k)
		used := l.used()
		if got := w.count(k, l); got != used {
			w.t.Fatalf("%+v: the counter holds %d, want %d", k, got, used)
		}
		// What the requests may pass their R by: those under way whose charge
		// the counter has, all of them, and those whose providers used more
		// than the Node knows.
		var spend, settled, all int64
		for _, s := range l.holds {
			spend += s.part(s.req.spend, l.unit)
			allowance := s.part(s.req.allowance, l.unit)
			if l.underWay[s.tbHold] && s.state == tbSettled {
				settled += allowance
			}
			if l.underWay[s.tbHold] || s.state == tbLeft || s.req.lost {
				all += allowance
			}
		}
		if over := used - l.budget; over > 0 {
			w.saw["an overshoot in "+map[bool]string{true: "tokens", false: "currency"}[l.unit == tbTokens]] = true
			if over > settled {
				w.t.Fatalf("%+v: %d %s beyond the budget of %d, want at most the %d that the requests under way at the last admission may add",
					k, over, l.unit, l.budget, settled)
			}
		}
		if over := spend - l.budget; over > all {
			w.t.Fatalf("%+v: the providers used %d %s beyond the budget of %d, want at most %d", k, over, l.unit, l.budget, all)
		}
	}
}

// read returns a call of the test's own, which asks the budgets for nothing.
func (w *tbWorld) read(key string, budgets ...tbBudget) *statestore.Call {
	w.ids++
	b := statestore.Budget{Digest: statestore.DigestOf(key)}
	binary.BigEndian.PutUint64(b.ID[:], w.ids)
	for _, o := range budgets {
		b.Limits = append(b.Limits, statestore.BudgetLimit{BudgetCounter: o.counter, Limit: o.limit})
	}
	return &statestore.Call{Kind: statestore.OpBudget, Timeout: tbTimeout, Budget: b}
}

// count reads a counter from the State Store. Every budget covers nothing, and the
// answer says what the window holds. For a window that closed the store's clock goes
// back to its start.
func (w *tbWorld) count(k tbCounter, l *tbLedger) int64 {
	w.t.Helper()
	if now := w.clk.Now(); !now.Before(l.closes) {
		w.server.ahead.Store(int64(k.start.Sub(now)))
		defer w.server.ahead.Store(0)
	}
	c := w.read(k.key, tbBudget{counter: k.BudgetCounter})
	w.store.Consume(w.t.Context(), nil, []*statestore.Call{c})
	if !c.Budget.Reserved || !c.Budget.Limits[0].WindowStart.Equal(k.start) {
		w.t.Fatalf("reading a counter: %v, %+v", c.Err, c.Budget)
	}
	st := &statestore.Write{Kind: statestore.OpSettle, Timeout: tbTimeout, Settle: c.Budget.Release()}
	if w.store.Write(w.t.Context(), []*statestore.Write{st}); st.Err != nil || !st.Applied {
		w.t.Fatalf("releasing nothing: applied %v, %v", st.Applied, st.Err)
	}
	return c.Budget.Limits[0].Used
}
