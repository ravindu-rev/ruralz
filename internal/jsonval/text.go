// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"hash/maphash"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// AppendUnescaped appends the decoded value of raw to dst, raw being the
// text between the quotes of a string a Scanner or an Index accepted.
func AppendUnescaped(dst, raw []byte) []byte { return appendUnescaped(dst, raw) }

// Unescaped returns what AppendUnescaped appends for raw as a string. It takes
// the memory of that string and no more.
func Unescaped(raw []byte) string {
	if bytes.IndexByte(raw, '\\') < 0 {
		return string(raw)
	}
	var b strings.Builder
	b.Grow(UnescapedLen(raw))
	u := Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		b.Write(piece)
	}
	return b.String()
}

// UnescapedLen returns the number of bytes that AppendUnescaped appends for raw.
func UnescapedLen(raw []byte) int {
	size := len(raw)
	for {
		at := bytes.IndexByte(raw, '\\')
		if at < 0 {
			return size
		}
		n := escapeLen(raw[at:])
		var buf [utf8.UTFMax]byte
		size -= n - len(appendUnescaped(buf[:0], raw[at:at+n]))
		raw = raw[at+n:]
	}
}

// Unescaper reads the decoded value of a string piece by piece, so that a
// string of any length is compared, hashed or written elsewhere without a copy
// of all of it.
type Unescaper struct {
	// Raw is what is left to read of the text between the quotes of a string
	// that a Scanner or an Index accepted.
	Raw []byte
	buf [utf8.UTFMax]byte
}

// Next returns the next piece, one or more whole characters, and nil when
// there is none left. The piece aliases the text of the string, or a buffer
// that the next call overwrites, so it is read-only.
func (u *Unescaper) Next() []byte {
	if len(u.Raw) == 0 {
		return nil
	}
	n := bytes.IndexByte(u.Raw, '\\')
	if n < 0 {
		n = len(u.Raw)
	}
	if n > 0 {
		piece := u.Raw[:n:n]
		u.Raw = u.Raw[n:]
		return piece
	}
	n = escapeLen(u.Raw)
	piece := appendUnescaped(u.buf[:0], u.Raw[:n])
	u.Raw = u.Raw[n:]
	return piece
}

// escapeLen returns the length of the valid escape sequence that raw starts
// with, that of a surrogate pair being both of its halves.
func escapeLen(raw []byte) int {
	if raw[1] != 'u' {
		return 2
	}
	if r, _ := hex4(raw, 2); utf16.IsSurrogate(r) {
		return 12
	}
	return 6
}

// TextIs reports whether raw, the text between the quotes of a string that a
// Scanner or an Index accepted, reads as s.
func TextIs(raw []byte, s string) bool {
	// An escape takes more bytes than what it stands for.
	if len(raw) < len(s) {
		return false
	}
	u := Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		if len(piece) > len(s) || string(piece) != s[:len(piece)] {
			return false
		}
		s = s[len(piece):]
	}
	return s == ""
}

// sameText reports whether a and b, the texts between the quotes of two strings
// that a Scanner accepted, read the same.
func sameText(a, b []byte) bool {
	ua, ub := Unescaper{Raw: a}, Unescaper{Raw: b}
	a, b = ua.Next(), ub.Next()
	for len(a) > 0 && len(b) > 0 {
		n := min(len(a), len(b))
		if !bytes.Equal(a[:n], b[:n]) {
			return false
		}
		if a = a[n:]; len(a) == 0 {
			a = ua.Next()
		}
		if b = b[n:]; len(b) == 0 {
			b = ub.Next()
		}
	}
	return len(a) == len(b)
}

// hashUnescaped returns the maphash.Bytes of what raw reads as, the text
// between the quotes of a string that a Scanner accepted.
func hashUnescaped(seed maphash.Seed, raw []byte) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	u := Unescaper{Raw: raw}
	for piece := u.Next(); piece != nil; piece = u.Next() {
		_, _ = h.Write(piece)
	}
	return h.Sum64()
}
