// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"context"
	"errors"
	"net/http"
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
	body    []byte
	format  dialect.Format
	framing dialect.Framing
	// document is an answer that is one JSON document.
	document *dialect.Event
	// items are the texts of a stream, a run at the place of its first piece, and
	// runs the numbers of the runs among them.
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

// itemCost is what an item takes, in bytes, with the room that a list doubles.
const itemCost = 512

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
	switch {
	case c.request == nil || c.passing || c.endpoint.Operation != dialect.OpGenerate:
		return nil, nil
	case m.Generated() || m.Status() < http.StatusOK || m.Status() >= http.StatusMultipleChoices:
		return nil, nil
	}
	body, err := m.Body(ctx)
	if err != nil {
		return nil, err
	}
	if a := c.answer; a != nil && len(body) == len(a.body) && (len(body) == 0 || &body[0] == &a.body[0]) {
		return a, nil
	}
	a := &Answer{body: body, format: c.request.Decoded.Format()}
	a.framing = a.format.Framing(m.Header().Get("Content-Type"))
	most := filter.DecodedLimitFactor * c.calls.options.Limits.ResponseBody
	err = Within(x, int64(len(body)), most, func(bound int64) (int64, error) {
		if a.framing == dialect.FramingNone {
			return a.readDocument(bound)
		}
		return a.readStream(bound)
	})
	switch {
	case errors.Is(err, jsonval.ErrTooLarge):
		return nil, &StatusError{http.StatusBadGateway, errcode.Wrap("RZ-AI-013", err)}
	case err != nil:
		return nil, err
	}
	c.answer = a
	return a, nil
}

// readDocument reads an answer that is one JSON document.
func (a *Answer) readDocument(bound int64) (kept int64, err error) {
	r := dialect.NewReader(a.format, a.framing, dialect.AnswerOptions{MaxCost: bound})
	if a.document, err = r.Read(a.body); err != nil {
		return 0, err
	}
	kept = a.document.Cost()
	longest := 0
	for _, t := range a.document.Texts {
		if t.Escaped {
			longest = max(longest, t.End-t.Start)
		}
	}
	if kept += int64(longest); kept > bound {
		return 0, errTooLarge()
	}
	return kept, nil
}

// events calls do for every event of the stream, with a bound of what reading one
// may take.
func (a *Answer) events(bound int64, do func(e *dialect.Event) error) error {
	r := dialect.NewReader(a.format, a.framing, dialect.AnswerOptions{MaxCost: bound})
	f := dialect.NewFramer(a.framing, len(a.body))
	read := func(frame []byte) error {
		e, err := r.Read(frame)
		if err != nil {
			return err
		}
		return do(e)
	}
	for frame, err := range f.Feed(a.body) {
		if err == nil {
			err = read(frame)
		}
		if err != nil {
			return err
		}
	}
	rest, err := f.Close()
	if err != nil || len(rest) == 0 {
		return err
	}
	return read(rest)
}

// readStream reads the texts of a stream, those of each run put together.
func (a *Answer) readStream(bound int64) (kept int64, err error) {
	a.items, a.runs = nil, map[dialect.Run]int{}
	longest := 0
	take := func(n int) error {
		if kept += int64(n); kept+int64(longest) > bound {
			return errTooLarge()
		}
		return nil
	}
	err = a.events(bound, func(e *dialect.Event) error {
		for i := range e.Texts {
			var t Text
			t.reset(&e.Content, i, 0)
			t.content = nil
			run, piece := e.Run(i)
			if !piece {
				raw := e.Raw(e.Texts[i].Span)
				if err := take(itemCost + len(raw)); err != nil {
					return err
				}
				if e.Texts[i].Escaped {
					longest = max(longest, len(raw))
				}
				a.items = append(a.items, item{text: t, raw: raw, form: e.Texts[i].Form, escaped: e.Texts[i].Escaped})
				continue
			}
			at, open := a.runs[run]
			if !open {
				if err := take(itemCost); err != nil {
					return err
				}
				at, a.runs[run] = len(a.items), len(a.items)
				t.Run = run
				a.items = append(a.items, item{text: t})
			}
			text := e.TextBytes(nil, e.Texts[i])
			joined := &a.items[at].joined
			if len(*joined)+len(text) > cap(*joined) {
				// The old one is there until it is copied.
				room := 2*cap(*joined) + len(text)
				if err := take(room); err != nil {
					return err
				}
				kept -= int64(cap(*joined))
				*joined = append(make([]byte, 0, room), *joined...)
			}
			*joined = append(*joined, text...)
		}
		return nil
	})
	return kept + int64(longest), err
}

// Texts returns every text of the answer. The pieces of a run come as one, at the
// place of the first, so a Policy sees no difference between a stream that the
// Node holds and an answer that is one document. Apply puts a new body in the
// place of the message's, in which the new content of a run is spread over the
// events that had what it changes.
func (a *Answer) Texts() *Texts {
	return &Texts{source: a.texts, change: a.apply}
}

// texts is Texts.source.
func (a *Answer) texts(t *Text, yield func(*Text) bool) {
	if a.document != nil {
		for i := range a.document.Texts {
			if t.reset(&a.document.Content, i, i); !yield(t) {
				return
			}
		}
		return
	}
	for i := range a.items {
		it := &a.items[i]
		texts := t.texts
		*t = it.text
		if t.texts, t.at = texts, i; it.raw == nil {
			t.is(it.joined)
		} else {
			content := dialect.Content{Body: it.raw}
			b := content.TextBytes(texts.buffer, dialect.Text{Span: dialect.Span{End: len(it.raw)}, Form: it.form, Escaped: it.escaped})
			if it.escaped {
				texts.buffer = b[:0]
			}
			t.is(b)
		}
		if !yield(t) {
			return
		}
	}
}

// apply is Texts.change.
func (a *Answer) apply(ctx context.Context, x filter.Exchange, changes []change) error {
	var body []byte
	err := changing(x, len(a.body), func(most int64) (err error) {
		if a.document != nil {
			body, err = a.document.Rewrite(rewrites(changes, 0), most)
			return err
		}
		body, err = a.rewritten(changes, most)
		return err
	})
	if err != nil {
		return err
	}
	return x.Message().SetBody(ctx, body)
}

// rewritten returns the body of a stream with the changes.
func (a *Answer) rewritten(changes []change, most int64) ([]byte, error) {
	size := len(a.body)
	spreads := map[int]*spread{}
	with := make(map[int][]byte, len(changes))
	for _, c := range changes {
		if it := &a.items[c.at]; it.raw == nil {
			spreads[c.at] = newSpread(it.joined, c.with)
		} else {
			with[c.at] = c.with
		}
		size += len(c.with)
	}
	// The new body, and what reading and changing one event takes beside it.
	if int64(size) > most/2 {
		return nil, errTooLarge()
	}
	out := make([]byte, 0, size)
	bound := most / 2
	at, runs := 0, map[dialect.Run]int{}
	err := a.events(bound, func(e *dialect.Event) error {
		var rs []dialect.Rewrite
		for i := range e.Texts {
			run, piece := e.Run(i)
			n, open := at, false
			if piece {
				n, open = runs[run]
			}
			if !open {
				n = at
				at++
				if piece {
					runs[run] = n
				}
			}
			if !piece {
				if w, ok := with[n]; ok {
					rs = append(rs, dialect.Rewrite{Text: i, With: w})
				}
				continue
			}
			if s := spreads[n]; s != nil {
				if w, ok := s.next(e.TextBytes(nil, e.Texts[i])); ok {
					rs = append(rs, dialect.Rewrite{Text: i, With: w})
				}
			}
		}
		frame, err := e.Bytes()
		if len(rs) > 0 {
			frame, err = e.Rewrite(rs, bound)
		}
		if err != nil {
			return err
		}
		if int64(len(out)+len(frame)) > most/2 {
			return errTooLarge()
		}
		out = append(out, frame...)
		return nil
	})
	return out, err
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
func newSpread(before, after []byte) *spread {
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
	s := &spread{from: from, to: len(before) - end, new: after[from : len(after)-end]}
	s.done = s.from == s.to && len(s.new) == 0
	return s
}

// starts reports whether a character starts at i of b, or b ends there.
func starts(b []byte, i int) bool { return i == len(b) || utf8.RuneStart(b[i]) }

// next returns what the next piece of the run reads as, and false where it stays
// as it is.
func (s *spread) next(piece []byte) ([]byte, bool) {
	start := s.at
	end := start + len(piece)
	s.at = end
	if s.done || end < s.from || end == s.from && end < s.to {
		return nil, false
	}
	// The piece has something of what changes: the bytes [from, to) of it.
	from, to := max(s.from-start, 0), min(s.to, end)-start
	n := len(s.new)
	if s.done = end >= s.to; !s.done {
		n = min(to-from, n)
		for n > 0 && !starts(s.new, n) {
			n--
		}
	}
	out := make([]byte, 0, len(piece)-(to-from)+n)
	out = append(append(append(out, piece[:from]...), s.new[:n]...), piece[to:]...)
	s.new = s.new[n:]
	return out, true
}
