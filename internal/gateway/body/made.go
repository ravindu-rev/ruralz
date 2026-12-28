// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"io"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Made is a request body that the Node made from another one and holds whole. Its
// memory serves no other request, so a transport may read it for as long as it
// likes; who made it has it charged (Build).
type Made struct {
	b       []byte
	message bool
}

var _ snapshot.RequestBody = (*Made)(nil)

// NewMade returns the request body with the bytes b, which the caller must not
// change any more. One that is the message of a call is handed over whole
// (NewMessage).
func NewMade(b []byte, message bool) *Made {
	if b == nil {
		b = []byte{}
	}
	return &Made{b: slices.Clip(b), message: message}
}

// ContentLength implements snapshot.RequestBody.
func (m *Made) ContentLength() int64 { return int64(len(m.b)) }

// Replayable implements snapshot.RequestBody.
func (*Made) Replayable() bool { return true }

// Open implements snapshot.RequestBody: a reader of its own for every call.
func (m *Made) Open() (io.ReadCloser, error) {
	switch {
	case len(m.b) == 0:
		return http.NoBody, nil
	case m.message:
		return NewMessage(m.b), nil
	default:
		return io.NopCloser(bytes.NewReader(m.b)), nil
	}
}

// Buffered implements snapshot.RequestBody.
func (m *Made) Buffered() []byte { return m.b }

// Charger takes the charge for memory: an Account, or the filter.Exchange of a
// request.
type Charger interface {
	// Reserve charges n more bytes, or none when it returns an error.
	Reserve(n int64) error
	Release(n int64)
}

// Build returns the text that write makes of an input of size bytes. What it takes, the
// smaller array beside the larger one while the text moves over, and what write reserves
// beside it are charged to c before the memory is taken. write knows itself how long its
// text may get. held is how much stays charged with the text: the caller gives that back
// once it lets go of the text, or hands it on. With an error, that of c or of write,
// nothing stays charged (jsonval.Build).
func Build(c Charger, size int, write func(to *jsonval.Buffer) error) (text []byte, held int64, err error) {
	return jsonval.Build(c, size, write)
}
