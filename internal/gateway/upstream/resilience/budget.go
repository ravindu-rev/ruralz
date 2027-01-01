// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package resilience

import "sync/atomic"

// Limit returns the in-flight retries the budget allows with originals legs in
// flight: max(Min, floor(Percent% × originals)).
func (c *BudgetConfig) Limit(originals int) int {
	return max(c.Min, originals/100*c.Percent+originals%100*c.Percent/100)
}

// budgetShift splits RetryBudget's word: in-flight originals in the high
// 32 bits, in-flight retries in the low 32 bits.
const (
	budgetShift = 32
	budgetMask  = 1<<budgetShift - 1
)

// RetryBudget is the retry budget of one Upstream on one Node: in-flight
// retries never exceed BudgetConfig.Limit of the in-flight originals when one is
// admitted. An original is a leg in flight, from BeginLeg to EndLeg; a
// retry is in flight from the start of its backoff to the end of its leg,
// so every retry a leg makes takes its own unit (TryRetry) and the leg
// releases them all when it ends (EndLeg): a leg on its third retry holds
// three. A hedge is a retry without a backoff. A leg alone in flight therefore
// makes at most BudgetConfig.Min retries, whatever retries.attempts allows.
//
// The zero value is ready to use; it is safe for concurrent use and never
// blocks (one compare-and-swap loop per call). It lives for the Node's
// lifetime and is carried across Hot Reloads by Upstream name. Every TryRetry
// takes the BudgetConfig of the caller's snapshot, so a new limit holds from the
// next one on and counts what is in flight already.
type RetryBudget struct {
	state atomic.Uint64
}

// BeginLeg counts a leg in flight.
func (b *RetryBudget) BeginLeg() {
	for {
		s := b.state.Load()
		if s>>budgetShift == budgetMask {
			return // saturated; unreachable with real leg counts.
		}
		if b.state.CompareAndSwap(s, s+1<<budgetShift) {
			return
		}
	}
}

// TryRetry takes one retry unit for a retry about to start its backoff, or for a
// hedge: it reports false, taking nothing, when one more retry in flight would
// pass the limit of cfg.
func (b *RetryBudget) TryRetry(cfg *BudgetConfig) bool {
	for {
		s := b.state.Load()
		originals, retries := int(s>>budgetShift), int(s&budgetMask)
		if retries+1 > cfg.Limit(originals) {
			return false
		}
		if b.state.CompareAndSwap(s, s+1) {
			return true
		}
	}
}

// ReturnRetry gives back the unit that TryRetry took for an attempt that was
// never sent, before its leg ends.
func (b *RetryBudget) ReturnRetry() { b.release(0, 1) }

// EndLeg ends a leg that took retries units with TryRetry, releasing them
// and the leg's original. Counts never go below zero, so an unpaired call
// cannot corrupt the budget.
func (b *RetryBudget) EndLeg(retries int) { b.release(1, retries) }

// release takes legs and retries out of the counts, down to zero.
func (b *RetryBudget) release(legs uint64, retries int) {
	n := uint64(max(retries, 0))
	for {
		s := b.state.Load()
		originals, inFlight := s>>budgetShift, s&budgetMask
		originals -= min(legs, originals)
		inFlight -= min(n, inFlight)
		if b.state.CompareAndSwap(s, originals<<budgetShift|inFlight) {
			return
		}
	}
}

// InFlight returns the in-flight originals and retries.
func (b *RetryBudget) InFlight() (originals, retries int) {
	s := b.state.Load()
	return int(s >> budgetShift), int(s & budgetMask)
}
