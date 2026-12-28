// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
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

// Build returns the bytes that build makes of an input of size bytes, with their
// memory charged to c before it is taken. build gets the most bytes it may hold,
// and has an error that wraps ErrTooLarge when it needs more. The first try has
// room for four times the input, since few conversions need more, and each one
// after it four times that of the last, up to limit; near the ceiling of the budget
// it is the half, or the half of that, as long as that is more than the last. build
// has to be free of effects for that. Without an error c is charged with the capacity
// of the result alone, which the caller releases.
func Build(c Charger, size int, limit int64, build func(limit int64) ([]byte, error)) ([]byte, error) {
	limit = max(limit, 0)
	room, last := min(max(DecodedFactor*int64(size), Increment), limit), int64(0)
	for {
		for {
			err := c.Reserve(room)
			if err == nil {
				break
			}
			if room /= 2; room < Increment || room <= last {
				return nil, err
			}
		}
		b, err := build(room)
		if err == nil {
			over := int64(cap(b)) - room
			if over <= 0 {
				c.Release(-over)
				return b, nil
			}
			// The array has grown in steps, past what was asked for.
			if err = c.Reserve(over); err == nil {
				return b, nil
			}
		}
		c.Release(room)
		if room >= limit || !errors.Is(err, ErrTooLarge) {
			return nil, err
		}
		room, last = min(limit, DecodedFactor*room), room
	}
}
