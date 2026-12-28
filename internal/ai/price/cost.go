// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package price

import (
	"math/big"
	"strings"
)

// Cost is an exact amount of money: a whole number of units of a power of
// ten, with as many decimals as the prices behind it need, so no sum of
// costs ever rounds. The zero Cost is no money. A Cost never changes, and
// its methods return new ones. It does not know its currency: nothing
// converts one currency into another
// (docs/architecture/06-ai-llm-gateway.md "Cost tracking and attribution"),
// so whoever adds costs adds only those of one currency.
type Cost struct {
	// units counts units of 10^-decimals of the currency's unit. It is nil
	// for no money, and copies of the Cost share it, so nothing writes to it.
	units    *big.Int
	decimals int
}

// ParseCost reads a decimal number of zero or more, such as "0.0375": the
// text that Cost.String gave a usage record or a stored completion.
func ParseCost(s string) (Cost, error) {
	whole, fraction, dotted := strings.Cut(s, ".")
	if !digits(whole) || (dotted && !digits(fraction)) {
		return Cost{}, errForm
	}
	units, ok := new(big.Int).SetString(whole+fraction, 10)
	if !ok {
		return Cost{}, errForm
	}
	if units.Sign() == 0 {
		return Cost{}, nil
	}
	return Cost{units: units, decimals: len(fraction)}, nil
}

// scaled returns n × 10^by as a number of its own.
func scaled(n *big.Int, by int) *big.Int {
	p := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(by)), nil)
	return p.Mul(p, n)
}

// align returns the units of c and d at the decimals of the finer one.
// Neither is zero.
func align(c, d Cost) (a, b *big.Int, decimals int) {
	switch {
	case c.decimals < d.decimals:
		return scaled(c.units, d.decimals-c.decimals), d.units, d.decimals
	case c.decimals > d.decimals:
		return c.units, scaled(d.units, c.decimals-d.decimals), c.decimals
	default:
		return c.units, d.units, c.decimals
	}
}

// IsZero reports whether c is no money at all.
func (c Cost) IsZero() bool { return c.units == nil }

// Add returns what c and d cost together.
func (c Cost) Add(d Cost) Cost {
	switch {
	case c.IsZero():
		return d
	case d.IsZero():
		return c
	}
	a, b, decimals := align(c, d)
	return Cost{units: new(big.Int).Add(a, b), decimals: decimals}
}

// Cmp returns -1 when c is less than d, 1 when it is more, and 0 when both
// are the same amount, whatever decimals each has.
func (c Cost) Cmp(d Cost) int {
	switch {
	case c.IsZero() && d.IsZero():
		return 0
	case c.IsZero():
		return -1
	case d.IsZero():
		return 1
	}
	a, b, _ := align(c, d)
	return a.Cmp(b)
}

// times returns n times c, of n of zero or more.
func (c Cost) times(n int64) Cost {
	if n == 0 || c.IsZero() {
		return Cost{}
	}
	return Cost{units: new(big.Int).Mul(c.units, big.NewInt(n)), decimals: c.decimals}
}

// String returns the exact amount as decimal text without an exponent or
// closing zeros: the form of a usage record.
func (c Cost) String() string {
	if c.IsZero() {
		return "0"
	}
	text := c.units.String()
	if missing := c.decimals + 1 - len(text); missing > 0 {
		text = strings.Repeat("0", missing) + text
	}
	whole, fraction := text[:len(text)-c.decimals], strings.TrimRight(text[len(text)-c.decimals:], "0")
	if fraction == "" {
		return whole
	}
	return whole + "." + fraction
}

// Cost returns n millionths as the exact amount they are: what a stored
// completion cost, as a State Store holds it. An n below one is no money.
func (n Micros) Cost() Cost {
	if n <= 0 {
		return Cost{}
	}
	return Cost{units: big.NewInt(int64(n)), decimals: decimals}
}

// Micros returns c in millionths, rounded up, as a Token Budget in currency
// counts it (docs/architecture/06-ai-llm-gateway.md "Shared and currency
// budgets"), or MaxAmount, the most a budget counts, when c is more.
func (c Cost) Micros() Micros {
	if c.IsZero() {
		return 0
	}
	n := c.units
	if c.decimals <= decimals {
		n = scaled(n, decimals-c.decimals)
	} else {
		var rest *big.Int
		n, rest = new(big.Int).QuoRem(n, scaled(big.NewInt(1), c.decimals-decimals), new(big.Int))
		if rest.Sign() > 0 {
			n.Add(n, big.NewInt(1))
		}
	}
	if !n.IsInt64() || Micros(n.Int64()) > MaxAmount {
		return MaxAmount
	}
	return Micros(n.Int64())
}

// RestUnits is how many units of the rest that Fixed returns make one
// millionth.
const RestUnits = 1_000_000_000_000

// fixedDecimals is how many decimals of a currency's unit Fixed keeps:
// those of Micros and those of RestUnits.
const fixedDecimals = decimals + 12

// Fixed returns c as whole millionths of its currency's unit and a rest
// below RestUnits, in units of 10^-18: two integers, by which a counter adds
// costs up without rounding any (docs/architecture/10-observability.md "AI
// metrics"). A cost of more than 18 decimals, which only a price of more
// than 12 decimals gives, rounds to the nearest, and one of MaxAmount or
// more is MaxAmount. Fixed allocates nothing for a cost whose digits fit 64
// bits.
func (c Cost) Fixed() (whole Micros, rest int64) {
	switch {
	case c.IsZero():
		return 0, 0
	case c.decimals > fixedDecimals:
		unit := scaled(big.NewInt(1), c.decimals-fixedDecimals)
		n := new(big.Int).Add(c.units, new(big.Int).Rsh(unit, 1))
		return fixed(n.Quo(n, unit), fixedDecimals)
	default:
		return fixed(c.units, c.decimals)
	}
}

// fixed is Fixed for n units of 10^-by, by at most fixedDecimals.
func fixed(n *big.Int, by int) (whole Micros, rest int64) {
	if !n.IsInt64() {
		// Whole millionths of 64 bits, if there are no more than MaxAmount.
		n = scaled(n, fixedDecimals-by)
		micros, left := n.QuoRem(n, big.NewInt(RestUnits), new(big.Int))
		if !micros.IsInt64() || Micros(micros.Int64()) >= MaxAmount {
			return MaxAmount, 0
		}
		return Micros(micros.Int64()), left.Int64()
	}
	v := n.Int64()
	if by <= decimals {
		unit := pow10(decimals - by)
		if v > int64(MaxAmount)/unit {
			return MaxAmount, 0
		}
		return Micros(v * unit), 0
	}
	unit := pow10(by - decimals)
	if v/unit >= int64(MaxAmount) {
		return MaxAmount, 0
	}
	return Micros(v / unit), v % unit * pow10(fixedDecimals-by)
}

// pow10 returns 10^n for an n of at most 18.
func pow10(n int) int64 {
	p := int64(1)
	for range n {
		p *= 10
	}
	return p
}
