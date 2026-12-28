// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"context"
	"math"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Stream looks through the text of a streamed answer while it arrives, in
// pieces that may end anywhere, even inside a character: where they do
// changes nothing. It follows one run of text at a time, such as one choice,
// one content block or the arguments of one tool call, so runs that arrive
// side by side take a Stream each. It serves one goroutine.
//
// Under the actions redact and block a Stream holds back the end of the text
// as long as it may still become part of a match, up to Window. Of a longer
// match, the text that this leaves no room for has gone on by the time the
// match is certain. Under flag it holds nothing.
type Stream struct {
	t *tracker
	outlet
	// holds is set for the actions that hold text back.
	holds bool
	// buf is the text that is held back, after head bytes that have gone
	// on, and then what is not read yet.
	buf  []byte
	head int
	// window is how much of it a match may still be in.
	window int
	// over is set once a match has ended the stream.
	over bool
}

// Stream starts a stream, and its first run.
func (s *Set) Stream() *Stream {
	t := newTracker(s)
	t.block = s.action == v1alpha1.GuardrailActionBlock
	return &Stream{t: t, holds: s.action != v1alpha1.GuardrailActionFlag, window: maxWindow}
}

// Write takes the next piece of the run and appends to dst, which does not
// overlap it, what may go on, under redact and block in whole characters.
// Once a match is certain, block ends the stream: the error is ErrBlocked,
// what is appended is the text before everything that a match may be in, and
// nothing goes on afterwards. Any other error is that of ctx, after which
// the stream is of no more use.
func (s *Stream) Write(ctx context.Context, dst, piece []byte) ([]byte, error) {
	if s.over {
		return dst, ErrBlocked
	}
	t := s.t
	defer t.release()
	if !s.holds {
		dst = append(dst, piece...)
		for len(piece) > 0 && t.unsettled > 0 {
			if err := ctx.Err(); err != nil {
				return dst, err
			}
			t.stop = math.MaxInt
			piece = piece[t.read(piece[:min(len(piece), step)]):]
		}
		return dst, nil
	}
	for len(piece) > 0 {
		n := min(len(piece), step)
		s.buf = append(s.buf[:copy(s.buf, s.buf[s.head:])], piece[:n]...)
		s.head, piece = 0, piece[n:]
		for {
			unread := s.buf[s.head+t.pos+t.cut-s.left:]
			if len(unread) == 0 {
				break
			}
			if err := ctx.Err(); err != nil {
				return dst, err
			}
			t.stop = s.left + s.window
			t.read(unread)
			if t.blocked != math.MaxInt {
				return s.cutOff(dst, min(t.blocked, t.pending()))
			}
			dst = s.pass(dst, max(t.cover.past(t.pending(), t.pos), s.whole(t.pos-s.window)))
		}
	}
	return dst, nil
}

// End ends the run, which settles what was held, and appends to dst what is
// left of it. The error is ErrBlocked when the end completes a match under
// block. The next piece starts another run.
func (s *Stream) End(dst []byte) ([]byte, error) {
	if s.over {
		return dst, ErrBlocked
	}
	t := s.t
	defer t.release()
	t.finish()
	if t.blocked != math.MaxInt {
		return s.cutOff(dst, t.blocked)
	}
	if s.holds {
		dst = s.pass(dst, t.pos)
	}
	t.reset()
	s.outlet, s.buf, s.head = outlet{}, s.buf[:0], 0
	return dst, nil
}

// Findings returns the first match of each detector that found something,
// in the order of config. The end of one may still grow while its run goes
// on.
func (s *Stream) Findings() []Finding { return s.t.set.findings(s.t.hits) }

// pass appends to dst the text up to end.
func (s *Stream) pass(dst []byte, end int) []byte {
	dst, n := s.leave(dst, s.buf[s.head:], &s.t.cover, end)
	s.head += n
	return dst
}

// cutOff ends the stream after the text up to end.
func (s *Stream) cutOff(dst []byte, end int) ([]byte, error) {
	dst = s.pass(dst, end)
	s.buf, s.over = nil, true
	return dst, ErrBlocked
}

// whole returns the end of the character that the byte at is in, or at
// when one starts there.
func (s *Stream) whole(at int) int {
	for from := at - 1; from >= max(s.left, at-utf8.UTFMax+1); from-- {
		if _, width := utf8.DecodeRune(s.buf[s.head+from-s.left:]); from+width > at {
			return from + width
		}
	}
	return at
}
