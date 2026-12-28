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

// relay is one direction of a direct session: it passes the messages of one
// peer on to the other, one at a time, so a peer that takes nothing stops the
// reads of the other and TCP pushes back
// (docs/architecture/07-multi-protocol.md "Backpressure and per-message
// Policies").
type relay struct {
	from, to *Conn
	// half passes each message through the onChunk Policies of its direction,
	// whole; without one a message is copied as it comes and never held whole.
	half *stream.Half
	// count is how many messages came whole.
	count int64
}

// run is the Task of the direction.
func (r *relay) run(ctx context.Context) End {
	pass := r.copy
	if r.half != nil {
		pass = r.chunk
	}
	for {
		m, err := r.from.Next(ctx)
		if err != nil {
			return endOf(r.from, err)
		}
		if e, more := pass(ctx, m); !more {
			return e
		}
	}
}

// endOf returns how the session ends after err, the error of c or of the
// messages it reads.
func endOf(c *Conn, err error) End {
	if c.upstream {
		return UpstreamEnd(err)
	}
	return ClientEnd(err)
}

// copy passes m on as it comes: as one frame when it fits in one, else in
// pieces. What its sender sends as a fragment goes on without a wait for the
// next one. Those that are there already go with it where that takes no wait
// either, so a sender of many small ones does not cost a write for each. more is
// false once the session ends, with e.
func (r *relay) copy(ctx context.Context, m *Message) (e End, more bool) {
	w := &r.to.out
	if err := w.begin(ctx, m.Text); err != nil {
		return endOf(r.to, err), false
	}
	defer w.finish()
	buf := r.to.e.buffer()
	defer r.to.e.buffers.Put(buf)
	// One byte more than a piece tells whether it is the last one.
	room := buf.b[headerSize : headerSize+pieceSize+1]
	for n := 0; ; {
		k, err := m.Read(room[n:])
		n += k
		if errors.Is(err, io.EOF) {
			r.count++
			if err := w.piece(buf.b[:headerSize+n], true); err != nil {
				return endOf(r.to, err), false
			}
			return End{}, true
		}
		if err != nil {
			return endOf(r.from, err), false
		}
		if n == len(room) {
			next := room[pieceSize]
			if err := w.piece(buf.b[:headerSize+pieceSize], false); err != nil {
				return endOf(r.to, err), false
			}
			room[0], n = next, 1
		}
		if n > 0 && r.from.in.pausing.Load() {
			if err := w.piece(buf.b[:headerSize+n], false); err != nil {
				return endOf(r.to, err), false
			}
			n = 0
		}
	}
}

// chunk passes m on through the onChunk Policies. more is false once the
// session ends, with e.
func (r *relay) chunk(ctx context.Context, m *Message) (e End, more bool) {
	b, err := r.half.Read(ctx, m, -1)
	if err != nil {
		return endOf(r.from, err), false
	}
	defer r.half.Done()
	r.count++
	out, stop := r.half.Run(ctx, stream.Piece{Data: b})
	if out != nil {
		if m.Text && !same(out, b) && !utf8.Valid(out) {
			return streamEnd(errcode.Wrap(codeResult, errText)), false
		}
		if err := r.to.Write(ctx, m.Text, out); err != nil {
			return endOf(r.to, err), false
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
