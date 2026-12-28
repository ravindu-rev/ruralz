// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import (
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Table holds the pricing of one AIProvider, read once when its snapshot is
// compiled (docs/architecture/06-ai-llm-gateway.md "Cost tracking and
// attribution"). It never changes, so any number of requests use it at
// once.
type Table struct {
	currency, version string
	models            map[string]*Model
}

// Model holds the prices of one model of an AIProvider.
type Model struct {
	base rates
	// long are the prices that take the place of all of base once the input
	// tokens of an attempt pass aboveTokens, and nil without longPrompt.
	long        *rates
	aboveTokens int64
	// webSearch and webFetch are the prices of one call, the same for every
	// model of the provider.
	webSearch, webFetch rate
}

// rates are the prices of one token, by what it was used for.
type rates struct {
	input, cacheRead, cacheWrite, extendedCacheWrite, output rate
}

// rate is the price of one token or call.
type rate struct {
	price Cost
	// missing is set when the pricing has no such price, and borrowed when
	// the price of another kind of token stands in for it.
	missing, borrowed bool
}

// Token prices are authored per 10^6 tokens, call prices per 10^3 calls.
const (
	perMillion  = 6
	perThousand = 3
)

// NewTable reads the pricing of an AIProvider. Without pricing, p nil, the
// Table has no model, so every request of the provider is unpriced. An
// error names a price that is not a decimal number of zero or more, which
// validation refuses first (RZ-CFG-005).
func NewTable(p *v1alpha1.Pricing) (*Table, error) {
	t := &Table{models: map[string]*Model{}}
	if p == nil {
		return t, nil
	}
	t.currency, t.version = p.Currency, p.Version
	var r reader
	search, fetch := rate{missing: true}, rate{missing: true}
	for i := range p.ServerTools {
		tool := &p.ServerTools[i]
		call := r.rate("serverTools["+string(tool.Tool)+"].perThousandCalls", &tool.PerThousandCalls, perThousand)
		switch tool.Tool {
		case v1alpha1.AIServerToolWebSearch:
			search = call
		case v1alpha1.AIServerToolWebFetch:
			fetch = call
		}
	}
	for i := range p.Models {
		m := r.model(&p.Models[i])
		m.webSearch, m.webFetch = search, fetch
		t.models[p.Models[i].Model] = m
	}
	if r.err != nil {
		return nil, r.err
	}
	return t, nil
}

// reader reads prices and keeps the first error.
type reader struct{ err error }

// model reads the prices of one model.
func (r *reader) model(p *v1alpha1.ModelPrice) *Model {
	at := "models[" + p.Model + "]."
	m := &Model{base: r.rates(at, p.InputPerMillionTokens, p.OutputPerMillionTokens,
		p.CachedInputPerMillionTokens, p.CacheWriteInputPerMillionTokens, p.ExtendedCacheWriteInputPerMillionTokens)}
	if l := p.LongPrompt; l != nil {
		long := r.rates(at+"longPrompt.", &l.InputPerMillionTokens, &l.OutputPerMillionTokens,
			l.CachedInputPerMillionTokens, l.CacheWriteInputPerMillionTokens, l.ExtendedCacheWriteInputPerMillionTokens)
		m.long, m.aboveTokens = &long, l.AboveTokens
	}
	return m
}

// rates reads one set of token prices and fills in the missing cache
// prices: the extended write price is the default write price, and that one
// and the cache-read price are the input price of the same set.
func (r *reader) rates(at string, input, output, cached, cacheWrite, extendedCacheWrite *v1alpha1.Decimal) rates {
	p := rates{
		input:              r.rate(at+"inputPerMillionTokens", input, perMillion),
		output:             r.rate(at+"outputPerMillionTokens", output, perMillion),
		cacheRead:          r.rate(at+"cachedInputPerMillionTokens", cached, perMillion),
		cacheWrite:         r.rate(at+"cacheWriteInputPerMillionTokens", cacheWrite, perMillion),
		extendedCacheWrite: r.rate(at+"extendedCacheWriteInputPerMillionTokens", extendedCacheWrite, perMillion),
	}
	p.cacheRead = p.cacheRead.or(p.input)
	p.cacheWrite = p.cacheWrite.or(p.input)
	p.extendedCacheWrite = p.extendedCacheWrite.or(p.cacheWrite)
	return p
}

// rate reads the price of 10^per tokens or calls as that of one.
func (r *reader) rate(field string, d *v1alpha1.Decimal, per int) rate {
	if d == nil {
		return rate{missing: true}
	}
	c, err := ParseCost(string(*d))
	if err != nil && r.err == nil {
		r.err = fmt.Errorf("%s %q: %w", field, string(*d), err)
	}
	if !c.IsZero() {
		c.decimals += per
	}
	return rate{price: c}
}

// or returns r, or other in its place when the pricing has no such price.
func (r rate) or(other rate) rate {
	if !r.missing {
		return r
	}
	other.borrowed = true
	return other
}

// Currency returns the ISO 4217 code of every price in t, or "" without
// pricing.
func (t *Table) Currency() string { return t.currency }

// Version returns the pricing.version that a usage record names beside its
// cost, or "" without pricing.
func (t *Table) Version() string { return t.version }

// Model returns the prices of the model that the provider knows by name.
// Without any, false, its requests are unpriced.
func (t *Table) Model(name string) (*Model, bool) {
	m, ok := t.models[name]
	return m, ok
}

// Complete reports whether input and output tokens both have a price. A
// model without both can neither back a Token Budget in currency, whose
// Reserve would leave out what it cannot price, nor be compared with others
// by the strategy cost.
func (m *Model) Complete() bool { return !m.base.input.missing && !m.base.output.missing }

// Cost returns what an attempt that used u costs, at the longPrompt prices
// once its input tokens, cache reads and writes included, pass aboveTokens.
//
// The cost is approximate when u counts something the pricing has no price
// for: a cache price, which another price stands in for, or the price of a
// server tool, of input or of output, whose count then costs nothing. It is
// too when otherTools says that the request offered a server tool whose
// calls no usage reports, such as code execution billed by container time.
func (m *Model) Cost(u ai.Usage, otherTools bool) (cost Cost, approximate bool) {
	r := &m.base
	if m.long != nil && u.AllInput() > m.aboveTokens {
		r = m.long
	}
	approximate = otherTools
	bill := func(n int64, r rate) {
		if n > 0 {
			cost = cost.Add(r.price.times(n))
			approximate = approximate || r.missing || r.borrowed
		}
	}
	bill(u.Input, r.input)
	bill(u.CacheRead, r.cacheRead)
	bill(u.CacheWrite, r.cacheWrite)
	bill(u.ExtendedCacheWrite, r.extendedCacheWrite)
	bill(u.Output, r.output)
	bill(u.WebSearches, m.webSearch)
	bill(u.WebFetches, m.webFetch)
	return cost, approximate
}

// Estimate returns what e input tokens and c output tokens cost, by which
// the strategy cost orders its candidates.
func (m *Model) Estimate(e, c int64) Cost {
	cost, _ := m.Cost(ai.Usage{Input: e, Output: c}, false)
	return cost
}
