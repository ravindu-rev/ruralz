// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TranslatorOptions configures a Translator.
type TranslatorOptions struct {
	// AnswerOptions are those of a Reader. No translated answer has an ID of
	// stored state, so Tag and StoredIDs count for a provider of dialect openai
	// alone. MaxCost bounds the memory that a read takes beside its frame, and
	// what the client gets for a frame of a stream is a part of that.
	AnswerOptions
	// MaxBody bounds what the client gets for an answer that the provider gives
	// as one JSON document and that is translated, in bytes, for a caller that
	// has reserved so much beside MaxCost. More of it is a SizeError before any
	// memory is taken for it. 0 is no bound. The events of Responses, which say each
	// text several times, have MaxEvent in its place.
	MaxBody int64
	// ID and Created are what the client gets as the ID and the time of an
	// answer whose provider gives none, and ID is that of every translated answer of
	// Responses. Each answer needs an ID of its own: the IDs of what is in it and has
	// none are made of it.
	ID      string
	Created time.Time
	// The rest is for a client of the Responses API. Echo is the Call.Echo, which stays
	// in use until the answer has ended. MaxEvent bounds each event of a stream, in
	// bytes, if it is not 0: the limits.maxChunkBytes of the Gateway. The last event has
	// the whole answer once more, so an answer that is longer is an error that matches
	// ErrFrameTooLarge. Now says when an answer is whole, for which Created stands
	// where it is nil.
	Echo     []byte
	MaxEvent int64
	Now      func() time.Time
}

// Translator turns the answer of a provider into the one that OpenAI gives, for
// the client of the façade
// (docs/architecture/06-ai-llm-gateway.md "OpenAI-compatible façade"): Chat
// Completions, as chunks that end with data: [DONE] or as one document,
// Responses, as its events or as one document, embeddings and the model list. The
// client gets the text, the refusal and the calls of its own functions, why the
// answer ended and what it used, and in Responses the reasoning that it asks for.
// Media, citations and the tools that a provider runs itself have no place in
// what the façade translates.
//
// A provider of dialect openai answers in it already, so its frames pass as
// they are. A document in answer to a request for a stream becomes a stream,
// whatever the dialect, so a Translator with FramingNone replays an answer that
// was kept as one document too.
type Translator struct {
	in, out *Reader
	o       TranslatorOptions
	// over is set once the answer has ended or failed.
	over bool
	// size is what the client has got of an answer that is one document.
	size int64

	// What every chunk says of the answer, as the provider has said it before
	// the first one.
	id, model, tier, fingerprint string
	created                      int64
	// started is set once the client has a chunk, and finished once it knows why
	// the answer ended.
	started, finished bool

	// calls are the calls of a stream whose arguments may go on, in their order,
	// and given is the number of all that the client has got.
	calls []openCall
	given int
	seed  maphash.Seed
	// mark is in the IDs that the Translator makes, behind what OpenAI starts one
	// with.
	mark []byte
	// response is the answer so far for a client of the Responses API whose provider
	// has another one, and nil for any other.
	response *response
}

// openCall is a call of a tool in a stream.
type openCall struct {
	// block is the block of the stream that it is in, and index its number at the
	// client, -1 for one that the client does not get.
	block, index int
	// id is the hash of its ID, and 0 where it has none.
	id uint64
	// args reports that it has had arguments.
	args bool
}

// The sizes of what a Translator makes lists of, in bytes.
const (
	writerSize    = 224
	eventSize     = 472
	openCallSize  = 32
	callDeltaSize = 24
)

// NewTranslator returns a Translator for an answer in the format f, the
// Call.Format of a request to the façade, whose frames a Framer of the same
// framing splits.
func NewTranslator(f Format, framing Framing, o TranslatorOptions) *Translator {
	if f.Dialect != v1alpha1.AIDialectOpenAI {
		o.Tag, o.StoredIDs = nil, nil
	}
	o.ID, f.model = strings.ToValidUTF8(o.ID, "?"), strings.ToValidUTF8(f.model, "?")
	t := &Translator{in: NewReader(f, framing, o.AnswerOptions), o: o, seed: maphash.MakeSeed()}
	client := APIChat
	if f.client == APIResponses || f.API == APIResponses {
		client = APIResponses
		if !t.passes() {
			t.response = newResponse(f, o.Echo)
		}
	}
	t.out = NewReader(Format{
		Dialect: v1alpha1.AIDialectOpenAI, API: client, Operation: f.Operation, Stream: f.Stream,
	}, t.Framing(), AnswerOptions{Tag: o.Tag, StoredIDs: o.StoredIDs, Runs: o.Runs})
	return t
}

// Framing returns the framing of what the client gets, whose String is the
// Content-Type of that.
func (t *Translator) Framing() Framing {
	if t.in.format.Stream {
		return FramingSSE
	}
	return FramingNone
}

// Outcome returns what the provider has said about its answer so far.
func (t *Translator) Outcome() *Outcome { return &t.in.Outcome }

// passes reports whether the provider answers as OpenAI does.
func (t *Translator) passes() bool { return t.in.format.Dialect == v1alpha1.AIDialectOpenAI }

// whole reports whether the provider answers with one JSON document.
func (t *Translator) whole() bool { return t.in.framing == FramingNone }

// Read reads the next frame of the provider and returns the events that the
// client gets for it, in their order: none for a frame that says nothing to it,
// and several where one says what OpenAI says in several. All of them commit if
// the frame does.
//
// Each is the event of a Reader of what the client gets, so a guardrail reads
// and redacts that. Output yields what the model wrote in the frame of the
// provider, once for all events of the frame, for the client's format has no
// place for all of it. A Hidden event has nothing for the client: it is there
// for its Output, or for its Failure, after which the answer is over. An answer
// that the model itself breaks off with an error is a Failure too.
//
// The error is that of Reader.Read, or a SizeError for an answer over
// TranslatorOptions.MaxBody. The answer cannot go on after it.
func (t *Translator) Read(frame []byte) ([]*Event, error) { return t.ReadWith(frame, nil) }

// ReadWith is Read, which has m reserve what it takes, as Reader.ReadWith does,
// with the document that the client gets.
func (t *Translator) ReadWith(frame []byte, m Memory) ([]*Event, error) {
	defer t.release()
	return t.next(frame, &budget{max: t.o.MaxCost, memory: m})
}

// Kept returns a bound of the memory that the Translator has in use between two
// frames, in bytes, as Reader.Kept does.
func (t *Translator) Kept() int64 {
	kept := readerBytes + t.in.Kept() + t.out.Kept() + openCallSize*int64(cap(t.calls))
	if t.response != nil {
		kept += t.response.kept
	}
	return kept
}

// release lets go of the frame that was read, and of what that took for the one
// at hand alone.
func (t *Translator) release() {
	t.in.release()
	t.out.release()
}

// next is Read with what it takes on the budget b, but for embeddings and for
// the document that the client gets.
func (t *Translator) next(frame []byte, b *budget) (events []*Event, err error) {
	if t.over {
		return nil, nil
	}
	switch t.in.format.Operation {
	case OpModels:
		events, err = t.models(frame, b)
	case OpEmbed:
		events, err = t.embeddings(frame, b)
	default:
		events, err = t.answer(frame, b)
	}
	t.over = t.over || t.whole() || err != nil
	return events, err
}

// Again is Reader.Again for what the client gets: data stands in the place of the
// last event that the Translator has returned.
func (t *Translator) Again(data []byte, maxFrame int) ([]*Event, error) {
	return t.AgainWith(data, maxFrame, nil)
}

// AgainWith is Again, which has m reserve what it takes as Reader.AgainWith does.
func (t *Translator) AgainWith(data []byte, maxFrame int, m Memory) ([]*Event, error) {
	if t.passes() && t.whole() != t.in.format.Stream {
		return t.in.AgainWith(data, maxFrame, m)
	}
	return t.out.AgainWith(data, maxFrame, m)
}

// Close ends the answer after the last frame, and returns the events that are
// left for the client. A stream whose provider has not said how it ends has
// broken off: its Outcome is not Complete, and nothing is left for it.
func (t *Translator) Close() ([]*Event, error) { return t.CloseWith(nil) }

// CloseWith is Close, which has m reserve what it takes as ReadWith does.
func (t *Translator) CloseWith(m Memory) ([]*Event, error) {
	defer t.release()
	return t.end(&budget{max: t.o.MaxCost, memory: m})
}

// end is Close with what it takes on the budget b.
func (t *Translator) end(b *budget) ([]*Event, error) {
	if t.over || !t.in.Complete() {
		return nil, nil
	}
	p := passage{budget: b, t: t, e: new(Event)}
	switch {
	case t.response != nil:
		p.completes()
	case t.out.format.API == APIResponses:
		// Its last event says that it ends.
	case t.passes():
		p.done()
	default:
		p.end()
	}
	return p.result()
}

// result returns what the client gets for the frame.
func (p *passage) result() ([]*Event, error) {
	if p.err != nil {
		return nil, p.err
	}
	return p.events, nil
}

// models translates a model list.
func (t *Translator) models(frame []byte, b *budget) ([]*Event, error) {
	if t.in.format.API != APIChat {
		x := &t.in.index
		if _, err := openText(x, frame, b); err != nil {
			return nil, err
		}
		doc, err := t.written(b, func(w *writer) { t.in.format.providerModels(w, x) })
		if err != nil {
			return nil, err
		}
		frame = doc
	}
	return []*Event{documentEvent(frame)}, nil
}

// documentEvent returns the event of a document whose parts nobody asks for.
func documentEvent(doc []byte) *Event {
	return &Event{framed: framed{frame: doc, payload: doc}, Content: Content{Body: doc}}
}

// written is the function written for what the client gets of an answer that is
// one document. It has a bound of its own beside that of b.
func (t *Translator) written(b *budget, write func(w *writer)) ([]byte, error) {
	limit := t.o.MaxBody
	if limit > 0 {
		limit = max(limit-t.size, 1)
	}
	var w writer
	size, err := w.measure(limit, write)
	var over *SizeError
	switch {
	case errors.As(err, &over):
		return nil, &SizeError{Limit: t.o.MaxBody}
	case err != nil:
		return nil, err
	}
	if err = b.beside(taken(int64(size))); err != nil {
		return nil, err
	}
	out, err := w.fill(nil, size, write)
	if err != nil {
		return nil, err
	}
	t.size += int64(len(out))
	return out, nil
}

// answer translates a frame of what a model writes.
func (t *Translator) answer(frame []byte, b *budget) ([]*Event, error) {
	e, err := t.in.next(frame, b)
	if err != nil {
		return nil, err
	}
	if t.whole() && len(e.Body) == 0 {
		return nil, fmt.Errorf("%w: there is nothing in it", ErrMalformed)
	}
	if e.Failure == nil && t.in.Stop == StopError {
		e.Failure = &Failure{Class: FailurePreContent, Code: t.in.Reason}
	}
	stream := t.in.format.Stream
	switch {
	case e.Failure != nil:
		e.Hidden, t.over = true, true
		return []*Event{e}, nil
	case t.passes() && t.whole() != stream:
		// Nothing comes after [DONE].
		t.over = t.in.Ended
		return []*Event{e}, nil
	}
	// A document says all at once, so one with content commits.
	p := passage{budget: b, t: t, e: e, commits: e.Commits || t.whole() && stream && t.in.HasContent}
	t.describe()
	switch {
	case t.response != nil:
		p.respond()
	case t.out.format.API == APIResponses:
		p.again()
	case t.passes():
		p.replay()
	case stream:
		p.frame()
	default:
		p.document()
	}
	return p.result()
}

// describe takes what the frame at hand says of the answer itself. Every chunk
// repeats it, so that has to be a word of the API, and not a text.
func (t *Translator) describe() {
	if t.started {
		return
	}
	x, at := &t.in.index, jsonval.Pos(0)
	var buf [maxWord]byte
	take := func(to *string, name string) {
		if *to != "" {
			return
		}
		if word := wordAt(x, x.Get(at, name), &buf); plainWord(word) {
			*to = string(word)
		}
	}
	switch t.in.format.API {
	case APIMessages:
		if !t.whole() {
			at = x.Get(0, "message")
		}
		take(&t.id, "id")
		take(&t.model, "model")
	case APIGemini:
		take(&t.id, "responseId")
		take(&t.model, "modelVersion")
	case APIChat:
		take(&t.id, "id")
		take(&t.model, "model")
		take(&t.tier, "service_tier")
		take(&t.fingerprint, "system_fingerprint")
		if v, ok := x.Int(x.Get(0, "created")); ok && v > 0 && t.created == 0 {
			t.created = v
		}
	default:
		// Converse says nothing of the kind.
	}
}

// head writes the fields that a document and every chunk start with.
func (t *Translator) head(w *writer, object string) {
	w.field("id").string(cmp.Or(t.id, t.o.ID))
	w.field("object").string(object)
	w.field("created").int(t.madeAt())
	w.field("model").string(cmp.Or(t.model, t.in.format.model))
	if t.tier != "" {
		w.field("service_tier").string(t.tier)
	}
	if t.fingerprint != "" {
		w.field("system_fingerprint").string(t.fingerprint)
	}
}

// madeAt returns when the answer was made, in seconds.
func (t *Translator) madeAt() int64 {
	if t.created == 0 && !t.o.Created.IsZero() {
		return t.o.Created.Unix()
	}
	return t.created
}

// reason returns why the answer ended in the words of OpenAI
// (https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_chunk.py).
func (t *Translator) reason() string {
	stop := t.in.Stop
	if stop == StopNone && t.given > 0 {
		stop = StopTool
	}
	switch stop {
	case StopLength, StopPause:
		return "length"
	case StopTool:
		if t.in.format.legacy {
			return "function_call"
		}
		return "tool_calls"
	case StopPolicy, StopGuardrail:
		return "content_filter"
	default:
		return "stop"
	}
}

// usage writes what the answer has used, unless the provider does not say it.
func (t *Translator) usage(w *writer) {
	if u, state := t.in.Usage(); state != UsageNone {
		w.field("usage").object(func() { chatUsage(w, u) })
	}
}

// chatUsage writes the members of the usage of Chat Completions that says u.
func chatUsage(w *writer, u ai.Usage) {
	w.field("prompt_tokens").int(u.AllInput())
	w.field("completion_tokens").int(u.Output)
	w.field("total_tokens").int(u.Tokens())
	w.field("prompt_tokens_details").object(func() {
		w.field("cached_tokens").int(u.CacheRead)
		w.field("cache_write_tokens").int(u.CacheWrite + u.ExtendedCacheWrite)
	})
	w.field("completion_tokens_details").object(func() {
		w.field("reasoning_tokens").int(u.Reasoning)
	})
}

// makeID puts an ID that starts with start into the string at hand, that of the
// call or the item with the number index, for a client that needs one where the
// provider has given none. It is another one in every answer, and has what every
// dialect takes in an ID.
func (t *Translator) makeID(w *writer, start string, index int) {
	if t.mark == nil {
		id := cmp.Or(t.id, t.o.ID)
		if t.response != nil {
			// The IDs of a server need not differ, and a client of Responses may keep the
			// items of many answers by theirs.
			id = t.o.ID
		}
		sum := sha256.Sum256([]byte(id))
		t.mark = append(t.mark, madeID...)
		for _, c := range sum[:16] {
			t.mark = append(t.mark, alphanumeric[int(c)%len(alphanumeric)])
		}
		t.mark = append(t.mark, '_')
	}
	put(w, start)
	put(w, t.mark)
	var buf [20]byte
	put(w, strconv.AppendInt(buf[:0], int64(index), 10))
}

// quotes reports whether the provider writes the arguments of a call as a string
// that holds their JSON text, and not as that text itself.
func (t *Translator) quotes() bool {
	api := t.in.format.API
	return api == APIChat || !t.whole() && api != APIGemini
}

// openAt returns the position in calls of the one in a block, and -1 where there
// is none.
func (t *Translator) openAt(block int) int {
	return slices.IndexFunc(t.calls, func(c openCall) bool { return c.block == block })
}

// passage is one frame of a provider on its way to the client.
type passage struct {
	*budget
	t *Translator
	// e is the frame. The index of t.in is of it.
	e       *Event
	commits bool

	// text, refusal, thought and asked report that the frame has some of it or a call, and
	// speaks that it has at least the field for text.
	text, refusal, thought, asked, speaks bool
	// calls are what it adds to the calls that the client gets.
	calls []callDelta
	// blocks goes through the content of a document.
	blocks blockCursor

	events []*Event
	err    error
}

// add makes an event of what write writes.
func (p *passage) add(write func(w *writer)) {
	if p.err == nil {
		p.err = p.take(taken(writerSize))
	}
	if p.err != nil {
		return
	}
	var frame []byte
	if p.t.whole() {
		frame, p.err = p.t.written(p.budget, write)
	} else {
		frame, p.err = p.written(write)
	}
	p.give(frame, p.budget)
}

// give adds the event that the frame is. What it takes to read that goes on the budget b,
// which may go on through all events of the frame of the provider.
func (p *passage) give(frame []byte, b *budget) {
	if p.err == nil {
		// The list of events doubles its room when that is full.
		p.err = p.take(taken(eventSize) + 32)
	}
	if p.err != nil {
		return
	}
	before := b.cost
	e, err := p.t.out.next(frame, b)
	if err != nil {
		p.err = err
		return
	}
	e.cost -= before
	e.Commits, e.output = p.commits, nil
	if len(p.events) == 0 {
		e.output = p.e
	}
	p.events = append(p.events, e)
}

// chunk adds a chunk whose choice, the only one, has the delta that delta
// writes, and what more writes behind that.
func (p *passage) chunk(delta, more func(w *writer)) {
	p.choice(func(w *writer) {
		w.field("index").int(0)
		w.field("delta").object(func() { delta(w) })
		more(w)
	})
}

// choice adds a chunk whose choice has the members that fill writes.
func (p *passage) choice(fill func(w *writer)) {
	p.t.started = true
	p.add(func(w *writer) {
		put(w, "data: ")
		w.object(func() {
			p.t.head(w, "chat.completion.chunk")
			w.field("choices").array(func() { w.object(func() { fill(w) }) })
			if !p.t.in.format.HideUsage {
				w.field("usage").null()
			}
		})
		put(w, "\n\n")
	})
}

// summary adds the chunk without a choice that has the usage, which usage
// writes.
func (p *passage) summary(usage func(w *writer)) {
	p.add(func(w *writer) {
		put(w, "data: ")
		w.object(func() {
			p.t.head(w, "chat.completion.chunk")
			w.field("choices").array(func() {})
			usage(w)
		})
		put(w, "\n\n")
	})
}

// goesOn says that the answer goes on behind a chunk.
func goesOn(w *writer) { w.field("finish_reason").null() }

// nothing writes a delta without anything in it.
func nothing(*writer) {}

// begin gives the client the chunk that every answer of OpenAI starts with.
func (p *passage) begin() {
	if p.t.started {
		return
	}
	p.chunk(func(w *writer) {
		w.field("role").string("assistant")
		w.field("content").string("")
		w.field("refusal").null()
	}, goesOn)
}

// frame translates a frame, or a document, into chunks: all that it adds to the
// answer into one, and what else the client has to know into chunks of their
// own, as OpenAI does.
func (p *passage) frame() {
	p.gather()
	likely := p.likely()
	says := p.text || p.refusal || likely || len(p.calls) > 0
	if says || p.commits {
		p.begin()
	}
	if says {
		p.chunk(func(w *writer) {
			if p.text || likely {
				p.said(w.field("content"), KindText)
			}
			if p.refusal {
				p.said(w.field("refusal"), KindRefusal)
			}
			p.called(w, true)
		}, func(w *writer) {
			if likely {
				p.logprobs(w.field("logprobs"))
			}
			goesOn(w)
		})
	}
	// Gemini may give a reason to stop with every chunk, and does not say which
	// one is the last.
	if p.t.in.Stop != StopNone && (p.t.whole() || p.t.in.format.API != APIGemini) {
		p.finish()
	}
	if p.t.in.Ended {
		p.end()
	}
	p.unseen()
}

// unseen adds an event that is not sent for a frame that has none, if the model has
// written something in it that the client does not get.
func (p *passage) unseen() {
	if len(p.events) > 0 || p.err != nil {
		return
	}
	for piece := range p.e.Output() {
		if len(piece) > 0 {
			p.events = []*Event{{Commits: p.commits, Hidden: true, output: p.e, sequence: p.t.out.sequence}}
			return
		}
	}
}

// finish tells the client why the answer ended.
func (p *passage) finish() {
	if p.t.finished {
		return
	}
	p.begin()
	if p.settle(); len(p.calls) > 0 {
		p.chunk(func(w *writer) { p.called(w, true) }, goesOn)
	}
	p.chunk(nothing, func(w *writer) { w.field("finish_reason").string(p.t.reason()) })
	p.t.finished = true
}

// end ends a stream.
func (p *passage) end() {
	p.finish()
	if _, state := p.t.in.Usage(); state != UsageNone && !p.t.in.format.HideUsage {
		p.summary(p.t.usage)
	}
	p.done()
}

// done adds the event with which every stream of OpenAI ends.
func (p *passage) done() {
	p.add(func(w *writer) { put(w, "data: [DONE]\n\n") })
	p.t.over = true
}

// document translates a document into another one.
func (p *passage) document() {
	p.gather()
	p.add(func(w *writer) {
		w.object(func() {
			p.t.head(w, "chat.completion")
			w.field("choices").array(func() {
				w.object(func() {
					w.field("index").int(0)
					w.field("message").object(func() { p.message(w) })
					if w.field("logprobs"); p.likely() {
						p.logprobs(w)
					} else {
						w.null()
					}
					w.field("finish_reason").string(p.t.reason())
				})
			})
			p.t.usage(w)
		})
	})
}

// message writes the message of a document. Its text is null only where there is
// something else in its place.
func (p *passage) message(w *writer) {
	w.field("role").string("assistant")
	if w.field("content"); p.text || !p.refusal && len(p.calls) == 0 {
		p.said(w, KindText)
	} else {
		w.null()
	}
	if w.field("refusal"); p.refusal {
		p.said(w, KindRefusal)
	} else {
		w.null()
	}
	p.called(w, false)
}

// survey finds out what there is for the client in the frame, and makes room for what
// that adds to its calls.
func (p *passage) survey() {
	calls := 0
	for i := range p.e.Parts {
		q := &p.e.Parts[i]
		if q.Message != 0 {
			// No client gets more than one choice.
			continue
		}
		filled := !blank(p.e.Raw(q.Value))
		switch q.Kind {
		case KindText:
			p.speaks, p.text = true, p.text || filled
		case KindRefusal:
			p.refusal = p.refusal || filled
		case KindReasoning:
			p.thought = p.thought || filled
		case KindToolCall:
			calls++
		default:
		}
	}
	p.asked = calls > 0
	// A call may take the place of one that has to be closed first.
	p.room(2*calls + len(p.e.over))
}

// gather finds out what there is for the client in the frame, and reads its calls.
func (p *passage) gather() {
	if p.survey(); p.err != nil {
		return
	}
	for i := range p.e.Parts {
		if q := &p.e.Parts[i]; q.Kind == KindToolCall && q.Message == 0 && p.err == nil {
			p.call(i, q)
		}
	}
	if api := p.t.in.format.API; api == APIMessages || api == APIConverse {
		for _, block := range p.e.over {
			p.closeCall(block)
		}
	}
}

// callDelta is what a frame adds to a call that the client gets.
type callDelta struct {
	// part is the position of the part that has it in the frame, and -1 where
	// none has, and index the number of the call at the client.
	part, index int
	// start reports that the call begins here, and last that nothing of its
	// arguments follows.
	start, last bool
}

// room empties the list of calls and makes room in it for n of them.
func (p *passage) room(n int) {
	if p.calls = nil; p.err != nil || n == 0 {
		return
	}
	if p.err = p.take(taken(int64(n) * callDeltaSize)); p.err == nil {
		p.calls = make([]callDelta, 0, n)
	}
}

// clientCall reports whether a call of the type typ is one of a function that
// the client runs. All other tools are those of the provider.
func clientCall(typ string) bool {
	return has("function function_call tool_use toolUse functionCall", typ)
}

// call reads the part q of a tool call, which is the part i of the frame.
func (p *passage) call(i int, q *Part) {
	t := p.t
	index := -1
	if clientCall(q.Type) && (t.given == 0 || !t.in.format.legacy) {
		// What came before the tools of OpenAI has room for one call.
		if index = t.given; t.response != nil {
			index = len(t.response.items)
		}
	}
	if t.whole() || t.in.format.API == APIGemini {
		if index >= 0 {
			p.calls = append(p.calls, callDelta{part: i, index: index, start: true, last: true})
			t.given++
		}
		return
	}
	id := uint64(0)
	if raw := p.e.Raw(q.ID); !blank(raw) {
		id = maphash.Bytes(t.seed, raw)
	}
	at := t.openAt(q.Block)
	start := id != 0 && (at < 0 || t.calls[at].id != id) || at < 0 && q.Name.End > 0
	if start {
		p.closeCall(q.Block)
		if p.open(openCall{block: q.Block, index: index, id: id}); p.err != nil {
			return
		}
		at = len(t.calls) - 1
		if index >= 0 {
			t.given++
		}
	}
	if at < 0 {
		// Nothing says what this is a part of.
		return
	}
	c, filled := &t.calls[at], len(p.arguments(q)) > 0
	c.args = c.args || filled
	if c.index >= 0 && (start || filled) {
		p.calls = append(p.calls, callDelta{part: i, index: c.index, start: start})
	}
}

// open adds c to the calls whose arguments may go on.
func (p *passage) open(c openCall) {
	t := p.t
	if len(t.calls) == cap(t.calls) {
		room := min(max(2*len(t.calls), 4), maxEntries)
		if room == len(t.calls) {
			p.err = tooLarge("an answer with too many calls")
			return
		}
		if p.err = p.take(taken(int64(room) * openCallSize)); p.err != nil {
			return
		}
		t.calls = append(make([]openCall, 0, room), t.calls...)
	}
	t.calls = append(t.calls, c)
}

// arguments returns what the part q has of the arguments of its call, a string
// or another value, and nothing where that is empty.
func (p *passage) arguments(q *Part) []byte {
	raw := p.e.Raw(q.Value)
	if blank(raw) || raw[0] == 'n' {
		return nil
	}
	return raw
}

// closeCall ends the call of a block. Its arguments are a JSON text, so one that
// has had none gets an object without members.
func (p *passage) closeCall(block int) {
	at := p.t.openAt(block)
	if at < 0 {
		return
	}
	switch c := p.t.calls[at]; {
	case c.index < 0:
	case p.t.response != nil:
		p.ends(c.index)
	case !c.args:
		p.calls = append(p.calls, callDelta{part: -1, index: c.index, last: true})
	}
	p.t.calls = slices.Delete(p.t.calls, at, at+1)
}

// settle ends all calls that are open still, and leaves in calls what that adds.
func (p *passage) settle() {
	for p.room(len(p.t.calls)); p.err == nil && len(p.t.calls) > 0; {
		p.closeCall(p.t.calls[0].block)
	}
}

// raw returns the value at s as the provider has written it. The body of an
// event may have another character in the place of half a one.
func (p *passage) raw(s Span) []byte { return p.e.framed.payload[s.Start:s.End] }

// inside returns the text between the quotes of the JSON string raw.
func inside(raw []byte) []byte { return raw[1 : len(raw)-1] }

// said writes all text of the kind k in the frame as one string.
func (p *passage) said(w *writer, k Kind) {
	w.text(func() {
		for i := range p.e.Parts {
			if q := &p.e.Parts[i]; q.Kind == k && q.Message == 0 {
				put(w, inside(p.raw(q.Value)))
			}
		}
	})
}

// called writes the calls, for a chunk with their numbers.
func (p *passage) called(w *writer, numbered bool) {
	switch {
	case len(p.calls) == 0:
	case p.t.in.format.legacy:
		w.field("function_call").object(func() { p.function(w, p.calls) })
	default:
		w.field("tool_calls").array(func() {
			for i := range p.calls {
				if w.object(func() { p.toolCall(w, p.calls[i:i+1], numbered) }); w.err != nil {
					return
				}
			}
		})
	}
}

// toolCall writes the one call in calls. Google's own compatible API carries the
// thought signature of a call in it, which Gemini wants back
// (https://docs.cloud.google.com/gemini/platform/models/capabilities/thinking/thought-signatures).
func (p *passage) toolCall(w *writer, calls []callDelta, numbered bool) {
	c := calls[0]
	if numbered {
		w.field("index").int(int64(c.index))
	}
	if !c.start {
		w.field("function").object(func() { p.function(w, calls) })
		return
	}
	q := &p.e.Parts[c.part]
	if w.field("id"); blank(p.e.Raw(q.ID)) {
		w.text(func() { p.t.makeID(w, "call_", c.index) })
	} else {
		w.raw(p.raw(q.ID))
	}
	w.field("type").string("function")
	w.field("function").object(func() { p.function(w, calls) })
	if q.signature.End > 0 {
		w.field("extra_content").object(func() {
			w.field("google").object(func() { w.field("thought_signature").raw(p.raw(q.signature)) })
		})
	}
}

// function writes the function of a call: its name where it starts, and all that
// calls add to its arguments.
func (p *passage) function(w *writer, calls []callDelta) {
	if c := calls[0]; c.start {
		if name := p.e.Parts[c.part].Name; name.End > 0 {
			w.field("name").raw(p.raw(name))
		} else {
			w.field("name").string("")
		}
	}
	w.field("arguments").text(func() {
		for _, c := range calls {
			var q Part
			if c.part >= 0 {
				q = p.e.Parts[c.part]
			}
			switch args := p.arguments(&q); {
			case len(args) == 0:
				if c.last {
					put(w, "{}")
				}
			case args[0] == '"' && p.t.quotes():
				put(w, inside(p.raw(q.Value)))
			default:
				w.condensed(args, true)
			}
		}
	})
}

// likely reports whether the frame has log probabilities of its text. Those of a
// frame that has nothing but reasoning are of that.
func (p *passage) likely() bool {
	if !p.text && (!p.speaks || p.thought || p.asked) {
		return false
	}
	return p.t.in.index.First(p.tokens("content", "chosenCandidates")) != jsonval.NoPos
}

// tokens returns the list of tokens with their log probabilities that OpenAI
// calls chat, and Gemini gemini.
func (p *passage) tokens(chat, gemini string) jsonval.Pos {
	x := &p.t.in.index
	list, field, name := "choices", "logprobs", chat
	switch p.t.in.format.API {
	case APIChat:
	case APIGemini:
		list, field, name = "candidates", "logprobsResult", gemini
	default:
		return jsonval.NoPos
	}
	for i, c := range x.Elements(x.Get(0, list)) {
		if n, ok := x.Int(x.Get(c, "index")); ok && n == 0 || !ok && i == 0 {
			return x.Get(c, field, name)
		}
	}
	return jsonval.NoPos
}

// logprobs writes the log probabilities of the text
// (https://github.com/openai/openai-python/blob/main/src/openai/types/chat/chat_completion_token_logprob.py).
func (p *passage) logprobs(w *writer) {
	w.object(func() {
		w.field("content").array(func() { p.likelyTokens(w) })
		w.field("refusal").null()
	})
}

// likelyTokens writes the tokens of the text with their log probabilities, the elements of
// a list (https://ai.google.dev/api/generate-content#LogprobsResult). Gemini lists the
// tokens that it has not chosen apart.
func (p *passage) likelyTokens(w *writer) {
	x := &p.t.in.index
	others, other := jsonval.NoPos, jsonval.NoPos
	if p.t.in.format.API == APIGemini {
		others = p.tokens("", "topCandidates")
		other = x.First(others)
	}
	for _, e := range x.Elements(p.tokens("content", "chosenCandidates")) {
		top := x.Get(e, "top_logprobs")
		if others != jsonval.NoPos {
			top, other = x.Get(other, "candidates"), x.Next(others, other)
		}
		w.object(func() {
			p.logprob(w, e)
			p.likelies(w.field("top_logprobs"), top)
		})
		if w.err != nil {
			return
		}
	}
}

// likelies writes the tokens in the list top, which were likely in the place of
// one.
func (p *passage) likelies(w *writer, top jsonval.Pos) {
	w.array(func() {
		for _, e := range p.t.in.index.Elements(top) {
			if w.object(func() { p.logprob(w, e) }); w.err != nil {
				return
			}
		}
	})
}

// logprob writes what the token at e says of itself. A number that no double
// holds is none that a client can read.
func (p *passage) logprob(w *writer, e jsonval.Pos) {
	x := &p.t.in.index
	name := "logprob"
	if p.t.in.format.API == APIGemini {
		name = "logProbability"
	}
	number := x.Get(e, name)
	if _, ok := x.Float(number); !ok {
		number = jsonval.NoPos
	}
	token := x.Get(e, "token")
	p.member(w, "token", token, jsonval.KindString, `""`)
	p.member(w, "logprob", number, jsonval.KindNumber, "0")
	p.octets(w.field("bytes"), x.Get(e, "bytes"), token)
}

// octets writes the list at v of the bytes that the one at token stands for, each as
// an integer, however the provider spells it. A list with anything else in it is
// none, and a token need not have one, but in Responses, where the bytes are those
// that the token itself has then.
func (p *passage) octets(w *writer, v, token jsonval.Pos) {
	x := &p.t.in.index
	some := x.Kind(v) == jsonval.KindArrayStart
	for _, e := range x.Elements(v) {
		n, ok := x.Int(e)
		if some = ok && n >= 0 && n <= math.MaxUint8; !some {
			break
		}
	}
	switch {
	case some:
	case p.t.response != nil:
		w.array(func() { p.spelled(w, token) })
		return
	default:
		w.null()
		return
	}
	w.array(func() {
		for _, e := range x.Elements(v) {
			n, _ := x.Int(e)
			if w.int(n); w.err != nil {
				return
			}
		}
	})
}

// spelled writes the bytes of the string at token, the elements of a list.
func (p *passage) spelled(w *writer, token jsonval.Pos) {
	if p.t.in.index.Kind(token) != jsonval.KindString {
		return
	}
	text := jsonval.Unescaper{Raw: inside(p.at(token))}
	for piece := text.Next(); piece != nil && w.err == nil; piece = text.Next() {
		for _, c := range piece {
			w.int(int64(c))
		}
	}
}

// member writes the member name with the value at v if that is one of the kind,
// and with without if it is not.
func (p *passage) member(w *writer, name string, v jsonval.Pos, kind jsonval.Kind, without string) {
	if w.field(name); p.t.in.index.Kind(v) == kind {
		w.condense(p.at(v))
	} else {
		w.next()
		put(w, without)
	}
}

// at returns the value or the name at v as the provider has written it, but for a client of
// the Responses API without half a character in it (response).
func (p *passage) at(v jsonval.Pos) []byte {
	t := p.t.in.index.Token(v)
	s := Span{t.Offset, t.End}
	if p.t.response != nil {
		return p.e.Raw(s)
	}
	return p.raw(s)
}

// replay turns a document of OpenAI into the stream that says the same: each
// message in one chunk, and why it ended in another.
func (p *passage) replay() {
	x := &p.t.in.index
	for c := range chatChunks(x, p.e.framed.payload, 0) {
		p.choice(c.write)
	}
	if v := x.Get(0, "usage"); x.Kind(v) == jsonval.KindObjectStart && !p.t.in.format.HideUsage {
		p.summary(func(w *writer) { w.field("usage").condense(p.at(v)) })
	}
	p.done()
}
