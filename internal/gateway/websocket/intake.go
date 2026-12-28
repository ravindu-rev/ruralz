// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// loss says why the data of a message is not in what intake.next returns: the
// envelope was longer than the Node keeps one. It costs the session that the
// envelope names its message, and no other session anything
// (docs/architecture/07-multi-protocol.md "Envelope format").
type loss uint8

// Losses.
const (
	// lossLimit is an envelope over the read limit, which has room for every
	// message that a session may get.
	lossLimit loss = iota + 1
	// lossBudget is one for which the buffer budget had no bytes.
	lossBudget
)

const (
	// firstText is the size of the first buffer for the text of an envelope.
	// Buffers double from there, and those of up to idleText stay for the next
	// envelope: the reservation of an idle connection covers them.
	firstText = 4 << 10
	idleText  = stream.Reservation
)

// holder charges bytes to a stream beside its chunks, as stream.Stream does.
type holder interface {
	Reserve(n int) bool
	Release(n int)
	// Beside runs move, which copies a buffer of n bytes into the one that takes
	// its place, with the bytes of both charged.
	Beside(n int, move func())
}

// sizeOf returns what the memory of b takes, all of its capacity.
func sizeOf(b []byte) int { return int(jsonval.AllocSize(int64(cap(b)), false)) }

// intake reads the envelopes of one shared connection. What it holds of an
// envelope is reserved while it does, and it never waits for that: the messages
// of every other session are behind.
type intake struct {
	e     *Engine
	codec *codec
	limit int
	held  holder
	// buf has the text of the envelope that is being read, and all of its
	// capacity is charged to held. ahead is the byte behind a full buf.
	buf   []byte
	ahead [1]byte
}

// newIntake returns the intake of a connection whose sessions get messages of
// maxMessage bytes at most, which charges what it holds to held.
func (e *Engine) newIntake(maxMessage int64, held holder) *intake {
	return &intake{e: e, codec: newCodec(), limit: envelopeLimit(maxMessage), held: held}
}

// next reads m whole and returns the envelope in it, valid until done. An error
// is that of the connection, or of an Upstream that sent something else.
func (in *intake) next(m *Message) (envelope, error) {
	if !m.Text {
		return envelope{}, errBinary
	}
	in.buf = in.buf[:0]
	for {
		if len(in.buf) == cap(in.buf) {
			// Only a text that goes on needs more room.
			_, err := io.ReadFull(m, in.ahead[:])
			switch {
			case errors.Is(err, io.EOF):
				return in.codec.decode(in.buf)
			case err != nil:
				return envelope{}, err
			case !in.grow():
				return in.skim(m)
			}
			in.buf = append(in.buf, in.ahead[0])
		}
		n, err := m.Read(in.buf[len(in.buf):cap(in.buf)])
		in.buf = in.buf[:len(in.buf)+n]
		if errors.Is(err, io.EOF) {
			return in.codec.decode(in.buf)
		}
		if err != nil {
			return envelope{}, err
		}
	}
}

// done ends the use of what next returned last. Nothing refers to its text any
// more then, but for a buffer that is small enough to stay.
func (in *intake) done() {
	in.codec.done()
	if cap(in.buf) > idleText {
		in.drop()
	}
}

// grow doubles the room for the text, and reports false when it has all it may
// have, or the budget has no bytes for more.
func (in *intake) grow() bool {
	had := cap(in.buf)
	size := min(max(2*had, firstText), in.limit)
	if size == had || !in.held.Reserve(size-had) {
		return false
	}
	in.held.Beside(had, func() { in.buf = append(make([]byte, 0, size), in.buf...) })
	return true
}

// drop lets go of the text, and then of the bytes reserved for it.
func (in *intake) drop() {
	n := cap(in.buf)
	in.codec.done()
	in.buf = nil
	in.held.Release(n)
}

// skim reads the rest of m, whose text up to here is in buf and ahead, without
// keeping any of it, and returns whose message it is with the reason of its
// loss. The end of a session is short enough for all of it to be kept.
func (in *intake) skim(m *Message) (envelope, error) {
	var s skimmer
	n := len(in.buf) + len(in.ahead)
	s.add(in.buf)
	s.add(in.ahead[:])
	in.drop()
	piece := in.e.buffer()
	defer in.e.buffers.Put(piece)
	for {
		k, err := m.Read(piece.b[:])
		n += k
		s.add(piece.b[:k])
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return envelope{}, err
		}
	}
	e, err := s.envelope(in.codec)
	switch {
	case err != nil:
		return envelope{}, err
	case e.kind == kindMessage && n > in.limit:
		e.data, e.lost = payload{}, lossLimit
	case e.kind == kindMessage:
		e.data, e.lost = payload{}, lossBudget
	case n > in.limit:
		return envelope{}, fmt.Errorf("%w: %w", errEnvelope, errLimit)
	}
	return e, nil
}

const (
	// maxString is the longest text between the quotes of a string that a
	// skimmer keeps: that of a reason a close frame has room for, whichever of
	// its characters are escaped. Every other string of an envelope is shorter
	// but for the data.
	maxString = maxEscape * maxReason
	// maxSkimmed is the longest text that it keeps, twice what an envelope has
	// left with its longest strings.
	maxSkimmed = 2 << 10
)

// skimmer keeps of the text of an envelope, which it gets in pieces, what tells
// whose it is: the text of another one with the same members, in which a string
// longer than maxString is empty and a run of whitespace is one space. What was
// in such a string is not looked at. The zero skimmer is ready for a text.
type skimmer struct {
	text []byte
	// inside says that the text is in a string, whose own begins at from, and
	// escaped that a backslash stands before the next byte. long is set once the
	// string is an empty one.
	inside, escaped, long bool
	from                  int
	// blank says that the last byte was whitespace.
	blank bool
	// full is set once the text went over maxSkimmed: it is no envelope.
	full bool
}

// add reads the next piece of the text.
func (s *skimmer) add(b []byte) {
	for len(b) > 0 {
		if s.long && !s.escaped {
			// Only its end matters of the string any more.
			n := bytes.IndexAny(b, `"\`)
			if n < 0 {
				return
			}
			b = b[n:]
		}
		c := b[0]
		b = b[1:]
		blank := !s.inside && (c == ' ' || c == '\t' || c == '\n' || c == '\r')
		switch {
		case blank && s.blank:
		case blank:
			s.keep(' ')
		case s.inside && (s.escaped || c != '"'):
			s.escaped = !s.escaped && c == '\\'
			s.within(c)
		default:
			s.keep(c)
			if c == '"' {
				s.inside, s.long, s.from = !s.inside, false, len(s.text)
			}
		}
		s.blank = blank
	}
}

// within keeps c, a byte of the string that the text is in.
func (s *skimmer) within(c byte) {
	switch {
	case s.long:
	case len(s.text)-s.from == maxString:
		s.text, s.long = s.text[:s.from], true
	default:
		s.keep(c)
	}
}

// keep appends c to what is left of the text.
func (s *skimmer) keep(c byte) {
	if s.full = s.full || len(s.text) == maxSkimmed; !s.full {
		s.text = append(s.text, c)
	}
}

// envelope reads what is left of the text as an envelope of an Upstream, whose
// data is of no use.
func (s *skimmer) envelope(c *codec) (envelope, error) {
	if s.full {
		return envelope{}, fmt.Errorf("%w: %w", errEnvelope, errMember)
	}
	return c.decode(s.text)
}
