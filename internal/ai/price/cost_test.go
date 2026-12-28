// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import (
	"errors"
	"math/big"
	"strings"
	"testing"
)

// cost reads a cost that a test writes as text.
func cost(t testing.TB, s string) Cost {
	t.Helper()
	c, err := ParseCost(s)
	if err != nil {
		t.Fatalf("ParseCost(%q): %v", s, err)
	}
	return c
}

// TestCostText: a cost is written as the exact decimal it is, without an
// exponent or zeros that say nothing, however small, and reads back from
// that text; anything but a decimal number of zero or more is refused.
func TestCostText(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"0", "0"},
		{"0.000", "0"},
		{"3", "3"},
		{"3.00", "3"},
		{"100", "100"},
		{"007.50", "7.5"},
		{"0.0375", "0.0375"},
		{"0.10", "0.1"},
		{"0.000000000001", "0.000000000001"},
		{"0.0000000000000000000000000000012", "0.0000000000000000000000000000012"},
		{"123456789012345678901234567890.123456789", "123456789012345678901234567890.123456789"},
	} {
		c := cost(t, tt.in)
		if got := c.String(); got != tt.want {
			t.Errorf("ParseCost(%q).String() = %q, want %q", tt.in, got, tt.want)
		}
		if again := cost(t, c.String()); again.Cmp(c) != 0 {
			t.Errorf("%q reads back as %q", tt.in, again)
		}
		if c.IsZero() != (tt.want == "0") {
			t.Errorf("ParseCost(%q).IsZero() = %v", tt.in, c.IsZero())
		}
	}
	for _, in := range []string{"", ".", ".5", "5.", "-1", "+1", "1e3", "1,5", " 1", "1 ", "1.2.3", "0x1", "1_000", "NaN", "٣"} {
		if c, err := ParseCost(in); !errors.Is(err, errForm) || !c.IsZero() {
			t.Errorf("ParseCost(%q) = %v, %v; want %v", in, c, err, errForm)
		}
	}
}

// TestCostAdd: costs add up exactly where binary floating point drifts,
// whatever decimals they have, and adding one leaves its operands alone.
func TestCostAdd(t *testing.T) {
	for _, tt := range []struct{ a, b, want string }{
		{"0.1", "0.2", "0.3"},
		{"0", "0.2", "0.2"},
		{"0.1", "0", "0.1"},
		{"0", "0", "0"},
		{"999.999", "0.001", "1000"},
		{"0.0000001", "12", "12.0000001"},
		{"12", "0.0000001", "12.0000001"},
	} {
		a, b := cost(t, tt.a), cost(t, tt.b)
		if got := a.Add(b).String(); got != tt.want {
			t.Errorf("%s + %s = %s, want %s", tt.a, tt.b, got, tt.want)
		}
		if a.Cmp(cost(t, tt.a)) != 0 || b.Cmp(cost(t, tt.b)) != 0 {
			t.Errorf("%s + %s changed an operand: %s, %s", tt.a, tt.b, a, b)
		}
	}
	var sum Cost
	for range 1_000_000 {
		sum = sum.Add(cost(t, "0.0000003"))
	}
	if got := sum.String(); got != "0.3" {
		t.Errorf("a million costs of 0.0000003 add up to %s, want 0.3", got)
	}
}

// TestCostCmp: costs compare by amount, not by how many decimals they have.
func TestCostCmp(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want int
	}{
		{"0", "0.000", 0},
		{"1.50", "1.5", 0},
		{"0", "0.000001", -1},
		{"0.000001", "0", 1},
		{"0.0999999", "0.1", -1},
		{"2", "1.9999999", 1},
	} {
		if got := cost(t, tt.a).Cmp(cost(t, tt.b)); got != tt.want {
			t.Errorf("%s compared with %s is %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

// TestCostMicros: a budget counts a cost in millionths, rounded up so that
// it never counts less than was spent, and at most what a budget can hold.
func TestCostMicros(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want Micros
	}{
		{"0", 0},
		{"0.0000000000000000001", 1},
		{"0.000001", 1},
		{"0.0000010000", 1},
		{"0.0000010001", 2},
		{"0.0375", 37_500},
		{"0.0375001", 37_501},
		{"12", 12_000_000},
		{"9007199254.740990999", MaxAmount},
		{"9007199254.740991", MaxAmount},
		{"9007199254.740992", MaxAmount},
		{"9223372036854.775807", MaxAmount},
		{"99999999999999999999999999999999", MaxAmount},
	} {
		if got := cost(t, tt.in).Micros(); got != tt.want {
			t.Errorf("%s is %d millionths, want %d", tt.in, got, tt.want)
		}
	}
}

// TestMicrosCost: millionths that something keeps are the exact amount
// again, which adds to other costs and counts as the same millionths.
func TestMicrosCost(t *testing.T) {
	for _, tt := range []struct {
		in   Micros
		want string
	}{
		{-1, "0"},
		{0, "0"},
		{1, "0.000001"},
		{37_500, "0.0375"},
		{12_000_000, "12"},
		{MaxAmount, "9007199254.740991"},
	} {
		c := tt.in.Cost()
		if got := c.String(); got != tt.want {
			t.Errorf("%d millionths are %s, want %s", tt.in, got, tt.want)
		}
		if got := c.Micros(); got != max(tt.in, 0) {
			t.Errorf("%d millionths are a cost of %d millionths", tt.in, got)
		}
		if got, want := c.Add(cost(t, "0.0000001")).Cmp(c), 1; got != want {
			t.Errorf("%d millionths and a tenth of one compare as %d with them, want %d", tt.in, got, want)
		}
	}
}

// TestCostFixed: a counter adds a cost up as whole millionths and a rest of
// 10^-18, exactly for every cost that prices of at most 12 decimals give,
// and never as more than a budget can hold.
func TestCostFixed(t *testing.T) {
	for _, tt := range []struct {
		name, in string
		whole    Micros
		rest     int64
	}{
		{"nothing", "0", 0, 0},
		{"whole units", "3", 3_000_000, 0},
		{"six decimals", "0.0375", 37_500, 0},
		{"seven decimals", "0.0071148", 7_114, 800_000_000_000},
		{"the smallest", "0.000000000000000001", 0, 1},
		{"eighteen decimals", "1.234567890123456789", 1_234_567, 890_123_456_789},
		{"more digits than 64 bits", "4096.123456789012345678", 4_096_123_456, 789_012_345_678},
		{"nineteen decimals, down", "0.0000010000000000004", 1, 0},
		{"nineteen decimals, up", "0.0000010000000000005", 1, 1},
		{"up to a whole millionth", "0.0000009999999999999999", 1, 0},
		{"far too many decimals", "0.0000000000000000000000000000012", 0, 0},
		{"just below the most", "9007199254.740990999999999999", MaxAmount - 1, 999_999_999_999},
		{"the most", "9007199254.740991", MaxAmount, 0},
		{"the most of whole units", "9007199254", 9_007_199_254_000_000, 0},
		{"above the most", "9007199254.740991000001", MaxAmount, 0},
		{"above the most, whole units", "9007199255", MaxAmount, 0},
		{"above 64 bits", "99999999999999999999999999999999", MaxAmount, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			whole, rest := cost(t, tt.in).Fixed()
			if whole != tt.whole || rest != tt.rest {
				t.Errorf("%s is %d millionths and %d, want %d and %d", tt.in, whole, rest, tt.whole, tt.rest)
			}
		})
	}
	c := cost(t, "0.0071148")
	if n := testing.AllocsPerRun(100, func() { _, _ = c.Fixed() }); n != 0 {
		t.Errorf("Fixed of %s allocates %v times", c, n)
	}
}

// FuzzCost: sums, comparisons, products, texts and rounding agree with
// exact rational arithmetic for any two decimal numbers.
func FuzzCost(f *testing.F) {
	f.Add("0.1", "0.2", int64(3))
	f.Add("3.00", "0.0000001", int64(1_000_000))
	f.Add("9007199254.740991", "0", int64(0))
	f.Add("0.0000000000000000005", "4096.123456789012345678", int64(7))
	f.Fuzz(func(t *testing.T, a, b string, n int64) {
		c, err := ParseCost(a)
		d, err2 := ParseCost(b)
		if err != nil || err2 != nil || n < 0 || len(a)+len(b) > 1<<10 {
			t.Skip()
		}
		rat := func(s string) *big.Rat {
			r, ok := new(big.Rat).SetString(s)
			if !ok {
				t.Fatalf("no rational number: %q", s)
			}
			return r
		}
		x, y := rat(a), rat(b)
		if got := rat(c.String()); got.Cmp(x) != 0 {
			t.Errorf("%q is written %s", a, c)
		}
		if text := c.String(); strings.Contains(text, ".") && strings.HasSuffix(text, "0") {
			t.Errorf("%q is written %s, with a closing zero", a, text)
		}
		if got := rat(c.Add(d).String()); got.Cmp(new(big.Rat).Add(x, y)) != 0 {
			t.Errorf("%s + %s = %s", a, b, c.Add(d))
		}
		if got := rat(c.times(n).String()); got.Cmp(new(big.Rat).Mul(x, new(big.Rat).SetInt64(n))) != 0 {
			t.Errorf("%s × %d = %s", a, n, c.times(n))
		}
		if got := c.Cmp(d); got != x.Cmp(y) {
			t.Errorf("%s compared with %s is %d", a, b, got)
		}
		micros := new(big.Rat).Mul(x, new(big.Rat).SetInt64(1_000_000))
		got := new(big.Rat).SetInt64(int64(c.Micros()))
		switch most := new(big.Rat).SetInt64(int64(MaxAmount)); {
		case micros.Cmp(most) >= 0:
			if got.Cmp(most) != 0 {
				t.Errorf("%s is %s millionths, want the most", a, got)
			}
		case got.Cmp(micros) < 0 || new(big.Rat).Sub(got, micros).Cmp(big.NewRat(1, 1)) >= 0:
			t.Errorf("%s is %s millionths, not the next whole one", a, got)
		}
		whole, rest := c.Fixed()
		if rest < 0 || rest >= RestUnits || whole > MaxAmount {
			t.Fatalf("%s is %d millionths and a rest of %d", a, whole, rest)
		}
		sum := new(big.Rat).Add(new(big.Rat).SetInt64(int64(whole)), big.NewRat(rest, RestUnits))
		off := new(big.Rat).Sub(sum, micros)
		switch most := new(big.Rat).SetInt64(int64(MaxAmount)); {
		case micros.Cmp(most) >= 0:
			if sum.Cmp(most) != 0 {
				t.Errorf("%s is %s millionths in two integers, want the most", a, sum)
			}
		case off.Sign() != 0 && c.decimals <= fixedDecimals, off.Abs(off).Cmp(big.NewRat(1, 2*RestUnits)) > 0:
			t.Errorf("%s is %s millionths in two integers", a, sum)
		}
	})
}
