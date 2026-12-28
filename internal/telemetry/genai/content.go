// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"bytes"
	"math/bits"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Budget is what the text of prompts and answers is reserved from: the general
// buffer budget of the Node, limits.maxBufferedBytes.
type Budget interface {
	// ReserveCapture reserves n bytes, or none and returns an error.
	ReserveCapture(n int64, s emit.Stripe) error
	// ReleaseCapture gives n bytes back, from any goroutine.
	ReleaseCapture(n int64, s emit.Stripe)
}

// maxText bounds the JSON text of one attribute
// (docs/architecture/10-observability.md "Content capture").
const maxText = 32 << 10

// outputSlack is what stays free each time that the text of an answer is cut to
// its limit, so that not every piece that follows cuts it again.
const outputSlack = 512

// recorderBytes is what a Recorder takes itself.
const recorderBytes = 1 << 10

// Recorder takes the text of a model call for the span of one of its attempts,
// which waits for it (emit.ContentSpan.Await) until Attach or Drop. It has one
// user at a time. A nil Recorder is that of a call whose text no span shows, and
// its methods do nothing.
//
// It takes no memory that it has not reserved before. Once a reservation is
// refused it gives back all it has, and the span holds no text of the call.
type Recorder struct {
	// span is the one that waits, and nil once nothing more is recorded for it.
	span    emit.ContentSpan
	purse   purse
	content emit.Content
	format  dialect.Format
	// page holds what the client has got so far of an answer that is one document.
	page []byte
	// reader reads the answer as the client gets it, and kept is what of the
	// purse is for the state that it has between two frames.
	reader *dialect.Reader
	kept   int64
	out    box
	// ended is set once no more of the answer is recorded.
	ended bool
}

// Record starts to record an attempt at an AIModel that sets captureContent, and
// copies the prompt: r is the request that the provider gets, as the ai.guardrail
// Policies left it, and s the span of the attempt. A caller records no prompt that
// a guardrail blocked. The memory is reserved from b, on the stripe of the
// request.
//
// It returns nil where no span shows a text: for a model without
// captureContent, for a request that is not sampled, on a Node that exports no
// spans, for an operation that generates nothing, and where b has no room.
func (m *Model) Record(s emit.Span, b Budget, stripe emit.Stripe, r *dialect.Request) *Recorder {
	to, ok := s.(emit.ContentSpan)
	if !ok || !m.capture || r.Operation != dialect.OpGenerate {
		return nil
	}
	rec := &Recorder{span: to, purse: purse{budget: b, stripe: stripe}, format: r.Format()}
	rec.purse.take(recorderBytes)
	rec.content.SystemInstructions = systemOf(&rec.purse, r)
	rec.settle()
	rec.content.InputMessages = inputOf(&rec.purse, r)
	rec.settle()
	if rec.purse.spent {
		return nil
	}
	to.Await()
	return rec
}

// Follow has the text go on s, the span of another attempt with the same request.
// The one before has given the client nothing, so its span waits no more and shows
// no text.
func (r *Recorder) Follow(s emit.Span) {
	if r == nil || r.span == nil {
		return
	}
	to, ok := s.(emit.ContentSpan)
	if !ok {
		// The Node has stopped to export spans since.
		r.Drop()
		return
	}
	r.span.SetContent(emit.Content{})
	r.span = to
	to.Await()
}

// systemOf returns the parts of the system prompt that the API of r keeps apart
// from the messages.
func systemOf(p *purse, r *dialect.Request) []byte {
	x := newBox(p, r.Dialect, 0)
	for i := range r.Parts {
		if r.Parts[i].Message < 0 && r.Parts[i].Role == dialect.RoleSystem && !x.add(&r.Content, i) {
			break
		}
	}
	return x.parts()
}

// inputOf returns the messages of r. The newest one has all the room that it
// needs, in which its oldest parts are the first to go. Those before it come
// whole or, with all that are older, not at all.
func inputOf(p *purse, r *dialect.Request) []byte {
	x := newBox(p, r.Dialect, 0)
	for end := len(r.Parts); end > 0 && !x.cut; x.whole = true {
		before := len(x.pieces)
		if end = x.message(&r.Content, end); x.whole && x.cut {
			x.pieces = x.pieces[:before]
		}
	}
	slices.Reverse(x.pieces)
	return x.messages()
}

// Sent records b, what the client got of the answer, after all Filters. f is how
// all of the answer splits into frames: of a stream b are whole events, and of one
// JSON document, with dialect.FramingNone, any piece, last with the end of it.
// Nobody can read a part of a document, so it is held until then, and one that the
// client never got whole does not show. What a guardrail blocked never comes here,
// and of what it redacted only what it put in its place.
func (r *Recorder) Sent(f dialect.Framing, b []byte, last bool) {
	if r == nil || r.ended {
		return
	}
	if f == dialect.FramingNone && (!last || len(r.page) > 0) {
		r.purse.extend(&r.page, b)
		b = r.page
	}
	switch {
	case r.purse.spent:
		r.Drop()
		return
	case len(b) == 0, f == dialect.FramingNone && !last:
		return
	}
	limit := readCost(b)
	// The Framer may copy the frames, and a read takes a few KiB that it does
	// not count.
	if room := limit + int64(len(b)) + 12<<10; r.purse.take(room) {
		if r.reader == nil {
			r.reader = dialect.NewReader(r.format, f, dialect.AnswerOptions{})
			r.out = newBox(&r.purse, r.format.Dialect, outputSlack)
		}
		r.reader.Limit(limit)
		r.ended = !r.read(f, b)
		kept := r.reader.Kept()
		if more := kept - r.kept - room; more > 0 {
			r.purse.take(more)
		} else {
			r.purse.give(-more)
		}
		r.kept = kept
	}
	page := int64(cap(r.page))
	r.page = nil
	if r.purse.give(page); r.purse.spent {
		r.Drop()
	}
}

// readCost returns what a dialect.Reader may take beside b to read it: some 50
// bytes for each value and each name of most answers, and 300 at the most where
// each is a part of its own, as the fields are that an API does not have.
func readCost(b []byte) int64 {
	n := 0
	for _, mark := range []string{",", ":", "[", "{"} {
		n += bytes.Count(b, []byte(mark))
	}
	return 4<<10 + int64(len(b)) + 320*int64(n)
}

// read records the frames in b, and reports false for one that cannot be read.
// What was recorded before it stays.
func (r *Recorder) read(f dialect.Framing, b []byte) bool {
	if f == dialect.FramingNone {
		return r.frame(b)
	}
	// What a client gets at a time is whole events, also what a Filter put in
	// place of one, so nothing is left from one call to the next.
	framer := dialect.NewFramer(f, len(b))
	for frame, err := range framer.Feed(b) {
		if err != nil || !r.frame(frame) {
			return false
		}
	}
	rest, err := framer.Close()
	return err == nil && (len(rest) == 0 || r.frame(rest))
}

// frame records one event of the answer, or all of it.
func (r *Recorder) frame(b []byte) bool {
	e, err := r.reader.Read(b)
	if err != nil {
		return false
	}
	for i := range e.Parts {
		if p := &e.Parts[i]; p.Message >= 0 && !p.Repeat && !p.Echo {
			r.out.follow(&e.Content, i)
		}
	}
	return true
}

// Attach gives the span what was recorded: that of the attempt that answered or,
// where none did, of the last one. It comes once the client gets nothing more. The
// Recorder has nothing left then, and the reservation goes with the span until that
// is exported or dropped.
func (r *Recorder) Attach() {
	if r == nil || r.span == nil {
		return
	}
	if r.reader != nil {
		r.content.OutputMessages = r.out.answer()
	}
	r.reader, r.out, r.page = nil, box{}, nil
	r.settle()
	if r.purse.spent || r.content.Empty() {
		r.Drop()
		return
	}
	c, to := r.content, r.span
	b, n, stripe := r.purse.budget, r.purse.held, r.purse.stripe
	c.Release = func() { b.ReleaseCapture(n, stripe) }
	*r = Recorder{ended: true}
	to.SetContent(c)
}

// Drop lets go of the text and of its span, which shows none: that of an attempt
// whose answer nobody gets while another one follows.
func (r *Recorder) Drop() {
	if r == nil {
		return
	}
	p, to := r.purse, r.span
	*r = Recorder{ended: true}
	if p.give(p.held); to != nil {
		to.SetContent(emit.Content{})
	}
}

// settle gives back all but what the texts that are done take, and that too once
// the budget had no room.
func (r *Recorder) settle() {
	keep := int64(0)
	if !r.purse.spent {
		keep = int64(recorderBytes + cap(r.content.SystemInstructions) + cap(r.content.InputMessages) + cap(r.content.OutputMessages))
	}
	r.purse.give(r.purse.held - keep)
}

// purse has the memory that a Recorder reserved. Whatever it uses is taken from
// there first.
type purse struct {
	budget Budget
	stripe emit.Stripe
	held   int64
	// spent is set once the budget had no room. Nothing more is taken then, and
	// what was recorded is worth nothing.
	spent bool
}

// take reserves n bytes and reports whether there was room for them.
func (p *purse) take(n int64) bool {
	if p.spent = p.spent || p.budget.ReserveCapture(n, p.stripe) != nil; p.spent {
		return false
	}
	p.held += n
	return true
}

// give returns n bytes. A purse that has none left may have no budget either.
func (p *purse) give(n int64) {
	if n > 0 {
		p.budget.ReleaseCapture(n, p.stripe)
		p.held -= n
	}
}

// buffer returns an empty buffer with room for n bytes, and nil where the budget
// has none. Its size is a power of two, which is what an allocator gives for it.
func (p *purse) buffer(n int) []byte {
	size := 1 << bits.Len(uint(max(n, 64)-1))
	if !p.take(int64(size)) {
		return nil
	}
	return make([]byte, 0, size)
}

// free gives back b, a buffer to which nothing refers any more.
func (p *purse) free(b []byte) { p.give(int64(cap(b))) }

// extend appends text to b, a buffer or nil, which moves to a larger one where it
// has no room for that. Without the memory b stays as it is.
func (p *purse) extend(b *[]byte, text []byte) {
	if len(text) > cap(*b)-len(*b) {
		larger := p.buffer(len(*b) + len(text))
		if p.spent {
			return
		}
		old := int64(cap(*b))
		*b = append(larger, *b...)
		p.give(old)
	}
	*b = append(*b, text...)
}

// copied returns text in a buffer of its own, and nil for an empty one and where the
// budget has no room.
func (p *purse) copied(text []byte) []byte {
	var b []byte
	p.extend(&b, text)
	return b
}
