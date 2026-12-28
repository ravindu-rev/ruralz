// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"bytes"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// bom is the byte order mark a stream may begin with.
const bom = "\xef\xbb\xbf"

// lineEnds are the bytes that end a line: LF, CR, or CR and LF together.
const lineEnds = "\r\n"

// Splitter cuts an event stream into events (stream.Splitter). The zero value
// is at the beginning of one.
type Splitter struct {
	// begun is set once the bytes a byte order mark would take were seen.
	begun bool
	// lf is set after a CR that ended a piece: an LF that follows belongs to
	// it. comment is set while a comment line between events is not over.
	lf, comment bool

	// The event being read: pos is how far it was looked through, text is
	// set inside a line that is not empty so far, and cr after a CR that ended
	// a line at pos.
	pos      int
	text, cr bool
}

var _ stream.Splitter = (*Splitter)(nil)

// Split implements stream.Splitter. An event that the stream ends in the
// middle of is a chunk all the same, so a subscriber sees every byte a client
// gets.
func (s *Splitter) Split(data []byte, eof bool) (stream.Cut, error) {
	if s.pos == 0 {
		n, wait := s.plain(data, eof)
		if n > 0 || wait {
			return stream.Cut{N: n, Plain: true}, nil
		}
	}
	if n := s.event(data); n > 0 {
		return stream.Cut{N: n}, nil
	}
	if eof {
		s.pos, s.text, s.cr = 0, false, false
		return stream.Cut{N: len(data)}, nil
	}
	return stream.Cut{}, nil
}

// plain returns how many bytes at the start of data are none of an event's;
// wait says there are too few to tell.
func (s *Splitter) plain(data []byte, eof bool) (n int, wait bool) {
	if !s.begun {
		if len(data) < len(bom) && !eof && string(data) == bom[:len(data)] {
			return 0, true
		}
		if bytes.HasPrefix(data, []byte(bom)) {
			n = len(bom)
		}
		s.begun = true
	}
	if s.lf {
		s.lf = false
		if data[0] == '\n' {
			n = 1
		}
	}
	for n < len(data) {
		if !s.comment && data[n] != ':' && data[n] != '\r' && data[n] != '\n' {
			break
		}
		i := bytes.IndexAny(data[n:], lineEnds)
		if s.comment = i < 0; s.comment {
			return len(data), false
		}
		n = s.lineEnd(data, n+i)
	}
	return n, false
}

// lineEnd returns where the line end at i, which ends a piece or a line
// between events, is over, and remembers a CR an LF may still follow.
func (s *Splitter) lineEnd(data []byte, i int) int {
	if data[i] == '\n' {
		return i + 1
	}
	if i+1 == len(data) {
		s.lf = true
		return i + 1
	}
	if data[i+1] == '\n' {
		return i + 2
	}
	return i + 1
}

// event returns the length of the event data begins with, 0 while its blank
// line is not in.
func (s *Splitter) event(data []byte) int {
	for s.pos < len(data) {
		if s.cr {
			s.cr = false
			if data[s.pos] == '\n' {
				s.pos++
				continue
			}
		}
		i := bytes.IndexAny(data[s.pos:], lineEnds)
		if i < 0 {
			s.pos, s.text = len(data), true
			return 0
		}
		end := s.pos + i
		if i == 0 && !s.text {
			// The line is blank, so the event is over.
			s.pos = 0
			return s.lineEnd(data, end)
		}
		s.pos, s.text, s.cr = end+1, false, data[end] == '\r'
	}
	return 0
}
