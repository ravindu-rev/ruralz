// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"errors"

	"github.com/open-policy-agent/opa/v1/ast"
)

// The time that OPA takes for the values of a request. It looks for the deadline between
// the steps of an evaluation, and not while it converts the input. Of two things in the
// input the size does not tell how long they take, so a request may have few of them:
//
//   - digits that only an exponent stands for: OPA computes with each of them, as with
//     those that are written;
//   - names and texts whose hashes are equal or follow each other: OPA finds the members
//     of an object and the elements of a set by their hash, and compares those that are
//     next to one another.
const (
	// maxDigits is the most characters that a number may have, written out without an
	// exponent, and maxZeros the most that all exponents of a request may stand for.
	// maxExponent is more than any number has that OPA takes.
	maxDigits, maxZeros, maxExponent = 4300, 1 << 19, 1 << 20
	// maxNear is the most names and texts whose hash may be near that of another one,
	// at most 1<<nearBits places from it. By chance none is.
	maxNear, nearBits = 64, 20
	// lastBits is the binary logarithm of how many texts are kept to compare others with.
	lastBits = 8
)

// Errors of an evaluation with more of these than it may have.
var (
	errDigits = errors.New("the numbers of the request or of a built-in have too many digits")
	errHashes = errors.New("too many names or texts of the request have hashes next to each other")
)

// work finds in the values of a request what OPA takes longer for than to go through them.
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
// without an exponent, or at least maxExponent.
func written(text string) int {
	for i := range len(text) {
		if text[i]|' ' != 'e' {
			continue
		}
		exponent := 0
		for _, c := range []byte(text[i+1:]) { // A sign, or a digit.
			if c >= '0' && c <= '9' {
				exponent = min(10*exponent+int(c-'0'), maxExponent)
			}
		}
		return i + exponent
	}
	return len(text)
}
