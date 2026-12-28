// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// prefixBytes is the size of what stands before each message of an enveloped
	// call: a byte of flags and the length of the message.
	prefixBytes = 5
	// flagCompressed is the flag of a message that is compressed. It is the only
	// one that a client may set, in every protocol.
	flagCompressed = 1
)

// source is the body of a request. It remembers how it ended, which its readers
// say in words of their own.
type source struct {
	r io.Reader
	// ended is set once the client ended the body, and err once it broke off.
	ended bool
	err   error
}

// Read implements io.Reader.
func (s *source) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	switch {
	case errors.Is(err, io.EOF):
		s.ended = true
	case err != nil:
		s.err = err
	}
	return n, err
}

// inflating is what a gzip reader takes, with what it looks back at. It is charged
// while a message is read that is compressed.
const inflating = 48 << 10

// envelopes reads the messages of an enveloped call. next goes to the next one,
// whose bytes, decompressed, Read then returns until io.EOF. Nothing of a message
// is held but what a gzip reader looks back at (inflating), so a message counts for
// what it decompresses to, while it does.
//
// An error is a fault when the client broke the protocol, and otherwise the one
// that broke the request off.
type envelopes struct {
	body source
	lib  *Library
	// gzip tells that the client says how it compresses.
	gzip bool
	// up tells that the messages are those of the Upstream: what is wrong with one is
	// no fault of the client.
	up bool

	head [prefixBytes]byte
	// rest is how much of the current message is still to come, as it was sent, and
	// zipped tells that it is compressed. z decompresses it from its first byte to its
	// last, after which read is set.
	rest         int64
	zipped, read bool
	z            *gzip.Reader
}

// next goes to the next message and returns its length, -1 for one that is
// compressed. It returns io.EOF when the client ended its messages.
func (e *envelopes) next() (int64, error) {
	switch _, err := io.ReadFull(&e.body, e.head[:]); {
	case err == nil:
	case e.body.err != nil:
		return 0, e.body.err
	case errors.Is(err, io.EOF):
		return 0, io.EOF
	default:
		return 0, errCutShort()
	}
	flags := e.head[0]
	switch {
	case flags > flagCompressed:
		return 0, malformed("a message has flags that the protocol does not define")
	case flags == flagCompressed && !e.gzip:
		return 0, malformed("a message is compressed, and the call does not say how")
	}
	e.rest = int64(binary.BigEndian.Uint32(e.head[1:]))
	e.zipped, e.read = flags == flagCompressed && e.rest > 0, false
	if e.zipped {
		return -1, nil
	}
	return e.rest, nil
}

// Read implements io.Reader for the current message.
func (e *envelopes) Read(p []byte) (int, error) {
	switch {
	case !e.zipped:
		n, err := (*section)(e).Read(p)
		return n, e.judge(err)
	case e.read:
		return 0, io.EOF
	case e.z == nil:
		e.z = e.lib.inflater()
		if err := e.z.Reset((*section)(e)); err != nil {
			return 0, e.judge(err)
		}
	}
	n, err := e.z.Read(p)
	if errors.Is(err, io.EOF) {
		e.read = true
		e.release()
	}
	return n, e.judge(err)
}

// judge returns err, with which a read of a message ended, in the words of the
// Node.
func (e *envelopes) judge(err error) error {
	switch {
	case err == nil:
		return nil
	case e.body.err != nil:
		return e.body.err
	case errors.Is(err, io.EOF):
		return io.EOF
	case e.up:
		return fmt.Errorf("grpc: decompress a message of the Upstream: %w", err)
	case e.body.ended && e.rest > 0:
		return errCutShort()
	default:
		return malformed("a message is no gzip, as the call says it is")
	}
}

// errCutShort is the fault of a request that ends where more of a message has to
// come.
func errCutShort() error { return malformed("the request ends inside a message") }

// release gives back what the messages were decompressed with, once nobody reads
// them any more.
func (e *envelopes) release() {
	if e.z != nil {
		e.lib.keep(e.z)
		e.z = nil
	}
}

// section is what the client sent of the current message.
type section envelopes

// Read implements io.Reader.
func (s *section) Read(p []byte) (int, error) {
	if s.rest == 0 {
		return 0, io.EOF
	}
	n, err := s.body.Read(p[:min(int64(len(p)), s.rest)])
	s.rest -= int64(n)
	if errors.Is(err, io.EOF) {
		err = nil
		if s.rest > 0 {
			err = io.ErrUnexpectedEOF
		}
	}
	return n, err
}

// only reads the current message of a call that has one, whose end is the end of
// the request too.
type only struct{ *envelopes }

// Read implements io.Reader.
func (o only) Read(p []byte) (int, error) {
	n, err := o.envelopes.Read(p)
	if errors.Is(err, io.EOF) {
		err = o.last()
	}
	return n, err
}

// last returns io.EOF when no message follows the current one.
func (e *envelopes) last() error {
	if _, err := e.next(); err != nil {
		return err
	}
	if e.zipped {
		// One that is no message at all is another fault.
		if _, err := gzip.NewReader((*section)(e)); err != nil {
			return e.judge(err)
		}
	}
	return unserved("the method takes one message")
}

// failed is the content of a message that cannot be read.
type failed struct{ err error }

// Read implements io.Reader.
func (f failed) Read([]byte) (int, error) { return 0, f.err }

// inflated is the message of a unary Connect call that is compressed. It has no
// envelope, and one without content is a message without content.
type inflated struct {
	body source
	lib  *Library
	z    *gzip.Reader
	err  error
}

// Read implements io.Reader.
func (m *inflated) Read(p []byte) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	if m.z == nil {
		var first [1]byte
		if _, err := io.ReadFull(&m.body, first[:]); err != nil {
			m.err = err
			return 0, err
		}
		m.z = m.lib.inflater()
		m.err = m.z.Reset(io.MultiReader(bytes.NewReader(first[:]), &m.body))
	}
	n := 0
	if m.err == nil {
		n, m.err = m.z.Read(p)
	}
	switch {
	case m.err == nil, errors.Is(m.err, io.EOF):
	case m.body.err != nil:
		m.err = m.body.err
	default:
		m.err = malformed("the message is no gzip, as the call says it is")
	}
	return n, m.err
}

// release gives back what the message was decompressed with.
func (m *inflated) release() {
	if m.z != nil {
		m.lib.keep(m.z)
		m.z, m.err = nil, errOver
	}
}
