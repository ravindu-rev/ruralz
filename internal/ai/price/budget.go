// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import "github.com/ravindu-rev/ruralz/internal/ai"

// Reserve returns the R of a Token Budget in currency for one candidate:
// the e estimated input tokens at the highest of its input and cache-write
// prices, as only the provider decides what it writes to its Prompt Cache,
// plus the c output tokens the request may get at its output price. All are
// longPrompt prices once e raised by 10% (target) passes aboveTokens, as
// the provider may count more input than the Node estimated
// (docs/architecture/06-ai-llm-gateway.md "Shared and currency budgets").
func (m *Model) Reserve(e, c int64) Cost {
	r := &m.base
	// For a whole e this is e × 1.1 > aboveTokens, and it never overflows.
	if m.long != nil && e > m.aboveTokens*10/11 {
		r = m.long
	}
	input := r.input.price
	for _, write := range []Cost{r.cacheWrite.price, r.extendedCacheWrite.price} {
		if write.Cmp(input) > 0 {
			input = write
		}
	}
	return input.times(max(e, 0)).Add(r.output.price.times(max(c, 0)))
}

// Dearest returns the R of a Token Budget in currency for a request that
// may reach any of the candidates: that of the dearest one. The steps of a
// composition reserve the sum of theirs.
func Dearest(candidates []*Model, e, c int64) Cost {
	var dearest Cost
	for _, m := range candidates {
		if r := m.Reserve(e, c); r.Cmp(dearest) > 0 {
			dearest = r
		}
	}
	return dearest
}

// Charge returns what a Token Budget in currency that reserved for the
// request is charged for an attempt that ended as o, of which the usage the
// provider reported so far costs used: the rule of ai.Outcome.Charge, in
// money. A request is charged the sum over its attempts, which Micros then
// rounds up once.
func Charge(o ai.Outcome, reserved, used Cost) Cost {
	switch o {
	case ai.OutcomeReported:
		return used
	case ai.OutcomeUsageLost:
		if used.Cmp(reserved) > 0 {
			return used
		}
		return reserved
	default:
		return Cost{}
	}
}
