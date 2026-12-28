// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// codeResult is a Policy that made of a text message what is no text.
const codeResult = "RZ-PLG-007"

// sink is what the messages of a session go to, one at a time.
type sink interface {
	// Write writes b, which it leaves as it is, as a message of text, which the
	// caller knows to be UTF-8, or of bytes, and returns once it is done with b.
	// ctx ends the wait for that.
	Write(ctx context.Context, text bool, b []byte) error
	// endOf returns how the session ends after err, an error of Write.
	endOf(err error) End
}

// relay is one direction of a session: it passes the messages of one peer on to
// the other, one at a time, so a peer that takes nothing stops the reads of the
// other and TCP pushes back (docs/architecture/07-multi-protocol.md
// "Backpressure and per-message Policies").
type relay struct {
	from *Conn
	to   sink
	// half passes each message through the onChunk Policies of its direction,
	// whole; without one a message is copied as it comes and never held whole,
	// which only a hop takes. scratch then reserves what a compressed one takes, on a
	// session that has them.
	half, scratch *stream.Half
	// count is how many messages came whole.
	count int64
}

// run is the Task of the direction.
func (r *relay) run(ctx context.Context) End {
	pass := r.chunk
	if to, ok := r.to.(*Conn); ok && r.half == nil {
		pass = func(ctx context.Context, m *Message) (End, bool) { return r.copy(ctx, m, to) }
	}
	for {
		m, err := r.from.Next(ctx)
		if err != nil {
			return r.from.endOf(err)
		}
		if e, more := pass(ctx, m); !more {
			return e
		}
	}
}

// endOf implements sink, for an error of the hop or of the messages it reads.
func (c *Conn) endOf(err error) End {
	if c.upstream {
		return UpstreamEnd(err)
	}
	return ClientEnd(err)
}

// copy passes m on to the hop to as it comes: as one frame when it fits in one,
// else in pieces. What its sender sends as a fragment goes on without a wait for
// the next one. Those that are there already go with it where that takes no wait
// either, so a sender of many small ones does not cost a write for each. more is
// false once the session ends, with e.
func (r *relay) copy(ctx context.Context, m *Message, to *Conn) (e End, more bool) {
	if r.scratch != nil {
		done, err := m.reserve(ctx, r.scratch)
		if err != nil {
			return r.from.endOf(err), false
		}
		defer done()
	}
	w := &to.out
	if err := w.begin(ctx, m.Text); err != nil {
		return to.endOf(err), false
	}
	defer w.finish()
	buf := to.e.buffer()
	defer to.e.buffers.Put(buf)
	// One byte more than a piece tells whether it is the last one.
	room := buf.b[headerSize : headerSize+pieceSize+1]
	for n := 0; ; {
		k, err := m.Read(room[n:])
		n += k
		if errors.Is(err, io.EOF) {
			r.count++
			if err := w.piece(buf.b[:headerSize+n], true); err != nil {
				return to.endOf(err), false
			}
			return End{}, true
		}
		if err != nil {
			return r.from.endOf(err), false
		}
		if n == len(room) {
			next := room[pieceSize]
			if err := w.piece(buf.b[:headerSize+pieceSize], false); err != nil {
				return to.endOf(err), false
			}
			room[0], n = next, 1
		}
		if n > 0 && r.from.in.pausing.Load() {
			if err := w.piece(buf.b[:headerSize+n], false); err != nil {
				return to.endOf(err), false
			}
			n = 0
		}
	}
}

// chunk passes m on through the onChunk Policies. more is false once the
// session ends, with e.
func (r *relay) chunk(ctx context.Context, m *Message) (e End, more bool) {
	b, err := m.Hold(ctx, r.half)
	if err != nil {
		return r.from.endOf(err), false
	}
	defer r.half.Done()
	r.count++
	return pass(ctx, r.half, m.Text, b, r.to)
}

// pass passes b, a message that is whole and reserved, through the onChunk
// Policies of h and writes what they left of it to to. h is done with it only
// once the caller says so. more is false once the session ends, with e.
func pass(ctx context.Context, h *stream.Half, text bool, b []byte, to sink) (e End, more bool) {
	out, stop := h.Run(ctx, stream.Piece{Data: b})
	if out != nil {
		if text && !same(out, b) && !utf8.Valid(out) {
			return streamEnd(errcode.Wrap(codeResult, errText)), false
		}
		if err := to.Write(ctx, text, out); err != nil {
			return to.endOf(err), false
		}
	}
	if stop != nil {
		return streamEnd(stop), false
	}
	return End{}, true
}

// same reports whether a and b are the same memory.
func same(a, b []byte) bool {
	return len(a) == len(b) && (len(a) == 0 || &a[0] == &b[0])
}
