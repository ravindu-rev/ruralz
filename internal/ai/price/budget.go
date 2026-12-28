// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import "github.com/ravindu-rev/ruralz/internal/ai"

// Reserve returns the R of a Token Budget in currency for one candidate: the
// most that an attempt may cost which uses no more input than the e
// estimated tokens and no more output than the c tokens the request may get.
// Every input token counts at the highest of the candidate's input and
// cache-write prices, as only the provider decides what it writes to its
// Prompt Cache.
//
// Once e raised by 10% (target) passes aboveTokens, either set of prices may
// be the one that the provider bills by, as it may count more input than the
// Node estimated, or less. R is then the dearer of the cost by longPrompt and
// the cost by the standard prices, which bill no more than aboveTokens input
// tokens (docs/architecture/06-ai-llm-gateway.md "Shared and currency
// budgets").
func (m *Model) Reserve(e, c int64) Cost {
	e, c = max(e, 0), max(c, 0)
	// For a whole e this is e × 1.1 <= aboveTokens, and it never overflows.
	if m.long == nil || e <= m.aboveTokens*10/11 {
		return m.base.reserve(e, c)
	}
	short, long := m.base.reserve(min(e, m.aboveTokens), c), m.long.reserve(e, c)
	if short.Cmp(long) > 0 {
		return short
	}
	return long
}

// reserve returns the most that e input and c output tokens cost by p.
func (p *rates) reserve(e, c int64) Cost {
	input := p.input.price
	for _, write := range []Cost{p.cacheWrite.price, p.extendedCacheWrite.price} {
		if write.Cmp(input) > 0 {
			input = write
		}
	}
	return input.times(e).Add(p.output.price.times(c))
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
