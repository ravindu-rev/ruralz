// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"cmp"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
)

// grouping is a value of --group-by: what a row of ruralz ai cost stands
// for. The zero grouping is a run without the flag.
type grouping struct {
	// value is the flag's value, member the name of the JSON member and the
	// CSV column that hold the name of a row, and what the thing it names.
	value, member, what string
	// name returns the name that the usage of an attempt goes under, "" for
	// one that has none, and whether it has none because a Node cut it out
	// of the access record.
	name func(a *accessRecord, call *usage.Record, attempt *usage.Attempt) (name string, cut bool)
	// set names a row.
	set func(r *costRow, name string)
}

// grouped reports whether g is a value of --group-by.
func (g *grouping) grouped() bool { return g.value != "" }

// groupings returns the values of --group-by.
func groupings() []grouping {
	return []grouping{
		{
			value: "consumer", member: "consumer", what: "Consumer",
			name: func(a *accessRecord, _ *usage.Record, _ *usage.Attempt) (string, bool) {
				return whole(a.consumer, a.cut, memberConsumer)
			},
			set: func(r *costRow, name string) { r.Consumer = name },
		},
		{
			value: "tier", member: "tier", what: "Tier",
			name: func(a *accessRecord, _ *usage.Record, _ *usage.Attempt) (string, bool) {
				return whole(a.tier, a.cut, memberTier)
			},
			set: func(r *costRow, name string) { r.Tier = name },
		},
		{
			value: "route", member: "route", what: "Route",
			name: func(a *accessRecord, _ *usage.Record, _ *usage.Attempt) (string, bool) {
				return whole(a.route, a.cut, memberRoute)
			},
			set: func(r *costRow, name string) { r.Route = name },
		},
		{
			value: "aimodel", member: "aiModel", what: "AIModel",
			name: func(_ *accessRecord, call *usage.Record, _ *usage.Attempt) (string, bool) {
				return whole(call.AIModel, call.Truncated, usage.TruncatedAIModel)
			},
			set: func(r *costRow, name string) { r.AIModel = name },
		},
		{
			value: "provider", member: "provider", what: "AIProvider",
			// The attempts that a Node added up have none.
			name: func(_ *accessRecord, _ *usage.Record, attempt *usage.Attempt) (string, bool) {
				return attempt.Provider, attempt.Summed > 0
			},
			set: func(r *costRow, name string) { r.Provider = name },
		},
	}
}

// whole returns name, the member of a record, unless the members cut of it
// are cut short: the start of a name may be that of another thing.
func whole(name string, cut []string, member string) (string, bool) {
	if slices.Contains(cut, member) {
		return "", true
	}
	return name, false
}

// costKey is what the attempts of one row have in common: currency is empty
// for those without a price, and name for those without a name of the
// grouping.
type costKey struct{ currency, name string }

// totals adds up what requests used and what that cost, by currency and by a
// grouping. It grows with the names and the currencies in the logs, never
// with their length.
type totals struct {
	by grouping
	// groups holds the rows, and all what each currency adds up to: a
	// request that counts in two rows counts there once.
	groups map[costKey]*total
	all    map[string]*total
	// requests is how many access records add has read, and unnamed how many
	// of them hold usage whose name a Node cut out.
	requests, unnamed int64
}

// newTotals returns empty totals by the --group-by value groupBy, "" for one
// row per currency.
func newTotals(groupBy string) *totals {
	t := &totals{groups: map[costKey]*total{}, all: map[string]*total{}}
	for _, g := range groupings() {
		if g.value == groupBy {
			t.by = g
		}
	}
	return t
}

// add adds what the request of a used. An attempt that used nothing is no
// part of any row: one that failed, or one whose provider reports no usage
// for what it serves free of charge.
func (t *totals) add(a *accessRecord) {
	t.requests++
	unnamed := false
	for i := range a.calls {
		call := &a.calls[i]
		for j := range call.Attempts {
			attempt := &call.Attempts[j]
			if attempt.Usage == (ai.Usage{}) && attempt.LostUsage() == 0 {
				continue
			}
			k := costKey{currency: attempt.Currency}
			if t.by.grouped() {
				name, cut := t.by.name(a, call, attempt)
				k.name, unnamed = name, unnamed || cut
			}
			totalOf(t.groups, k).add(t.requests, attempt)
			totalOf(t.all, k.currency).add(t.requests, attempt)
		}
	}
	if unnamed {
		t.unnamed++
	}
}

// totalOf returns the total of k in m, a new one for a new key.
func totalOf[K comparable](m map[K]*total, k K) *total {
	t := m[k]
	if t == nil {
		t = &total{}
		m[k] = t
	}
	return t
}

// rows returns the rows by currency and then by name, those without a price
// and those without a name last.
func (t *totals) rows() []costRow {
	keys := slices.SortedFunc(maps.Keys(t.groups), func(a, b costKey) int {
		return cmp.Or(emptyLast(a.currency, b.currency), emptyLast(a.name, b.name))
	})
	rows := make([]costRow, 0, len(keys))
	for _, k := range keys {
		r := t.groups[k].row(k.currency)
		if t.by.grouped() {
			t.by.set(&r, k.name)
		}
		rows = append(rows, r)
	}
	return rows
}

// currency returns the row of all usage in the currency code, or of that
// without a price for "".
func (t *totals) currency(code string) costRow { return t.all[code].row(code) }

// emptyLast compares two strings, an empty one being more than any other.
func emptyLast(a, b string) int {
	if (a == "") != (b == "") {
		return cmp.Compare(len(b), len(a))
	}
	return strings.Compare(a, b)
}

// total is what a number of attempts used and cost.
type total struct {
	requests, usageMissing                           tally
	input, cacheRead, cacheWrite, extendedCacheWrite tally
	output, reasoning, webSearches, webFetches       tally
	cost                                             price.Cost
	approximate                                      bool
	// last is the number of the request that requests counted last.
	last int64
}

// add adds attempt, one of request number request, from 1.
func (t *total) add(request int64, attempt *usage.Attempt) {
	if t.last != request {
		t.last = request
		t.requests.add(1)
	}
	t.usageMissing.add(attempt.LostUsage())
	u := &attempt.Usage
	t.input.add(u.Input)
	t.cacheRead.add(u.CacheRead)
	t.cacheWrite.add(u.CacheWrite)
	t.extendedCacheWrite.add(u.ExtendedCacheWrite)
	t.output.add(u.Output)
	t.reasoning.add(u.Reasoning)
	t.webSearches.add(u.WebSearches)
	t.webFetches.add(u.WebFetches)
	t.cost = t.cost.Add(attempt.Cost)
	t.approximate = t.approximate || attempt.Approximate
}

// row returns t as a row in the currency code, "" for usage without a price.
func (t *total) row(code string) costRow {
	r := costRow{
		Currency: code, Approximate: t.approximate, Requests: t.requests, UsageMissing: t.usageMissing,
		InputTokens: t.input, CacheReadInputTokens: t.cacheRead,
		CacheWriteInputTokens: t.cacheWrite, ExtendedCacheWriteInputTokens: t.extendedCacheWrite,
		OutputTokens: t.output, ReasoningTokens: t.reasoning, WebSearches: t.webSearches, WebFetches: t.webFetches,
	}
	if code != "" {
		r.Cost = t.cost.String()
	}
	return r
}

// tally is a count that no log is too long for. A copy of one must not be
// added to.
type tally struct{ n big.Int }

// add adds n of zero or more.
func (t *tally) add(n int64) {
	if n != 0 {
		t.n.Add(&t.n, big.NewInt(n))
	}
}

// plus returns t and u together.
func (t tally) plus(u tally) tally {
	var sum tally
	sum.n.Add(&t.n, &u.n)
	return sum
}

// String returns the count as decimal text.
func (t tally) String() string { return t.n.String() }

// MarshalJSON returns the count as a JSON number.
func (t tally) MarshalJSON() ([]byte, error) { return []byte(t.String()), nil }
