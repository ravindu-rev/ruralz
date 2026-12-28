// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import "unicode/utf8"

// textCheck tells whether a text message is UTF-8 while it arrives, whatever
// its parts cut through. The zero value is at the start of a message.
type textCheck struct {
	// part is the begun character at the end of what came so far, of n
	// bytes.
	part [utf8.UTFMax]byte
	n    int
}

// add takes the next bytes of the message, and reports false as soon as what
// came cannot be the beginning of UTF-8.
func (t *textCheck) add(p []byte) bool {
	for t.n > 0 && len(p) > 0 {
		t.part[t.n] = p[0]
		t.n++
		p = p[1:]
		if !utf8.FullRune(t.part[:t.n]) {
			continue
		}
		if r, size := utf8.DecodeRune(t.part[:t.n]); r == utf8.RuneError && size <= 1 {
			return false
		}
		t.n = 0
	}
	end := len(p)
	for i := max(0, len(p)-(utf8.UTFMax-1)); i < len(p); i++ {
		if utf8.RuneStart(p[i]) && !utf8.FullRune(p[i:]) {
			end = i
			break
		}
	}
	if !utf8.Valid(p[:end]) {
		return false
	}
	if end < len(p) {
		t.n = copy(t.part[:], p[end:])
	}
	return true
}

// whole reports whether the message may end here, between two characters.
func (t *textCheck) whole() bool { return t.n == 0 }
