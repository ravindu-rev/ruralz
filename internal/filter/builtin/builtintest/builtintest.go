// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package builtintest builds the table of the built-in Filters for tests that
// make a Node of their own. Production code never imports it.
package builtintest

import (
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/quota"
	"github.com/ravindu-rev/ruralz/internal/filter/ratelimit"
)

// New is builtin.New with little room for the keys of Rate Limits and for denied
// Quotas. The tables of a real Node take about 80 MB from the start, several times
// that under the race detector, so a package that builds a Node per test case would
// need more memory than the machine of the PR pipeline has
// (docs/engineering/03-testing-and-quality-strategy.md "Test conventions").
func New(o builtin.Options) (*filter.Registry, error) {
	o.RateLimitTable = ratelimit.TableOptions{Entries: 1 << 10, LocalOnlyEntries: 1 << 7, Shards: 4}
	o.QuotaDenials = quota.CacheOptions{Entries: 1 << 7, Shards: 1}
	return builtin.New(o)
}
