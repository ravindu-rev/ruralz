// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"encoding/binary"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// The seconds that a google.protobuf.Timestamp, of the years 1 to 9999, and a
// google.protobuf.Duration may have.
const (
	minTimestamp = -62_135_596_800
	maxTimestamp = 253_402_300_799
	maxDuration  = 315_576_000_000
)

// asText reports whether the JSON form of a message type is one string or one
// scalar, which a parameter can carry.
func asText(m *descriptor.Message) bool {
	switch m.WellKnown() {
	case descriptor.Timestamp, descriptor.Duration, descriptor.FieldMask, descriptor.Wrapper:
		return true
	default:
		return false
	}
}

// digits reads n digits at the start of s.
func digits(s []byte, n int) (v int, ok bool) {
	if len(s) < n {
		return 0, false
	}
	for _, c := range s[:n] {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + int(c-'0')
	}
	return v, true
}

// fraction reads the fraction of a second at the start of s, a point and 1 to
// 9 digits, in nanoseconds, and returns what follows. There may be none.
func fraction(s []byte) (nanos int32, rest []byte, ok bool) {
	if len(s) == 0 || s[0] != '.' {
		return 0, s, true
	}
	s = s[1:]
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		if n++; n > 9 {
			return 0, nil, false
		}
		nanos = nanos*10 + int32(s[n-1]-'0')
	}
	if n == 0 {
		return 0, nil, false
	}
	for i := n; i < 9; i++ {
		nanos *= 10
	}
	return nanos, s[n:], true
}

// timestampOf reads the JSON form of a google.protobuf.Timestamp, a time of
// RFC 3339 (https://www.rfc-editor.org/rfc/rfc3339#section-5.6) with an upper
// case T and Z and at most nine digits of a second, of the years 1 to 9999.
func timestampOf(s []byte) (seconds int64, nanos int32, ok bool) {
	const form = "2006-01-02T15:04:05"
	if len(s) <= len(form) || s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' {
		return 0, 0, false
	}
	var part [6]int
	for i, at := range [...]struct{ from, digits int }{{0, 4}, {5, 2}, {8, 2}, {11, 2}, {14, 2}, {17, 2}} {
		if part[i], ok = digits(s[at.from:], at.digits); !ok {
			return 0, 0, false
		}
	}
	year, month, day, hour, minute, second := part[0], part[1], part[2], part[3], part[4], part[5]
	t := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
	if month < 1 || month > 12 || day < 1 || t.Day() != day || hour > 23 || minute > 59 || second > 59 {
		return 0, 0, false
	}
	nanos, s, ok = fraction(s[len(form):])
	if !ok {
		return 0, 0, false
	}
	seconds = t.Unix()
	if string(s) != "Z" {
		offset, ok := zone(s)
		if !ok {
			return 0, 0, false
		}
		seconds -= offset
	}
	return seconds, nanos, seconds >= minTimestamp && seconds <= maxTimestamp
}

// zone reads the offset of a time zone such as "+05:30" in seconds.
func zone(s []byte) (int64, bool) {
	if len(s) != len("+05:30") || (s[0] != '+' && s[0] != '-') || s[3] != ':' {
		return 0, false
	}
	hours, ok := digits(s[1:], 2)
	minutes, ok2 := digits(s[4:], 2)
	if !ok || !ok2 || hours > 23 || minutes > 59 {
		return 0, false
	}
	offset := int64(hours)*3600 + int64(minutes)*60
	if s[0] == '-' {
		return -offset, true
	}
	return offset, true
}

// durationOf reads the JSON form of a google.protobuf.Duration: seconds with
// at most nine digits after the point, and an s.
func durationOf(s []byte) (seconds int64, nanos int32, ok bool) {
	negative := len(s) > 0 && s[0] == '-'
	if negative {
		s = s[1:]
	}
	n := 0
	for ; n < len(s) && s[n] >= '0' && s[n] <= '9'; n++ {
		if seconds = seconds*10 + int64(s[n]-'0'); seconds > maxDuration {
			return 0, 0, false
		}
	}
	if n == 0 {
		return 0, 0, false
	}
	nanos, s, ok = fraction(s[n:])
	if !ok || string(s) != "s" {
		return 0, 0, false
	}
	if negative {
		return -seconds, -nanos, true
	}
	return seconds, nanos, true
}

// appendTime appends the content of a google.protobuf.Timestamp or a
// google.protobuf.Duration.
func appendTime(dst []byte, seconds int64, nanos int32) []byte {
	if seconds != 0 {
		dst = protowire.AppendTag(dst, 1, protowire.VarintType)
		dst = protowire.AppendVarint(dst, uint64(seconds)) //nolint:gosec // G115: the bits of the number.
	}
	if nanos != 0 {
		dst = protowire.AppendTag(dst, 2, protowire.VarintType)
		dst = protowire.AppendVarint(dst, signed(nanos))
	}
	return dst
}

// own appends the content of a message of a type that [asText] knows, but for
// the wrappers, whose JSON form is the string s.
func (c *conversion) own(m *descriptor.Message, s []byte, offset int) error {
	var seconds int64
	var nanos int32
	var ok bool
	switch m.WellKnown() {
	case descriptor.Timestamp:
		if seconds, nanos, ok = timestampOf(s); !ok {
			return c.fail(Mismatch, offset, "is no time of RFC 3339 such as 2006-01-02T15:04:05.5Z of the years 1 to 9999")
		}
	case descriptor.Duration:
		if seconds, nanos, ok = durationOf(s); !ok {
			return c.fail(Mismatch, offset, "is no duration in seconds such as 1.5s of at most 10,000 years")
		}
	default:
		return c.mask(s, offset)
	}
	if out, ok := c.out.Spare(2 * (1 + binary.MaxVarintLen64)); ok {
		c.out.Set(appendTime(out, seconds, nanos))
	}
	return c.check(offset)
}

// mask appends the content of the google.protobuf.FieldMask whose JSON form is
// s: paths in lowerCamelCase, separated by commas. A path is not empty and has
// no character that the form never has: an underscore, a space or a control
// character.
func (c *conversion) mask(s []byte, offset int) error {
	if !utf8.Valid(s) {
		return c.fail(Mismatch, offset, "is no valid UTF-8")
	}
	for more := len(s) > 0; more; {
		n, upper := 0, 0
		for ; n < len(s) && s[n] != ','; n++ {
			switch b := s[n]; {
			case b <= ' ', b == '_', b == 0x7F:
				return c.fail(Mismatch, offset, "is no list of field paths in lowerCamelCase, separated by commas")
			case 'A' <= b && b <= 'Z':
				upper++
			}
		}
		if n == 0 {
			return c.fail(Mismatch, offset, "is a list of field paths of which one is empty")
		}
		c.key(1, protowire.BytesType)
		c.varint(uint64(n + upper))
		if !c.room(n + upper) {
			return c.tooLarge(offset)
		}
		out, ok := c.out.Spare(n + upper)
		if !ok {
			return c.out.Err()
		}
		for _, b := range s[:n] {
			if 'A' <= b && b <= 'Z' {
				out = append(out, '_')
				b += 'a' - 'A'
			}
			out = append(out, b)
		}
		c.out.Set(out)
		if more = n < len(s); more {
			s = s[n+1:]
		}
	}
	return nil
}
