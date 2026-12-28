// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"errors"
	"io"
	"unicode/utf16"
	"unicode/utf8"
)

// Compactor rewrites JSON texts in the transform form without building a
// tree (package documentation, "Encoding"): no insignificant whitespace,
// object members in their input order, strings and member names with the
// minimal escaping of AppendString and numbers and literals verbatim, so
// the output keeps each object's member order and each number's text. It
// checks its input as a Scanner with its Options does. A Compactor reuses
// its scanner, so after warm-up Append allocates nothing beyond the growth
// of dst; like Decoder, it drops its reference to the input and every
// scratch structure over about 64 KiB after each call. The zero Compactor
// is ready to use with the strict defaults.
type Compactor struct {
	// Options selects the checks: the zero value is the strict default
	// (nesting depth DefaultMaxDepth, duplicate member names rejected).
	Options ScanOptions
	s       Scanner
}

// Append appends src, one JSON text, to dst in the transform form, which is
// never longer than src. An input the Scanner refuses is its *Error, and dst
// then holds a partial value; an error of the Budget of the Options is
// returned as it is. Appending the output of Append again yields identical
// bytes.
func (c *Compactor) Append(dst, src []byte) ([]byte, error) {
	c.s.Reset(src, c.Options)
	defer c.s.Reset(nil, ScanOptions{})
	base := len(dst)
	for {
		t, err := c.s.Next()
		switch {
		case errors.Is(err, io.EOF):
			return dst, nil
		case err != nil:
			return dst, err
		}
		if t.Kind == KindObjectEnd || t.Kind == KindArrayEnd {
			dst = append(dst, src[t.Offset])
			continue
		}
		// The Scanner has checked the structure, so the byte written last
		// tells whether a separator is due: none after an opening bracket
		// or a name's colon, a comma after any value.
		if len(dst) > base {
			switch dst[len(dst)-1] {
			case '{', '[', ':':
			default:
				dst = append(dst, ',')
			}
		}
		switch t.Kind {
		case KindString, KindName:
			if t.Escaped {
				dst = append(dst, '"')
				dst = AppendMinimal(dst, src[t.Offset+1:t.End-1])
				dst = append(dst, '"')
			} else {
				// Text without an escape holds no quote, backslash or
				// control character: it is its own minimal form.
				dst = append(dst, src[t.Offset:t.End]...)
			}
			if t.Kind == KindName {
				dst = append(dst, ':')
			}
		default:
			dst = append(dst, src[t.Offset:t.End]...)
		}
	}
}

// MinimalLen returns how many bytes AppendMinimal appends for raw.
func MinimalLen(raw []byte) int {
	size := len(raw)
	var buf [12]byte
	for {
		at := bytes.IndexByte(raw, '\\')
		if at < 0 {
			return size
		}
		raw = raw[at:]
		n := escapeLen(raw)
		size -= n - len(AppendMinimal(buf[:0], raw[:n]))
		raw = raw[n:]
	}
}

// AppendMinimal appends raw, the text between the quotes of a string that a
// Scanner accepted, with the minimal escaping of AppendString, which makes it no
// longer: only an escape is ever written in another way than raw has it.
func AppendMinimal(dst, raw []byte) []byte {
	for len(raw) > 0 {
		if raw[0] != '\\' {
			n := bytes.IndexByte(raw, '\\')
			if n < 0 {
				n = len(raw)
			}
			dst, raw = append(dst, raw[:n]...), raw[n:]
			continue
		}
		n := escapeLen(raw)
		switch raw[1] {
		case 'u':
			// The Scanner has checked the digits and the surrogate pairs.
			r, _ := hex4(raw, 2)
			switch {
			case n > 6:
				low, _ := hex4(raw, 8)
				dst = utf8.AppendRune(dst, utf16.DecodeRune(r, low))
			case r < ' ', r == '"', r == '\\':
				dst = appendEscape(dst, byte(r)) //nolint:gosec // an ASCII character
			default:
				dst = utf8.AppendRune(dst, r)
			}
		case '/':
			dst = append(dst, '/')
		default:
			dst = append(dst, raw[:n]...)
		}
		raw = raw[n:]
	}
	return dst
}
