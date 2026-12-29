// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"math"
	"math/big"
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/topdown/builtins"
)

// numbers returns the checks of the built-ins that compute with numbers. OPA computes with
// all digits of a number, so these count, and not how many numbers there are alone.
func numbers() map[string]cost {
	out := map[string]cost{
		"sum":     sum,
		"product": product,
		"bits.lsh": func(b *budget, ops []*ast.Term) {
			if arithmetic(b, ops); b.err() == nil {
				// The result is as much longer as it is shifted, three bits or more for a digit.
				b.spend(numberSteps(shift(ops[1].Value) / 3))
			}
		},
		"numbers.range":      ranged,
		"numbers.range_step": ranged,
		"to_number":          readNumber,
	}
	for _, name := range []string{
		"abs", "bits.and", "bits.negate", "bits.or", "bits.rsh", "bits.xor", "ceil", "div", "floor", "format_int", "mul", "plus",
		"rem", "round",
	} {
		out[name] = arithmetic
	}
	for _, name := range []string{"units.parse", "units.parse_bytes"} {
		out[name] = func(b *budget, ops []*ast.Term) {
			readNumber(b, ops)
			b.spend(numberSteps(max(bigDigits, written(text(ops[0])))))
		}
	}
	return out
}

// arithmetic counts a calculation with all operands, whose result has as many digits as
// these have together. OPA computes with machine numbers where all are integers of 32 bits.
func arithmetic(b *budget, ops []*ast.Term) {
	n, large := 0, false
	for _, op := range ops {
		if op, ok := op.Value.(ast.Number); ok {
			i, ok := op.Int64()
			large = large || !ok || i != int64(int32(i)) //nolint:gosec // G115: it is what the comparison finds out.
			n += written(string(op))
		}
	}
	if large {
		n = max(n, bigDigits)
	}
	b.spend(numberSteps(n))
}

// readNumber counts the reading of a number out of a text.
func readNumber(b *budget, ops []*ast.Term) { b.spend(4 * textSteps(len(text(ops[0])))) }

// decimalSteps is what a number takes that is no small integer: OPA adds and multiplies
// these with package math/big.
const decimalSteps = 25

// sum counts the numbers of an array or a set, which OPA goes through once where all are
// small integers and up to three times otherwise.
func sum(b *budget, ops []*ast.Term) {
	steps := 1
	b.each(ops[0].Value, func(t *ast.Term) bool {
		n, ok := t.Value.(ast.Number)
		if ok && !small(n) {
			steps = decimalSteps
		}
		return ok && b.spend(number(n))
	})
	b.spend(times(max(0, length(ops[0].Value)), steps))
}

// product counts as sum does. The product of integers is exact, and so has all their
// digits. With the first number that has a fraction, OPA rounds.
func product(b *budget, ops []*ast.Term) {
	digits, exact := 0, true
	b.each(ops[0].Value, func(t *ast.Term) bool {
		n, ok := t.Value.(ast.Number)
		if exact = exact && ok && !fraction(string(n)); exact {
			digits += written(string(n))
		}
		return ok && b.spend(number(n)+decimalSteps)
	})
	b.spend(numberSteps(digits))
}

// small reports whether n is an integer of so few digits that the sum of all that a request
// may hold is one too.
func small(n ast.Number) bool { return len(n) <= 10 && !strings.ContainsAny(string(n), ".eE") }

// fraction reports whether a JSON number is no integer. It says no where it does not tell
// at a glance.
func fraction(n string) bool {
	_, after, _ := strings.Cut(n, ".")
	return strings.Trim(after, "0") != "" && !strings.ContainsAny(after, "eE")
}

// shift returns by how many bits a shift by v goes, 0 where v is no positive integer.
func shift(v ast.Value) int {
	n, ok := v.(ast.Number)
	if !ok {
		return 0
	}
	x, err := builtins.NumberToInt(n)
	if err != nil || x.Sign() < 0 {
		return 0
	}
	return int(min(x.Uint64(), math.MaxInt))
}

// rangeSteps is what an element of a range of numbers takes.
const rangeSteps = 20

// ranged counts the elements of a range of numbers, all of which OPA makes.
func ranged(b *budget, ops []*ast.Term) {
	var at [3]*big.Int // From, to and the step.
	at[2] = big.NewInt(1)
	digits := 0
	for i, op := range ops {
		n, ok := op.Value.(ast.Number)
		if !ok || !b.spend(number(n)) {
			return
		}
		x, err := builtins.NumberToInt(n)
		if err != nil {
			return
		}
		at[i], digits = x, max(digits, written(string(n)))
	}
	if at[2].Sign() <= 0 {
		return
	}
	n := new(big.Int).Sub(at[1], at[0])
	if n.Quo(n.Abs(n), at[2]); !n.IsInt64() {
		n.SetInt64(math.MaxInt64)
	}
	b.spend(times(1+int(min(n.Int64(), math.MaxInt-1)), rangeSteps+numberSteps(digits)/3))
}
