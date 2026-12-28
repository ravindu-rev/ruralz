// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// modelID names one reservation: rz:tr:<id>:{<digest>}.
type modelID struct {
	id     statestore.ReservationID
	digest statestore.Digest
}

// modelReservation is what one reservation added to its counters, held for
// its settlement up to exp, in Unix milliseconds.
type modelReservation struct {
	charges []modelCharge
	exp     int64
}

// modelCharge is the amount one limit added to its counter.
type modelCharge struct {
	key    ModelWindow
	amount int64
}

// modelCounter names the counter of c's window start.
func modelCounter(c statestore.BudgetCounter, start int64, d statestore.Digest) ModelWindow {
	w := modelWindow(c.Quota, c.Window, c.Month, start, d)
	w.Policy, w.Unit = c.Policy, c.Unit
	return w
}

// expiry returns when the counter expires, in Unix milliseconds: as long
// after its window closed as the window lasts.
func (w ModelWindow) expiry() int64 {
	start, end := QuotaWindowAt(time.UnixMilli(w.Start), w.Window, w.Month)
	return end + (end - start)
}

// BudgetScript decides the Token Budgets of one script, sub-operation b:
// Decide takes them in order, and Reserve reserves all of them once every
// call of the script allowed. A script that ends in a deny or an error
// never calls Reserve, and reserves nothing.
type BudgetScript struct {
	m            *Model
	node, now    time.Time
	decided      []*statestore.Budget
	reservations map[modelID]modelReservation
	adds         map[ModelWindow]int64
}

// Budgets starts a script at server time now, with the window candidates
// the Node computes from its clock node.
func (m *Model) Budgets(node, now time.Time) *BudgetScript {
	return &BudgetScript{m: m, node: node, now: now, reservations: map[modelID]modelReservation{}, adds: map[ModelWindow]int64{}}
}

// Decide fills b's outcome: whether every counter covers its amount on top
// of what the script's earlier budgets reserve. ok is false for a call the
// library refuses, an invalid one or one whose ID a reservation holds;
// skew is true when neither candidate of a counter is the server's window.
func (p *BudgetScript) Decide(b *statestore.Budget) (ok, skew bool) {
	nowMs := p.now.UnixMilli()
	id := modelID{b.ID, b.Digest}
	if r, held := p.m.reservations[id]; held && nowMs <= r.exp {
		return false, false
	}
	if _, twice := p.reservations[id]; twice || !b.Valid() {
		return false, false
	}
	b.Allowed, b.Reserved, b.Denied, b.RetryAfter = true, false, -1, 0
	b.ServerNow, b.Offered = time.UnixMilli(nowMs).UTC(), time.Time{}
	r := modelReservation{}
	var closes int64
	for i := range b.Limits {
		l := &b.Limits[i]
		ws, we := QuotaWindowAt(p.now, l.Window, l.Month)
		if a, c := QuotaWindows(p.node, l.Window, l.Month); ws != a && ws != c {
			return false, true
		}
		key := modelCounter(l.BudgetCounter, ws, b.Digest)
		l.WindowStart, l.WindowEnd = time.UnixMilli(ws).UTC(), time.UnixMilli(we).UTC()
		l.Used = p.m.counts[key] + p.adds[key]
		// No counter holds more than MaxBudgetCount, whatever its limit.
		if left := min(l.Limit, statestore.MaxBudgetCount) - l.Used; l.Amount > 0 && l.Amount > left {
			if b.Allowed || we > closes {
				b.Denied, closes = i, we
			}
			b.Allowed = false
		}
		r.charges = append(r.charges, modelCharge{key, l.Amount})
		r.exp = max(r.exp, key.expiry())
	}
	if !b.Allowed {
		b.RetryAfter = time.Duration(closes-nowMs) * time.Millisecond
		return true, false
	}
	for _, c := range r.charges {
		p.adds[c.key] += c.amount
	}
	r.exp = min(r.exp, nowMs+statestore.ReservationTTL.Milliseconds())
	p.reservations[id] = r
	p.decided = append(p.decided, b)
	return true, false
}

// Reserve charges every budget Decide allowed.
func (p *BudgetScript) Reserve() {
	for id, r := range p.reservations {
		p.m.reservations[id] = r
	}
	for key, n := range p.adds {
		p.m.counts[key] += n
	}
	for _, b := range p.decided {
		b.Reserved, b.Offered = true, time.UnixMilli(p.node.UnixMilli()).UTC()
		for i := range b.Limits {
			b.Limits[i].Used += b.Limits[i].Amount
		}
	}
}

// Settle runs operation t at server time now: it moves each counter of the
// reservation from what it reserved to st's charge, within 0 and
// MaxBudgetCount, but one that expired, and forgets the reservation.
// applied reports that a reservation waited; ok is false for a settlement
// the library refuses.
func (m *Model) Settle(now time.Time, st *statestore.Settlement) (applied, ok bool) {
	if !st.Valid() {
		return false, false
	}
	nowMs := now.UnixMilli()
	id := modelID{st.ID, st.Digest}
	r, held := m.reservations[id]
	if !held || nowMs > r.exp {
		return false, true
	}
	if len(r.charges) != len(st.Charges) {
		return false, false
	}
	for i, c := range r.charges {
		if nowMs <= c.key.expiry() {
			m.counts[c.key] = min(max(m.counts[c.key]-c.amount+st.Charges[i].Amount, 0), statestore.MaxBudgetCount)
		}
	}
	delete(m.reservations, id)
	return true, true
}

// Counter returns the count of the counter c names in the window starting
// at start, as a driver holds it at server time now; held is false for one
// never charged or expired.
func (m *Model) Counter(now time.Time, c statestore.BudgetCounter, start time.Time, d statestore.Digest) (n int64, held bool) {
	key := modelCounter(c, start.UnixMilli(), d)
	n, held = m.counts[key]
	if !held || now.UnixMilli() > key.expiry() {
		return 0, false
	}
	return n, true
}
