// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"context"
	"iter"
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
// Under the actions redact and block the end of the text has to wait as long as
// it may still become part of a match, up to Window. Of a longer match, the
// text that this leaves no room for has gone on by the time the match is
// certain. Under flag nothing waits. It is the caller that holds the text: a
// Stream has positions alone.
type Stream struct {
	t *tracker
	// holds is set for the actions under which text waits.
	holds bool
	// window is how much of the text a match may still be in.
	window int
	// left is where the text of the last call starts, and gone up to where it
	// goes on. settled is up to where nothing that is still to come changes it.
	left, gone, settled int
	// ended is set at the end of a run, and over once a match has ended the
	// stream.
	ended, over bool
}

// Stream starts a stream, and its first run.
func (s *Set) Stream() *Stream {
	t := newTracker(s)
	t.block = s.action == v1alpha1.GuardrailActionBlock
	return &Stream{t: t, holds: s.action != v1alpha1.GuardrailActionFlag, window: maxWindow}
}

// Read looks through text: what has not gone on of the text of the last call,
// followed by what has arrived since. It returns how many bytes of text may go
// on, under redact and block in whole characters and under flag all, with a
// marker in the place of each of Ranges. What is left the caller gives to the
// next call. A range that starts there may go on from the one that the text
// before has ended with, and one marker stands for both. With last the run ends
// behind text, which settles all of it, and the next call starts another run.
//
// Once a match is certain, block ends the stream: the error is ErrBlocked, now
// and from then on, and the bytes that may go on are those before everything
// that a match may be in. Any other error is that of ctx, after which the stream
// is of no more use.
func (s *Stream) Read(ctx context.Context, text []byte, last bool) (n int, err error) {
	if s.over {
		return 0, ErrBlocked
	}
	s.begin()
	t := s.t
	t.cover.holds(len(text))
	defer t.release()
	if !s.holds {
		for at := 0; at < len(text) && t.unsettled > 0; {
			if err := ctx.Err(); err != nil {
				return len(text), err
			}
			t.stop = math.MaxInt
			at += t.read(text[at:min(len(text), at+step)])
		}
		if last {
			t.finish()
			s.ended = true
		}
		return len(text), nil
	}
	for {
		unread := text[t.pos+t.cut-s.left:]
		if len(unread) == 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return s.goOn(err)
		}
		t.stop = s.settled + s.window
		t.read(unread[:min(len(unread), step)])
		if t.blocked != math.MaxInt {
			return s.block(min(t.blocked, t.pending()))
		}
		s.settle(max(t.cover.past(t.pending(), t.pos), s.whole(text, t.pos-s.window)))
	}
	if last {
		t.finish()
		if t.blocked != math.MaxInt {
			return s.block(t.blocked)
		}
		s.settle(t.pos)
		s.ended = true
	}
	return s.goOn(nil)
}

// Keep says that only n bytes of the text of the last call go on, fewer than
// Read has let go: up to where a character starts. The text of the next call
// starts there: with 0 it is the same text once more, of which nothing is read
// twice, and with last all of it goes on after all.
func (s *Stream) Keep(n int) { s.gone = s.left + n }

// Owes reports whether a match has been found in what has not gone on of the text of
// the last call, whose marker is still to come.
func (s *Stream) Owes() bool {
	from, to := s.t.cover.next(s.gone, s.t.pos)
	return from < to
}

// Restart ends the run where it is, so the next call starts another one,
// whatever has become of the text of this one.
func (s *Stream) Restart() { s.ended = true }

// Fork returns a stream that has read what s has, and goes on without it: for a
// text that reads in two ways from there on.
func (s *Stream) Fork() *Stream {
	f := *s
	f.t = s.t.fork()
	return &f
}

// Ranges yields what a marker takes the place of in the text that goes on after
// the last call, in the order of the text. There is nothing to redact under an
// action other than redact.
func (s *Stream) Ranges() iter.Seq[Range] { return s.t.cover.ranges(s.left, s.gone) }

// Found returns how many detectors have found something so far.
func (s *Stream) Found() int { return len(s.t.hits) }

// Findings returns the first match of each detector that found something,
// in the order of config. The end of one may still grow while its run goes
// on.
func (s *Stream) Findings() []Finding { return s.t.set.findings(s.t.hits) }

// begin lets go of what has gone on, and starts the next run after the end of
// one.
func (s *Stream) begin() {
	if s.ended {
		s.t.reset()
		s.left, s.gone, s.settled, s.ended = 0, 0, 0, false
	}
	s.left = s.gone
	s.t.cover.drop(s.left)
}

// settle settles the text up to end. What becomes certain later has no part of
// it, so how the text was cut changes nothing.
func (s *Stream) settle(end int) {
	s.settled = max(s.settled, end)
	s.t.cover.floor = s.settled
}

// block ends the stream, of which the text up to end may go on.
func (s *Stream) block(end int) (int, error) {
	s.settle(end)
	s.over = true
	return s.goOn(ErrBlocked)
}

// goOn lets go on what is settled, and returns how many bytes that is, with err.
func (s *Stream) goOn(err error) (int, error) {
	s.gone = s.settled
	return s.gone - s.left, err
}

// whole returns the end of the character of the text that the byte at is in, or
// at when one starts there.
func (s *Stream) whole(text []byte, at int) int {
	for from := at - 1; from >= max(s.settled, at-utf8.UTFMax+1); from-- {
		if _, width := utf8.DecodeRune(text[from-s.left:]); from+width > at {
			return from + width
		}
	}
	return at
}
