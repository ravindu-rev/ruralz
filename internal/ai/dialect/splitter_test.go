// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
)

// splitAll returns the frames that a Splitter finds in a body which arrives in
// pieces, in a buffer that holds what no frame has taken yet.
func splitAll(tb testing.TB, f Framing, most int, pieces ...[]byte) ([][]byte, error) {
	tb.Helper()
	s := NewSplitter(f, most)
	var buf []byte
	var out [][]byte
	for i, p := range append(slices.Clone(pieces), nil) {
		buf = append(buf, p...)
		for eof := i == len(pieces); ; {
			n, least, err := s.Split(buf, eof)
			if err != nil {
				return out, err
			}
			if least > 0 && f != FramingEvents {
				tb.Fatalf("a frame of %v says that it has %d bytes", f, least)
			}
			if n == 0 {
				break
			}
			out = append(out, bytes.Clone(buf[:n]))
			buf = bytes.Clone(buf[n:])
		}
	}
	if len(buf) > 0 {
		tb.Fatalf("%d bytes are left over", len(buf))
	}
	return out, nil
}

// TestSplitter: a Splitter finds the frames of a Framer, however the answer is
// cut into pieces.
func TestSplitter(t *testing.T) {
	bodies := map[Framing][][]byte{
		FramingSSE:   {[]byte("data: 1\r\rdata: 2\r\n\r\ndata: 3\n\n: x\n\ndata: last"), []byte("\n\n\ndata: 1\r\r"), []byte("data: 1\n\n\n")},
		FramingLines: {[]byte("{}\n\n{\"a\":1}\r\n \n{}")},
		FramingArray: {[]byte("[{\"a\":\"]}\"}\n,{\"b\":[{}]}]\n"), []byte("[]"), []byte("{}")},
		FramingNone:  {[]byte("{\n\n}")},
	}
	for _, f := range answerFixtures() {
		bodies[f.framing()] = append(bodies[f.framing()], f.body(t))
	}
	for framing, all := range bodies {
		for _, body := range all {
			want := frames(t, framing, body)
			check := func(name string, pieces ...[]byte) {
				t.Helper()
				if got, err := splitAll(t, framing, 1<<20, pieces...); err != nil || !slices.EqualFunc(got, want, bytes.Equal) {
					t.Fatalf("%v, %s: %d frames %q, %v, want %q", framing, name, len(got), got, err, want)
				}
			}
			for i := 0; i <= len(body); i += 1 + len(body)/300 {
				check("in two", body[:i], body[i:])
			}
			check("byte by byte", slices.Collect(slices.Chunk(body, 1))...)
		}
	}
}

// TestSplitterLimits: a frame of the most bytes passes and one more is
// ErrFrameTooLarge as soon as it is there, or as soon as a message says so. A
// message that breaks off or is none is ErrMalformed, and an error stays.
func TestSplitterLimits(t *testing.T) {
	message := frameOf(t, FramingEvents, `contentBlockStop {"contentBlockIndex":0}`)
	for _, c := range []struct {
		name    string
		framing Framing
		body    string
		most    int
		err     error
	}{
		{"an event of the most bytes", FramingSSE, "data: 12\n\n", 10, nil},
		{"an event of one more", FramingSSE, "data: 123\n\n", 10, ErrFrameTooLarge},
		{"an event without an end", FramingSSE, "data: 12345", 10, ErrFrameTooLarge},
		{"a line", FramingLines, strings.Repeat(" ", 11), 10, ErrFrameTooLarge},
		{"a message of the most bytes", FramingEvents, string(message), len(message), nil},
		{"a message of one more", FramingEvents, string(message[:eventstream.PreludeBytes]), len(message) - 1, ErrFrameTooLarge},
		{"a message that breaks off", FramingEvents, string(message[:len(message)-1]), len(message), ErrMalformed},
		{"a prelude that breaks off", FramingEvents, string(message[:3]), len(message), ErrMalformed},
		{"no message", FramingEvents, strings.Repeat("\x00", 20), 100, ErrMalformed},
	} {
		if _, err := splitAll(t, c.framing, c.most, []byte(c.body)); !errors.Is(err, c.err) || (err == nil) != (c.err == nil) {
			t.Errorf("%s: %v, want %v", c.name, err, c.err)
		}
	}
	s := NewSplitter(FramingSSE, 4)
	for range 2 {
		if n, _, err := s.Split([]byte("data: 1\n\n"), false); n != 0 || !errors.Is(err, ErrFrameTooLarge) {
			t.Errorf("Split = %d, %v, want %v each time", n, err, ErrFrameTooLarge)
		}
	}
	m := NewSplitter(FramingEvents, 1<<20)
	if n, least, err := m.Split(message[:5], false); n != 0 || least != eventstream.PreludeBytes || err != nil {
		t.Errorf("Split of 5 bytes = %d, %d, %v, want a message of at least %d", n, least, err, eventstream.PreludeBytes)
	}
	if n, least, err := m.Split(message[:20], false); n != 0 || least != len(message) || err != nil {
		t.Errorf("Split of 20 bytes = %d, %d, %v, want a message of %d", n, least, err, len(message))
	}
}

// TestSplitterReadsOnce: a frame that arrives byte by byte is read in proportion
// to its length.
func TestSplitterReadsOnce(t *testing.T) {
	body := []byte("data: " + strings.Repeat("a", 1<<20))
	s := NewSplitter(FramingSSE, 1<<21)
	for i := range len(body) + 1 {
		if n, _, err := s.Split(body[:i], false); n != 0 || err != nil {
			t.Fatalf("Split of %d bytes = %d, %v", i, n, err)
		}
	}
	if s.seen != len(body) {
		t.Errorf("a Splitter has read %d of %d bytes", s.seen, len(body))
	}
}
