// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bufio"
	"compress/flate"
	"errors"
	"io"
)

// tailSize is what permessage-deflate takes off the end of a compressed
// message and its reader puts back (RFC 7692 sections 7.2.1 and 7.2.2): the
// length fields of the empty block that ends it.
const tailSize = 4

// inflateTail is what a compressed message is read with behind its payload:
// what permessage-deflate took off its end, and an empty last block, so the
// decompressor comes to an end of its own.
const inflateTail = "\x00\x00\xff\xff\x01\x00\x00\xff\xff"

// inflating is what an inflater takes, with what it looks back at. It is reserved
// while a compressed message is read (Message.Hold).
const inflating = 48 << 10

// deflater compresses the pieces of messages. It takes over a megabyte, so
// the Engine has few of them, each lent for one piece at a time.
type deflater struct {
	fw *flate.Writer
	// out is what the last piece came to.
	out []byte
}

// newDeflater returns a deflater.
func newDeflater() *deflater {
	d := &deflater{out: make([]byte, 0, bufferSize)}
	// NewWriter fails for a level that does not exist only.
	d.fw, _ = flate.NewWriter(d, flate.BestSpeed)
	return d
}

// Write implements io.Writer for the compressor.
func (d *deflater) Write(p []byte) (int, error) {
	d.out = append(d.out, p...)
	return len(p), nil
}

// piece returns b, the next piece of a message, its last one or not, compressed
// in a window of 1<<window bytes, until the next call. No piece refers to one
// before it, and neither does a part of one that is as long as the window, which is
// what keeps to a window smaller than the compressor's.
func (d *deflater) piece(b []byte, window int, last bool) []byte {
	d.out = d.out[:0]
	if len(b) == 0 {
		// What is left of an empty block without its length fields.
		d.out = append(d.out, 0)
		return d.out
	}
	for len(b) > 0 {
		n := min(len(b), 1<<window)
		d.fw.Reset(d)
		// Neither fails, since Write above does not.
		_, _ = d.fw.Write(b[:n])
		_ = d.fw.Flush()
		b = b[n:]
	}
	if last {
		return d.out[:len(d.out)-tailSize]
	}
	return d.out
}

// inflater decompresses one message at a time as it is read. It is an
// io.Reader of the message.
type inflater struct {
	// in is what fl reads from: byte for byte, so that it takes nothing that
	// follows a last block.
	in *bufio.Reader
	fl io.ReadCloser
	// src is the payload of the message, begun and ended say that it had a
	// byte and is over, and tail is what is left of what follows it.
	src          io.Reader
	begun, ended bool
	tail         string
}

// payloadReader is the inflater as what its decompressor reads: the payload
// of the message and the tail behind it.
type payloadReader struct{ f *inflater }

// newInflater returns an inflater, for reset.
func newInflater() *inflater {
	f := &inflater{}
	f.in = bufio.NewReader(payloadReader{f})
	f.fl = flate.NewReader(f.in)
	return f
}

// reset readies f for the message with the payload src; nil lets go of the
// one before.
func (f *inflater) reset(src io.Reader) {
	f.src, f.begun, f.ended, f.tail = src, false, false, inflateTail
	f.in.Reset(payloadReader{f})
	f.restart()
}

// restart has the decompressor begin at what in reads next, with nothing to
// refer back to.
func (f *inflater) restart() {
	if r, ok := f.fl.(flate.Resetter); ok {
		// Reset fails for no input there is here: it takes no dictionary.
		_ = r.Reset(f.in, nil)
	}
}

// Read implements io.Reader for the decompressor.
func (r payloadReader) Read(p []byte) (int, error) {
	f := r.f
	if !f.ended {
		n, err := f.src.Read(p)
		f.begun = f.begun || n > 0
		if !errors.Is(err, io.EOF) {
			return n, err
		}
		f.ended = true
		if n > 0 {
			return n, nil
		}
	}
	if !f.begun || f.tail == "" {
		return 0, io.EOF
	}
	n := copy(p, f.tail)
	f.tail = f.tail[n:]
	return n, nil
}

// Read implements io.Reader: it returns the message decompressed, io.EOF at
// its end, errDeflate for one that is no such message, and the error of the
// payload.
func (f *inflater) Read(p []byte) (int, error) {
	for {
		n, err := f.fl.Read(p)
		switch {
		case n > 0 || err == nil:
			return n, nil
		case f.ended && !f.begun:
			// A message without a payload is empty, though its sender should
			// have said so with an empty block.
			return 0, io.EOF
		case errors.Is(err, io.EOF):
		case fromHop(err):
			return 0, err
		default:
			return 0, errDeflate
		}
		// A last block ends the message, or, where the sender flushes with
		// one, a part of it (RFC 7692 section 7.2.3.4): another block then
		// follows in the payload.
		if more, err := f.more(); err != nil {
			return 0, err
		} else if !more {
			return 0, io.EOF
		}
		f.restart()
	}
}

// more reports whether the payload goes on behind the block that was read
// last. It waits for the payload only while nothing of what follows is there.
func (f *inflater) more() (bool, error) {
	for {
		// What in holds of the tail lies behind all it holds of the payload.
		if f.in.Buffered() > len(inflateTail)-len(f.tail) {
			return true, nil
		}
		if f.ended {
			return false, nil
		}
		if _, err := f.in.Peek(1); err != nil {
			return false, err
		}
	}
}
