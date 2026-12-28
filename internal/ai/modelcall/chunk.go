// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"bytes"
	"context"
	"hash/maphash"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Stream shows the events of a streamed answer to the Policies of onChunk. The
// source of the stream says which event is at hand (Next), and answers for the
// value of a chunk with it (Value). It belongs to the goroutine of the stream.
type Stream struct {
	again func(data []byte) ([]*dialect.Event, error)
	seed  maphash.Seed
	// event is the one at hand, and versions what the Policies have made of it so
	// far, itself first.
	event    *dialect.Event
	versions []*Chunk
}

// NewStream returns the Stream of an answer whose events go to the Policies of
// onChunk one by one: Answer has nothing to give in onResponse then. The events
// come from a dialect.Reader or a dialect.Translator with AnswerOptions.Runs, and
// again is its Again.
func (c *Call) NewStream(again func(data []byte) ([]*dialect.Event, error)) *Stream {
	c.passing = true
	return &Stream{again: again, seed: maphash.MakeSeed()}
}

// Next says that e is the event at hand, which goes to the client as data.
func (s *Stream) Next(e *dialect.Event, data []byte) {
	s.event = e
	first := &Chunk{stream: s, events: []*dialect.Event{e}, changes: make([][]dialect.Rewrite, 1), ends: slices.Collect(e.Ends())}
	first.sum(data)
	clear(s.versions)
	s.versions = append(s.versions[:0], first)
}

// Value returns the value of a chunk that reads as data, for filter.Chunk.Value:
// what a Policy has made of the event at hand, or the event itself where data are
// its bytes again, as after a Policy that failed. Bytes that no Texts.Apply has
// written, such as those of a Plugin, are read anew.
func (s *Stream) Value(data []byte) *Chunk {
	c := &Chunk{stream: s}
	c.sum(data)
	for _, v := range s.versions {
		if v.size == c.size && v.hash == c.hash {
			return v
		}
	}
	if len(s.versions) == 0 {
		c.err = filter.ErrNotAvailable
		return c
	}
	c.ends = s.versions[0].ends
	if len(bytes.TrimSpace(data)) > 0 {
		c.events, c.err = s.again(data)
	}
	c.changes = make([][]dialect.Rewrite, len(c.events))
	for _, e := range c.events {
		repeats(e, s.event)
	}
	s.versions = append(s.versions, c)
	return c
}

// repeats marks the parts of e that stand for one which its original marks as a
// repeat: nothing in an event by itself tells.
func repeats(e, original *dialect.Event) {
	for i := range e.Parts {
		p := &e.Parts[i]
		p.Repeat = p.Repeat || slices.ContainsFunc(original.Parts, func(o dialect.Part) bool {
			return o.Repeat && o.Message == p.Message && o.Block == p.Block && o.Kind == p.Kind && o.Type == p.Type
		})
	}
}

// Chunk is one event of a streamed answer as a Policy reads it in onChunk. It is
// valid for the one call.
type Chunk struct {
	stream *Stream
	// events are what the client gets in the place of the event, one as a rule, and
	// changes the texts of each that Policies have rewritten, in their order.
	events  []*dialect.Event
	changes [][]dialect.Rewrite
	// ends are the runs that end with the event.
	ends []dialect.Run
	// size and hash tell the bytes of the chunk from those of others.
	size int
	hash uint64
	err  error
}

// ChunkOf returns the event that an onChunk call is for. The error is that of an
// event which a Policy has replaced with something the API does not have, or
// filter.ErrNotAvailable outside of onChunk.
func ChunkOf(x filter.Exchange) (*Chunk, error) {
	chunk := x.Chunk()
	if chunk == nil {
		return nil, filter.ErrNotAvailable
	}
	c, _ := chunk.Value().(*Chunk)
	if c == nil {
		return nil, filter.ErrNotAvailable
	}
	if c.err != nil {
		return nil, c.err
	}
	return c, nil
}

// sum notes what tells data from others. The line ends behind an event do not
// count, since the data plane adds those that it lacks.
func (c *Chunk) sum(data []byte) {
	data = bytes.TrimRight(data, "\r\n")
	c.size, c.hash = len(data), maphash.Bytes(c.stream.seed, data)
}

// Texts returns every text that the event adds to the answer, and for each run
// that ends with it and has no piece in it one more, empty, last piece. Apply
// replaces the chunk; what a run got in such a last piece goes to the client in an
// event of its own in front of this one.
func (c *Chunk) Texts() *Texts { return &Texts{source: c.texts, change: c.apply} }

// lasts returns the number of the last text of each run that ends with the event,
// and -1 for one without any.
func (c *Chunk) lasts() map[dialect.Run]int {
	if len(c.ends) == 0 {
		return nil
	}
	last := make(map[dialect.Run]int, len(c.ends))
	for _, run := range c.ends {
		last[run] = -1
	}
	at := 0
	for _, e := range c.events {
		for i := range e.Texts {
			if run, ok := e.Run(i); ok {
				if _, ends := last[run]; ends {
					last[run] = at
				}
			}
			at++
		}
	}
	return last
}

// texts is Texts.source.
func (c *Chunk) texts(t *Text, yield func(*Text) bool) {
	last := c.lasts()
	at := 0
	for i, e := range c.events {
		changed := c.changes[i]
		for j := range e.Texts {
			t.reset(&e.Content, j, at)
			if t.Run, t.Piece = e.Run(j); t.Piece {
				n, ends := last[t.Run]
				t.Last = ends && n == at
			}
			if len(changed) > 0 && changed[0].Text == j {
				t.is(changed[0].With)
				changed = changed[1:]
			}
			if !yield(t) {
				return
			}
			at++
		}
	}
	for i, run := range c.ends {
		if last[run] >= 0 {
			continue
		}
		*t = Text{
			Kind: run.Kind, Role: dialect.RoleAssistant, Type: run.Type, JSON: run.JSON,
			Piece: true, Last: true, Run: run, texts: t.texts, at: at + i,
		}
		if t.is(nil); !yield(t) {
			return
		}
	}
}

// apply is Texts.change.
func (c *Chunk) apply(_ context.Context, x filter.Exchange, changes []change) error {
	chunk := x.Chunk()
	if chunk == nil {
		return filter.ErrNotAvailable
	}
	next := &Chunk{stream: c.stream, ends: c.ends}
	var out []byte
	err := changing(x, len(chunk.Data()), func(most int64) (err error) {
		out, err = next.build(c, changes, most)
		return err
	})
	if err != nil {
		return err
	}
	if err := chunk.Replace(out); err != nil {
		return err
	}
	next.sum(out)
	c.stream.versions = append(c.stream.versions, next)
	return nil
}

// build makes c the chunk from with the changes, and returns its bytes. What it
// takes is at most most.
func (c *Chunk) build(from *Chunk, changes []change, most int64) ([]byte, error) {
	var parts [][]byte
	size := 0
	add := func(e *dialect.Event, changed []dialect.Rewrite, frame func(left int64) ([]byte, error)) error {
		// All parts are put together at the end.
		left := most - 2*int64(size)
		if left <= 0 {
			return errTooLarge()
		}
		part, err := frame(left)
		if err != nil {
			return err
		}
		c.events, c.changes = append(c.events, e), append(c.changes, changed)
		parts, size = append(parts, part), size+len(part)
		return nil
	}

	texts := 0
	for _, e := range from.events {
		texts += len(e.Texts)
	}
	split, _ := slices.BinarySearchFunc(changes, texts, func(c change, at int) int { return c.at - at })
	for _, held := range changes[split:] {
		if len(held.with) == 0 {
			continue
		}
		var late *dialect.Event
		err := add(nil, nil, func(left int64) (frame []byte, err error) {
			if late, err = from.stream.event.Late(from.ends[held.at-texts], held.with, left); err != nil {
				return nil, err
			}
			return late.Bytes()
		})
		if err != nil {
			return nil, err
		}
		c.events[len(c.events)-1] = late
	}
	changes = changes[:split]
	first := 0
	for i, e := range from.events {
		own, _ := slices.BinarySearchFunc(changes, first+len(e.Texts), func(c change, at int) int { return c.at - at })
		changed := merged(from.changes[i], rewrites(changes[:own], first))
		changes, first = changes[own:], first+len(e.Texts)
		err := add(e, changed, func(left int64) ([]byte, error) {
			if len(changed) == 0 {
				return e.Bytes()
			}
			return e.Rewrite(changed, left)
		})
		if err != nil {
			return nil, err
		}
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return slices.Concat(parts...), nil
}

// merged returns the changes of both lists in the order of the texts, those of
// later where both change one.
func merged(before, later []dialect.Rewrite) []dialect.Rewrite {
	if len(before) == 0 {
		return later
	}
	out := make([]dialect.Rewrite, 0, len(before)+len(later))
	for _, r := range before {
		for len(later) > 0 && later[0].Text < r.Text {
			out, later = append(out, later[0]), later[1:]
		}
		if len(later) == 0 || later[0].Text != r.Text {
			out = append(out, r)
		}
	}
	return append(out, later...)
}

// errTooLarge returns the error of a body that would be larger than it may be.
func errTooLarge() error {
	return &jsonval.Error{Kind: jsonval.ErrTooLarge, Msg: "a changed text needs more memory than its body allows", Other: -1}
}
