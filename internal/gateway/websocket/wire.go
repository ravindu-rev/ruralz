// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
)

// errClosing is what a read or a write of a hop returns once its session
// closes: whoever gets it has nothing left to do and nothing to say about how
// the session ends.
var errClosing = errors.New("websocket: the session closes")

// Violations of the protocol by a peer.
var (
	errReserved     = errors.New("websocket: a reserved bit or opcode")
	errMasking      = errors.New("websocket: a frame masked the wrong way for its sender")
	errControl      = errors.New("websocket: a control frame that is fragmented or too long")
	errContinuation = errors.New("websocket: a frame out of the order of its message")
	errLength       = errors.New("websocket: a payload length without a meaning")
	errCloseFrame   = errors.New("websocket: a close frame with a payload no close frame has")
	errText         = errors.New("websocket: a text message that is not UTF-8")
	errDeflate      = errors.New("websocket: a compressed message that does not decompress")
)

// peerCause is what a peer did that ends the use of its hop.
type peerCause uint8

const (
	// peerClosed: its close frame came.
	peerClosed peerCause = iota + 1
	// peerBroke: it broke the protocol.
	peerBroke
	// peerGone: its connection ended without a close frame.
	peerGone
	// peerRefuses: a write to it failed. What it sent before may still wait to
	// be read, its close frame included.
	peerRefuses
)

// peerError is why a hop is of no more use to its session. It does not unwrap
// to err: a reader of a message would take the io.EOF of a lost connection for
// the message's end.
type peerError struct {
	cause peerCause
	// close is what the peer's close frame said, or what answers its
	// violation.
	close Close
	err   error
}

// Error implements error.
func (e *peerError) Error() string {
	switch e.cause {
	case peerClosed:
		return fmt.Sprintf("websocket: the peer closed with %d", e.close.Code)
	case peerBroke:
		return e.err.Error()
	case peerRefuses:
		return fmt.Sprintf("websocket: writing to the peer: %v", e.err)
	default:
		return fmt.Sprintf("websocket: the connection of the peer ended: %v", e.err)
	}
}

// fromHop reports whether err is how a hop ended, or that its session closes,
// and not a failure of what was read from it.
func fromHop(err error) bool {
	var peer *peerError
	return errors.As(err, &peer) || errors.Is(err, errClosing)
}

// wire is the way in of one hop: it reads the frames of the peer off the
// connection, answers those that belong to the hop alone, ping, pong and
// close, and holds the peer to the protocol. The frames of a message it hands
// on, to the library that puts messages together, but cut to what has
// arrived: each holds no more than the bytes src has, so whoever reads the
// message gets every byte as it comes and waits only between two of those
// frames. A message that is not allowed to begin, because its session closes,
// stays unread.
type wire struct {
	src *bufio.Reader
	// client says that the peer is a client, whose frames are masked; those
	// of a server are not.
	client bool
	// deflate says that the hop agreed on permessage-deflate.
	deflate bool
	// pong answers a ping whose payload is p, which is valid during the call
	// only.
	pong func(p []byte)
	// gate lets a message begin.
	gate *gate

	// bytes counts what was read of the connection.
	bytes atomic.Int64
	// closing has whoever reads leave the wire to drain, with what it finds
	// unread.
	closing atomic.Bool
	// held is set while the message last begun is in hand.
	held atomic.Bool
	// compressed says whether the message being handed on is, and pausing
	// that whoever reads on behind the bytes handed on last may have to wait for
	// another fragment, so that what it has of the message goes on first.
	compressed, pausing atomic.Bool

	// mu is held by whoever reads, also while it waits for the peer.
	mu sync.Mutex
	// end is why nothing more is handed on, nil while the peer sends.
	end *peerError
	// over is set once the peer said goodbye or its connection ended, and lost
	// once what follows cannot be cut into frames any more.
	over, lost bool

	// rest is how many bytes of the peer's data frame are still to come, fin
	// that it is its message's last, and key what masks the next of them.
	rest int64
	fin  bool
	key  [keySize]byte
	// open says that a message began and its end was not handed on, and op is
	// the opcode of the next frame handed on.
	open bool
	op   byte

	// head is what is left to hand on of a frame's header, which room holds,
	// and chunk how many bytes of its payload follow.
	head  []byte
	room  [headerSize]byte
	chunk int
	ctl   [maxControl]byte
}

// Read implements io.Reader for the library: it hands on the next bytes of a
// frame. Its error is a *peerError, or errClosing.
func (w *wire) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for {
		switch {
		case w.end != nil:
			return 0, w.end
		case w.closing.Load():
			return 0, errClosing
		case len(w.head) > 0:
			n := copy(p, w.head)
			w.head = w.head[n:]
			return n, nil
		case w.chunk > 0:
			// These bytes are in src, so this waits for nothing.
			n, err := w.src.Read(p[:min(len(p), w.chunk)])
			w.chunk -= n
			w.rest -= int64(n)
			w.bytes.Add(int64(n))
			return n, err
		}
		if err := w.next(); err != nil {
			return 0, err
		}
	}
}

// next readies the next frame to hand on, once there is something to put in
// it: bytes of a message, or its end.
func (w *wire) next() error {
	for {
		switch {
		case w.rest > 0:
			if err := w.await(1); err != nil {
				return err
			}
			w.hand(int(min(w.rest, int64(w.src.Buffered()), math.MaxUint16)))
			return nil
		case w.open && w.fin:
			w.hand(0)
			return nil
		}
		if err := w.frame(); err != nil {
			return err
		}
	}
}

// hand readies the frame that hands on the next n bytes of the peer's data
// frame.
func (w *wire) hand(n int) {
	whole := int64(n) == w.rest
	first := w.op
	if whole && w.fin {
		first |= finBit
		w.open = false
	}
	w.op = opContinuation
	w.pausing.Store(w.pauses(n))
	w.chunk = n
	if !w.client {
		w.head = putHeader(w.room[:], first, n, nil)
		return
	}
	w.head = putHeader(w.room[:], first, n, &w.key)
	turned := w.key
	for i := range turned {
		w.key[i] = turned[(i+n)%keySize]
	}
}

// pauses reports whether whoever reads on behind the next n bytes of a fragment
// may have to wait for another one. An uncompressed fragment has more to read
// until it ends, but what is left of a compressed one may decompress to nothing.
// So only the end of the message is enough for a compressed one, and any
// fragment that is not empty for another, if src has it whole. A control frame
// in between is answered first, which takes as long as the peer likes.
func (w *wire) pauses(n int) bool {
	switch {
	case int64(n) < w.rest:
		return w.compressed.Load()
	case w.fin:
		return false
	}
	b, _ := w.src.Peek(w.src.Buffered())
	for b = b[n:]; len(b) >= 2; {
		h := head{first: b[0], second: b[1]}
		at := h.size()
		if h.first&controlBit != 0 || len(b) < at {
			return true
		}
		size, ok := h.length(b)
		if !ok || size > int64(len(b)-at) {
			return true
		}
		if last := h.first&finBit != 0; last || size > 0 {
			return !last && w.compressed.Load()
		}
		// An empty fragment hands nothing on.
		b = b[at:]
	}
	return true
}

// await waits until n bytes of the connection are in src. It takes none of
// them, so once the session closes they stay for drain.
func (w *wire) await(n int) error {
	if w.src.Buffered() >= n {
		return nil
	}
	_, err := w.src.Peek(n)
	switch {
	case w.closing.Load():
		return errClosing
	case err != nil:
		return w.gone(err)
	}
	return nil
}

// frame reads the header of the peer's next frame, and a control frame whole.
func (w *wire) frame() error {
	if err := w.await(2); err != nil {
		return err
	}
	b, _ := w.src.Peek(2)
	h := head{first: b[0], second: b[1]}
	if err := w.allowed(h); err != nil {
		return w.broke(CodeProtocol, err)
	}
	if h.first&controlBit != 0 {
		return w.control(h)
	}
	if err := w.await(h.size()); err != nil {
		return err
	}
	b, _ = w.src.Peek(h.size())
	n, ok := h.length(b)
	if !ok {
		w.lost = true
		return w.broke(CodeProtocol, errLength)
	}
	if !w.open {
		if !w.gate.enter() {
			return errClosing
		}
		w.held.Store(true)
		w.open, w.op = true, h.first&opBits
		w.compressed.Store(h.first&zipBit != 0)
	}
	w.rest, w.fin = n, h.first&finBit != 0
	w.take(h)
	return nil
}

// allowed returns how the header h breaks the protocol, nil when it does not
// (RFC 6455 sections 5.1, 5.2, 5.4 and 5.5; RFC 7692 section 6).
func (w *wire) allowed(h head) error {
	op := h.first & opBits
	switch {
	case h.first&rsvBits != 0:
		return errReserved
	case (h.second&maskBit != 0) != w.client:
		return errMasking
	case h.first&zipBit != 0 && (!w.deflate || op != opText && op != opBinary):
		return errReserved
	}
	switch op {
	case opContinuation:
		if !w.open {
			return errContinuation
		}
	case opText, opBinary:
		if w.open {
			return errContinuation
		}
	case opClose, opPing, opPong:
		if h.first&finBit == 0 || h.second&lengthBits > maxControl {
			return errControl
		}
	default:
		return errReserved
	}
	return nil
}

// control reads the control frame whose header is h and does what it asks for.
func (w *wire) control(h head) error {
	n := int(h.second & lengthBits)
	if err := w.await(h.size() + n); err != nil {
		return err
	}
	w.take(h)
	p := w.ctl[:n]
	_, _ = io.ReadFull(w.src, p) // src has them
	w.bytes.Add(int64(n))
	if w.client {
		mask(p, w.key)
	}
	switch h.first & opBits {
	case opPing:
		w.pong(p)
	case opClose:
		w.over = true
		c, bad := readClose(p)
		if bad != 0 {
			return w.broke(bad, errCloseFrame)
		}
		w.end = &peerError{cause: peerClosed, close: c}
		return w.end
	default:
		// A pong answers nothing the Node sent, and is allowed all the same.
	}
	return nil
}

// head is the first two bytes of a frame.
type head struct{ first, second byte }

// size returns what the header takes in all.
func (h head) size() int {
	n := 2
	switch h.second & lengthBits {
	case length16:
		n += 2
	case length64:
		n += 8
	}
	if h.second&maskBit != 0 {
		n += keySize
	}
	return n
}

// length returns the payload length of the frame whose header h is, which b
// begins with whole, and false for one no frame can have.
func (h head) length(b []byte) (int64, bool) {
	switch n := h.second & lengthBits; n {
	case length16:
		return int64(binary.BigEndian.Uint16(b[2:])), true
	case length64:
		high, low := binary.BigEndian.Uint32(b[2:]), binary.BigEndian.Uint32(b[6:])
		return int64(high)<<32 | int64(low), high <= math.MaxInt32
	default:
		return int64(n), true
	}
}

// take takes the header h off src, which has it whole, with the key in it.
func (w *wire) take(h head) {
	n := h.size()
	if h.second&maskBit != 0 {
		b, _ := w.src.Peek(n)
		copy(w.key[:], b[n-keySize:])
	}
	_, _ = w.src.Discard(n)
	w.bytes.Add(int64(n))
}

// done lets go of the message last begun, once its reader is through with it.
func (w *wire) done() {
	if w.held.Swap(false) {
		w.gate.leave()
	}
}

// broke ends what the wire hands on: the peer broke the protocol with err,
// which code answers. A frame that is not allowed stays unread.
func (w *wire) broke(code Code, err error) error {
	w.end = &peerError{cause: peerBroke, close: Close{Code: code}, err: err}
	return w.end
}

// gone ends what the wire hands on: the peer's connection ended with err.
func (w *wire) gone(err error) error {
	w.over = true
	w.end = &peerError{cause: peerGone, err: err}
	return w.end
}

// drain reads on for a hop that closes and drops what comes, until the
// peer's close frame, or with eof the end of its connection. It takes over
// from whoever still waits for the peer in Read, which gets nothing more from
// then on.
func (w *wire) drain(eof bool) {
	w.closing.Store(true)
	w.mu.Lock()
	defer w.mu.Unlock()
	for !w.over {
		if w.lost {
			_ = w.drop(math.MaxInt64)
			break
		}
		if w.drop(w.rest) != nil {
			break
		}
		w.rest = 0
		w.skip()
	}
	if eof {
		_ = w.drop(math.MaxInt64)
	}
}

// skip reads the header of the next frame, whatever it says, for drain to
// drop its payload. After the peer's goodbye, or the end of its connection,
// the wire is over.
func (w *wire) skip() {
	b, err := w.src.Peek(2)
	if err != nil {
		w.over = true
		return
	}
	h := head{first: b[0], second: b[1]}
	if b, err = w.src.Peek(h.size()); err != nil {
		w.over = true
		return
	}
	n, ok := h.length(b)
	w.take(h)
	w.rest, w.lost = n, !ok
	if h.first&opBits == opClose {
		w.over = true
		_ = w.drop(n)
	}
}

// drop takes n bytes off the connection.
func (w *wire) drop(n int64) error {
	for n > 0 {
		k, err := w.src.Discard(int(min(n, math.MaxInt32)))
		w.bytes.Add(int64(k))
		n -= int64(k)
		if err != nil {
			w.over = true
			return err
		}
	}
	return nil
}
