// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"bytes"
	"context"
	"hash/maphash"
	"iter"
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
	// signed says that the API is one that signs its reasoning.
	signed bool
	// event is the one at hand, ends are the runs that end with it (closing), and
	// versions what the Policies have made of it so far, itself first.
	event    *dialect.Event
	ends     []ending
	versions []*Chunk
	// held is what is reserved from budget for the ends, for the versions, but for the
	// event itself, and for the buffer that a Policy reads their texts with.
	held, buffer int64
	budget       Budget
}

// ending is a run that ends with an event, and path the jsonPath that the event has
// for it, empty where it has none.
type ending struct {
	run  dialect.Run
	path []byte
}

// NewStream returns the Stream that shows the events of an answer to the Policies of
// onChunk one by one. The events come from a dialect.Reader or a dialect.Translator with
// AnswerOptions.Runs, and again is its Again. The source of the stream reserves what an
// event takes until Clear, and so does again for those that it returns.
func (c *Call) NewStream(again func(data []byte) ([]*dialect.Event, error)) *Stream {
	return &Stream{again: again, seed: maphash.MakeSeed(), signed: c.format.API.SignsReasoning()}
}

// Passes says of the answer that the client gets whether the Policies read it event by
// event, by a Stream: Answer has nothing to give in onResponse then. The Forwarder says so
// when it hands that answer over, for an earlier candidate may have begun one of the other
// kind.
func (c *Call) Passes(events bool) { c.passing = events }

// Passing reports, in onChunk, that the event at hand is of an answer which goes to the
// Policies event by event. It is false for one that they have read whole in onResponse
// (Replayed).
func (c *Call) Passing() bool { return c.passing }

// Next says that e is the event at hand, which goes to the client as data.
func (s *Stream) Next(e *dialect.Event, data []byte) {
	s.Clear()
	s.event = e
	first := &Chunk{stream: s, events: []*dialect.Event{e}, changes: make([][]dialect.Rewrite, 1)}
	first.sum(data)
	s.versions = append(s.versions, first)
}

// keep counts n bytes, which are reserved from b, until the event is over.
func (s *Stream) keep(b Budget, n int64) { s.budget, s.held = b, s.held+n }

// Clear lets go of the event at hand, of its bytes and of all that the Policies
// have made of it, and gives back what is reserved for that. The source of the
// stream calls it once the client has the event, before it gives the memory of the
// event back; what Clear would have given back goes with the request otherwise.
func (s *Stream) Clear() {
	s.event, s.ends, s.buffer = nil, nil, 0
	clear(s.versions)
	if s.versions = s.versions[:0]; s.held > 0 {
		s.budget.Release(s.held)
		s.held = 0
	}
}

// shortText is the length up to which a text with escape sequences needs no mention: what
// it reads as takes less than the stream itself does.
const shortText = 1 << 10

// reads reserves from b what the buffer takes that the longest text of c with escape
// sequences is read with (Texts.read). Each Policy has one of its own, and it is gone
// before the next Policy reads the event.
func (s *Stream) reads(b Budget, c *Chunk) error {
	most := 0
	for _, e := range c.events {
		most = max(most, longest(&e.Content))
	}
	more := bufferSize(most) - s.buffer
	if most <= shortText || more <= 0 {
		return nil
	}
	if err := b.Reserve(more); err != nil {
		return err
	}
	s.keep(b, more)
	s.buffer += more
	return nil
}

// closing finds the runs that end with the event at hand, with memory from b.
func (s *Stream) closing(b Budget) error {
	if s.ends != nil {
		return nil
	}
	n, size := 0, 0
	for path := range s.event.Paths() {
		n, size = n+1, size+len(path)
	}
	if n == 0 {
		return nil
	}
	room := jsonval.ListSize[ending](n) + jsonval.AllocSize(int64(size), false)
	if err := b.Reserve(room); err != nil {
		return err
	}
	s.keep(b, room)
	s.ends = make([]ending, 0, n)
	for run := range s.event.Ends() {
		s.ends = append(s.ends, ending{run: run})
	}
	paths, at := make([]byte, 0, size), 0
	for path := range s.event.Paths() {
		from := len(paths)
		paths = append(paths, path...)
		s.ends[at].path = paths[from:len(paths):len(paths)]
		at++
	}
	return nil
}

// Value returns the value of a chunk that reads as data, for filter.Chunk.Value:
// what a Policy has made of the event at hand, or the event itself where data are
// its bytes again, as after a Policy that failed. Bytes that no Texts.Apply has
// written, such as those of a Plugin, are read anew.
//
// A Policy that has changed only the path of a run without a piece in the event has
// left the bytes as they were, so the last version with these bytes counts. That
// holds for one which failed behind it as well: no byte says that its path is not
// to stay, and the path of a redaction does no harm.
func (s *Stream) Value(data []byte) *Chunk {
	c := &Chunk{stream: s}
	c.sum(data)
	for _, v := range slices.Backward(s.versions) {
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
	c.fresh = true
	s.versions = append(s.versions, c)
	return c
}

// moved yields the runs whose path Policies have changed before the version at of the
// event was there, each with its new path, in the order of the changes.
func (s *Stream) moved(at int) iter.Seq2[dialect.Run, []byte] {
	return func(yield func(dialect.Run, []byte) bool) {
		for _, v := range s.versions[:at] {
			for i, e := range v.events {
				for _, r := range v.changes[i] {
					if run, _, ok := e.Place(r.Text); ok && !yield(v.known(run), r.With) {
						return
					}
				}
			}
		}
	}
}

// recall gives the version at of the event, whose bytes have been read anew, what these
// do not tell of the runs: the path of each that ends with the event as the Policies
// have left it, and which run a piece belongs to whose path one of them has changed.
// The memory is from b.
func (s *Stream) recall(b Budget, at int) error {
	c := s.versions[at]
	c.paths = s.versions[at-1].paths
	n, words := 0, int64(0)
	for _, with := range s.moved(at) {
		n, words = n+1, words+jsonval.AllocSize(int64(len(with)), false)
	}
	if n == 0 {
		return nil
	}
	// pieces is how many strings of the version have a path, and longest the length of
	// the longest path that takes a buffer to read.
	pieces, longest := 0, 0
	for _, e := range c.events {
		for i, t := range e.Texts {
			if _, _, ok := e.Place(i); ok {
				if pieces++; t.Escaped {
					longest = max(longest, t.End-t.Start)
				}
			}
		}
	}
	entries := func(n int, size int64) int64 {
		return jsonval.MapSizeOf(int64(n), size) + jsonval.MapSpare(int64(n), size)
	}
	stays := jsonval.ListSize[[]byte](len(s.ends)) + entries(pieces, 2*runSize)
	goes := entries(len(s.ends), runSize) + entries(n, runSize+8) + words + jsonval.AllocSize(int64(longest), false)
	if err := b.Reserve(stays + goes); err != nil {
		return err
	}
	s.keep(b, stays)
	defer b.Release(goes)

	ends := make(map[dialect.Run]int, len(s.ends))
	for i, end := range s.ends {
		ends[end.run] = i
	}
	paths, changed := c.pathed(), make(map[string]dialect.Run, n)
	for run, with := range s.moved(at) {
		changed[string(with)] = run
		if at, ok := ends[run]; ok && len(paths[at]) > 0 {
			paths[at] = with
		}
	}
	c.paths, c.was = paths, make(map[dialect.Run]dialect.Run, pieces)
	buf := make([]byte, 0, longest)
	for _, e := range c.events {
		for i, t := range e.Texts {
			if run, _, ok := e.Place(i); ok {
				if was, ok := changed[string(e.TextBytes(buf, t))]; ok {
					c.was[run] = was
				}
			}
		}
	}
	return nil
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
	// paths has the jsonPath of each run that ends with the event as the Policies have
	// left it, which an event with more text of the run has. It is nil where all are as
	// they have come.
	paths [][]byte
	// was has the runs of which the bytes of a Plugin have pieces under a path that a
	// Policy had changed before, by those that such a path says.
	was map[dialect.Run]dialect.Run
	// fresh says that the bytes have been read anew, so that paths and was are still to
	// be found (Stream.recall).
	fresh bool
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

// Replayed returns the value of a chunk of an answer that every Policy has read
// whole in onResponse, and that goes to the client only then: a stream that the
// Node has held to its last event, or a completion of the Semantic Cache. Its
// Texts are none, so no Policy finds a text a second time.
func Replayed() *Chunk { return &Chunk{} }

// ChunkOf returns the event that an onChunk call is for. The error is that of an
// event which a Policy has replaced with something the API does not have,
// filter.ErrBudget where there is no room for the list of the runs that end with
// the event or for what its longest text reads as, or filter.ErrNotAvailable outside of
// onChunk.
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
	if c.stream != nil {
		if err := c.prepare(x); err != nil {
			return nil, err
		}
	}
	c.budget = x
	return c, nil
}

// prepare makes what the texts of c need beside its events, with memory from b.
func (c *Chunk) prepare(b Budget) error {
	s := c.stream
	if err := s.closing(b); err != nil {
		return err
	}
	for i, v := range s.versions {
		// A version needs what those in front of it have.
		if !v.fresh {
			continue
		}
		if err := s.recall(b, i); err != nil {
			return err
		}
		v.fresh = false
	}
	if err := s.reads(b, c); err != nil {
		return err
	}
	return c.lasts(b)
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
// event of its own in front of this one. Where the run has a path, that event has it
// as well, so it comes as a whole text in front of the last piece, for a Policy that
// has changed it in the events before. What one makes of it there stays, whichever
// Policy gives the event its text.
func (c *Chunk) Texts() *Texts {
	return &Texts{source: c.texts, change: c.apply, budget: c.budget, signed: c.stream != nil && c.stream.signed}
}

// known returns the run that the Policies know a piece by which e.Run or e.Place says
// is one of run.
func (c *Chunk) known(run dialect.Run) dialect.Run {
	if was, ok := c.was[run]; ok {
		return was
	}
	return run
}

// path returns the jsonPath of the run i of those that end with the event.
func (c *Chunk) path(i int) []byte {
	if c.paths == nil {
		return c.stream.ends[i].path
	}
	return c.paths[i]
}

// pathed returns a list of the paths of all runs that end with the event, for the
// caller to change.
func (c *Chunk) pathed() [][]byte {
	paths := make([][]byte, len(c.stream.ends))
	for i := range paths {
		paths[i] = c.path(i)
	}
	return paths
}

// lasts finds the last text of each run that ends with the event, with memory from b.
func (c *Chunk) lasts(b Budget) error {
	ends := c.stream.ends
	if c.last != nil || len(ends) == 0 {
		return nil
	}
	n := int64(len(ends))
	size := jsonval.MapSizeOf(n, runSize) + jsonval.MapSpare(n, runSize)
	if err := b.Reserve(size); err != nil {
		return err
	}
	c.stream.keep(b, size)
	c.last = make(map[dialect.Run]int, n)
	for _, end := range ends {
		c.last[end.run] = -1
	}
	at := 0
	for _, e := range c.events {
		for i := range e.Texts {
			if run, ok := e.Run(i); ok {
				run = c.known(run)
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
				t.Run = c.known(t.Run)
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
	if c.stream == nil {
		return
	}
	for i, end := range c.stream.ends {
		if c.last[end.run] >= 0 {
			continue
		}
		run := end.run
		for j, text := range [...][]byte{c.path(i), nil} {
			piece := j == 1
			if !piece && len(text) == 0 {
				continue
			}
			*t = Text{
				Kind: run.Kind, Role: dialect.RoleAssistant, Type: run.Type,
				JSON:  run.JSON || bytes.IndexByte(text, '\\') >= 0,
				Piece: piece, Last: true, texts: t.texts, at: at + 2*i + j,
			}
			if piece {
				t.Run = run
			}
			if t.is(text); !yield(t) {
				return
			}
		}
	}
}

// apply is Texts.change.
func (c *Chunk) apply(_ context.Context, x filter.Exchange, changes []change) error {
	chunk := x.Chunk()
	if chunk == nil {
		return filter.ErrNotAvailable
	}
	// A later Policy reads what is new in the event where the changes have it.
	content := int64(0)
	for _, c := range changes {
		content += jsonval.AllocSize(int64(len(c.with)), false)
	}
	lists := c.lists(changes)
	return Reserving(x, func(m dialect.Memory) (stays int64, err error) {
		if err = m(content + 2*lists); err != nil {
			return 0, err
		}
		next := &Chunk{stream: c.stream, paths: c.paths, was: c.was}
		out, late, err := next.build(c, changes, changeBound(len(chunk.Data())+c.more(changes)), m)
		if err == nil {
			err = chunk.Replace(out)
		}
		if err != nil {
			return 0, err
		}
		next.sum(out)
		stays = content + lists + late
		c.stream.versions = append(c.stream.versions, next)
		c.stream.keep(x, stays)
		return stays, nil
	})
}

// split returns which of the changes are of the paths and of the empty last pieces that
// Texts yields behind the texts of the events, whose number is texts.
func (c *Chunk) split(changes []change) (own, late []change, texts int) {
	for _, e := range c.events {
		texts += len(e.Texts)
	}
	n, _ := slices.BinarySearchFunc(changes, texts, func(c change, at int) int { return c.at - at })
	return changes[:n], changes[n:], texts
}

// more returns how much longer the changes make what the client gets in the place of the
// event, whose texts are JSON strings there: by what a Policy has held back of them until
// now.
func (c *Chunk) more(changes []change) int {
	n, first := 0, 0
	own, late, _ := c.split(changes)
	for _, e := range c.events {
		longer := 0
		for ; len(own) > 0 && own[0].at < first+len(e.Texts); own = own[1:] {
			t := e.Texts[own[0].at-first]
			longer += max(jsonval.EscapedLen(own[0].with)+len(`""`)-(t.End-t.Start), 0)
		}
		n, first = n+e.Longer(longer), first+len(e.Texts)
	}
	for _, l := range late {
		n += c.stream.event.Longer(jsonval.EscapedLen(l.with))
	}
	return n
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
	size := int64(texts)*rewriteCost + int64(len(c.events)+len(late))*eventCost + int64(len(late))*lateCost
	if len(late) > 0 {
		size += jsonval.ListSize[[]byte](len(c.stream.ends))
	}
	return size
}

// build makes c the chunk from with the changes, and returns its bytes. What it
// takes beside the lists is at most most, which m reserves, and of which c keeps stays.
func (c *Chunk) build(from *Chunk, changes []change, most int64, m dialect.Memory) (out []byte, stays int64, err error) {
	var parts [][]byte
	// size is that of the parts, and own that of the frames that events refer to and
	// that are no parts.
	size, own := int64(0), int64(0)
	add := func(e *dialect.Event, changed []dialect.Rewrite, frame func(left int64) ([]byte, error)) error {
		// All parts are put together at the end.
		left := most - 2*size - own
		if left <= 0 {
			return errTooLarge()
		}
		part, err := frame(left)
		if err != nil {
			return err
		}
		c.events, c.changes = append(c.events, e), append(c.changes, changed)
		parts, size = append(parts, part), size+int64(len(part))
		return nil
	}

	changes, last, texts := from.split(changes)
	moved := false // whether c has paths of its own
	for _, held := range last {
		n := held.at - texts
		if n%2 == 0 {
			// It is the path of the run, whose last piece comes next.
			if !moved {
				c.paths, moved = from.pathed(), true
			}
			c.paths[n/2] = held.with
			continue
		}
		if len(held.with) == 0 {
			continue
		}
		var changed []dialect.Rewrite
		if path := c.path(n / 2); !bytes.Equal(path, from.stream.ends[n/2].path) {
			changed = []dialect.Rewrite{{Text: 0, With: path}}
		}
		var late *dialect.Event
		err := add(nil, changed, func(left int64) (frame []byte, err error) {
			if late, err = from.stream.event.LateWith(from.stream.ends[n/2].run, held.with, left, m); err != nil {
				return nil, err
			}
			if frame, err = late.Bytes(); err != nil {
				return nil, err
			}
			// The event refers to its frame, which is the part but where the path is
			// another one.
			kept := jsonval.AllocSize(int64(len(frame)), false)
			if stays += kept; len(changed) == 0 {
				return frame, nil
			}
			own += kept
			if left -= kept; left <= 0 {
				return nil, errTooLarge()
			}
			return late.RewriteWith(changed, left, m)
		})
		if err != nil {
			return nil, 0, err
		}
		c.events[len(c.events)-1] = late
	}
	first := 0
	for i, e := range from.events {
		own, _ := slices.BinarySearchFunc(changes, first+len(e.Texts), func(c change, at int) int { return c.at - at })
		changed := merged(from.changes[i], rewrites(changes[:own], first))
		changes, first = changes[own:], first+len(e.Texts)
		err := add(e, changed, func(left int64) ([]byte, error) {
			if len(changed) == 0 {
				// It has its tags once more.
				left = 0
			}
			return e.RewriteWith(changed, left, m)
		})
		if err != nil {
			return nil, 0, err
		}
	}
	if len(parts) == 1 {
		return parts[0], stays, nil
	}
	if err := m(jsonval.AllocSize(size, false)); err != nil {
		return nil, 0, err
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
