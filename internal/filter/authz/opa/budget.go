// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"errors"
	"math"
	"math/bits"
	"sync/atomic"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/topdown"
)

// The work of the built-ins of one evaluation. OPA looks for the deadline between the
// steps of an evaluation, and one of these may be the call of a built-in that goes through
// a whole value of the request, whatever its length. So a Node counts what these calls
// do, in steps of about 10 ns that make at most some 32 bytes each, and an evaluation gets
// maxSteps of them (target): as many as fit into Deadline.
//
// A built-in counts in one of two ways. Most of them count by the lengths of their
// operands what a call takes at most, before OPA's own function runs. Where the lengths
// do not tell, a function of this package takes the place of OPA's: it gives the same
// result, counts as it goes, and stops when the steps are used up or the deadline is over.
const maxSteps = 1 << 19

// Errors of an evaluation that a built-in ends.
var (
	errSteps   = errors.New("the built-ins have more to go through than an evaluation may")
	errStopped = errors.New("the evaluation was stopped within a built-in")
)

// budget is what the built-ins of one evaluation may still do. It is the cancel flag of
// the evaluation as well, which OPA hands to each call of a built-in.
type budget struct {
	left     int
	stopped  atomic.Bool
	patterns *patterns
	// long is set by a number with more digits than one may have (digits).
	long bool
	// sorted holds the long objects and sets whose order has been counted.
	sorted map[any]struct{}
}

var _ topdown.Cancel = (*budget)(nil)

// newBudget returns the budget of an evaluation, which finds compiled patterns in p.
func newBudget(p *patterns) *budget { return &budget{left: maxSteps, patterns: p} }

// Cancel stops the evaluation. Another goroutine may call it.
func (b *budget) Cancel() { b.stopped.Store(true) }

// Whether the evaluation was stopped.
func (b *budget) Cancelled() bool { return b.stopped.Load() } //nolint:misspell // the name in topdown.Cancel.

// spend takes n steps, and reports whether they were left and the evaluation was not
// stopped. Once it has said no, it always does.
func (b *budget) spend(n int) bool {
	if b.left >= 0 {
		b.left -= n
	}
	return b.left >= 0 && !b.stopped.Load()
}

// err returns why the evaluation has to end, or nil.
func (b *budget) err() error {
	switch {
	case b.stopped.Load():
		return errStopped
	case b.long:
		return errDigits
	case b.left < 0:
		return errSteps
	default:
		return nil
	}
}

// times returns the product of numbers that are not negative, or the largest int.
func times(ns ...int) int {
	out := uint(1)
	for _, n := range ns {
		hi, lo := bits.Mul(out, uint(n))
		if hi != 0 || lo > math.MaxInt/2 {
			return math.MaxInt / 2
		}
		out = lo
	}
	return int(out)
}

// The steps of what many built-ins do.
const (
	// elementSteps puts an element into a new array, whose hash is not counted.
	elementSteps = 2
	// insertSteps puts an element into a new set or a member into a new object, and
	// findSteps finds one there.
	insertSteps, findSteps = 10, 3
	// readBytes is how many bytes of a text a step goes through, and copyBytes how many
	// it compares, hashes or copies.
	readBytes, copyBytes = 16, 64
)

// textSteps returns the steps to go through n bytes of a text.
func textSteps(n int) int { return 1 + n/readBytes }

// copySteps returns the steps to compare, to hash or to copy n bytes.
func copySteps(n int) int { return 1 + n/copyBytes }

// bigDigits is from how many digits on OPA computes with a number by package math/big.
const bigDigits = 17

// numberSteps returns the steps to read, to compare or to write out a number of n digits,
// those that its exponent stands for included. They grow with the square of n.
func numberSteps(n int) int {
	if n < bigDigits {
		return 1 + n/8
	}
	return 60 + 2*n + times(n, n)/2000
}

// number returns the steps for the number n (numberSteps).
func number(n ast.Number) int { return numberSteps(written(string(n))) }

// hashSteps returns the steps to find the hash of v and to compare it with an equal one of
// a scalar. An array, an object and a set keep their hash.
func hashSteps(v ast.Value) int {
	switch v := v.(type) {
	case ast.String:
		return copySteps(len(v))
	case ast.Number:
		return 2 + len(v)/8
	default:
		return 1
	}
}

// sort counts the order of the n names of an object or the n elements of a set, which OPA
// makes the first time that it goes through c, and keeps. A comparison takes half steps.
func (b *budget) sort(c any, n, half int) bool {
	if n < 2 {
		return b.spend(1)
	}
	if n > 16 {
		if _, ok := b.sorted[c]; ok {
			return b.spend(1)
		}
		if b.sorted == nil {
			b.sorted = map[any]struct{}{}
		}
		b.sorted[c] = struct{}{}
	}
	return b.spend(times(n, bits.Len(uint(n)), half) / 2)
}

// order counts what it takes to go through v the first time (sort).
func (b *budget) order(v ast.Value) bool {
	switch v := v.(type) {
	case ast.Object:
		return b.sort(v, v.Len(), 3) // Its names are texts.
	case ast.Set:
		return b.sort(v, v.Len(), 4)
	default:
		return true
	}
}

// each calls f for the elements of an array or of a set, or the values of an object, until
// f returns false. It takes a step for each and reports whether it came to the end. For any
// other value it does nothing.
func (b *budget) each(v ast.Value, f func(*ast.Term) bool) bool {
	next := func(t *ast.Term) bool { return !b.spend(1) || !f(t) }
	switch v := v.(type) {
	case *ast.Array:
		return !v.Until(next)
	case ast.Set:
		return b.order(v) && !v.Until(next)
	case ast.Object:
		return b.order(v) && !v.Until(func(_, t *ast.Term) bool { return next(t) })
	default:
		return true
	}
}

// elements counts what it takes to put the elements of an array or a set into a new array.
func (b *budget) elements(v ast.Value) bool {
	return b.spend(1) && b.each(v, func(t *ast.Term) bool { return b.spend(elementSteps - 1 + hashSteps(t.Value)) })
}

// deep counts what it takes to go through v and all that is in it, and returns how many
// values that are and how many bytes their texts and numbers have. A number counts as if
// it was read.
func (b *budget) deep(v ast.Value) (values, bytes int) {
	switch v := v.(type) {
	case ast.String:
		b.spend(1)
		return 1, len(v)
	case ast.Number:
		b.spend(number(v))
		return 1, len(v)
	case ast.Object:
		values = 1
		if b.order(v) {
			v.Until(func(k, t *ast.Term) bool {
				kv, kb := b.deep(k.Value)
				tv, tb := b.deep(t.Value)
				values += kv + tv
				bytes += kb + tb
				return !b.spend(1)
			})
		}
		return values, bytes
	default:
		values = 1
		b.each(v, func(t *ast.Term) bool {
			tv, tb := b.deep(t.Value)
			values += tv
			bytes += tb
			return true
		})
		return values, bytes
	}
}

// digits looks at the numbers in v, which a built-in has made or has read out of a text.
// Each may have as many digits as one of the request (work), and counts as if it was read.
func (b *budget) digits(v ast.Value) bool {
	switch v := v.(type) {
	case ast.Number:
		n := written(string(v))
		b.long = b.long || n > maxDigits
		return b.spend(numberSteps(min(n, maxDigits))) && !b.long
	case ast.String:
		return true
	default:
		return b.each(v, func(t *ast.Term) bool { return b.digits(t.Value) })
	}
}
