// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// MaxSafeInteger is 2^53−1, the largest integer every IEEE 754 double
// represents exactly. RFC 8785 serializes numbers as doubles, so the
// canonical form rounds integer literals beyond ±MaxSafeInteger, and
// authored configuration refuses them (CheckNumber).
const MaxSafeInteger = 1<<53 - 1

// ValidNumber reports whether s is an RFC 8259 number literal.
func ValidNumber[T ~string | ~[]byte](s T) bool {
	if len(s) == 0 {
		return false
	}
	// scanNumber reads a prefix; the literal must be all of s.
	end, bad := scanNumber(s, 0)
	return bad < 0 && end == len(s)
}

// AppendFloat appends f in the ECMAScript Number.prototype.toString form
// that RFC 8785 section 3.2.2.3 mandates: shortest round-trip digits, "0"
// for ±0, plain decimal notation when 1e-6 <= |f| < 1e21, otherwise
// exponent notation with an explicit exponent sign ("1e+21", "1e-7"). NaN
// and infinities are ErrNumberRange.
func AppendFloat(dst []byte, f float64) ([]byte, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return dst, ErrNumberRange
	}
	if f == 0 {
		return append(dst, '0'), nil
	}
	if f < 0 {
		dst = append(dst, '-')
		f = -f
	}
	// Shortest round-trip digits in scientific form: d[.ddd]e±XX.
	var buf [32]byte
	sci := strconv.AppendFloat(buf[:0], f, 'e', -1, 64)
	var digits [24]byte
	k, e := 0, 0
	for ; sci[e] != 'e'; e++ {
		if sci[e] != '.' {
			digits[k] = sci[e]
			k++
		}
	}
	exp := 0
	for _, c := range sci[e+2:] {
		exp = exp*10 + int(c-'0')
	}
	if sci[e+1] == '-' {
		exp = -exp
	}
	// The value is 0.d1..dk × 10^n.
	n := exp + 1
	d := digits[:k]
	switch {
	case k <= n && n <= 21:
		dst = append(dst, d...)
		for range n - k {
			dst = append(dst, '0')
		}
	case 0 < n && n <= 21:
		dst = append(dst, d[:n]...)
		dst = append(dst, '.')
		dst = append(dst, d[n:]...)
	case -6 < n && n <= 0:
		dst = append(dst, '0', '.')
		for range -n {
			dst = append(dst, '0')
		}
		dst = append(dst, d...)
	default:
		dst = append(dst, d[0])
		if k > 1 {
			dst = append(dst, '.')
			dst = append(dst, d[1:]...)
		}
		dst = append(dst, 'e')
		if n-1 < 0 {
			dst = append(dst, '-')
			dst = strconv.AppendInt(dst, int64(1-n), 10)
		} else {
			dst = append(dst, '+')
			dst = strconv.AppendInt(dst, int64(n-1), 10)
		}
	}
	return dst, nil
}

// AppendCanonicalNumber appends the RFC 8785 form of the number literal lit:
// the literal read as an IEEE 754 double and written by AppendFloat, as
// encoding/json/jsontext canonicalizes, so "1.0" is "1", "1e21" is "1e+21"
// and the integer literal "9007199254740993" is "9007199254740992". Integer
// literals within ±MaxSafeInteger take an exact decimal path ("-0" is "0").
// The form is total over finite literals and idempotent: its output is a
// literal whose canonical form is itself. A literal outside the grammar is
// ErrInvalidNumber and one that overflows a double ErrNumberRange. Authored
// configuration must refuse the integer literals a double rounds before
// canonicalizing; CheckNumber applies that rule.
func AppendCanonicalNumber(dst []byte, lit json.Number) ([]byte, error) {
	s := string(lit)
	if !ValidNumber(s) {
		return dst, ErrInvalidNumber
	}
	if u, ok := safeInteger(s); ok {
		if u != 0 && s[0] == '-' {
			dst = append(dst, '-')
		}
		return strconv.AppendUint(dst, u, 10), nil
	}
	f, ok := finiteDouble(s)
	if !ok {
		return dst, ErrNumberRange
	}
	return AppendFloat(dst, f)
}

// CheckNumber applies the canonical number rule to the literal lit: the
// check stage G makes on authored numbers before canonicalization
// (RZ-CFG-005). It returns nil when the canonical form keeps the literal's
// value as a double does, ErrInvalidNumber outside the RFC 8259 grammar,
// and ErrNumberRange for an integer literal (no '.', 'e' or 'E') outside
// ±MaxSafeInteger, which AppendCanonicalNumber would round, or for a
// literal that overflows a double.
func CheckNumber(lit json.Number) error {
	s := string(lit)
	if !ValidNumber(s) {
		return ErrInvalidNumber
	}
	if !strings.ContainsAny(s, ".eE") {
		if _, ok := safeInteger(s); !ok {
			return ErrNumberRange
		}
		return nil
	}
	if _, ok := finiteDouble(s); !ok {
		return ErrNumberRange
	}
	return nil
}

// decimal is a number literal taken apart. It stands for value × 10^exp, value
// being the integer of its significant digits, which neither start nor end with
// a 0.
type decimal struct {
	neg bool
	// value has the sign of the literal, and is the nearest bound of an int64
	// where that has no room for it.
	value int64
	// head is the integer of the first headDigits digits, and n is the number of
	// all of them, 0 for a literal that is zero.
	head uint64
	n    int
	exp  int64
}

// headDigits is how many digits an uint64 has room for, whatever they are.
const headDigits = 19

// add puts the digit c behind those of d.
func (d *decimal) add(c byte) {
	if d.n < headDigits {
		d.head = d.head*10 + uint64(c-'0')
	}
	d.n++
	d.value = shiftDigit(d.value, c, d.neg)
}

// shiftDigit returns v × 10 and the digit c, or the bound of an int64 that
// this would pass. v is not above 0 with neg, and not below it without.
func shiftDigit(v int64, c byte, neg bool) int64 {
	digit := int64(c - '0')
	switch {
	case neg && v < (math.MinInt64+digit)/10:
		return math.MinInt64
	case neg:
		return v*10 - digit
	case v > (math.MaxInt64-digit)/10:
		return math.MaxInt64
	default:
		return v*10 + digit
	}
}

// readDecimal takes a valid number literal of any length apart, without a copy
// of it.
func readDecimal[T ~string | ~[]byte](lit T) decimal {
	d := decimal{neg: lit[0] == '-'}
	i := 0
	if d.neg {
		i = 1
	}
	// zeros are those behind the last digit that counts so far.
	zeros, fraction := 0, 0
	point := false
	for ; i < len(lit) && lit[i] != 'e' && lit[i] != 'E'; i++ {
		c := lit[i]
		if c == '.' {
			point = true
			continue
		}
		if point {
			fraction++
		}
		if c == '0' {
			if d.n > 0 {
				zeros++
			}
			continue
		}
		for ; zeros > 0; zeros-- {
			d.add('0')
		}
		d.add(c)
	}
	exp, neg := int64(0), false
	for i++; i < len(lit); i++ {
		switch c := lit[i]; c {
		case '+':
		case '-':
			neg = true
		default:
			// Past the bound the number is 0, or too large for every type.
			exp = min(exp*10+int64(c-'0'), math.MaxInt32)
		}
	}
	if neg {
		exp = -exp
	}
	d.exp = exp - int64(fraction) + int64(zeros)
	return d
}

// Integer returns the integer that the number literal lit stands for,
// whatever its spelling: 1000, 1000.0 and 1e3 are one integer. One outside
// the range of an int64 is returned as its nearest bound. ok is false when
// lit is no RFC 8259 number or has a fraction.
func Integer[T ~string | ~[]byte](lit T) (v int64, ok bool) {
	if len(lit) == 0 {
		return 0, false
	}
	if end, bad := scanNumber(lit, 0); bad >= 0 || end != len(lit) {
		return 0, false
	}
	d := readDecimal(lit)
	if d.n == 0 {
		return 0, true
	}
	if d.exp < 0 {
		return 0, false
	}
	v = d.value
	for ; d.exp > 0 && v != math.MaxInt64 && v != math.MinInt64; d.exp-- {
		v = shiftDigit(v, '0', d.neg)
	}
	return v, true
}

// Double returns the double nearest to the number that the literal lit stands
// for, as strconv.ParseFloat does. ok is false when lit is no RFC 8259 number or
// out of the range of a double. It takes less than 2 KiB, however long the literal
// is, where ParseFloat keeps a copy of one that is out of range in its error.
func Double[T ~string | ~[]byte](lit T) (v float64, ok bool) {
	if len(lit) == 0 {
		return 0, false
	}
	if end, bad := scanNumber(lit, 0); bad >= 0 || end != len(lit) {
		return 0, false
	}
	d := readDecimal(lit)
	exp := d.exp + int64(max(d.n-headDigits, 0))
	v, ok = shortDouble(d.neg, d.head, exp)
	if d.n <= headDigits {
		return v, ok
	}
	// What follows the head adds less than one to its last digit, so where that
	// one makes no other double, neither does what follows.
	if next, fits := shortDouble(d.neg, d.head+1, exp); next == v && fits == ok {
		return v, ok
	}
	return longDouble(lit, d)
}

// farExponent is past the exponents that a double has with an integer of any
// uint64 before it.
const farExponent = 1000

// shortDouble returns the double nearest to m × 10^exp.
func shortDouble(neg bool, m uint64, exp int64) (float64, bool) {
	// A sign, at most 20 digits and an exponent of at most 6 bytes: a string of
	// that size needs no memory of its own.
	var buf [32]byte
	out := buf[:0]
	if neg {
		out = append(out, '-')
	}
	out = append(strconv.AppendUint(out, m, 10), 'e')
	exp = min(max(exp, -farExponent), farExponent)
	return finiteDouble(string(strconv.AppendInt(out, exp, 10)))
}

// decidingDigits is more than the digits of any number halfway between two
// doubles: which of the two is the nearest one is known from as many digits, and
// from whether another follows that is not 0.
const decidingDigits = 800

// longDouble is Double for a literal whose first digits leave two doubles.
func longDouble[T ~string | ~[]byte](lit T, d decimal) (float64, bool) {
	var buf [decidingDigits + 32]byte
	out := buf[:0]
	if d.neg {
		out = append(out, '-')
	}
	// ParseFloat reads an exponent behind more than 800 digits without a point
	// as that of the first 800, so all of them follow one.
	out = append(out, "0."...)
	keep := min(d.n, decidingDigits)
	for i, n := 0, 0; n < keep; i++ {
		// Neither the sign, the point nor a leading 0 is one of the digits.
		if c := lit[i]; c > '0' || c == '0' && n > 0 {
			out = append(out, c)
			n++
		}
	}
	if d.n > keep {
		// The last digit of all is not 0.
		out = append(out, '1')
	}
	return finiteDouble(string(strconv.AppendInt(append(out, 'e'), d.exp+int64(d.n), 10)))
}

// safeInteger returns the magnitude of a valid number literal that is an
// integer literal within ±MaxSafeInteger.
func safeInteger(s string) (uint64, bool) {
	digits := strings.TrimPrefix(s, "-")
	if len(digits) > len("9007199254740991") || strings.ContainsAny(digits, ".eE") {
		return 0, false
	}
	u, err := strconv.ParseUint(digits, 10, 64)
	return u, err == nil && u <= MaxSafeInteger
}

// finiteDouble reads a valid number literal as a double; ok is false when it
// overflows. Underflow reads as zero.
func finiteDouble(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && (math.IsInf(f, 0) || math.IsNaN(f)) {
		return 0, false
	}
	return f, true
}
