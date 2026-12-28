// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"errors"

	"github.com/open-policy-agent/opa/v1/ast"
)

// The time that OPA takes for the values of a request. It looks for the deadline between
// the steps of an evaluation, and not while it converts the input or within the call of a
// built-in. Two things in a request can make either take a time that has nothing to do
// with its size, and a request may have few of them:
//
//   - digits that only an exponent stands for: OPA computes with each of them, as with
//     those that are written, so that 1e4000 takes as long as a number of 4,000 digits,
//     and the time for one number grows with the square of its digits;
//   - names and texts whose hashes are equal or follow each other: OPA finds the members
//     of an object and the elements of a set by xxHash64, which has no secret, and
//     compares a new one with those that have the places after its hash. Texts of 16
//     characters can be made for any hash, and a built-in such as object.keys then
//     compares each of them with all others.
const (
	// maxDigits is the most characters that a number may have, written out without an
	// exponent, and maxZeros the most that all exponents of a request may stand for.
	maxDigits, maxZeros = 4300, 1 << 19
	// maxNear is the most names and texts whose hash may be near that of another one,
	// at most 1<<nearBits places from it. By chance none is.
	maxNear, nearBits = 64, 20
	// lastBits is the binary logarithm of how many texts are kept to compare others with.
	lastBits = 8
)

// Errors of a request with more of these than it may have.
var (
	errDigits = errors.New("the numbers of the request have too many digits")
	errHashes = errors.New("too many names or texts of the request have hashes next to each other")
)

// work finds in the values of a request what could keep OPA busy for longer than it
// takes to go through them.
type work struct {
	// secret is an odd number that no client knows. It picks the texts that are kept, so
	// that a client cannot tell which text takes the place of another one.
	secret uint64
	last   [1 << lastBits]struct {
		near int
		text string
	}
	near, zeros int
	long        bool
}

// text looks at a name or a text.
func (w *work) text(text string) {
	near := ast.String(text).Hash() >> nearBits
	l := &w.last[uint64(near)*w.secret>>(64-lastBits)] //nolint:gosec // G115: the bits of a hash.
	if l.near == near && l.text != text {
		w.near++
	}
	l.near, l.text = near, text
}

// number looks at the text of a JSON number.
func (w *work) number(text string) {
	n := written(text)
	w.long = w.long || n > maxDigits
	w.zeros += max(0, n-len(text))
}

// err returns errDigits or errHashes where there was too much of these.
func (w *work) err() error {
	switch {
	case w.long || w.zeros > maxZeros:
		return errDigits
	case w.near > maxNear:
		return errHashes
	default:
		return nil
	}
}

// written returns how many characters the JSON number text has when it is written out
// without an exponent, or some number above maxDigits.
func written(text string) int {
	for i := range len(text) {
		if text[i]|' ' != 'e' {
			continue
		}
		exponent := 0
		for _, c := range []byte(text[i+1:]) { // A sign, or a digit.
			if c >= '0' && c <= '9' {
				exponent = min(10*exponent+int(c-'0'), maxDigits)
			}
		}
		return i + exponent
	}
	return len(text)
}
