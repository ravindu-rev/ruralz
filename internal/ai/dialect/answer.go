// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"iter"
	"slices"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Format says how a provider answers one Call, and so how to read the
// answer.
type Format struct {
	// Dialect is that of the provider.
	Dialect v1alpha1.AIDialect
	// API is the format of the answer and Operation what was asked for.
	API       API
	Operation Operation
	// Stream reports that the call asks for a stream.
	Stream bool
	// Array reports a Gemini stream without alt=sse, which is one JSON
	// array.
	Array bool
	// ExtendedCache is that of the Request.
	ExtendedCache bool
	// HideUsage reports that the client of a Chat Completions stream did not
	// ask for its usage chunk, which the Node needs all the same.
	HideUsage bool

	// What a Translator has to know of the request: the API of the client,
	// whether it offered functions, as before OpenAI had tools, or wants vectors
	// in base64, and the model that the provider got.
	client         API
	legacy, base64 bool
	model          string
	// What a client of the Responses API asks for beside the answer: the
	// reasoning, a summary of it and log probabilities. maker and state are for
	// the reasoning that the Node seals, as in recall.
	reasons, summary, logprobs bool
	maker                      sealName
	state                      string
	// texts is how many texts a request for embeddings or for a moderation has.
	// The answer has one result for each: one that has another number of them says
	// nothing about some text, and nobody knows of which.
	texts int
}

// Format returns how a provider answers the native request r.
func (r *Request) Format() Format {
	return Format{
		Dialect: r.Dialect, API: r.API, Operation: r.Operation, Stream: r.Stream,
		Array:         r.API == APIGemini && r.Stream && r.alt != "sse",
		ExtendedCache: r.ExtendedCache,
		HideUsage:     r.API == APIChat && r.Stream && !r.IncludeUsage,
	}
}

// Framing returns how an answer with this Content-Type splits into frames.
// A provider that answers a request for a stream with one JSON document, as
// some servers behind the openai dialect do, says so there.
func (f Format) Framing(contentType string) Framing {
	switch {
	case !f.Stream:
		return FramingNone
	case f.Array:
		return FramingArray
	case jsonval.IsJSONMediaType(contentType):
		return FramingNone
	case f.API.aws():
		return FramingEvents
	case f.API == APIOllama:
		return FramingLines
	default:
		return FramingSSE
	}
}

// AnswerOptions configures a Reader or a Scanner.
type AnswerOptions struct {
	// Tag returns the tag that goes behind an ID of stored state on its way
	// to the client, from isolation.Keeper.Tagger. It is asked for the IDs that
	// the provider itself has given to what it keeps, at the places where its
	// API writes them, and for no string that the client, a model or a tool
	// may have written. Without it IDs pass as they are.
	Tag func(id string) string
	// StoredIDs are the Attempt.StoredIDs of the call, whose tags the Node
	// has checked. An ID that the answer repeats from its request gets a tag
	// if it is one of them, and passes without one if it is not.
	StoredIDs []string
	// Runs asks for Event.Ends. Only a Policy that holds back the end of a run
	// needs it, and a Reader then keeps some 700 bytes for each run that is open.
	Runs bool
	// MaxCost bounds the memory that a read takes beside the frame, and
	// Event.Bytes after it, as that of Options bounds a decode. What a Reader
	// keeps of a stream from one frame to the next is less than 1 MiB and does
	// not count.
	MaxCost int64
}

// Stop says why an answer ended.
type Stop uint8

// The reasons.
const (
	// StopNone is that of an answer that has not ended or gave no reason.
	StopNone Stop = iota
	// StopEnd is the end the model chose.
	StopEnd
	// StopSequence is a stop sequence of the request.
	StopSequence
	// StopLength is the output cap or the end of the context window.
	StopLength
	// StopTool waits for the result of a tool that the client runs.
	StopTool
	// StopPause is a turn that the provider interrupted and that the client
	// may go on with.
	StopPause
	// StopPolicy is the content policy of the provider.
	StopPolicy
	// StopGuardrail is a guardrail that the request itself configures.
	StopGuardrail
	// StopError is a failure of the model or the provider. A Reader reports the
	// one of the provider as the Failure of its Event too, and leaves the output
	// that a model has spoiled to the client, whose API has a word for that.
	StopError
	// StopOther is any other reason.
	StopOther
)

// String returns the reason in a word.
func (s Stop) String() string {
	switch s {
	case StopNone:
		return "none"
	case StopEnd:
		return "end"
	case StopSequence:
		return "sequence"
	case StopLength:
		return "length"
	case StopTool:
		return "tool"
	case StopPause:
		return "pause"
	case StopPolicy:
		return "policy"
	case StopGuardrail:
		return "guardrail"
	case StopError:
		return "error"
	default:
		return "other"
	}
}

// Outcome is what a provider has said about an answer so far.
type Outcome struct {
	// HasContent reports that the answer has content: text, reasoning, a
	// tool call or media.
	HasContent bool
	// Ended reports that the provider sent the end of the answer, or an
	// error in its place.
	Ended bool
	// Stop says why the answer ended, and Reason how the provider puts it,
	// "" where that is no plain word.
	Stop   Stop
	Reason string

	format Format
	report report
	// final is set once the counts are the final ones.
	final bool
	// calls reports a call of a tool that the client runs, for the APIs
	// whose reason to stop does not tell.
	calls bool
	// searches counts the web searches of a Responses answer, for one that
	// leaves out how many were billed.
	searches int64
}

// Usage returns the usage the provider has reported, and how much of it.
func (o *Outcome) Usage() (ai.Usage, UsageState) {
	r := o.report
	if !r.any() {
		return ai.Usage{}, UsageNone
	}
	if o.searches > 0 && !r.known[countSearches] {
		r.set(countSearches, o.searches)
	}
	u := r.usage(o.format.API, o.format.ExtendedCache)
	if o.final {
		return u, UsageFinal
	}
	return u, UsagePartial
}

// Refused reports a content-policy refusal: an answer that ends for that
// reason without any content
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback"). One that
// had content first is none, since the client may have seen it.
func (o *Outcome) Refused() bool { return o.Stop == StopPolicy && !o.HasContent }

// Complete reports whether the provider has said how the answer ends, so
// that a connection which closes now cuts nothing off. A reason to stop is
// all that a Gemini stream ends with.
func (o *Outcome) Complete() bool { return o.Ended || o.Stop != StopNone }

// Event is one frame of an answer, or an answer that is one JSON document,
// as a Reader read it.
type Event struct {
	// Content are the parts this frame adds to the answer. Its Body is the
	// JSON text in the frame.
	Content
	// Commits reports a content event: the first one of a stream commits the
	// response header (docs/architecture/06-ai-llm-gateway.md "Streaming").
	Commits bool
	// Hidden reports the usage chunk that the client did not ask for. It is
	// not sent.
	Hidden bool
	// Failure is the failure that the frame reports, or nil.
	Failure *Failure

	framed framed
	// delta marks texts that go on in later frames.
	delta bool
	// tags put the tags behind stored IDs.
	tags []edit
	// over are the open parts of the stream that end with the frame, and ending
	// the runs of text that do. An event that Late writes starts with head, and
	// has the number sequence, which is that of the last event of Responses up to
	// this one, and -1 in front of the first.
	over     []int
	ending   []openRun
	head     []byte
	sequence int64
	api      API
	// cost is what the event holds beside its frame.
	cost int64
	// output is the frame of the provider with what the model wrote: the event
	// itself, or for one that a Translator wrote the frame that it is made of,
	// and nil where another event of that frame has it.
	output *Event
}

// Cost returns the memory that the event holds beside its frame, in bytes, for a
// caller that keeps it: with the event of the provider that Output reads, but not the
// frame of that, where a Translator has made this one of it.
func (e *Event) Cost() int64 {
	cost := taken(eventSize) + e.cost
	if e.output != nil && e.output != e {
		cost += e.output.Cost()
	}
	return cost
}

// Name returns the event that an SSE frame or an AWS message names.
func (e *Event) Name() string { return e.framed.name }

// Bytes returns the frame as the client gets it: with the tags of
// AnswerOptions behind its stored IDs, and otherwise the very bytes of the
// provider. The memory that it takes for the tags has counted against
// AnswerOptions.MaxCost when the frame was read.
func (e *Event) Bytes() ([]byte, error) { return e.edited(nil, new(budget)) }

// Redact is Bytes with every replacement made, as Content.Redact makes
// them, and no byte of a match stays. The log probabilities of the frame,
// which spell its text out token by token, are emptied with it.
//
// The arguments of a tool arrive in pieces of a JSON text, in texts of
// FormPartial, and the pieces that are sent have to make one again. So the
// replacement shows inside of strings only. Outside of them the punctuation,
// true, false and null stay, and every digit of a number becomes a 1. What the
// end of a piece cuts in two is not known yet and does not stay: there a
// number becomes a 1 and a literal null, and an escape sequence one for a
// space or a slash. The client gets arguments that do not parse where a match
// ends inside of a literal or of an exponent that two pieces share, and where
// they were no JSON to begin with: from the first byte on that JSON does not
// have there, they are plain text and a match is replaced as it is.
//
// maxCost bounds the memory that this takes, the new frame included, as that
// of Content.Redact does: beside what is said there one needs the size of the
// frame a second time, and for a chunk of InvokeModel a third time.
//
// The error is that of a replacement which is no UTF-8 or does not fit its
// text, of a redaction that needs more than maxCost, or of a frame with no room
// for it. Nothing of the frame may be sent then.
func (e *Event) Redact(rs []Replacement, maxCost int64) ([]byte, error) {
	return e.redact(rs, &budget{max: maxCost})
}

// redact is Redact with what it takes on the budget b.
func (e *Event) redact(rs []Replacement, b *budget) ([]byte, error) {
	edits, _, err := e.redactions(rs, b)
	if err != nil {
		return nil, err
	}
	return e.edited(edits, b)
}

// edited returns the frame with edits and the tags. What it takes goes on the
// budget b.
func (e *Event) edited(edits []edit, b *budget) ([]byte, error) {
	if len(edits)+len(e.tags) == 0 {
		return e.framed.frame, nil
	}
	edits, err := grow(b, edits, len(e.tags), editSize)
	if err != nil {
		return nil, err
	}
	payload, err := b.edited(e.framed.payload, append(edits, e.tags...))
	if err != nil {
		return nil, err
	}
	return e.framed.rebuild(payload, b)
}

// tagging returns what Bytes takes to put the tags into the frame.
func (e *Event) tagging() int64 {
	if len(e.tags) == 0 {
		return 0
	}
	size := len(e.framed.payload)
	for _, t := range e.tags {
		size += len(t.with)
	}
	cost := taken(int64(max(len(e.tags), 2))*editSize) + taken(int64(size)) + taken(int64(e.framed.around(size)))
	if e.framed.chunk {
		cost += taken(int64(e.framed.wrapped(size)))
	}
	return cost
}

// Output yields what the model itself wrote in this frame, for the
// streaming guard to count: text, reasoning and the calls of tools, but
// neither what the stream repeats nor what a tool of the provider gave.
// The pieces are those of Content.Pieces, but end is false for a text that
// may go on: in the next frame, with the same Message, Block and Kind.
func (e *Event) Output() iter.Seq2[[]byte, bool] {
	return func(yield func([]byte, bool) bool) {
		if e.output == nil {
			return
		}
		e.output.pieces(func(k Kind) bool {
			return k == KindText || k == KindReasoning || k == KindRefusal || k == KindToolCall
		}, e.output.delta, nil)(yield)
	}
}

// Reader reads an answer frame by frame: whether a frame has content, the
// text in it, how the answer ends and what it used. Of the frames it keeps
// nothing but the Outcome, which is why it counts as the extractor of
// docs/architecture/06-ai-llm-gateway.md "Streaming final-usage chunk".
type Reader struct {
	Outcome
	framing Framing
	maxCost int64
	tagger  tagger
	// brief is set for the digest of an answer that a Scanner reads, of which
	// only the Outcome counts, and more for a part of it that others follow.
	brief, more bool

	// Storage from one frame to the next.
	index jsonval.Index
	known []uint64
	side  Request

	// open is what a stream has begun and not ended, and entries how much a
	// Reader remembers of it in all.
	open    map[int]*openPart
	entries int
	// most are the largest numbers of entries, of runs and of items that ended
	// ahead that there have been at once: a map keeps the room it has grown to.
	most struct{ entries, runs, ended int }
	// ended are the output items of a Responses stream that have ended, sequence
	// is the number of its last event, -1 before the first one, and sent that of
	// the last one that the client has got.
	ended          endedItems
	sequence, sent int64
	// flow is the last part of a Gemini stream, and before what it was in front
	// of the last frame. closed is set once the JSON array that the stream may be
	// has ended.
	flow, before flow
	closed       bool
	// guarded is set once an answer of InvokeModel has said that a guardrail stepped in.
	guarded bool
	// follows is AnswerOptions.Runs. runs are the runs of text that have begun and
	// not ended, began counts all that have begun, and head are the members that
	// each chunk of the answer repeats.
	follows bool
	runs    map[Run]openRun
	began   int
	head    []byte
	// lacks are the line ends that the last frame has come without.
	lacks string
}

// openPart is what a Reader remembers of a part of a stream until it ends: of
// a choice of Chat Completions, of an output item of Responses, of a content
// block of Messages and Converse. What is inside of it has a number.
type openPart struct {
	// states say where in a JSON text the arguments of each tool call stand
	// that arrives in pieces.
	states map[int]jsonState
	// given are the texts that a stream of Responses has given and that its
	// later events repeat.
	given map[givenText]struct{}
}

// stand records where the arguments of the tool call at stand.
func (o *openPart) stand(at int, s jsonState) {
	if o.states == nil {
		o.states = map[int]jsonState{}
	}
	o.states[at] = s
}

// give records that the stream has given t.
func (o *openPart) give(t givenText) {
	if o.given == nil {
		o.given = map[givenText]struct{}{}
	}
	o.given[t] = struct{}{}
}

// givenText names a text of an output item.
type givenText struct {
	block int
	kind  Kind
}

// flow is where a Gemini stream stands, which does not number its parts.
type flow struct {
	message, block int
	kind           Kind
	// more says that the last part is a call which goes on in the next one, and open
	// are the places of its strings that wait for another piece, the one that has had
	// a piece last behind the others. Nobody changes the list.
	more bool
	open []string
}

// maxEntries bounds what a Reader remembers of the open parts of one stream.
// An answer that goes past it ends with jsonval.ErrTooLarge, since a Reader
// that forgot one of them would take it for something else.
const maxEntries = 1 << 10

// endedItems are the output items that have ended: all below a number, and
// those that ended before one in front of them.
type endedItems struct {
	below int
	ahead map[int]struct{}
}

// has reports whether item i has ended.
func (e *endedItems) has(i int) bool {
	_, ok := e.ahead[i]
	return ok || i < e.below
}

// add records that item i has ended.
func (e *endedItems) add(i int) {
	if e.has(i) {
		return
	}
	if e.ahead == nil {
		e.ahead = map[int]struct{}{}
	}
	for e.ahead[i] = struct{}{}; e.has(e.below); e.below++ {
		delete(e.ahead, e.below)
	}
}

// NewReader returns a Reader for the frames of a Framer with the same
// framing. With FramingNone it reads an answer that is one JSON document.
func NewReader(f Format, framing Framing, o AnswerOptions) *Reader {
	return &Reader{
		Outcome: Outcome{format: f}, framing: framing, maxCost: o.MaxCost, tagger: newTagger(o),
		flow: flow{block: -1}, sequence: -1, sent: -1, follows: o.Runs,
	}
}

// Read reads the next frame. The Event aliases it, so a caller that keeps
// the one keeps the other. An error matches ErrMalformed, for a frame that
// is not what the API documents, or jsonval.ErrTooLarge; the answer cannot
// go on after either.
func (r *Reader) Read(frame []byte) (*Event, error) { return r.ReadWith(frame, nil) }

// ReadWith is Read, which has m reserve what it takes: what the Event holds,
// Event.Cost in all, what Event.Bytes takes for it, what is gone with the
// reading, and what the Reader keeps, of which Kept says how much that is.
func (r *Reader) ReadWith(frame []byte, m Memory) (*Event, error) {
	defer r.release()
	return r.next(frame, &budget{max: r.maxCost, memory: m})
}

// release lets go of the frame that was read, and of what that took for the one
// at hand alone: a stream may pause after a long frame, and nobody reserves
// memory for that. The Event keeps what it refers to.
func (r *Reader) release() {
	r.index.Clear()
	r.side = Request{}
}

const (
	// readerBytes is what a Reader takes with nothing in it.
	readerBytes = 4 << 10
	// entryBytes, runBytes and endedBytes are what a Reader keeps at the most for
	// each part that is open, for each run of text that is, and for each item that
	// ended ahead of others: the room of the maps that they are in.
	entryBytes = 512
	runBytes   = 4*openRunSize + maxAddress
	endedBytes = 64
)

// Kept returns a bound of the memory that r has in use between two frames, in
// bytes, beside that of its AnswerOptions, for a caller that reserves it: a few
// KiB for most streams, and less than 2 MiB for any.
func (r *Reader) Kept() int64 {
	return readerBytes + r.index.Kept() + 8*int64(cap(r.known)) + r.tagger.kept() +
		int64(r.most.entries)*entryBytes + int64(r.most.runs)*runBytes + int64(r.most.ended)*endedBytes
}

// next is Read with what it takes on the budget b.
func (r *Reader) next(frame []byte, b *budget) (*Event, error) {
	f, err := r.format.API.openFrame(r.framing, frame, b)
	if err != nil {
		return nil, err
	}
	e := &Event{framed: f, Content: Content{Body: f.payload}, api: r.format.API, cost: b.cost}
	e.output, r.before = e, r.flow
	switch {
	case f.failure:
		err = r.failure(e, b)
	case len(f.payload) == 0, r.format.Operation == OpModels:
	case r.framing == FramingSSE && string(bytes.TrimSpace(f.payload)) == "[DONE]":
		// Nothing follows, so the counts of a chunk before the last one are
		// the final ones too.
		r.Ended, r.final = true, r.final || r.report.any()
		err = r.endRuns(e, all, b)
		e.cost = b.cost
	default:
		err = r.document(e, f.payload, b)
		if errors.Is(err, ErrMalformed) && r.framing == FramingSSE && f.name == errorEvent {
			err = r.failure(e, b)
		}
	}
	if err == nil {
		err = b.take(e.tagging())
	}
	if err != nil {
		return nil, err
	}
	e.sequence = r.sequence
	r.most.entries = max(r.most.entries, r.entries)
	r.most.runs = max(r.most.runs, len(r.runs))
	r.most.ended = max(r.most.ended, len(r.ended.ahead))
	if len(frame) > 0 {
		r.lacks = lacks(r.framing, frame)
	}
	r.closed = r.closed || r.framing == FramingArray && len(f.pieces) == 0 && bytes.IndexByte(frame, ']') >= 0
	return e, nil
}

// Again reads data that stands in the place of the last frame that r has read,
// such as what a Plugin has made of it, and changes nothing of r. The data may
// hold several frames, each of at most maxFrame bytes, and its events have
// neither tags nor runs that end with them: those of the frame hold for them.
func (r *Reader) Again(data []byte, maxFrame int) ([]*Event, error) {
	return r.AgainWith(data, maxFrame, nil)
}

// AgainWith is Again, which has m reserve what it takes as ReadWith does.
func (r *Reader) AgainWith(data []byte, maxFrame int, m Memory) ([]*Event, error) {
	// The Framer takes a copy of what is behind the last whole frame.
	b := budget{memory: m}
	if err := b.beside(readerBytes + taken(int64(len(data)))); err != nil {
		return nil, err
	}
	again := NewReader(r.format, r.framing, AnswerOptions{MaxCost: r.maxCost})
	again.flow, again.entries, again.sequence = r.before, len(r.before.open), r.sequence
	f := NewFramer(r.framing, maxFrame)
	var events []*Event
	read := func(frame []byte) error {
		// The frame may be in a buffer that the next one overwrites. The list of
		// events doubles its room when that is full.
		err := b.beside(taken(int64(len(frame))) + 32)
		if err != nil {
			return err
		}
		e, err := again.ReadWith(slices.Clone(frame), m)
		if err == nil {
			events = append(events, e)
		}
		return err
	}
	for frame, err := range f.Feed(data) {
		if err == nil {
			err = read(frame)
		}
		if err != nil {
			return nil, err
		}
	}
	rest, err := f.Close()
	if err == nil && len(rest) > 0 {
		err = read(rest)
	}
	if err != nil {
		return nil, err
	}
	return events, nil
}

// errorEvent is the name of an SSE event that reports an error in every API,
// whatever its data says.
const errorEvent = "error"

// failure reads a frame that reports a failure, whatever is in it: a message
// of AWS may have a sentence in a header, and no payload, and others write
// text that is no JSON. The sentence can quote the prompt or the answer, so it
// is a text of the Event like any other.
func (r *Reader) failure(e *Event, b *budget) (err error) {
	f := &e.framed
	f.failure = true
	e.Body, err = openText(&r.index, f.payload, b)
	if spent(err) {
		return err
	}
	if err != nil || len(f.message.Text(eventstream.HeaderErrorMessage)) > 0 {
		if err = f.quote(err == nil, b); err != nil {
			return err
		}
		if e.Body, err = openText(&r.index, f.payload, b); err != nil {
			return err
		}
	}
	return r.read(e, b)
}

// document reads the JSON object text into e.
func (r *Reader) document(e *Event, text []byte, b *budget) (err error) {
	if e.Body, err = openText(&r.index, text, b); err != nil {
		return err
	}
	if r.index.Kind(0) != jsonval.KindObjectStart {
		return fmt.Errorf("%w: no JSON object", ErrMalformed)
	}
	return r.read(e, b)
}

// fail records a failure that the provider reports in the answer.
func (r *Reader) fail(e *Event, w *errorWords) {
	e.Failure = r.format.streamFailure(w)
	r.Ended, r.Stop, r.Reason = true, StopError, e.Failure.Code
}

// read reads the text in the index.
func (r *Reader) read(e *Event, b *budget) error {
	r.side = Request{Endpoint: Endpoint{Dialect: r.format.Dialect, API: r.format.API, Operation: r.format.Operation}}
	a := &answer{
		decoder: decoder{
			walker: walker{x: &r.index, lenient: true, budget: *b},
			r:      &r.side, c: &e.Content, role: RoleAssistant, brief: r.brief,
		},
		out: r, e: e, whole: r.framing == FramingNone,
	}
	if a.open(r.known); a.err == nil {
		if r.known = a.known; cap(r.known) > keptBytes/8 {
			r.known = nil
		}
		a.payload()
	}
	*b, e.cost = a.budget, a.cost-a.scratch
	return a.err
}

// payload reads what is in the frame.
func (a *answer) payload() {
	rest := jsonval.Pos(0)
	switch {
	case a.e.framed.failure:
		a.failed(0)
		a.apart(func() {
			// The sentences that framed.quote has put there.
			for _, s := range a.elements(0) {
				if a.x.Kind(s) == jsonval.KindString {
					a.value(KindOther, "message", s)
				}
			}
		})
	case a.r.Operation == OpEmbed:
		// Its vectors are numbers, and hold no text.
		rest = a.embeddings()
	default:
		a.generated()
		if a.e.Failure == nil && a.e.framed.framing == FramingSSE && a.e.framed.name == errorEvent {
			a.failed(0)
		}
	}
	if a.message, a.role = -1, RoleNone; !a.brief {
		// What nothing has accounted for is text, and no content.
		a.sweep(rest)
	}
	if a.err == nil {
		a.finish()
	}
}

// openText indexes a text that a provider wrote and returns the one that
// the index is of. Members of one name are for its client to make sense of.
// Some providers cut a character in two between the events of a stream: the
// index is of a copy then, which has another character of the same length
// in its place, and the client gets the bytes as they came.
//
// The index is that of budget.indexing. The copy is on the budget.
func openText(x *jsonval.Index, text []byte, b *budget) ([]byte, error) {
	o := jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}
	err := x.Reset(text, b.indexing(o))
	if errors.Is(err, jsonval.ErrInvalidUTF8) || errors.Is(err, jsonval.ErrSurrogate) {
		if err = b.take(taken(int64(len(text)))); err != nil {
			return nil, err
		}
		text = repair(text)
		err = x.Reset(text, b.indexing(o))
	}
	switch {
	case err == nil:
		return text, nil
	case spent(err):
		return nil, err
	default:
		return nil, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
}

// repair returns text with every byte that is no UTF-8 and every escape of
// half a surrogate pair replaced by a character of the same length, so
// whatever sits in the copy sits at the same place in the text.
func repair(text []byte) []byte {
	out := slices.Clone(text)
	mend(out, true)
	return out
}

// mend is repair in place, and returns how much of the text is whole. Unless this is the
// last of it, half a character at the very end stays as it is, for what comes behind it may
// be the other half.
func mend(text []byte, last bool) int {
	const replacement = `\ufffd`
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == '\\':
			unit, ok := hexUnit(text[i:])
			if !ok {
				i += 2
				continue
			}
			next := i + len(replacement)
			if unit < 0xD800 || unit > 0xDFFF {
				i = next
				continue
			}
			low, ok := hexUnit(text[next:])
			switch first := unit < 0xDC00; {
			case first && ok && low >= 0xDC00 && low <= 0xDFFF:
				i = next + len(replacement)
			case first && !last && next == len(text):
				return i
			default:
				i += copy(text[i:], replacement)
			}
		case c < utf8.RuneSelf:
			i++
		case !last && !utf8.FullRune(text[i:]):
			return i
		default:
			char, n := utf8.DecodeRune(text[i:])
			if char == utf8.RuneError && n == 1 {
				text[i] = '?'
			}
			i += n
		}
	}
	return len(text)
}

// hexUnit returns the UTF-16 code unit of the \u escape that text starts
// with.
func hexUnit(text []byte) (unit rune, ok bool) {
	if len(text) < 6 || text[0] != '\\' || text[1] != 'u' {
		return 0, false
	}
	for _, c := range text[2:6] {
		switch {
		case c >= '0' && c <= '9':
			unit = unit<<4 | rune(c-'0')
		case c|0x20 >= 'a' && c|0x20 <= 'f':
			unit = unit<<4 | rune(c|0x20-'a'+10)
		default:
			return 0, false
		}
	}
	return unit, true
}

// answer reads the payload of one frame. Nothing in it is refused: what the
// API does not document is text, as in a request.
type answer struct {
	decoder
	out *Reader
	e   *Event
	// whole reports an answer that is one JSON document.
	whole bool
	// counted reports that the frame has usage, and last that no other
	// usage follows it.
	counted, last bool
	// signed is one more than the number of the block whose reasoning the frame has the
	// signature of, and 0 for none.
	signed int
}

// generated reads the payload as the API of the answer writes it. Nobody can say what is
// in one of an API without a reader of its own, so none of it goes to the client.
func (a *answer) generated() {
	switch a.r.API {
	case APIChat:
		a.chatAnswer()
	case APIResponses:
		a.responsesAnswer()
	case APIMessages:
		a.messagesAnswer()
	case APIGemini:
		a.geminiAnswer()
	case APIConverse:
		a.converseAnswer()
	case APIOllama:
		a.ollamaAnswer()
	case APIInvoke:
		a.invokeAnswer()
	default:
		a.foreign()
	}
}

// foreign ends an answer of an API that the Node cannot read.
func (a *answer) foreign() {
	if a.err == nil {
		a.err = errForeign(a.r.API)
	}
}

// errForeign returns the error of an answer whose API the Node cannot read.
func errForeign(a API) error {
	return fmt.Errorf("%w: the Node reads no answers of the API %q", ErrMalformed, a)
}

// embeddings reads the usage of an answer to OpEmbed, and returns the error
// in it, if there is one.
func (a *answer) embeddings() jsonval.Pos {
	r := &a.out.report
	switch a.r.API {
	case APIChat:
		a.usage(a.get(0, "usage"), r.chatUsage)
	case APIGemini:
		a.usage(a.get(0, "usageMetadata"), r.geminiUsage)
	case APIOllama:
		a.usage(0, r.ollamaUsage)
	default:
		// The others have no embeddings.
		a.foreign()
	}
	failure := a.get(0, "error")
	a.failed(failure)
	return failure
}

// usage reads the counts in the object at p.
func (a *answer) usage(p jsonval.Pos, read func(*jsonval.Index, jsonval.Pos)) {
	if a.present(p) {
		read(a.x, p)
		a.counted = true
		if p != 0 {
			a.claim(p)
		}
	}
}

// failed records the error at p, if there is one. AWS names an exception in a
// header, and beside that only its sentence is in the payload.
func (a *answer) failed(p jsonval.Pos) {
	if a.present(p) {
		w := new(errorWords)
		w.read(a.x, 0, 0)
		if a.e.framed.framing == FramingEvents && a.e.framed.failure {
			w.word([]byte(a.e.framed.name))
		}
		a.out.fail(a.e, w)
	}
}

// stop records the reason at p why the answer ended, which class sorts, and
// reports whether there is one.
func (a *answer) stop(p jsonval.Pos, class func([]byte) Stop) bool {
	if a.setting(p); a.x.Kind(p) != jsonval.KindString {
		return false
	}
	s := class(a.word(p))
	if s == StopNone {
		return false
	}
	a.out.Stop, a.out.Reason = s, ""
	if a.marked(p) {
		a.out.Reason = a.label(p)
	}
	return true
}

// number returns the number at p of a choice, an item or a block, or i where
// the API gives none. There are less than limit of them: a stream that states
// another number cannot go on, since a Reader could not tell the parts of it
// from each other.
func (a *answer) number(p jsonval.Pos, i, limit int) int {
	if v, ok := a.x.Int(p); ok {
		a.mark(p)
		if (v < 0 || v >= int64(limit)) && !a.whole {
			a.tooMany()
		}
		return int(min(max(v, 0), int64(limit-1)))
	}
	return min(i, limit-1)
}

// maxIndex bounds the numbers of the choices, the items and the blocks of an
// answer.
const maxIndex = 1 << 16

// inBlock gives the parts from first on the number of the block that they are in.
func (a *answer) inBlock(first, block int) {
	for i := first; i < len(a.c.Parts); i++ {
		a.c.Parts[i].Block = block
	}
}

// tooMany ends an answer with more parts than a Reader keeps apart.
func (a *answer) tooMany() {
	if a.err == nil {
		a.err = tooLarge("an answer with too many parts")
	}
}

// remember returns what the Reader keeps of the open part i, with room for one
// more entry in it, or nil where there is none.
func (a *answer) remember(i int) *openPart {
	r := a.out
	if r.entries >= maxEntries {
		a.tooMany()
		return nil
	}
	if a.aside(entryBytes); a.err != nil {
		return nil
	}
	if r.open == nil {
		r.open = map[int]*openPart{}
	}
	o := r.open[i]
	if o == nil {
		o = new(openPart)
		r.open[i] = o
	}
	r.entries++
	return o
}

// ends records that the open part i ends with the frame.
func (a *answer) ends(i int) { a.e.over = push(&a.walker, a.e.over, i, 8) }

// end forgets the part i, which has ended.
func (r *Reader) end(i int) {
	if o := r.open[i]; o != nil {
		r.entries -= len(o.states) + len(o.given)
		delete(r.open, i)
	}
}

// provider accounts for everything in the value at p that is a number, a
// name or a plain word: ratings, metrics and other notes of the provider
// that hold nothing of the answer. A sentence in it is text all the same.
func (a *answer) provider(p jsonval.Pos) {
	for q := range a.all(p) {
		switch a.x.Kind(q) {
		case jsonval.KindName, jsonval.KindString:
			if plainWord(a.word(q)) {
				a.mark(q)
			}
		default:
		}
	}
}

// echo reads the field name of the request, which the answer gives back with
// the value v.
func (a *answer) echo(name string, v jsonval.Pos) {
	a.apart(func() {
		if p := a.value(KindOther, name, v); p != nil {
			p.Echo = true
		}
	})
}

// finish draws the conclusions from what the frame holds.
func (a *answer) finish() {
	r := a.out
	r.HasContent = r.HasContent || a.filled()
	if a.e.delta {
		a.pieces()
	}
	a.join(&r.before, &r.flow)
	if r.entries += len(r.flow.open) - len(r.before.open); r.entries > maxEntries {
		a.tooMany()
	}
	if a.whole {
		a.link()
	}
	a.runs()
	for _, i := range a.e.over {
		r.end(i)
	}
	if a.whole && !r.more {
		r.Ended, a.last = true, true
	}
	// Messages says what the input was at the start only, or once more at
	// the end: without either the counts are not whole.
	if a.counted && (a.last || r.Stop != StopNone) && r.report.any() &&
		(!r.format.API.messages() || r.report.known[countInput]) {
		r.final = true
	}
}

// filled reports whether the part of an answer is content: more than an
// empty text or an empty value.
func (c *Content) filled(p *Part) bool {
	switch p.Kind {
	case KindText, KindReasoning, KindRefusal, KindToolCall, KindToolResult:
		return p.Name.End > 0 || !blank(c.Raw(p.Value))
	case KindMedia, KindReference:
		return true
	default:
		return false
	}
}

// blank reports whether the JSON value raw is a string, an array or an
// object without anything in it, or no value at all. A text that begins as one of
// them and does not end is not blank.
func blank(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	last := len(raw) - 1
	switch raw[0] {
	case '"':
		return len(raw) == len(`""`) && raw[last] == '"'
	case '{', '[':
		// Both brackets stand two places in front of the ones that close them.
		return raw[last] == raw[0]+2 && len(bytes.TrimSpace(raw[1:last])) == 0
	default:
		return false
	}
}

// pieces marks the arguments of tools in the frame as pieces of a JSON
// text, each with the state it starts in.
func (a *answer) pieces() {
	if a.r.API == APIOllama {
		// Its calls come whole.
		return
	}
	for i := range a.c.Texts {
		t := &a.c.Texts[i]
		if t.Form != FormJSON {
			continue
		}
		part, at := a.place(&a.c.Parts[t.Part])
		o := a.out.open[part]
		var state jsonState
		known := false
		if o != nil {
			state, known = o.states[at]
		}
		if !known {
			if o = a.remember(part); o == nil {
				return
			}
		}
		t.Form = FormPartial
		a.c.starts = push(&a.walker, a.c.starts, partialStart{i, state}, partialStartSize)
		text := jsonval.Unescaper{Raw: a.c.inside(t.Span)}
		for piece := text.Next(); piece != nil; piece = text.Next() {
			for _, c := range piece {
				state = state.next(c)
			}
		}
		o.stand(at, state)
	}
}

// place returns the number of the part of the stream that ends as one and that
// p belongs to, and that of p in it.
func (a *answer) place(p *Part) (part, at int) {
	switch a.r.API {
	case APIChat:
		return p.Message, p.Block
	case APIResponses:
		return p.Block / itemBlocks, p.Block % itemBlocks
	default:
		return p.Block, 0
	}
}

// event returns the type of the event at hand, which the payload gives, or
// the event field beside it.
func (a *answer) event() string {
	if typ := a.typeOf(0); typ != "" {
		return typ
	}
	return a.e.framed.name
}
