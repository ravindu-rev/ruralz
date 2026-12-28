// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import (
	"math"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestReserve: the hand-computed R of one candidate takes the highest of
// its input and cache-write prices for E, its output price for C, and, once
// E raised by 10% passes aboveTokens, the dearer of the cost by longPrompt
// and the cost by the standard prices of at most aboveTokens input tokens.
func TestReserve(t *testing.T) {
	// long returns prices of 4.00 and 10.00, and of input and output for a
	// prompt above 1,100 tokens.
	long := func(input, output v1alpha1.Decimal) *v1alpha1.Pricing {
		return only(func(m *v1alpha1.ModelPrice) {
			m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("4.00"), dec("10.00")
			m.LongPrompt = &v1alpha1.LongPromptPrice{AboveTokens: 1_100, InputPerMillionTokens: input, OutputPerMillionTokens: output}
		})
	}
	flat := func(input, write, extended v1alpha1.Decimal) *v1alpha1.Pricing {
		return only(func(m *v1alpha1.ModelPrice) {
			m.InputPerMillionTokens, m.OutputPerMillionTokens = dec(input), dec("15.00")
			if write != "" {
				m.CacheWriteInputPerMillionTokens = dec(write)
			}
			if extended != "" {
				m.ExtendedCacheWriteInputPerMillionTokens = dec(extended)
			}
		})
	}
	for _, tt := range []struct {
		name    string
		pricing *v1alpha1.Pricing
		e, c    int64
		want    string
		micros  Micros
	}{
		{"the extended write price is the highest", flat("3.00", "3.75", "6.00"), 2_000, 4_096, "0.07344", 73_440},                                // 0.012 + 0.06144
		{"the default write price is the highest", flat("3.00", "3.75", "2.00"), 2_000, 4_096, "0.06894", 68_940},                                 // 0.0075 + 0.06144
		{"the default write price stands in for the extended one", flat("3.00", "3.75", ""), 2_000, 4_096, "0.06894", 68_940},                     // 0.0075 + 0.06144
		{"the input price is the highest", flat("3.00", "1.00", "2.00"), 2_000, 4_096, "0.06744", 67_440},                                         // 0.006 + 0.06144
		{"without write prices the input price counts", flat("3.00", "", ""), 2_000, 4_096, "0.06744", 67_440},                                    // 0.006 + 0.06144
		{"a cache-read price never counts", sonnet(), 0, 1, "0.000015", 15},                                                                       // output only
		{"the last E whose raised count stays at or below aboveTokens", sonnet(), 181_818, 1_000, "1.105908", 1_105_908},                          // 199,999.8: 6.00 and 15.00
		{"the first E whose raised count passes aboveTokens", sonnet(), 181_819, 1_000, "1.113414", 1_113_414},                                    // 200,000.9: 6.00 and 22.50
		{"below the margin a cheaper longPrompt changes nothing", long("1.00", "2.00"), 1_000, 100, "0.005", 5_000},                               // 1,100.0: 0.004 + 0.001
		{"inside the margin a cheaper longPrompt leaves the standard prices", long("1.00", "2.00"), 1_001, 100, "0.005004", 5_004},                // 1,101.1: 0.004004 + 0.001, not 0.001201
		{"at aboveTokens a cheaper longPrompt leaves the standard prices", long("1.00", "2.00"), 1_100, 100, "0.0054", 5_400},                     // 0.0044 + 0.001, not 0.0013
		{"above aboveTokens the standard prices bill no more than that input", long("1.00", "2.00"), 1_200, 100, "0.0054", 5_400},                 // 0.0044 + 0.001, not 0.0014
		{"a longer prompt costs more by the cheaper longPrompt", long("1.00", "2.00"), 5_300, 100, "0.0055", 5_500},                               // 0.0053 + 0.0002, not 0.0054
		{"inside the margin the sums decide, here the standard one", long("5.00", "2.00"), 1_050, 1_000, "0.0142", 14_200},                        // 0.0042 + 0.01, not 0.00525 + 0.002
		{"inside the margin the sums decide, here that of longPrompt", long("5.00", "2.00"), 1_050, 100, "0.00545", 5_450},                        // 0.00525 + 0.0002, not 0.0042 + 0.001
		{"an amount is rounded up to a millionth", flat("0.10", "", ""), 1, 0, "0.0000001", 1},                                                    // a tenth of a millionth
		{"the parts of an amount are rounded up together", flat("0.40", "", ""), 1, 1, "0.0000154", 16},                                           // 0.4 + 15 millionths
		{"the largest E and C", flat("3.00", "", ""), 9_007_199_254_740_991, 9_007_199_254_740_991, "162129586585.337838", 9_007_199_254_740_991}, // more than a budget holds
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := model(t, tt.pricing).Reserve(tt.e, tt.c)
			if got.String() != tt.want || got.Micros() != tt.micros {
				t.Errorf("Reserve(%d, %d) = %s, %d millionths; want %s, %d", tt.e, tt.c, got, got.Micros(), tt.want, tt.micros)
			}
		})
	}
}

// TestReserveMargin: E raised by 10% passes aboveTokens only when it is
// above it, exactly, for every threshold up to the largest.
func TestReserveMargin(t *testing.T) {
	for _, tt := range []struct {
		above, e int64
		long     bool
	}{
		{11, 10, false}, // 11.0
		{11, 11, true},  // 12.1
		{10, 9, false},  // 9.9
		{10, 10, true},  // 11.0
		{1, 0, false},
		{1, 1, true},
		{100_000, 90_909, false}, // 99,999.9
		{100_000, 90_910, true},  // 100,001.0
		{9_007_199_254_740_991, 8_188_362_958_855_446, false}, // 9,007,199,254,740,990.6
		{9_007_199_254_740_991, 8_188_362_958_855_447, true},  // 9,007,199,254,740,991.7
		{9_007_199_254_740_991, math.MaxInt64, true},
	} {
		m := model(t, only(func(m *v1alpha1.ModelPrice) {
			m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("0"), dec("1")
			m.LongPrompt = &v1alpha1.LongPromptPrice{AboveTokens: tt.above, InputPerMillionTokens: "0", OutputPerMillionTokens: "2"}
		}))
		want := "0.000001"
		if tt.long {
			want = "0.000002"
		}
		if got := m.Reserve(tt.e, 1).String(); got != want {
			t.Errorf("above %d tokens, Reserve(%d, 1) = %s, want %s", tt.above, tt.e, got, want)
		}
	}
}

// TestDearest: a budget in currency reserves what the dearest candidate
// would cost, which depends on how much of the request is input, and never
// less than any of them.
func TestDearest(t *testing.T) {
	input := model(t, only(func(m *v1alpha1.ModelPrice) {
		m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("10"), dec("1")
	}))
	output := model(t, only(func(m *v1alpha1.ModelPrice) {
		m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("1"), dec("30")
	}))
	free := model(t, only(func(m *v1alpha1.ModelPrice) {
		m.InputPerMillionTokens, m.OutputPerMillionTokens = dec("0"), dec("0")
	}))
	for _, tt := range []struct {
		name       string
		candidates []*Model
		e, c       int64
		want       string
	}{
		{"a long prompt is dearest where input is", []*Model{input, output}, 100_000, 100, "1.0001"},
		{"a long answer is dearest where output is", []*Model{input, output}, 100, 4_096, "0.12298"},
		{"in either order", []*Model{output, input}, 100_000, 100, "1.0001"},
		{"a free candidate changes nothing", []*Model{free, output, free}, 100, 4_096, "0.12298"},
		{"only free candidates", []*Model{free}, 100, 4_096, "0"},
		{"no candidate", nil, 100, 4_096, "0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Dearest(tt.candidates, tt.e, tt.c).String(); got != tt.want {
				t.Errorf("Dearest(%d, %d) = %s, want %s", tt.e, tt.c, got, tt.want)
			}
		})
	}
}

// TestReserveCoversCost: whatever a provider reads from its Prompt Cache or
// writes to it, an attempt that uses no more input than E and no more
// output than C costs no more than its R, on either side of aboveTokens and
// whichever of the standard and the longPrompt prices are the dearer.
func TestReserveCoversCost(t *testing.T) {
	cheaper := sonnet()
	cheaper.Models[0].LongPrompt = &v1alpha1.LongPromptPrice{AboveTokens: 200_000, InputPerMillionTokens: "0.50", OutputPerMillionTokens: "0.50"}
	for name, m := range map[string]*Model{"a dearer longPrompt": model(t, sonnet()), "a cheaper longPrompt": model(t, cheaper)} {
		t.Run(name, func(t *testing.T) {
			for _, e := range []int64{0, 1, 3, 1_000, 181_818, 181_819, 199_999, 200_000, 200_001, 1_000_000} {
				const c = 4_096
				reserved := m.Reserve(e, c)
				for _, u := range []ai.Usage{
					{Input: e, Output: c},
					{CacheRead: e, Output: c},
					{CacheWrite: e, Output: c},
					{ExtendedCacheWrite: e, Output: c},
					{Input: e - e/3*3, CacheRead: e / 3, CacheWrite: e / 3, ExtendedCacheWrite: e / 3, Output: c},
					{Input: e / 2, Output: c / 2},
					{ExtendedCacheWrite: min(e, 200_000), Output: c},
				} {
					if cost, _ := m.Cost(u, false); cost.Cmp(reserved) > 0 {
						t.Errorf("an attempt that used %+v costs %s, above its R of %s", u, cost, reserved)
					}
				}
			}
		})
	}
}

// TestCharge: a budget in currency is charged for an attempt by how it
// ended, as one in tokens is.
func TestCharge(t *testing.T) {
	const reserved = "0.07344"
	for _, tt := range []struct {
		name string
		o    ai.Outcome
		used string
		want string
	}{
		{"an attempt that reported its usage costs that usage", ai.OutcomeReported, "0.0105", "0.0105"},
		{"a reported usage may pass what was reserved", ai.OutcomeReported, "0.08", "0.08"},
		{"an attempt that lost its usage costs what was reserved", ai.OutcomeUsageLost, "0", reserved},
		{"a smaller partial usage changes nothing", ai.OutcomeUsageLost, "0.07343999", reserved},
		{"a larger partial usage takes the place of what was reserved", ai.OutcomeUsageLost, "0.07344001", "0.07344001"},
		{"an attempt that got an error status or was never sent costs nothing", ai.OutcomeUnserved, "0.0105", "0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := Charge(tt.o, cost(t, reserved), cost(t, tt.used)).String(); got != tt.want {
				t.Errorf("Charge(%s, %s) = %s, want %s", reserved, tt.used, got, tt.want)
			}
		})
	}
}
