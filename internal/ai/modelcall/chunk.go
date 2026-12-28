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
	// held is what is reserved from budget for the versions, but for the event itself.
	held   int64
	budget Budget
}

// NewStream returns the Stream of an answer whose events go to the Policies of
// onChunk one by one: Answer has nothing to give in onResponse then. The events
// come from a dialect.Reader or a dialect.Translator with AnswerOptions.Runs, and
// again is its Again. The source of the stream reserves what an event takes until
// the next one, and so does again for those that it returns.
func (c *Call) NewStream(again func(data []byte) ([]*dialect.Event, error)) *Stream {
	c.passing = true
	return &Stream{again: again, seed: maphash.MakeSeed()}
}

// Next says that e is the event at hand, which goes to the client as data.
func (s *Stream) Next(e *dialect.Event, data []byte) {
	s.Close()
	s.event = e
	first := &Chunk{stream: s, events: []*dialect.Event{e}, changes: make([][]dialect.Rewrite, 1)}
	first.sum(data)
	s.versions = append(s.versions, first)
}

// keep counts n bytes, which are reserved from b, until the event is over.
func (s *Stream) keep(b Budget, n int64) { s.budget, s.held = b, s.held+n }

// Close lets go of the event at hand and of what the Policies have made of it, and
// gives back what is reserved for that. The source of the stream calls it behind
// the last event; what it would have given back goes with the request otherwise.
func (s *Stream) Close() {
	s.event = nil
	clear(s.versions)
	if s.versions = s.versions[:0]; s.held > 0 {
		s.budget.Release(s.held)
		s.held = 0
	}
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
	// last has, for each run that ends with the event, the number of its last text, and
	// -1 where it has none. ChunkOf makes it.
	last map[dialect.Run]int
	// size and hash tell the bytes of the chunk from those of others.
	size int
	hash uint64
	err  error
	// budget is that of the Policy which has asked for the chunk last.
	budget Budget
}

// ChunkOf returns the event that an onChunk call is for. The error is that of an
// event which a Policy has replaced with something the API does not have,
// filter.ErrBudget where there is no room for the list of the runs that end with
// the event, or filter.ErrNotAvailable outside of onChunk.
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
	if err := c.lasts(x); err != nil {
		return nil, err
	}
	c.budget = x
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
func (c *Chunk) Texts() *Texts {
	return &Texts{source: c.texts, change: c.apply, budget: c.budget}
}

// lasts finds the last text of each run that ends with the event, with memory from b.
func (c *Chunk) lasts(b Budget) error {
	if c.last != nil {
		return nil
	}
	ends := int64(0)
	for range c.stream.event.Ends() {
		ends++
	}
	if ends == 0 {
		return nil
	}
	size := jsonval.MapSizeOf(ends, runSize) + jsonval.MapSpare(ends, runSize)
	if err := b.Reserve(size); err != nil {
		return err
	}
	c.stream.keep(b, size)
	c.last = make(map[dialect.Run]int, ends)
	for run := range c.stream.event.Ends() {
		c.last[run] = -1
	}
	at := 0
	for _, e := range c.events {
		for i := range e.Texts {
			if run, ok := e.Run(i); ok {
				if _, ends := c.last[run]; ends {
					c.last[run] = at
				}
			}
			at++
		}
	}
	return nil
}

// texts is Texts.source.
func (c *Chunk) texts(t *Text, yield func(*Text) bool) {
	at := 0
	for i, e := range c.events {
		changed := c.changes[i]
		for j := range e.Texts {
			t.reset(&e.Content, j, at)
			if t.Run, t.Piece = e.Run(j); t.Piece {
				n, ends := c.last[t.Run]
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
	for run := range c.stream.event.Ends() {
		if c.last[run] < 0 {
			*t = Text{
				Kind: run.Kind, Role: dialect.RoleAssistant, Type: run.Type, JSON: run.JSON,
				Piece: true, Last: true, Run: run, texts: t.texts, at: at,
			}
			if t.is(nil); !yield(t) {
				return
			}
		}
		at++
	}
}

// apply is Texts.change.
func (c *Chunk) apply(_ context.Context, x filter.Exchange, changes []change) error {
	chunk := x.Chunk()
	if chunk == nil {
		return filter.ErrNotAvailable
	}
	next := &Chunk{stream: c.stream}
	most := changeBound(len(chunk.Data()))
	// A later Policy reads what is new in the event where the changes have it.
	content := int64(0)
	for _, c := range changes {
		content += jsonval.AllocSize(int64(len(c.with)), false)
	}
	lists := c.lists(changes)
	room := most + content + 2*lists
	if err := x.Reserve(room); err != nil {
		return err
	}
	out, late, err := next.build(c, changes, most)
	if err == nil {
		err = chunk.Replace(out)
	}
	if err != nil {
		x.Release(room)
		return err
	}
	next.sum(out)
	stays := content + lists + late
	c.stream.versions = append(c.stream.versions, next)
	c.stream.keep(x, stays)
	x.Release(room - stays)
	return nil
}

// split returns which of the changes are of the empty last pieces that Texts yields
// behind the texts of the events, whose number is texts.
func (c *Chunk) split(changes []change) (own, late []change, texts int) {
	for _, e := range c.events {
		texts += len(e.Texts)
	}
	n, _ := slices.BinarySearchFunc(changes, texts, func(c change, at int) int { return c.at - at })
	return changes[:n], changes[n:], texts
}

// What a Chunk takes at the most, in bytes, for each text with other content, for
// each event, in lists that have room for more, and for one that dialect.Event.Late
// has made, beside its frame.
const (
	rewriteCost = 40
	eventCost   = 128
	lateCost    = 2 << 10
)

// lists returns what the lists of a chunk that build makes of c take, with the
// events that it adds. While it makes them, they take that twice.
func (c *Chunk) lists(changes []change) int64 {
	_, late, _ := c.split(changes)
	texts := len(changes)
	for _, before := range c.changes {
		texts += len(before)
	}
	return int64(texts)*rewriteCost + int64(len(c.events)+len(late))*eventCost + int64(len(late))*lateCost
}

// build makes c the chunk from with the changes, and returns its bytes. What it
// takes beside the lists is at most most, of which c keeps stays.
func (c *Chunk) build(from *Chunk, changes []change, most int64) (out []byte, stays int64, err error) {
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

	changes, last, at := from.split(changes)
	for run := range from.stream.event.Ends() {
		var with []byte
		if len(last) > 0 && last[0].at == at {
			with, last = last[0].with, last[1:]
		}
		if at++; len(with) == 0 {
			continue
		}
		var late *dialect.Event
		err := add(nil, nil, func(left int64) (frame []byte, err error) {
			if late, err = from.stream.event.Late(run, with, left); err != nil {
				return nil, err
			}
			return late.Bytes()
		})
		if err != nil {
			return nil, 0, err
		}
		c.events[len(c.events)-1] = late
		// The event refers to its frame, which is the part.
		stays += jsonval.AllocSize(int64(len(parts[len(parts)-1])), false)
	}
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
			return nil, 0, err
		}
	}
	if len(parts) == 1 {
		return parts[0], stays, nil
	}
	return slices.Concat(parts...), stays, nil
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
