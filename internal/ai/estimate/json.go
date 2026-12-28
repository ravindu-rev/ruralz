// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"bytes"
	"encoding/hex"
	"unicode/utf16"
	"unicode/utf8"
)

// step is how many bytes of text are counted between two looks at the clock
// and at the limit.
const step = 1 << 10

// source returns the first bytes of the text that raw, which is not empty,
// stands for, at most step of them, and what follows them in raw. It may
// put them into buf.
type source func(raw []byte, buf *[utf8.UTFMax]byte) (text, rest []byte)

// plain is the source of text that stands for itself.
func plain(raw []byte, _ *[utf8.UTFMax]byte) (text, rest []byte) {
	n := min(len(raw), step)
	return raw[:n], raw[n:]
}

// unquoted is the source of the text of a JSON string, read from the raw
// bytes between its quotes: a stretch without an escape, or one escape. The
// caller has read the string as strict JSON; what is malformed all the same
// stands for itself, and half a surrogate pair for U+FFFD.
func unquoted(raw []byte, buf *[utf8.UTFMax]byte) (text, rest []byte) {
	if raw[0] != '\\' || len(raw) == 1 {
		n := min(len(raw), step)
		if escape := bytes.IndexByte(raw[1:n], '\\'); escape >= 0 {
			n = 1 + escape
		}
		return raw[:n], raw[n:]
	}
	char, size := rune(raw[1]), 2
	switch char {
	case '"', '\\', '/':
	case 'b':
		char = '\b'
	case 'f':
		char = '\f'
	case 'n':
		char = '\n'
	case 'r':
		char = '\r'
	case 't':
		char = '\t'
	default:
		unit, ok := codeUnit(raw)
		if !ok {
			return raw[:1], raw[1:]
		}
		char, size = unit, 6
		if low, ok := codeUnit(raw[size:]); ok && utf16.DecodeRune(unit, low) != utf8.RuneError {
			char, size = utf16.DecodeRune(unit, low), 12
		}
	}
	// AppendRune writes half a surrogate pair as U+FFFD.
	return utf8.AppendRune(buf[:0], char), raw[size:]
}

// codeUnit returns the UTF-16 code unit of the \uXXXX that raw starts with.
func codeUnit(raw []byte) (rune, bool) {
	if len(raw) < 6 || raw[0] != '\\' || raw[1] != 'u' {
		return 0, false
	}
	var unit [2]byte
	if _, err := hex.Decode(unit[:], raw[2:6]); err != nil {
		return 0, false
	}
	return rune(unit[0])<<8 | rune(unit[1]), true
}
