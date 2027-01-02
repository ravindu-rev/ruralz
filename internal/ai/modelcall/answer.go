// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Answer is a whole answer as a Policy reads it in onResponse: one that is no
// stream, a completion of the Semantic Cache, or a stream that the Node holds to
// its last event, as streaming: buffer of ai.guardrail asks for. It is valid for
// the one call.
type Answer struct {
	call *Call
	// budget is that of the Policy which has asked for the answer last, and kept what
	// is reserved for the answer beside its body.
	budget  Budget
	kept    int64
	body    []byte
	format  dialect.Format
	framing dialect.Framing
	// document is an answer that is one JSON document.
	document *dialect.Event
	// items are the texts of a stream, a run at the place of its first piece, and
	// runs the numbers of the runs among them. The path of the last piece of a run is
	// in runs as well, as that of one of the kind 0.
	items []item
	runs  map[dialect.Run]int
}

// item is one text of a stream.
type item struct {
	// text is what a Policy gets, but for its place.
	text Text
	// raw is the text as the stream writes it, in the form form, and joined for a
	// run what all of its pieces read as.
	raw     []byte
	form    dialect.Form
	escaped bool
	joined  []byte
}

const (
	// itemCost is what an item counts against the bound of an answer, in bytes, with the
	// room that a list and the map of the runs double.
	itemCost = 640
	// itemSize is the size of an item, and runSize that of an entry of runs.
	itemSize = 216
	runSize  = 64
)

// readerRoom is more than a dialect.Reader keeps from one event to the next.
const readerRoom = 1 << 20

// readerNotes returns more than a dialect.Reader adds to what it keeps for n bytes of
// a stream.
func readerNotes(n int) int64 { return min(16*int64(n), readerRoom) }

// Answer returns the whole answer, in onResponse. It is nil for one that passes
// event by event, whose texts are those of onChunk, for one that no model wrote,
// such as vectors, the model list or an error, and for the answer of a call that is
// a step of a composition.
//
// The error is filter.ErrBudget, one of Message.Body, or RZ-AI-013 for an answer
// that takes more memory than the Node allows for one
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func (c *Call) Answer(ctx context.Context, x filter.Exchange) (*Answer, error) {
	m := x.Message()
	if c.passing || !c.fromModel(m) {
		return nil, nil
	}
	body, err := m.Body(ctx)
	if err != nil {
		return nil, err
	}
	if a := c.answer; a != nil && same(body, a.body) {
		a.budget = x
		return a, nil
	}
	c.dropAnswer(x)
	a := &Answer{call: c, budget: x, body: body, format: c.format}
	a.framing = a.format.Framing(m.Header().Get("Content-Type"))
	err = a.read(filter.DecodedLimitFactor * c.calls.options.Limits.ResponseBody)
	switch {
	case errors.Is(err, jsonval.ErrTooLarge):
		return nil, &StatusError{Status: http.StatusBadGateway, Err: errcode.Wrap("RZ-AI-013", err)}
	case err != nil:
		return nil, err
	}
	c.answer = a
	return a, nil
}

// fromModel reports whether m is an answer that a model has written, now or for an
// entry of the Semantic Cache.
func (c *Call) fromModel(m filter.Message) bool {
	return c.decoded && c.endpoint.Operation == dialect.OpGenerate &&
		!m.Generated() && m.Status() >= http.StatusOK && m.Status() < http.StatusMultipleChoices
}

// read reads the texts, which may take limit, with memory from the budget.
func (a *Answer) read(limit int64) (err error) {
	p := purse{budget: a.budget}
	if a.framing == dialect.FramingNone {
		err = a.readDocument(limit, &p)
	} else {
		err = a.readStream(limit, &p)
	}
	if err != nil {
		a.document, a.items, a.runs = nil, nil, nil
		_ = p.settle(0)
		return err
	}
	a.kept = p.held
	return nil
}

// dropAnswer lets go of the answer that a Policy has read last, and gives back to b
// what is reserved for it.
func (c *Call) dropAnswer(b Budget) {
	if a := c.answer; a != nil {
		held := a.kept
		c.answer = nil
		b.Release(held)
	}
}

// readDocument reads an answer that is one JSON document, of which the texts and the
// buffer that it takes to read them may have limit. p holds what stays of it.
func (a *Answer) readDocument(limit int64, p *purse) (err error) {
	r := dialect.NewReader(a.format, a.framing, dialect.AnswerOptions{MaxCost: limit})
	if err = p.take(r.Kept()); err != nil {
		return err
	}
	if a.document, err = r.ReadWith(a.body, p.take); err != nil {
		return err
	}
	cost, n := a.document.Cost(), longest(&a.document.Content)
	if cost+int64(n) > limit {
		return errTooLarge()
	}
	return p.settle(cost + bufferSize(n))
}

// events calls do for every event of the stream, with memory from b. room returns what
// is left for the next one, with what the Reader knows of the stream, and limit is the
// most that reading one may take. do gets what is left beside the event, and m for what
// it takes until the next one.
func (a *Answer) events(b Budget, limit int64, room func() int64, do func(e *dialect.Event, left int64, m dialect.Memory) error) error {
	r := dialect.NewReader(a.format, a.framing, dialect.AnswerOptions{})
	p := purse{budget: b}
	defer func() { _ = p.settle(0) }()
	for frame, err := range dialect.Frames(a.framing, a.body) {
		if err != nil {
			return err
		}
		if err = p.settle(r.Kept()); err != nil {
			return err
		}
		most := min(room()-r.Kept()-readerNotes(len(frame)), limit)
		if most <= 0 {
			return errTooLarge()
		}
		r.Limit(most)
		e, err := r.ReadWith(frame, p.take)
		if err != nil {
			return err
		}
		if err = do(e, room()-r.Kept()-e.Cost(), p.take); err != nil {
			return err
		}
	}
	return nil
}

// streamTexts is the memory of the texts of a stream while they are read.
type streamTexts struct {
	// purse holds what they have in use.
	*purse
	// cost is what the texts count against limit, that of an answer.
	cost, limit int64
	// left is what they may have in use beside that and the event at hand.
	left int64
	// longest is the length of the longest text with escape sequences, which takes a
	// buffer to read.
	longest int
}

// take reserves n bytes that are about to be taken, for which cost counts against the
// limit.
func (s *streamTexts) take(cost, n int64) error {
	s.cost += cost
	s.left -= n
	if s.cost+int64(s.longest) > s.limit || s.left < 0 {
		return errTooLarge()
	}
	return s.purse.take(n)
}

// give gives back n bytes that are not in use any more, of which cost has counted
// against the limit.
func (s *streamTexts) give(cost, n int64) {
	s.cost -= cost
	s.left += n
	_ = s.settle(s.held - n)
}

// readStream reads the texts of a stream, those of each run put together. limit is what
// counts for the texts, and what one event may take. What is in use while they are read
// may be more: half as much again while their lists grow, and beside them the event at
// hand and what the Reader knows. p holds what stays of it.
func (a *Answer) readStream(limit int64, p *purse) error {
	bound := limit + limit/2 + limit + 2*readerRoom
	s := &streamTexts{purse: p, limit: limit}
	if err := p.take(jsonval.MapSizeOf(0, runSize)); err != nil {
		return err
	}
	a.items, a.runs = nil, map[dialect.Run]int{}
	room := func() int64 { return bound - s.held - bufferSize(s.longest) }
	err := a.events(p.budget, limit, room, func(e *dialect.Event, left int64, _ dialect.Memory) error {
		s.left = left
		for i := range e.Texts {
			if err := a.addText(s, e, i); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return p.take(bufferSize(s.longest))
}

// addText adds the text i of an event to the items: to that of its run, or as one of
// its own.
func (a *Answer) addText(s *streamTexts, e *dialect.Event, i int) error {
	text := e.Texts[i]
	it := item{form: text.Form, escaped: text.Escaped}
	it.text.reset(&e.Content, i, 0)
	it.text.content = nil
	run, piece := e.Run(i)
	if !piece {
		raw := e.Raw(text.Span)
		if of, _, ok := e.Place(i); ok {
			// It is the path of a run, and says it again where the last one was the same.
			of.Kind = 0
			last, said := a.runs[of]
			it.text.Repeat = said && bytes.Equal(raw, a.items[last].raw)
			if err := a.addRun(s, of, len(a.items)); err != nil {
				return err
			}
		}
		if err := s.take(int64(len(raw)), jsonval.AllocSize(int64(len(raw)), false)); err != nil {
			return err
		}
		// A copy: the event goes, with all that it holds.
		it.raw = bytes.Clone(raw)
		if err := a.addItem(s, it); err != nil {
			return err
		}
		if text.Escaped {
			s.longest = max(s.longest, len(raw))
		}
		return nil
	}
	at, open := a.runs[run]
	if !open {
		at, it.text.Run = len(a.items), run
		if err := a.addItem(s, it); err != nil {
			return err
		}
		if err := a.addRun(s, run, at); err != nil {
			return err
		}
	}
	joined := &a.items[at].joined
	n := e.TextLen(text)
	if len(*joined)+n > cap(*joined) {
		// The old one is there until it is copied.
		old, room := int64(cap(*joined)), int64(2*cap(*joined)+n)
		if err := s.take(room, jsonval.AllocSize(room, false)); err != nil {
			return err
		}
		*joined = append(make([]byte, 0, room), *joined...)
		s.give(old, jsonval.AllocSize(old, false))
	}
	// A text with escape sequences is written to its place right away.
	*joined = append(*joined, e.TextBytes((*joined)[len(*joined):], text)...)
	return nil
}

// addItem adds an item to the list.
func (a *Answer) addItem(s *streamTexts, it item) error {
	size := func(n int) int64 { return jsonval.AllocSize(int64(n)*itemSize, true) }
	was, room := cap(a.items), cap(a.items)
	if len(a.items) == was {
		room = max(was+was/2, 4)
	}
	// The old list is there until it is copied.
	if err := s.take(itemCost, jsonval.AllocSize(int64(len(it.text.Type)), false)+size(room)); err != nil {
		return err
	}
	if room > was {
		a.items = append(make([]item, 0, room), a.items...)
	}
	a.items = append(a.items, it)
	s.give(0, size(was))
	return nil
}

// addRun notes that the item at is that of the run, or the last one with its path.
func (a *Answer) addRun(s *streamTexts, run dialect.Run, at int) error {
	if _, there := a.runs[run]; !there {
		n := int64(len(a.runs))
		words := jsonval.AllocSize(int64(len(run.Type)), false) + jsonval.AllocSize(int64(len(run.Place)), false)
		more, was := jsonval.MapSizeOf(n+1, runSize)-jsonval.MapSizeOf(n, runSize), int64(0)
		if more > 0 {
			// One table of the map at a time is there until its entries have moved.
			was = min(jsonval.MapSizeOf(n, runSize), jsonval.MapSpare(math.MaxInt32, runSize))
		}
		if err := s.take(0, words+more+was); err != nil {
			return err
		}
		defer s.give(0, was)
	}
	a.runs[run] = at
	return nil
}

// Texts returns every text of the answer. The pieces of a run come as one, at the
// place of the first, so a Policy sees no difference between a stream that the
// Node holds and an answer that is one document. Apply puts a new body in the
// place of the message's, in which the new content of a run is spread over the
// events that had what it changes.
func (a *Answer) Texts() *Texts {
	return &Texts{source: a.texts, change: a.apply, budget: a.budget, signed: a.format.API.SignsReasoning()}
}

// texts is Texts.source.
func (a *Answer) texts(t *Text, yield func(*Text) bool) {
	if a.document != nil {
		whole(&a.document.Content, t, yield)
		return
	}
	for i := range a.items {
		it := &a.items[i]
		texts := t.texts
		*t = it.text
		if t.texts, t.at = texts, i; it.raw == nil {
			t.is(it.joined)
		} else {
			t.is(texts.read(&dialect.Content{Body: it.raw}, dialect.Text{Span: dialect.Span{End: len(it.raw)}, Form: it.form, Escaped: it.escaped}))
		}
		if !yield(t) {
			return
		}
	}
}

// apply is Texts.change.
func (a *Answer) apply(ctx context.Context, x filter.Exchange, changes []change) error {
	var body []byte
	var held int64
	var err error
	if a.document != nil {
		body, held, err = rewritten(x, a.body, &a.document.Content, changes)
	} else {
		body, held, err = a.rewriteStream(x, changes)
	}
	if err != nil || same(body, a.body) {
		return err
	}
	// What the old body reads as goes before the data plane gives its memory back.
	a.call.dropAnswer(x)
	a.body, a.document, a.items, a.runs = nil, nil, nil, nil
	return replace(ctx, x, body, held)
}

// rewriteStream returns the body of a stream with the changes, of which held bytes
// stay reserved. Half of changeBound is that of the new body. One event may have all
// of it, and what it takes to read that and to change it comes several times.
func (a *Answer) rewriteStream(x filter.Exchange, changes []change) (body []byte, held int64, err error) {
	bound := changeBound(len(a.body))
	size, written := int64(len(a.body)), int64(len(a.body))
	for _, c := range changes {
		size, written = size+int64(len(c.with)), written+int64(jsonval.EscapedLen(c.with)+len(`""`))
	}
	if size > bound/2 {
		return nil, 0, errTooLarge()
	}
	notes := jsonval.AllocSize(int64(len(changes))*spreadSize, true)
	if err := x.Reserve(notes); err != nil {
		return nil, 0, err
	}
	defer x.Release(notes)
	var out jsonval.Buffer
	defer out.Drop()
	out.Reset(x, int(bound/2))
	out.Grow(int(min(written, bound/2)))
	r := newRewriter(a, changes)
	// What the texts of an event read as and will read as is there beside it.
	most := 3*bound + 2*readerRoom
	err = a.events(x, most, func() int64 { return most }, func(e *dialect.Event, left int64, m dialect.Memory) error {
		frame, err := r.frame(e, left, m)
		if err != nil {
			return err
		}
		out.Append(frame)
		return out.Err()
	})
	switch {
	case errors.Is(err, jsonval.ErrOutputTooLarge):
		return nil, 0, errTooLarge()
	case err != nil:
		return nil, 0, err
	}
	return out.Take()
}

// rewriter puts changes into the events of a stream, one after the other.
type rewriter struct {
	runs map[dialect.Run]int
	// changes are in the order of their items, and spreads are those of the runs
	// among them.
	changes []change
	spreads []spread
	// at is the number of the next item: a text that is no piece, or a run whose first
	// piece has not come yet.
	at int
}

// spreadSize is the size of a spread, in bytes.
const spreadSize = 56

// newRewriter returns the rewriter for the changes of a.
func newRewriter(a *Answer, changes []change) *rewriter {
	r := &rewriter{runs: a.runs, changes: changes, spreads: make([]spread, len(changes))}
	for i, c := range changes {
		if it := &a.items[c.at]; it.raw == nil {
			r.spreads[i] = newSpread(it.joined, c.with)
		}
	}
	return r
}

// find returns which of the changes is that of the text i of the event, or that of
// the run that it is a piece of, and -1 for none.
func (r *rewriter) find(e *dialect.Event, i int) (at int, piece bool) {
	item := r.at
	run, piece := e.Run(i)
	if piece {
		item = r.runs[run]
	}
	if item == r.at {
		r.at++
	}
	at, ok := slices.BinarySearchFunc(r.changes, item, func(c change, item int) int { return c.at - item })
	if !ok {
		return -1, piece
	}
	return at, piece
}

// frame returns the frame of the event with the changes. What it takes is at most left,
// and m reserves it.
func (r *rewriter) frame(e *dialect.Event, left int64, m dialect.Memory) ([]byte, error) {
	first, changed := r.at, 0
	for i := range e.Texts {
		if at, _ := r.find(e, i); at >= 0 {
			changed++
		}
	}
	if changed == 0 {
		return e.Bytes()
	}
	take := func(n int64) error {
		if left -= n; left <= 0 {
			return errTooLarge()
		}
		return m(n)
	}
	if err := take(rewriting(changed)); err != nil {
		return nil, err
	}
	rs := make([]dialect.Rewrite, 0, changed)
	r.at = first
	for i, t := range e.Texts {
		at, piece := r.find(e, i)
		if at < 0 {
			continue
		}
		with := r.changes[at].with
		if piece {
			n := e.TextLen(t)
			c, ok := r.spreads[at].next(n)
			if !ok {
				continue
			}
			if t.Escaped {
				if err := take(jsonval.AllocSize(int64(n), false)); err != nil {
					return nil, err
				}
			}
			if err := take(jsonval.AllocSize(int64(c.size(n)), false)); err != nil {
				return nil, err
			}
			with = c.apply(e.TextBytes(nil, t))
		}
		rs = append(rs, dialect.Rewrite{Text: i, With: with})
	}
	if len(rs) == 0 {
		return e.Bytes()
	}
	return e.RewriteWith(rs, left, m)
}

// spread gives a run other content over the pieces that it has. What the old and
// the new content have in common in front and at the end stays in the pieces that
// had it, and what is new in between goes into those that had what it stands for,
// each getting no more than it had, but for the last one, which gets the rest.
type spread struct {
	// from and to bound what changes in the old content.
	from, to int
	// new is what comes there and has not been given out.
	new []byte
	// at is where the next piece starts in the old content, and done says that the
	// new content is all given out.
	at   int
	done bool
}

// newSpread returns the spread of a run that read as before and reads as after
// from now on.
func newSpread(before, after []byte) spread {
	from := 0
	for from < len(before) && from < len(after) && before[from] == after[from] {
		from++
	}
	for from > 0 && !starts(before, from) || from > 0 && !starts(after, from) {
		from--
	}
	end := 0
	for end < len(before)-from && end < len(after)-from && before[len(before)-1-end] == after[len(after)-1-end] {
		end++
	}
	for end > 0 && (!starts(before, len(before)-end) || !starts(after, len(after)-end)) {
		end--
	}
	s := spread{from: from, to: len(before) - end, new: after[from : len(after)-end]}
	s.done = s.from == s.to && len(s.new) == 0
	return s
}

// starts reports whether a character starts at i of b, or b ends there.
func starts(b []byte, i int) bool { return i == len(b) || utf8.RuneStart(b[i]) }

// next returns what becomes of the next piece of the run, of n bytes, and false where
// it stays as it is.
func (s *spread) next(n int) (cut, bool) {
	start := s.at
	end := start + n
	s.at = end
	if s.done || end < s.from || end == s.from && end < s.to {
		return cut{}, false
	}
	// The piece has something of what changes: the bytes [from, to) of it.
	c := cut{from: max(s.from-start, 0), to: min(s.to, end) - start}
	m := len(s.new)
	if s.done = end >= s.to; !s.done {
		m = min(c.to-c.from, m)
		for m > 0 && !starts(s.new, m) {
			m--
		}
	}
	c.with, s.new = s.new[:m], s.new[m:]
	return c, true
}

// cut puts with in the place of the bytes [from, to) of a piece.
type cut struct {
	from, to int
	with     []byte
}

// size returns the length that a piece of n bytes has afterwards.
func (c cut) size(n int) int { return n - (c.to - c.from) + len(c.with) }

// apply returns what the piece reads as afterwards, in memory of its own.
func (c cut) apply(piece []byte) []byte {
	out := append(make([]byte, 0, c.size(len(piece))), piece[:c.from]...)
	return append(append(out, c.with...), piece[c.to:]...)
}
