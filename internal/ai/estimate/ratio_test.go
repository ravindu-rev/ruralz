// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestRatioOf: a model's own entry wins over the provider's ratio, and a
// ratio nobody set is 1.0.
func TestRatioOf(t *testing.T) {
	provider := v1alpha1.Decimal("1.3")
	both := &v1alpha1.TokenEstimate{
		Ratio:  &provider,
		Models: []v1alpha1.ModelTokenEstimate{{Model: "claude-sonnet-4-5", Ratio: "1.15"}, {Model: "small", Ratio: "0.9"}},
	}
	for _, tt := range []struct {
		name  string
		in    *v1alpha1.TokenEstimate
		model string
		want  Ratio
	}{
		{"a model's own entry", both, "claude-sonnet-4-5", 1_150_000_000},
		{"even when it is the lower one", both, "small", 900_000_000},
		{"the provider's ratio for any other model", both, "claude-opus-4-1", 1_300_000_000},
		{"1.0 without a ratio for the model or the provider", &v1alpha1.TokenEstimate{Models: both.Models}, "claude-opus-4-1", One},
		{"1.0 without a tokenEstimate", nil, "claude-opus-4-1", One},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := RatioOf(tt.in, tt.model); got != tt.want || err != nil {
				t.Errorf("RatioOf(%q) = %d, %v; want %d", tt.model, got, err, tt.want)
			}
		})
	}
}

// TestRatioText: a ratio is read exactly up to nine decimals and rounded up
// beyond them, so none becomes zero, and what is no decimal above zero is
// refused.
func TestRatioText(t *testing.T) {
	for _, tt := range []struct {
		in   v1alpha1.Decimal
		want Ratio
	}{
		{"1", One},
		{"1.0", One},
		{"1.15", 1_150_000_000},
		{"0.000000001", 1},
		{"0.0000000001", 1},
		{"1.0000000000000", One},
		{"1.0000000001", One + 1},
		{"007", 7 * One},
		{"9223372036.854775807", math.MaxInt64},
		{"9223372036.8547758071", math.MaxInt64},
		{"99999999999999999999", math.MaxInt64},
	} {
		if got, err := parseRatio("ratio", tt.in); got != tt.want || err != nil {
			t.Errorf("ratio %s = %d, %v; want %d", tt.in, got, err, tt.want)
		}
	}
	for _, in := range []v1alpha1.Decimal{"", "0", "0.000", "-1", "1e3", ".5", "1.", "1,5", "one"} {
		for _, estimate := range []*v1alpha1.TokenEstimate{
			{Ratio: &in},
			{Models: []v1alpha1.ModelTokenEstimate{{Model: "m", Ratio: in}}},
		} {
			if got, err := RatioOf(estimate, "m"); !errors.Is(err, errRatio) {
				t.Errorf("ratio %q = %d, %v; want %v", in, got, err, errRatio)
			}
		}
	}
}

// TestRatioTokens: thirds of a token scale exactly and round up once, and a
// count beyond what a budget holds is the largest one it does.
func TestRatioTokens(t *testing.T) {
	for _, tt := range []struct {
		ratio Ratio
		units int64
		want  int64
	}{
		{0, 300, 100}, // a ratio that nobody set
		{One, 0, 0},
		{One, 1, 1},
		{One, 3, 1},
		{One, 4, 2},
		{1_150_000_000, 300, 115}, // 100 tokens
		{1_150_000_000, 303, 117}, // 116.15
		{500_000_000, 9, 2},       // 1.5
		{1, 1, 1},
		{1, 3_000_000_000, 1},
		{1, 3_000_000_001, 2},
		{One, 3 * jsonval.MaxSafeInteger, jsonval.MaxSafeInteger},
		{One, 3*jsonval.MaxSafeInteger + 1, jsonval.MaxSafeInteger},
		{math.MaxInt64, math.MaxInt64, jsonval.MaxSafeInteger},
	} {
		if got := tt.ratio.tokens(tt.units); got != tt.want {
			t.Errorf("%d billionths of %d thirds = %d tokens, want %d", tt.ratio, tt.units, got, tt.want)
		}
	}
}

// FuzzRatioTokens: scaling agrees with arithmetic on numbers of any size.
func FuzzRatioTokens(f *testing.F) {
	f.Add(int64(One), int64(3))
	f.Add(int64(1_150_000_000), int64(1<<40))
	f.Fuzz(func(t *testing.T, ratio, units int64) {
		if ratio <= 0 || units < 0 {
			t.Skip()
		}
		want := new(big.Int).Mul(big.NewInt(units), big.NewInt(ratio))
		want.Add(want, big.NewInt(3_000_000_000-1)).Div(want, big.NewInt(3_000_000_000))
		if most := big.NewInt(jsonval.MaxSafeInteger); want.Cmp(most) > 0 {
			want = most
		}
		if got := Ratio(ratio).tokens(units); got != want.Int64() {
			t.Errorf("%d billionths of %d thirds = %d tokens, want %d", ratio, units, got, want)
		}
	})
}
