// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"strconv"
	"strings"
	"time"
)

// MaxLifetime is the longest lifetime read: a longer one counts as 2^31 seconds (RFC 9111
// section 1.2.2).
const MaxLifetime = (1 << 31) * time.Second

// Lifetime is the value of a max-age in Surrogate-Control or Edge-Control. It is a number of
// seconds, as in Cache-Control, or of what the unit behind it says: s, m, h or d, for
// seconds, minutes, hours and days. A second number behind a plus, as in 60+30, says how
// much longer a cache may give the response after that time, while it asks for a new one.
type Lifetime struct {
	// Fresh is the first number, and Stale the second one, 0 without one.
	Fresh, Stale time.Duration
	// sum is set for a value with two numbers, and unit for one with a unit.
	sum, unit bool
}

// ParseLifetime reads such a value. ok is false for any other, such as one with a sign, a
// space or another unit.
func ParseLifetime(v string) (l Lifetime, ok bool) {
	first, second, sum := strings.Cut(v, "+")
	fresh, unit, ok := parseTime(first)
	if !ok {
		return Lifetime{}, false
	}
	l = Lifetime{Fresh: fresh, sum: sum, unit: unit}
	if sum {
		l.Stale, unit, ok = parseTime(second)
		if !ok {
			return Lifetime{}, false
		}
		l.unit = l.unit || unit
	}
	return l, true
}

// parseTime reads digits and at most one unit behind them.
func parseTime(v string) (d time.Duration, unit, ok bool) {
	number, per := strings.TrimRight(v, "smhd"), time.Second
	switch v[len(number):] {
	case "":
	case "s":
		unit = true
	case "m":
		per, unit = time.Minute, true
	case "h":
		per, unit = time.Hour, true
	case "d":
		per, unit = 24*time.Hour, true
	default:
		return 0, false, false
	}
	if number == "" {
		return 0, false, false
	}
	// n stops one past the most that fits, so that no number overflows.
	n, most := time.Duration(0), MaxLifetime/per+1
	for i := range len(number) {
		c := number[i]
		if c < '0' || c > '9' {
			return 0, false, false
		}
		n = min(n*10+time.Duration(c-'0'), most)
	}
	return min(n*per, MaxLifetime), unit, true
}

// Less returns what is left of l for a response that is older by age. The second number
// counts from the end of the first, and neither gets below 0.
func (l Lifetime) Less(age time.Duration) Lifetime {
	age = max(age, 0)
	past := max(age-l.Fresh, 0)
	l.Fresh, l.Stale = max(l.Fresh-age, 0), max(l.Stale-past, 0)
	return l
}

// String returns l as such a value, in whole seconds, rounded down. Where l was read from a
// value with a unit, the unit s is behind each number.
func (l Lifetime) String() string {
	unit := ""
	if l.unit {
		unit = "s"
	}
	v := strconv.FormatInt(int64(l.Fresh/time.Second), 10) + unit
	if l.sum {
		v += "+" + strconv.FormatInt(int64(l.Stale/time.Second), 10) + unit
	}
	return v
}
