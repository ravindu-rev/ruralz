// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"math"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Allowance is what a conversion holds without a charge.
const Allowance = allowance

// AppendFieldWire is [Codec.WriteFieldWire] without a budget, as [Codec.AppendWire] is.
func (c *Codec) AppendFieldWire(dst []byte, m *descriptor.Message, f *descriptor.Field, text []byte, limit int, unknown Unknown) ([]byte, error) {
	return appended(dst, func(to *jsonval.Buffer) error { return c.WriteFieldWire(to, m, f, text, limit, unknown) })
}

// AppendEdited is [Codec.WriteEdited] without a budget.
func (c *Codec) AppendEdited(dst []byte, m *descriptor.Message, data, text []byte, limit int) ([]byte, error) {
	return appended(dst, func(to *jsonval.Buffer) error { return c.WriteEdited(to, m, data, text, limit) })
}

// CutName is cutName.
func CutName(path []byte) (name, rest []byte, more bool) { return cutName(path) }

// Append is [Builder.Write] behind dst.
func (b *Builder) Append(dst []byte) ([]byte, error) { return appended(dst, b.Write) }

// AppendJSON is [Builder.WriteJSON] behind dst.
func (b *Builder) AppendJSON(dst, text []byte) ([]byte, error) {
	return appended(dst, func(to *jsonval.Buffer) error { return b.WriteJSON(to, text) })
}

// AppendRaw is [Builder.WriteRaw] behind dst.
func (b *Builder) AppendRaw(dst []byte, contentType string, data []byte) ([]byte, error) {
	return appended(dst, func(to *jsonval.Buffer) error { return b.WriteRaw(to, contentType, data) })
}

// StepsToJSON returns how many steps [Codec.WriteJSON] takes.
func (c *Codec) StepsToJSON(m *descriptor.Message, data []byte) (int, error) {
	w, err := newAside(c, nil, data, math.MaxInt32)
	if err != nil {
		return 0, err
	}
	pieces := w.all()
	err = w.message(m, pieces[:], nil)
	return w.steps, err
}

// StepsToWire returns how many steps [Codec.WriteWire] takes.
func (c *Codec) StepsToWire(m *descriptor.Message, text []byte, unknown Unknown) (int, error) {
	var r reader
	r.reset(c, new(jsonval.Buffer), text, math.MaxInt32, unknown)
	err := r.body(m, nil)
	return r.steps, err
}

// StepsToSplit returns how many steps [Codec.Split] takes.
func (c *Codec) StepsToSplit(s *Shape, data []byte) (int, error) {
	var w splitter
	if err := w.reset(c, nil, s, data, math.MaxInt32); err != nil {
		return 0, err
	}
	pieces := w.all()
	err := w.split(pieces[:])
	return w.steps, err
}

// StepsToEdit returns how many steps [Codec.WriteEdited] takes to carry the
// records of the message before over to the message after the edit.
func (c *Codec) StepsToEdit(m *descriptor.Message, before, after []byte) (int, error) {
	was, err := newAside(c, nil, before, math.MaxInt32)
	if err != nil {
		return 0, err
	}
	now, err := newAside(c, nil, after, math.MaxInt32)
	if err != nil {
		return 0, err
	}
	e := newEditor(was, now)
	err = e.edit(m)
	return was.steps + now.steps, err
}
