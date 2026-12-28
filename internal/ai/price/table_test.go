// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// dec returns a price that a test writes as text.
func dec(s v1alpha1.Decimal) *v1alpha1.Decimal { return &s }

// sonnet returns the pricing of the AIProvider sketch in
// docs/architecture/02-configuration-model.md "AIProvider".
func sonnet() *v1alpha1.Pricing {
	return &v1alpha1.Pricing{
		Currency: "USD",
		Version:  "2026-09-01",
		Models: []v1alpha1.ModelPrice{{
			Model:                                   "claude-sonnet-4-5",
			InputPerMillionTokens:                   dec("3.00"),
			OutputPerMillionTokens:                  dec("15.00"),
			CachedInputPerMillionTokens:             dec("0.30"),
			CacheWriteInputPerMillionTokens:         dec("3.75"),
			ExtendedCacheWriteInputPerMillionTokens: dec("6.00"),
			LongPrompt: &v1alpha1.LongPromptPrice{
				AboveTokens:                 200_000,
				InputPerMillionTokens:       "6.00",
				OutputPerMillionTokens:      "22.50",
				CachedInputPerMillionTokens: dec("0.60"),
			},
		}},
		ServerTools: []v1alpha1.ServerToolPrice{{Tool: v1alpha1.AIServerToolWebSearch, PerThousandCalls: "10.00"}},
	}
}

// model compiles a pricing and returns its only model.
func model(t testing.TB, p *v1alpha1.Pricing) *Model {
	t.Helper()
	table, err := NewTable(p)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := table.Model(p.Models[0].Model)
	if !ok {
		t.Fatalf("no prices of %s", p.Models[0].Model)
	}
	return m
}

// only returns a pricing whose one model has the prices that set gives it.
func only(set func(*v1alpha1.ModelPrice)) *v1alpha1.Pricing {
	p := &v1alpha1.Pricing{Currency: "USD", Version: "1", Models: []v1alpha1.ModelPrice{{Model: "m"}}}
	set(&p.Models[0])
	return p
}

// TestCostOfUsage: the hand-computed cost of every kind of count, the
// fallback of every missing price and the switch to longPrompt, by the
// formula of docs/architecture/06-ai-llm-gateway.md "Cost tracking and
// attribution".
func TestCostOfUsage(t *testing.T) {
	plain := only(func(m *v1alpha1.ModelPrice) {
		m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("3.00"), dec("15.00")
	})
	for _, tt := range []struct {
		name        string
		pricing     *v1alpha1.Pricing
		usage       ai.Usage
		otherTools  bool
		want        string
		approximate bool
	}{
		{
			name:    "uncached input and output",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 1_000, Output: 500},
			want:    "0.0105", // 0.003 + 0.0075
		},
		{
			name:    "one token of input",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 1},
			want:    "0.000003",
		},
		{
			name:    "input read from the Prompt Cache",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 100, CacheRead: 900, Output: 10},
			want:    "0.00072", // 0.0003 + 0.00027 + 0.00015
		},
		{
			name:    "input written to the Prompt Cache at both lifetimes",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 10, CacheWrite: 2_000, ExtendedCacheWrite: 1_000, Output: 1},
			want:    "0.013545", // 0.00003 + 0.0075 + 0.006 + 0.000015
		},
		{
			name:    "reasoning is output and costs nothing beside it",
			pricing: sonnet(),
			usage:   ai.Usage{Output: 1_000, Reasoning: 900},
			want:    "0.015",
		},
		{
			name:    "calls of a server tool, priced per thousand",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 1_000, WebSearches: 3},
			want:    "0.033", // 0.003 + 0.03
		},
		{
			name:    "no usage",
			pricing: sonnet(),
			want:    "0",
		},
		{
			name:    "input at aboveTokens keeps the base prices",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 200_000, Output: 1_000},
			want:    "0.615", // 0.6 + 0.015
		},
		{
			name:    "one input token above aboveTokens replaces every price, output included",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 200_001, Output: 1_000},
			want:    "1.222506", // 1.200006 + 0.0225
		},
		{
			name:    "cache reads count toward aboveTokens",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 1, CacheRead: 200_000},
			want:    "0.120006", // 0.000006 + 0.12
		},
		{
			name:        "cache writes count toward aboveTokens, and prices longPrompt leaves out fall back within it",
			pricing:     sonnet(),
			usage:       ai.Usage{Input: 1, CacheRead: 150_000, CacheWrite: 30_000, ExtendedCacheWrite: 20_000},
			want:        "0.390006", // 0.000006 + 0.09 + 30,000 and 20,000 at 6.00
			approximate: true,
		},
		{
			name: "an extended write price that longPrompt leaves out is its default write price",
			pricing: only(func(m *v1alpha1.ModelPrice) {
				m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("1"), dec("1")
				m.ExtendedCacheWriteInputPerMillionTokens = dec("2")
				m.LongPrompt = &v1alpha1.LongPromptPrice{
					AboveTokens: 10, InputPerMillionTokens: "10", OutputPerMillionTokens: "20", CacheWriteInputPerMillionTokens: dec("15"),
				}
			}),
			usage:       ai.Usage{ExtendedCacheWrite: 1_000},
			want:        "0.015",
			approximate: true,
		},
		{
			name:    "output never counts toward aboveTokens",
			pricing: sonnet(),
			usage:   ai.Usage{Input: 1, Output: 1_000_000},
			want:    "15.000003",
		},
		{
			name:        "a missing cache-read price is the input price",
			pricing:     plain,
			usage:       ai.Usage{CacheRead: 1_000},
			want:        "0.003",
			approximate: true,
		},
		{
			name:        "a missing default write price is the input price",
			pricing:     plain,
			usage:       ai.Usage{CacheWrite: 1_000},
			want:        "0.003",
			approximate: true,
		},
		{
			name:        "both missing write prices are the input price",
			pricing:     plain,
			usage:       ai.Usage{ExtendedCacheWrite: 1_000},
			want:        "0.003",
			approximate: true,
		},
		{
			name: "a missing extended write price is the default write price",
			pricing: only(func(m *v1alpha1.ModelPrice) {
				m.InputPerMillionTokens, m.CacheWriteInputPerMillionTokens = dec("3.00"), dec("3.75")
			}),
			usage:       ai.Usage{ExtendedCacheWrite: 1_000},
			want:        "0.00375",
			approximate: true,
		},
		{
			name:    "a missing price that no count needs leaves the cost exact",
			pricing: plain,
			usage:   ai.Usage{Input: 1_000, Output: 1_000},
			want:    "0.018",
		},
		{
			name:        "a reported call without a price costs nothing",
			pricing:     sonnet(),
			usage:       ai.Usage{Input: 1_000, WebFetches: 2},
			want:        "0.003",
			approximate: true,
		},
		{
			name:        "another server tool leaves the cost approximate, whatever it was used for",
			pricing:     sonnet(),
			usage:       ai.Usage{Input: 1_000},
			otherTools:  true,
			want:        "0.003",
			approximate: true,
		},
		{
			name:        "output without an output price costs nothing",
			pricing:     only(func(m *v1alpha1.ModelPrice) { m.InputPerMillionTokens = dec("0.02") }),
			usage:       ai.Usage{Input: 1_000, Output: 1_000},
			want:        "0.00002",
			approximate: true,
		},
		{
			name:    "an embedding needs no output price",
			pricing: only(func(m *v1alpha1.ModelPrice) { m.InputPerMillionTokens = dec("0.02") }),
			usage:   ai.Usage{Input: 1_000},
			want:    "0.00002",
		},
		{
			name: "a price of zero is a price",
			pricing: only(func(m *v1alpha1.ModelPrice) {
				m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("0"), dec("0.00")
				m.CachedInputPerMillionTokens = dec("0")
			}),
			usage: ai.Usage{Input: 1_000, CacheRead: 1_000, Output: 1_000},
			want:  "0",
		},
		{
			name: "prices of different and many decimals",
			pricing: only(func(m *v1alpha1.ModelPrice) {
				m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("0.0375"), dec("0.000000000001")
			}),
			usage: ai.Usage{Input: 3, Output: 7},
			want:  "0.000000112500000007",
		},
		{
			name:    "the largest counts a provider can report",
			pricing: plain,
			usage:   ai.Usage{Input: 9_007_199_254_740_991, Output: 9_007_199_254_740_991},
			want:    "162129586585.337838", // 9,007,199,254.740991 millions of tokens at 18.00
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, approximate := model(t, tt.pricing).Cost(tt.usage, tt.otherTools)
			if got.String() != tt.want || approximate != tt.approximate {
				t.Errorf("Cost(%+v) = %s, approximate %v; want %s, %v", tt.usage, got, approximate, tt.want, tt.approximate)
			}
		})
	}
}

// TestTable: a Table answers with its currency, its version and the models
// it prices, and without pricing every model is unpriced.
func TestTable(t *testing.T) {
	table, err := NewTable(sonnet())
	if err != nil {
		t.Fatal(err)
	}
	if table.Currency() != "USD" || table.Version() != "2026-09-01" {
		t.Errorf("Currency, Version = %q, %q", table.Currency(), table.Version())
	}
	if _, ok := table.Model("claude-opus-4-1"); ok {
		t.Error("a model without a pricing entry has prices")
	}
	none, err := NewTable(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := none.Model("claude-sonnet-4-5"); ok || none.Currency() != "" || none.Version() != "" {
		t.Error("an AIProvider without pricing has prices")
	}
}

// TestTableRefusesMalformedPrices: a price that is no decimal number names
// its field, in every place that holds one.
func TestTableRefusesMalformedPrices(t *testing.T) {
	const bad = "3,00"
	for field, set := range map[string]func(*v1alpha1.Pricing){
		"models[claude-sonnet-4-5].inputPerMillionTokens":                              func(p *v1alpha1.Pricing) { p.Models[0].InputPerMillionTokens = dec(bad) },
		"models[claude-sonnet-4-5].outputPerMillionTokens":                             func(p *v1alpha1.Pricing) { p.Models[0].OutputPerMillionTokens = dec(bad) },
		"models[claude-sonnet-4-5].cachedInputPerMillionTokens":                        func(p *v1alpha1.Pricing) { p.Models[0].CachedInputPerMillionTokens = dec(bad) },
		"models[claude-sonnet-4-5].cacheWriteInputPerMillionTokens":                    func(p *v1alpha1.Pricing) { p.Models[0].CacheWriteInputPerMillionTokens = dec(bad) },
		"models[claude-sonnet-4-5].extendedCacheWriteInputPerMillionTokens":            func(p *v1alpha1.Pricing) { p.Models[0].ExtendedCacheWriteInputPerMillionTokens = dec(bad) },
		"models[claude-sonnet-4-5].longPrompt.inputPerMillionTokens":                   func(p *v1alpha1.Pricing) { p.Models[0].LongPrompt.InputPerMillionTokens = bad },
		"models[claude-sonnet-4-5].longPrompt.outputPerMillionTokens":                  func(p *v1alpha1.Pricing) { p.Models[0].LongPrompt.OutputPerMillionTokens = bad },
		"models[claude-sonnet-4-5].longPrompt.cachedInputPerMillionTokens":             func(p *v1alpha1.Pricing) { p.Models[0].LongPrompt.CachedInputPerMillionTokens = dec(bad) },
		"models[claude-sonnet-4-5].longPrompt.cacheWriteInputPerMillionTokens":         func(p *v1alpha1.Pricing) { p.Models[0].LongPrompt.CacheWriteInputPerMillionTokens = dec(bad) },
		"models[claude-sonnet-4-5].longPrompt.extendedCacheWriteInputPerMillionTokens": func(p *v1alpha1.Pricing) { p.Models[0].LongPrompt.ExtendedCacheWriteInputPerMillionTokens = dec(bad) },
		"serverTools[web_search].perThousandCalls":                                     func(p *v1alpha1.Pricing) { p.ServerTools[0].PerThousandCalls = bad },
	} {
		p := sonnet()
		set(p)
		if _, err := NewTable(p); err == nil || !strings.HasPrefix(err.Error(), field+` "3,00"`) {
			t.Errorf("NewTable with a malformed %s: %v", field, err)
		}
	}
}

// TestComplete: a model backs a Token Budget in currency only when both its
// input and its output have a price.
func TestComplete(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  func(*v1alpha1.ModelPrice)
		want bool
	}{
		{"both", func(m *v1alpha1.ModelPrice) { m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("0"), dec("1") }, true},
		{"input only", func(m *v1alpha1.ModelPrice) { m.InputPerMillionTokens = dec("1") }, false},
		{"output only", func(m *v1alpha1.ModelPrice) { m.OutputPerMillionTokens = dec("1") }, false},
		{"neither", func(m *v1alpha1.ModelPrice) { m.CachedInputPerMillionTokens = dec("1") }, false},
	} {
		if got := model(t, only(tt.set)).Complete(); got != tt.want {
			t.Errorf("Complete() with %s = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestEstimate: the strategy cost compares E input plus C output tokens at
// the input and output prices of each candidate, cache prices aside, from
// longPrompt once E itself passes aboveTokens.
func TestEstimate(t *testing.T) {
	m := model(t, sonnet())
	for _, tt := range []struct {
		e, c int64
		want string
	}{
		{2_000, 4_096, "0.06744"},      // 0.006 + 0.06144
		{200_000, 4_096, "0.66144"},    // 0.6 + 0.06144
		{200_001, 4_096, "1.292166"},   // 1.200006 + 0.09216
		{190_000, 4_096, "0.63144"},    // 0.57 + 0.06144: no margin here
		{0, 4_096, "0.06144"},          // only output
		{1_000_000, 0, "6"},            // only input
		{1_000_000, 1_000_000, "28.5"}, // 6 + 22.5
	} {
		if got := m.Estimate(tt.e, tt.c).String(); got != tt.want {
			t.Errorf("Estimate(%d, %d) = %s, want %s", tt.e, tt.c, got, tt.want)
		}
	}
}
