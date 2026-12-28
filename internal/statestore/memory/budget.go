// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// Token Budgets (docs/architecture/06-ai-llm-gateway.md "Token Budget",
// Admission, and "Settlement"), with the semantics of the ruralz_v1.lua
// library's b and t operations: the budgets of one script reserve together
// once its last call allowed, or not at all, and each reservation leaves a
// record that its settlement consumes.

// trKey locates the record of one reservation:
// rz:tr:<id>:{<digest>}.
type trKey struct {
	id     statestore.ReservationID
	digest statestore.Digest
}

// reservation is a record: what the reservation added to each counter, in
// the order of the Budget's limits, and which of the Node's two candidate
// windows it charged, bit i set for the second candidate of limit i.
type reservation struct {
	amounts []int64
	second  uint8
	exp     int64
}

// second has a bit for every limit: this constant does not compile once a
// Budget may have more than 8.
const _ = uint(8 - statestore.MaxBudgetLimits)

// addition is what one limit of a budget adds to its counter.
type addition struct {
	key    qtKey
	amount int64
	// exp is a new counter's expiry: a window after its window closes.
	exp int64
}

// holding collects what the budgets of one script reserve once every call
// of the script allowed.
type holding struct {
	budgets []*statestore.Budget
	records []reservation
	adds    []addition
	// fresh counts the counters the script creates.
	fresh int
}

// taken reports whether an earlier budget of the script holds b's ID on
// b's digest, the same record.
func (h *holding) taken(b *statestore.Budget) bool {
	for _, o := range h.budgets {
		if o.ID == b.ID && o.Digest == b.Digest {
			return true
		}
	}
	return false
}

// count returns k's count as the script's next budget finds it: the stored
// one plus what earlier budgets of the script add; known is false for a
// counter neither the shard nor the script holds.
func (h *holding) count(s *shard, k qtKey, nowMs int64) (n int64, known bool) {
	if e, held := s.qt[k]; held && !expired(e.exp, nowMs) {
		n, known = e.n, true
	}
	for i := range h.adds {
		if h.adds[i].key == k {
			n, known = n+h.adds[i].amount, true
		}
	}
	return n, known
}

// budgetKey returns the key of counter c's window starting at start.
func budgetKey(c statestore.BudgetCounter, start int64, d statestore.Digest) qtKey {
	k := quotaKey(c.Quota, c.Window, c.Month, start, d)
	k.policy, k.unit = c.Policy, c.Unit
	return k
}

// budget runs sub-operation b: it decides b on the windows the server
// clock holds and, when b allows, adds its amounts to h. The caller holds
// s.mu. ok false is an error reply (RZ-STS-002): a Budget no driver takes,
// or an ID in use; skew is then the limit neither candidate window of
// which holds the server clock's now_ms, else -1.
func (d *Driver) budget(s *shard, h *holding, b *statestore.Budget, now instant, nodeMs int64) (ok bool, skew int) {
	if !b.Valid() || h.taken(b) {
		return false, -1
	}
	if r, held := s.tr[trKey{b.ID, b.Digest}]; held && !expired(r.exp, now.ms) {
		return false, -1
	}
	rec := reservation{amounts: make([]int64, len(b.Limits))}
	first := len(h.adds)
	for i := range b.Limits {
		l := &b.Limits[i]
		win, second := statestore.QuotaCandidates(nodeMs, l.Window, l.Month)
		if !inWindow(win, now.ms) {
			if win = second; !inWindow(win, now.ms) {
				return false, i
			}
			rec.second |= 1 << i
		}
		k := budgetKey(l.BudgetCounter, win.Start, b.Digest)
		n, known := h.count(s, k, now.ms)
		if !known {
			h.fresh++
		}
		l.Used = n
		l.WindowStart, l.WindowEnd = time.UnixMilli(win.Start).UTC(), time.UnixMilli(win.End).UTC()
		a := addition{key: k, amount: l.Amount, exp: win.End + (win.End - win.Start)}
		h.adds = append(h.adds, a)
		rec.amounts[i] = l.Amount
		rec.exp = max(rec.exp, a.exp)
	}
	if !b.Decide(time.UnixMilli(now.ms).UTC()) {
		h.adds = h.adds[:first]
		return true, -1
	}
	rec.exp = min(rec.exp, now.ms+statestore.ReservationTTL.Milliseconds())
	h.budgets, h.records = append(h.budgets, b), append(h.records, rec)
	return true, -1
}

// commit reserves what the script's budgets hold, every call having
// allowed. False is an error reply: a full shard, which reserves nothing.
// The caller holds s.mu.
func (d *Driver) commit(s *shard, h *holding, now instant, nodeMs int64) bool {
	if !d.room(s, h.fresh+len(h.records), now.ms) {
		return false
	}
	offered := time.UnixMilli(nodeMs).UTC()
	for i, b := range h.budgets {
		r := h.records[i]
		s.tr[trKey{b.ID, b.Digest}] = r
		s.track(r.exp)
		b.Confirm()
		b.Offered = offered
	}
	for i := range h.adds {
		a := &h.adds[i]
		e, held := s.qt[a.key]
		if !held || expired(e.exp, now.ms) {
			e = countEntry{exp: a.exp}
			s.track(a.exp)
		}
		e.n += a.amount
		s.qt[a.key] = e
	}
	return true
}

// settle runs operation t: it moves each counter the reservation's record
// names by the difference between the charge and what was reserved, within
// 0 and MaxBudgetCount, and deletes the record, so a second settlement
// finds none. It never creates a counter. It reports whether it settled;
// valid is false for an error reply, a settlement that does not fit its
// record.
func (d *Driver) settle(st *statestore.Settlement, now instant) (applied, valid bool) {
	if !st.Valid() {
		return false, false
	}
	s := d.shardOf(int(keys.DigestSlot(st.Digest)))
	s.mu.Lock()
	defer s.mu.Unlock()
	k := trKey{st.ID, st.Digest}
	r, held := s.tr[k]
	if !held || expired(r.exp, now.ms) {
		return false, true
	}
	if len(r.amounts) != len(st.Charges) {
		return false, false
	}
	offered := st.Offered.UnixMilli()
	for i := range st.Charges {
		c := &st.Charges[i]
		win, second := statestore.QuotaCandidates(offered, c.Window, c.Month)
		if r.second&(1<<i) != 0 {
			win = second
		}
		ck := budgetKey(c.BudgetCounter, win.Start, st.Digest)
		e, live := s.qt[ck]
		if !live || expired(e.exp, now.ms) {
			continue
		}
		e.n = min(max(e.n+c.Amount-r.amounts[i], 0), statestore.MaxBudgetCount)
		s.qt[ck] = e
	}
	delete(s.tr, k)
	return true, true
}
