// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"math"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
)

// Allowance is what a conversion holds without a charge.
const Allowance = allowance

// StepsToJSON returns how many steps [Codec.AppendJSON] takes.
func (c *Codec) StepsToJSON(m *descriptor.Message, data []byte) (int, error) {
	w, err := newWalk(c, nil, data, math.MaxInt32)
	if err != nil {
		return 0, err
	}
	pieces := w.all()
	err = w.message(m, pieces[:], nil)
	return w.steps, err
}

// StepsToWire returns how many steps [Codec.AppendWire] takes.
func (c *Codec) StepsToWire(m *descriptor.Message, text []byte, unknown Unknown) (int, error) {
	r := reader{conversion: newConversion(c, nil, math.MaxInt32), text: text, unknown: unknown}
	err := r.body(m, nil)
	return r.steps, err
}

// StepsToSplit returns how many steps [Codec.Split] takes.
func (c *Codec) StepsToSplit(s *Shape, data []byte) (int, error) {
	base, err := newWalk(c, nil, data, math.MaxInt32)
	if err != nil {
		return 0, err
	}
	w := &splitter{walk: base, shape: s, parts: &Parts{}}
	w.values = make([]PathValue, len(s.paths))
	pieces := w.all()
	err = w.split(pieces[:])
	return w.steps, err
}

// StepsToEdit returns how many steps [Codec.AppendEdited] takes to carry the
// records of the message before over to the message after the edit.
func (c *Codec) StepsToEdit(m *descriptor.Message, before, after []byte) (int, error) {
	was, err := newWalk(c, nil, before, math.MaxInt32)
	if err != nil {
		return 0, err
	}
	now, err := newWalk(c, nil, after, math.MaxInt32)
	if err != nil {
		return 0, err
	}
	e := newEditor(was, now)
	err = e.edit(m)
	return was.steps + now.steps, err
}
