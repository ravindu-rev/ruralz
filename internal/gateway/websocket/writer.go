// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"crypto/rand"
	"io"
	"sync"
	"sync/atomic"
)

const (
	// pieceSize is the most of a message one frame carries: a longer message
	// goes out in fragments, so a control frame never waits for more than
	// one of them, and the write bound times each on its own.
	pieceSize = 32 << 10
	// minDeflate is the size from which a message is worth compressing, that
	// of the library for messages without context takeover.
	minDeflate = 512
)

// writer is the way out of one hop: it frames what goes to the peer. Any
// goroutine may write a message or ask for a control frame. The frames of two
// messages never mix, and a control frame goes out between two frames of a
// message, written by whoever is at one. Once a close frame waits to go out,
// no message does any more.
type writer struct {
	e   *Engine
	dst io.Writer
	// masks says that the peer is a server, which gets masked frames.
	masks bool
	// window is the bits of the LZ77 window a message may be compressed in, 0
	// for a hop that did not agree on permessage-deflate.
	window int
	bound  bound

	// bytes counts what was written to the connection.
	bytes atomic.Int64

	// turn is taken by the goroutine whose message goes out. op is the
	// opcode of its next frame and zip says that it is compressed; the turn
	// guards both.
	turn chan struct{}
	op   byte
	zip  bool

	// mu is held for one frame at a time. It guards err, what every write
	// fails with since one did, key and the memory control frames are written
	// from, and settled, whether sent is closed.
	mu      sync.Mutex
	err     error
	key     [keySize]byte
	ctl     [headerSize + maxControl]byte
	settled bool
	// sent is closed once the close frame went out, or cannot.
	sent chan struct{}

	// asked guards what control frames wait: a pong with the first pongLen
	// bytes of pong while ponging is set, so the latest ping is answered when
	// several came during one frame, and the close frame with the payload
	// bye. quiet is set once none goes out any more.
	asked   sync.Mutex
	pong    [maxControl]byte
	pongLen int
	ponging bool
	bye     []byte
	quiet   bool
}

// begin takes the turn for a message, waiting until ctx ends for the one that
// goes out to be over. The caller ends its own with finish.
func (w *writer) begin(ctx context.Context, text bool) error {
	select {
	case w.turn <- struct{}{}:
	default:
		select {
		case w.turn <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	w.op = opcode(text)
	return nil
}

// finish gives the turn back.
func (w *writer) finish() { <-w.turn }

// piece writes the next piece of the message whose turn it is, its last one
// or not. It is what follows the first headerSize bytes of b, at most
// pieceSize, and the writer may change all of b. A message that is short, or
// whose pieces are not compressed on a hop that can, goes out as it is. piece
// returns once the connection took it: with a *peerError when it did not, and
// with errClosing when the hop closes.
func (w *writer) piece(b []byte, last bool) error {
	first := w.op
	if first != opContinuation {
		w.zip = w.window > 0 && (!last || len(b)-headerSize >= minDeflate)
		if w.zip {
			first |= zipBit
		}
		w.op = opContinuation
	}
	if last {
		first |= finBit
	}
	if !w.zip {
		return w.data(first, b)
	}
	out := w.e.buffer()
	defer w.e.buffers.Put(out)
	return w.data(first, w.e.deflate(out.b[:headerSize], b[headerSize:], w.window, last))
}

// data writes a frame of a message, as frame does, and then the control
// frames that waited for it.
func (w *writer) data(first byte, b []byte) error {
	w.mu.Lock()
	var err error
	if w.closing() {
		err = errClosing
	} else {
		err = w.frame(first, b)
	}
	w.controls()
	w.mu.Unlock()
	w.flush()
	return err
}

// frame writes one frame: its first byte, then the payload that follows the
// first headerSize bytes of b, which the header takes the end of. The caller
// holds mu.
func (w *writer) frame(first byte, b []byte) error {
	if w.err != nil {
		return w.err
	}
	payload := b[headerSize:]
	var key *[keySize]byte
	if w.masks {
		// Read never fails: it crashes the process instead.
		_, _ = rand.Read(w.key[:])
		mask(payload, w.key)
		key = &w.key
	}
	h := putHeader(b[:headerSize], first, len(payload), key)
	w.bound.begin()
	n, err := w.dst.Write(b[headerSize-len(h):])
	w.bound.end()
	w.bytes.Add(int64(n))
	if err != nil {
		// The peer may have a part of the frame, so nothing can follow it.
		w.err = &peerError{cause: peerRefuses, err: err}
		w.settle()
	}
	return w.err
}

// settle closes sent, once. The caller holds mu.
func (w *writer) settle() {
	if !w.settled {
		w.settled = true
		close(w.sent)
	}
}

// closing reports whether a close frame waits or went out.
func (w *writer) closing() bool {
	w.asked.Lock()
	defer w.asked.Unlock()
	return w.bye != nil
}

// answer has a pong with the payload p go out, unless the hop closes.
func (w *writer) answer(p []byte) {
	w.note(p)
	w.flush()
}

// note has a pong with the payload p wait for the next frame or flush, unless
// the hop closes.
func (w *writer) note(p []byte) {
	w.asked.Lock()
	defer w.asked.Unlock()
	if w.bye == nil {
		w.pongLen, w.ponging = copy(w.pong[:], p), true
	}
}

// close has the close frame that says c go out, the first one asked for, and
// returns the channel that is closed once it went out or cannot. Nothing of a
// message follows from then on.
func (w *writer) close(c Close) <-chan struct{} {
	w.asked.Lock()
	if w.bye == nil {
		w.bye = c.payload()
	}
	w.asked.Unlock()
	w.flush()
	return w.sent
}

// flush writes the control frames that wait, unless a goroutine is at a
// frame, which writes them behind it.
func (w *writer) flush() {
	for w.waiting() && w.mu.TryLock() {
		w.controls()
		w.mu.Unlock()
	}
}

// waiting reports whether a control frame waits.
func (w *writer) waiting() bool {
	w.asked.Lock()
	defer w.asked.Unlock()
	return !w.quiet && (w.ponging || w.bye != nil)
}

// controls writes the control frames that wait: the pong, then the close
// frame, the last frame of all. The caller holds mu.
func (w *writer) controls() {
	for {
		first, n := w.nextControl()
		if first == 0 {
			return
		}
		_ = w.frame(first, w.ctl[:headerSize+n])
		if first == finBit|opClose {
			w.settle()
		}
	}
}

// nextControl puts the payload of the next control frame in ctl and returns
// its first byte and the payload's length, or 0 when none waits.
func (w *writer) nextControl() (first byte, n int) {
	w.asked.Lock()
	defer w.asked.Unlock()
	switch {
	case w.quiet:
		return 0, 0
	case w.ponging:
		w.ponging = false
		return finBit | opPong, copy(w.ctl[headerSize:], w.pong[:w.pongLen])
	case w.bye != nil:
		w.quiet = true
		return finBit | opClose, copy(w.ctl[headerSize:], w.bye)
	default:
		return 0, 0
	}
}
