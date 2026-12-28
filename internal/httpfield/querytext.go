// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"strings"
	"unicode/utf8"
)

// QueryText is a name or a value as it stands in a query: "+" stands for a space and
// "%XX" for the byte, as [Query] compares names. Its methods read what it stands for
// without a copy of it, all but [QueryText.Text] and [QueryText.Append].
type QueryText string

// Valid reports whether every "%" in t starts a two-hex-digit escape and t stands for
// UTF-8. The other methods are for a text that does.
func (t QueryText) Valid() bool {
	for i := 0; i < len(t); i++ {
		switch c := t[i]; {
		case c == '%':
			if i+2 >= len(t) || !isHex(t[i+1]) || !isHex(t[i+2]) {
				return false
			}
			// An escape with a first digit under 8 is one of ASCII.
			if t[i+1] < '8' {
				i += 2
				continue
			}
		case c < utf8.RuneSelf:
			continue
		default:
		}
		_, rest, ok := t[i:].cut()
		if !ok {
			return false
		}
		i = len(t) - len(rest) - 1
	}
	return true
}

// Len returns how many bytes t stands for.
func (t QueryText) Len() int { return len(t) - 2*strings.Count(string(t), "%") }

// Plain reports whether t stands for itself: nothing in it is an escape or a "+".
func (t QueryText) Plain() bool {
	return strings.IndexByte(string(t), '%') < 0 && strings.IndexByte(string(t), '+') < 0
}

// Text returns what t stands for: t itself where t is [QueryText.Plain], else a copy of
// Len bytes.
func (t QueryText) Text() string {
	if t.Plain() {
		return string(t)
	}
	var (
		text strings.Builder
		part [256]byte
	)
	text.Grow(t.Len())
	for t != "" {
		n, rest := t.fill(part[:])
		text.Write(part[:n])
		t = rest
	}
	return text.String()
}

// Append appends the Len bytes that t stands for to dst.
func (t QueryText) Append(dst []byte) []byte {
	var part [256]byte
	for t != "" {
		n, rest := t.fill(part[:])
		dst = append(dst, part[:n]...)
		t = rest
	}
	return dst
}

// fill puts what t stands for into to, as much as fits, and returns how many bytes that
// are and the rest of t.
func (t QueryText) fill(to []byte) (n int, rest QueryText) {
	i := 0
	for ; n < len(to) && i < len(t); i++ {
		c := t[i]
		switch c {
		case '+':
			c = ' '
		case '%':
			c = unhex(t[i+1])<<4 | unhex(t[i+2])
			i += 2
		default:
		}
		to[n] = c
		n++
	}
	return n, t[i:]
}

// Cut returns the first character that t stands for, and the rest of t. t is not empty.
func (t QueryText) Cut() (first rune, rest QueryText) {
	if c := t[0]; c < utf8.RuneSelf && c != '%' && c != '+' {
		return rune(c), t[1:]
	}
	return t.cutCoded()
}

// cutCoded is Cut for any t.
func (t QueryText) cutCoded() (first rune, rest QueryText) {
	first, rest, _ = t.cut()
	return first, rest
}

// Same reports whether t and u stand for the same text.
func (t QueryText) Same(u QueryText) bool {
	if t == u {
		return true
	}
	for t != "" && u != "" {
		var a, b rune
		a, t = t.Cut()
		b, u = u.Cut()
		if a != b {
			return false
		}
	}
	return t == u
}

// cut is Cut for any t that is not empty, with ok false where t begins with an escape
// that is none or stands for no UTF-8.
func (t QueryText) cut() (first rune, rest QueryText, ok bool) {
	c, rest, ok := t.cutByte()
	if !ok || c < utf8.RuneSelf {
		return rune(c), rest, ok
	}
	text := [utf8.UTFMax]byte{c}
	n := 1
	for ; !utf8.FullRune(text[:n]) && rest != ""; n++ {
		if text[n], rest, ok = rest.cutByte(); !ok {
			return utf8.RuneError, rest, false
		}
	}
	first, size := utf8.DecodeRune(text[:n])
	return first, rest, n > 1 && size == n
}

// cutByte returns the first byte that t, which is not empty, stands for, and the rest of
// t; ok is false for an escape that is none.
func (t QueryText) cutByte() (c byte, rest QueryText, ok bool) {
	switch c = t[0]; {
	case c == '+':
		return ' ', t[1:], true
	case c != '%':
		return c, t[1:], true
	case len(t) < len("%XX") || !isHex(t[1]) || !isHex(t[2]):
		return 0, "", false
	default:
		return unhex(t[1])<<4 | unhex(t[2]), t[3:], true
	}
}
