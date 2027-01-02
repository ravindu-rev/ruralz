// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// event is one event, message, line or chunk of a stream, as the bytes of
// its framing.
type event struct {
	data []byte
	// content reports a content event, on which a Node commits.
	content bool
	// piece is the number of the piece the event holds, from 1; 0 for none.
	piece int
	// usage reports the event with the final usage.
	usage bool
}

// errPlace is a Position that the answer does not have.
var errPlace = errors.New("the answer has no such place")

// index returns the index of the event before which p lies in events.
func index(events []event, p Position) (int, error) {
	last := max(len(events)-1, 0)
	i := -1
	switch p.place {
	case atBody:
		return 0, nil
	case atContent:
		i = slices.IndexFunc(events, func(e event) bool { return e.content })
	case atPiece:
		if i = slices.IndexFunc(events, func(e event) bool { return e.piece == p.piece && p.piece > 0 }); i >= 0 {
			i++
		}
	case atUsage:
		if i = slices.IndexFunc(events, func(e event) bool { return e.usage }); i < 0 {
			i = last
		}
	case atEnd:
		return last, nil
	default:
	}
	if i < 0 || i >= len(events) {
		return 0, fmt.Errorf("%w: %s, of %d events", errPlace, p, len(events))
	}
	return i, nil
}

// encoder turns an Answer into the bytes of one API: the events of a stream,
// or one document.
type encoder struct {
	d   v1alpha1.AIDialect
	q   *request
	a   *Answer
	can ability
	use ai.Usage
	// total counts the pieces of the answer, pieces those sent so far.
	total, pieces int
	// mint makes an ID that starts with prefix, and store one that names
	// state the account keeps.
	mint, store func(prefix string) string
	// sign makes what signs a text of the reasoning.
	sign func(text string) string

	// id is the ID of a stream of Chat Completions, which every chunk bears.
	id     string
	events []event
	err    error
}

// newEncoder returns the encoder of a as the answer to q, or why the API of
// q cannot express a.
func newEncoder(d v1alpha1.AIDialect, q *request, a *Answer, prompt int64, mint, store func(string) string) (*encoder, error) {
	e := &encoder{d: d, q: q, a: a, can: abilities(d, q.wire, q.stream), mint: mint, store: store}
	if err := e.can.check(a); err != nil {
		return nil, fmt.Errorf("%s of %s: %w", q.wire, d, err)
	}
	e.total = a.pieces(e.wholeCalls())
	if a.Container && q.wire == wireResponses {
		e.total++ // the code
	}
	if a.Join && (e.total == 0 || a.UsageAt == UsageAfter) {
		return nil, errors.New("Join needs a piece, and an event that ends the answer with its usage") //nolint:staticcheck // ST1005: Join is the name of a field.
	}
	e.use = a.usage(prompt, e.total)
	return e, nil
}

// wholeCalls reports whether the API sends a tool call in one event.
func (e *encoder) wholeCalls() bool {
	switch e.q.wire {
	case wireGemini, wireOllama:
		return true
	case wireChat:
		return e.d != v1alpha1.AIDialectOpenAI
	default:
		return false
	}
}

// signature is what signs the reasoning of the answer.
func (e *encoder) signature() string { return e.sign(strings.Join(e.a.Thinking, "")) }

// fail keeps the first error of an encoding.
func (e *encoder) fail(err error) {
	if e.err == nil {
		e.err = err
	}
}

// json encodes v.
func (e *encoder) json(v any) []byte {
	b, err := marshal(v)
	if err != nil {
		e.fail(err)
	}
	return b
}

// sse frames v as an event of a Server-Sent Events stream, named name unless
// that is "".
func (e *encoder) sse(name string, v any) []byte {
	var b []byte
	if name != "" {
		b = append(append(append(b, "event: "...), name...), '\n')
	}
	return append(append(append(b, "data: "...), e.json(v)...), "\n\n"...)
}

// opening adds an event without content.
func (e *encoder) opening(data []byte) { e.events = append(e.events, event{data: data}) }

// content adds a content event that holds no piece.
func (e *encoder) content(data []byte) { e.events = append(e.events, event{data: data, content: true}) }

// piece adds a content event with the next piece.
func (e *encoder) piece(data []byte) {
	e.pieces++
	e.events = append(e.events, event{data: data, content: true, piece: e.pieces})
}

// ending adds an event that ends the answer; usage says whether it carries
// the final usage.
func (e *encoder) ending(data []byte, usage bool) {
	e.events = append(e.events, event{data: data, usage: usage})
}

// reported reports whether the answer carries its usage at the end.
func (e *encoder) reported() bool { return e.a.UsageAt != UsageNever }

// grown returns the usage after k of n steps: the output counts grow, and
// the last step has the final ones.
func (e *encoder) grown(k, n int) ai.Usage {
	u := e.use
	if k < n {
		u.Output = u.Output * int64(k) / int64(n)
		u.Reasoning = min(u.Reasoning, u.Output)
	}
	return u
}

// halves splits a document into the two events of an answer that is no
// stream.
func halves(doc []byte) []event {
	half := len(doc) / 2
	return []event{{data: doc[:half]}, {data: doc[half:]}}
}

// writes returns the events of a Raw answer.
func (r *Raw) writes() []event {
	events := make([]event, 0, len(r.Writes))
	for i, w := range r.Writes {
		events = append(events, event{data: w, content: true, piece: i + 1})
	}
	return events
}

// step is one thing the handler does after the headers: write, wait at a
// gate, or break the answer.
type step struct {
	data  []byte
	gate  *Gate
	fault FaultKind
}

// plan lays out the answer a whose body is events: what comes before the
// headers and what comes after. report is the error a Report sends. halved
// marks a body of one document, whose places are its two halves.
func plan(events []event, a *Answer, report []byte, halved bool) (before, after []step, err error) {
	place := func(p Position) (int, error) {
		if halved && p.place != atBody {
			return 1, nil
		}
		return index(events, p)
	}
	at := make([][]step, len(events)+1)
	for i, h := range a.Holds {
		if h.At.place == atHeaders {
			before = append(before, step{gate: h.Gate})
			continue
		}
		k, err := place(h.At)
		if err != nil {
			return nil, nil, fmt.Errorf("Holds[%d]: %w", i, err) //nolint:staticcheck // ST1005: Holds is the name of a field.
		}
		at[k] = append(at[k], step{gate: h.Gate})
	}
	end := len(events)
	if f := a.Fault; f != nil {
		if f.At.place == atHeaders {
			return append(before, step{fault: f.Kind}), nil, nil
		}
		if end, err = place(f.At); err != nil {
			return nil, nil, fmt.Errorf("Fault: %w", err)
		}
		if f.Kind == Report {
			at[end] = append(at[end], step{data: report})
		}
		at[end] = append(at[end], step{fault: f.Kind})
	}
	var flat []step
	for i := range events {
		flat = append(flat, at[i]...)
		if i == end {
			return before, chunked(flat, a.Chunk), nil
		}
		flat = append(flat, step{data: events[i].data})
	}
	return before, chunked(append(flat, at[len(events)]...), a.Chunk), nil
}

// chunked cuts what steps write into slices of n bytes: whatever lies
// between two other steps is written as one run of bytes, whichever events
// it holds. 0 leaves steps alone.
func chunked(steps []step, n int) []step {
	if n <= 0 {
		return steps
	}
	var out []step
	var run []byte
	flush := func() {
		for part := range slices.Chunk(run, n) {
			out = append(out, step{data: part})
		}
		run = nil
	}
	for _, s := range steps {
		if s.gate == nil && s.fault == "" {
			run = append(run, s.data...)
			continue
		}
		flush()
		out = append(out, s)
	}
	flush()
	return out
}
