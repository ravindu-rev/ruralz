// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"encoding/binary"
	"io"
	"net/http"
	"slices"
)

// messageReader reads a gated body that is one message of a call.
type messageReader struct {
	gateReader
	msg []byte
}

// Message returns the whole message, which nobody writes to any more.
func (r *messageReader) Message() []byte { return r.msg }

// givenMessage is a request body that is a message by itself.
type givenMessage struct {
	bytes.Reader
	msg []byte
}

// Message returns the whole message.
func (m *givenMessage) Message() []byte { return m.msg }

// Close implements io.Closer.
func (*givenMessage) Close() error { return nil }

// NewMessage returns a request body that is the one message msg of a call and
// hands it over as the readers of Request.PrepareMessage do. The caller must not
// change msg any more. An empty message is http.NoBody.
func NewMessage(msg []byte) io.ReadCloser {
	if len(msg) == 0 {
		return http.NoBody
	}
	m := &givenMessage{msg: slices.Clip(msg)}
	m.Reset(m.msg)
	return m
}

// PrefixBytes is the length of what stands before each message of a gRPC body: a
// byte of flags and the length of the message.
const PrefixBytes = 5

// Framed returns msg behind its prefix, as a call without compression carries it:
// the content of the request, for whoever signs it.
func Framed(msg []byte) io.ReadCloser {
	var prefix [PrefixBytes]byte
	binary.BigEndian.PutUint32(prefix[1:], uint32(min(int64(len(msg)), maxFrame)))
	return io.NopCloser(io.MultiReader(bytes.NewReader(prefix[:]), bytes.NewReader(msg)))
}

// maxFrame is the longest message a prefix can tell of.
const maxFrame = 1<<32 - 1
