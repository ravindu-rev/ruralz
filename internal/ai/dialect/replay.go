// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"fmt"
	"iter"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// ReplayOptions bounds a replay.
type ReplayOptions struct {
	// MaxEvent is the longest event that the stream may have, in bytes: the
	// limits.maxChunkBytes of the Gateway.
	MaxEvent int
	// MaxCost bounds the memory that the replay takes, the stream included.
	MaxCost int64
}

// replayPiece is the longest piece of a text that one event of a replay has, in
// bytes. A client reads a stream piece by piece, and what looks at each event has a
// bound for it.
const replayPiece = 4 << 10

// Replay returns the body with which the API gives the answer doc, the document of
// an Assembly, to a request whose Request.Format is f: the document itself, or the
// events of a stream, in the framing that Format.Framing says for an answer without
// a Content-Type. The stream ends as the one of a provider does, and has the usage
// where the client would have got it
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache").
//
// It has m reserve what it takes. An error that matches jsonval.ErrTooLarge says
// that this is more than ReplayOptions allows, or that an event would be, in which case
// it matches ErrFrameTooLarge too. That of m is its own, and any other says that doc is
// no answer that the API has a stream for.
func (f Format) Replay(doc []byte, o ReplayOptions, m Memory) ([]byte, error) {
	if !f.Stream {
		return doc, nil
	}
	return f.replay(doc, o.MaxEvent, &budget{max: o.MaxCost, memory: m})
}

// replay is Replay for a stream, whose events have at most most bytes, with what it takes
// on the budget b.
func (f Format) replay(doc []byte, most int, b *budget) ([]byte, error) {
	r := &replay{budget: *b, f: f, framing: f.Framing(""), doc: doc, most: most}
	defer func() { *b = r.budget }()
	err := r.x.Reset(doc, r.indexing(jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}))
	switch {
	case spent(err):
		return nil, err
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrMalformed, err)
	case !f.whole(&r.x):
		return nil, errNoStream("no whole answer")
	}
	if err = r.take(r.x.Kept()); err != nil {
		return nil, err
	}
	switch f.API {
	case APIChat:
		r.chat()
	case APIResponses:
		r.responses()
	case APIMessages, APIInvoke:
		r.messages()
	case APIGemini:
		r.gemini()
	case APIConverse:
		r.converse()
	case APIOllama:
		r.ollama()
	default:
		// No document of another API is whole.
	}
	if r.framing == FramingArray {
		r.put("]")
	}
	if r.err != nil {
		return nil, r.err
	}
	return r.out, nil
}

// replay is a document on its way to a stream.
type replay struct {
	budget
	f       Format
	framing Framing
	// doc is the document, and x the index of it.
	doc []byte
	x   jsonval.Index
	// out is the stream so far, with events events of at most most bytes.
	out    []byte
	events int64
	most   int
	err    error
}

// event adds the event name with the object whose members fill writes, once to
// measure it and once more.
func (r *replay) event(name string, fill func(w *writer)) {
	if r.err != nil {
		return
	}
	before, start := r.cost, len(r.out)
	text, err := r.written(func(w *writer) { w.object(func() { fill(w) }) })
	if err == nil && r.framing == FramingEvents {
		text, err = r.f.API.message(name, text, &r.budget)
	}
	if err != nil {
		r.err = err
		return
	}
	// What the event takes by itself is gone once it is a part of the stream.
	spent := r.cost - before
	switch r.framing {
	case FramingSSE:
		if name != "" {
			r.put("event: ", name, "\n")
		}
		r.put("data: ")
		r.add(text)
		r.put("\n\n")
	case FramingArray:
		if r.events == 0 {
			r.put("[")
		} else {
			r.put(",\n")
		}
		r.add(text)
	case FramingLines:
		r.add(text)
		r.put("\n")
	default:
		r.add(text)
	}
	r.cost -= spent
	if r.events++; r.err == nil && len(r.out)-start > r.most {
		r.err = overEvent()
	}
}

// overEvent is the error of an answer of which no event of its stream has room for what
// that has to say.
func overEvent() error {
	return fmt.Errorf("%w: %w", ErrFrameTooLarge, tooLarge("an event over the limit of its stream"))
}

// add adds p to the stream.
func (r *replay) add(p []byte) {
	if r.err == nil {
		r.out, r.err = r.extend(r.out, p)
	}
}

// put adds words of the framing to the stream.
func (r *replay) put(words ...string) {
	for _, s := range words {
		r.add([]byte(s))
	}
}

// value returns the JSON text of the value or the name at p.
func (r *replay) value(p jsonval.Pos) []byte { return r.x.Raw(p) }

// text returns what stands between the quotes of the string at p, and nothing for
// any other value.
func (r *replay) text(p jsonval.Pos) []byte {
	if r.x.Kind(p) != jsonval.KindString {
		return nil
	}
	return inside(r.value(p))
}

// lost refuses the document for what it says and no event of the API does, since the
// client of the stream would never get that.
func (r *replay) lost(what string) {
	if r.err == nil {
		r.err = errNoStream(what)
	}
}

// expect refuses a document that says something at p in another kind than kind, the
// only one that the events have there.
func (r *replay) expect(p jsonval.Pos, kind jsonval.Kind) {
	if r.x.Kind(p) != kind && !empty(&r.x, p) {
		r.lost("a value of a kind that no event has")
	}
}

// words is text for a string whose pieces are all that the stream says of it.
func (r *replay) words(p jsonval.Pos) []byte {
	r.expect(p, jsonval.KindString)
	return r.text(p)
}

// objects returns the elements of the list at p with their numbers. All of them are
// objects, or the document makes no stream.
func (r *replay) objects(p jsonval.Pos) iter.Seq2[int, jsonval.Pos] {
	r.expect(p, jsonval.KindArrayStart)
	for _, e := range r.x.Elements(p) {
		if r.x.Kind(e) != jsonval.KindObjectStart {
			r.lost("an element that no event has")
		}
	}
	return r.x.Elements(p)
}

// only has the document make no stream if the object at p says more than what is
// among names, separated by spaces.
func (r *replay) only(p jsonval.Pos, names string) {
	r.expect(p, jsonval.KindObjectStart)
	for k, v := range r.x.Members(p) {
		if !r.named(k, names) && !empty(&r.x, v) {
			r.lost("a member that no event has")
		}
	}
}

// member writes the member at k with its value at v as they are.
func (r *replay) member(w *writer, k, v jsonval.Pos) { w.member(r.value(k)).condense(r.value(v)) }

// members writes the members of the object at p that are not among those of apart,
// names separated by spaces, as they are.
func (r *replay) members(w *writer, p jsonval.Pos, apart string) {
	for k, v := range r.x.Members(p) {
		if !r.named(k, apart) {
			r.member(w, k, v)
		}
	}
}

// chosen writes the members of the object at p that are among names.
func (r *replay) chosen(w *writer, p jsonval.Pos, names string) {
	for k, v := range r.x.Members(p) {
		if r.named(k, names) {
			r.member(w, k, v)
		}
	}
}

// named reports whether the name at k is one of names, separated by spaces.
func (r *replay) named(k jsonval.Pos, names string) bool {
	var buf [maxWord]byte
	return has(names, wordAt(&r.x, k, &buf))
}

// inString returns the JSON text at p as it reads between the quotes of a string.
func (r *replay) inString(p jsonval.Pos) []byte {
	n := 0
	for run := range runs(r.value(p)) {
		n += jsonval.EscapedLen(run)
	}
	out, err := r.room(n)
	for run := range runs(r.value(p)) {
		if err == nil {
			out, err = jsonval.AppendEscaped(out, run)
		}
	}
	if err != nil && r.err == nil {
		r.err = err
	}
	return out
}

// pieces yields text, what stands between the quotes of a string, in pieces of at
// most n bytes that have whole characters: none where there is none.
func pieces(text []byte, n int) iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		for len(text) > 0 {
			cut := len(text)
			if cut > n {
				cut = cutRaw(text, n)
			}
			if !yield(text[:cut]) {
				return
			}
			text = text[cut:]
		}
	}
}

// quote writes text, what stands between the quotes of a string, as one.
func quote(w *writer, text []byte) { w.text(func() { put(w, text) }) }
