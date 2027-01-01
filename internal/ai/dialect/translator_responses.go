// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"cmp"
	"errors"
	"hash/maphash"
	"math"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// response is the answer that a client of the Responses API gets, as far as the provider
// has given it (docs/architecture/06-ai-llm-gateway.md "Façade answers of Responses").
//
// That API has an answer as a list of items, and a stream of it says each text again
// when that has ended, when its item has, and in the last event, which has the whole
// answer. So the Translator keeps all of it until then. What it gives has no half of a
// character: where a provider cuts one in two between two frames, the first half waits for
// the other one.
type response struct {
	items []outputItem
	// at is the item that goes on, and -1 where none does. The calls of a stream may go
	// on side by side, so none of those is at hand before it has ended.
	at int
	// ended is the number of the items at the start of the list that have ended.
	ended int
	// number is that of the next event.
	number int64
	// size is less than what the last event has, and kept the memory that the items take.
	size, kept int64
	// trail is the hash of the conversation up to the item at hand, for a provider that
	// binds its reasoning to that and a client that asks for the reasoning.
	trail *trail
	// unsaid is one more than the number of the last block of reasoning whose text the
	// client does not get and the provider wants back, and 0 for none.
	unsaid int
	// called are the hashes of the IDs of the calls.
	called map[uint64]struct{}
	// completed is when the answer was whole, in seconds.
	completed int64
}

// outputItem is one item of the answer.
type outputItem struct {
	kind outputKind
	// open is set as long as more of it may come, and cut where the answer has broken off
	// in it.
	open, cut bool
	// block is the block of the provider that reasoning is of.
	block int
	// texts are the parts of a message, the summary of reasoning or, as the only one, the
	// arguments of a call.
	texts []outputText
	// id and name are those of a call, as they stand in a JSON string.
	id, name []byte
	// seal is what reasoning is encrypted in, if its kind is not 0.
	seal seal
}

// outputKind says what an item is.
type outputKind uint8

const (
	outputMessage outputKind = iota
	outputReasoning
	outputCall
)

// outputText is one text of an item.
type outputText struct {
	kind textKind
	// block is the block of the provider that it is of.
	block int
	// text is what stands between the quotes of a JSON string, and likely the log
	// probabilities of its tokens, the elements of a list.
	text, likely []byte
	// sent is how much of the text the client of a stream has.
	sent int
}

// textKind says what a text is.
type textKind uint8

const (
	textSaid textKind = iota
	textRefused
	textSummary
	textArguments
)

// The sizes of the entries of a response, in bytes, and less than what an item, a call and
// a text add to the last event beside what is in them. So the memory that an answer takes
// until then is at most 5 times what that event has of it
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
const (
	outputItemSize = 136
	outputTextSize = 72
	leastItem      = 64
	leastCall      = 80
	leastText      = 32
	// calledSize is what the ID of a call takes in the map of them at the most.
	calledSize = 64
)

// textWords are the words of the API for a text
// (https://github.com/openai/openai-python/tree/main/src/openai/types/responses).
type textWords struct {
	// event starts the names of its events, and member is the one that has all of it.
	event, member string
	// For a text that is a part of its item, part starts the names of the events of that,
	// index is the member that has its number, and typ its type.
	part, index, typ string
}

func (k textKind) words() textWords {
	switch k {
	case textRefused:
		return textWords{"response.refusal", "refusal", "response.content_part", "content_index", "refusal"}
	case textSummary:
		return textWords{
			"response.reasoning_summary_text", "text", "response.reasoning_summary_part", "summary_index", "summary_text",
		}
	case textArguments:
		return textWords{event: "response.function_call_arguments", member: "arguments"}
	default:
		return textWords{"response.output_text", "text", "response.content_part", "content_index", "output_text"}
	}
}

// newResponse returns the response for an answer in the format f, in which the events
// repeat echo.
func newResponse(f Format, echo []byte) *response {
	r := &response{at: -1, size: int64(len(echo))}
	if f.reasons && (f.API == APIMessages || f.API == APIConverse) {
		r.trail = newTrail()
		r.trail.resume(f.state)
	}
	return r
}

// respond translates a frame, or a document, for a client of the Responses API: into
// events of its stream, or into another document.
func (p *passage) respond() {
	t := p.t
	if p.commits {
		p.opening()
	}
	p.gives()
	// Gemini may give a reason to stop with every chunk, and does not say which one is the
	// last.
	if t.in.Stop != StopNone && (t.whole() || t.in.format.API != APIGemini) {
		p.closing()
	}
	switch {
	case !t.in.format.Stream:
		p.closing()
		p.completed()
		p.add(func(w *writer) { w.object(func() { t.answered(w, true) }) })
		t.response.forget()
	case t.in.Ended:
		p.completes()
	default:
		p.unseen()
	}
}

// opening gives the client the events that every stream starts with, which have its
// request once more.
func (p *passage) opening() {
	if p.t.started {
		return
	}
	p.t.started = true
	for _, name := range [...]string{"response.created", "response.in_progress"} {
		p.event(name, func(w *writer) {
			w.field("response").object(func() { p.t.answered(w, false) })
		})
	}
}

// closing ends all items that are open. It is for an answer whose provider has said why it
// ends: one that has broken off has done so in the last item.
func (p *passage) closing() {
	r := p.t.response
	for ; r.ended < len(r.items) && p.err == nil; r.ended++ {
		p.shuts(r.ended, r.ended == len(r.items)-1 && p.t.unfinished() != "")
	}
	p.t.calls = p.t.calls[:0]
}

// completed records when the answer was whole.
func (p *passage) completed() {
	at := p.t.madeAt()
	if p.t.o.Now != nil {
		at = max(at, p.t.o.Now().Unix())
	}
	p.t.response.completed = at
}

// completes ends a stream with the event that has the whole answer.
func (p *passage) completes() {
	p.closing()
	p.completed()
	name := "response.completed"
	if p.t.unfinished() != "" {
		name = "response.incomplete"
	}
	p.event(name, func(w *writer) {
		w.field("response").object(func() { p.t.answered(w, true) })
	})
	p.t.over = true
	p.t.response.forget()
}

// forget lets go of the items, once the client has all of them.
func (r *response) forget() {
	r.items, r.called, r.at, r.ended, r.kept = nil, nil, -1, 0, 0
}

// unfinished returns why the answer has broken off, in the word of the API, and "" where
// it has not.
func (t *Translator) unfinished() string {
	switch t.in.Stop {
	case StopLength, StopPause:
		return "max_output_tokens"
	case StopPolicy, StopGuardrail:
		return "content_filter"
	default:
		return ""
	}
}

// event adds the event of the name, whose members behind its number fill writes, to a
// stream. It has the bounds of an event that a provider sends: MaxEvent for itself, and
// MaxCost for what it takes to read it. A document has no events.
func (p *passage) event(name string, fill func(w *writer)) {
	t := p.t
	if p.err != nil || !t.in.format.Stream {
		return
	}
	p.opening()
	number := t.response.number
	t.response.number++
	frame := p.made(t.o.MaxEvent, func(w *writer) {
		put(w, "event: ")
		put(w, name)
		put(w, "\ndata: ")
		w.object(func() {
			w.field("type").string(name)
			w.field("sequence_number").int(number)
			fill(w)
		})
		put(w, "\n\n")
	})
	p.give(frame, &budget{max: t.o.MaxCost, memory: p.memory})
}

// made returns the text that write writes, of at most limit bytes if that is not 0. It is
// a part of what the client gets, or of what the Translator keeps for that, and is
// reserved beside the bound of the frame at hand.
func (p *passage) made(limit int64, write func(w *writer)) (text []byte) {
	if p.err == nil {
		// write holds what it writes of.
		p.err = p.beside(taken(writerSize) + 96)
	}
	if p.err != nil {
		return nil
	}
	var w writer
	size, err := w.measure(limit, write)
	if errors.Is(err, jsonval.ErrTooLarge) {
		err = overEvent()
	}
	if err == nil {
		err = p.beside(taken(int64(size)))
	}
	if err == nil {
		text, err = w.fill(nil, size, write)
	}
	p.err = err
	return text
}

// grows counts n bytes more that the last event has.
func (p *passage) grows(n int) {
	t := p.t
	t.response.size += int64(n)
	if most := t.o.MaxEvent; p.err == nil && t.in.format.Stream && most > 0 && t.response.size > most {
		p.err = overEvent()
	}
}

// keep adds raw to the text at to, which the last event has once more. The frame of a
// document stays, so a text that is one piece of it is no copy.
func (p *passage) keep(to *[]byte, raw []byte) {
	if p.grows(len(raw)); p.err != nil || len(raw) == 0 {
		return
	}
	text := *to
	if p.t.whole() && len(text) == 0 {
		*to = raw[:len(raw):len(raw)]
		return
	}
	if len(text)+len(raw) > cap(text) {
		room := max(2*cap(text), len(text)+len(raw))
		if p.stays(int64(room), int64(cap(text))); p.err != nil {
			return
		}
		text = append(make([]byte, 0, room), text...)
	}
	text = append(text, raw...)
	*to = text
}

// stays reserves the memory for a list of n bytes, which the Translator keeps in the
// place of one of old bytes.
func (p *passage) stays(n, old int64) {
	if p.err = p.beside(taken(n)); p.err == nil {
		p.t.response.kept += taken(n) - taken(old)
	}
}

// hold returns raw for the events to come.
func (p *passage) hold(raw []byte) (text []byte) {
	p.keep(&text, raw)
	return text
}

// longer returns the list s, whose entries have size bytes, with room for one more.
func longer[T any](p *passage, s []T, size int64) []T {
	if p.err != nil || len(s) < cap(s) {
		return s
	}
	room := max(2*cap(s), 1)
	if p.stays(int64(room)*size, int64(cap(s))*size); p.err != nil {
		return s
	}
	return append(make([]T, 0, room), s...)
}

// gives adds to the items what the frame has for the client.
func (p *passage) gives() {
	if p.survey(); p.err != nil {
		return
	}
	// Chat Completions has the reasoning in a field beside the text that comes behind it,
	// and some servers give it under two names.
	const beside = "reasoning reasoning_content"
	for i := range p.e.Parts {
		q := &p.e.Parts[i]
		if q.Kind == KindReasoning && q.Message == 0 && has(beside, q.Type) && !blank(p.e.Raw(q.Value)) {
			p.thinks(q)
			break
		}
	}
	var likely []byte
	if p.t.in.format.logprobs && p.likely() {
		likely = p.made(0, p.likelyTokens)
	}
	for i := range p.e.Parts {
		q := &p.e.Parts[i]
		if p.err != nil {
			return
		}
		if q.Message != 0 {
			// No client gets more than one choice.
			continue
		}
		switch {
		case q.Kind == KindText:
			p.says(textSaid, q.Block, p.piece(q.Value), likely)
			likely = nil
			p.signs(q)
		case q.Kind == KindRefusal:
			p.says(textRefused, q.Block, p.piece(q.Value), nil)
		case q.Kind == KindReasoning && !has(beside, q.Type):
			p.thinks(q)
		case q.Kind == KindReference && has("redacted_thinking redactedContent", q.Type):
			p.sealed(sealRedacted, q.Block, p.string(q.Value))
		case q.Kind == KindToolCall:
			p.asks(i, q)
		}
	}
	if !p.t.whole() {
		block, signature := p.signature()
		p.sealed(sealThinking, block, signature)
	}
	if api := p.t.in.format.API; api == APIMessages || api == APIConverse {
		for _, block := range p.e.over {
			p.closeCall(block)
		}
	}
}

// string returns what stands between the quotes of the string at s, and nothing where there
// is no string.
func (p *passage) string(s Span) []byte {
	if raw := p.e.Raw(s); len(raw) > 0 && raw[0] == '"' {
		return inside(raw)
	}
	return nil
}

// piece is string for a text that goes on in the next frame of a stream: as the provider
// has written it, with the halves of its characters.
func (p *passage) piece(s Span) []byte {
	text := p.string(s)
	if len(text) > 0 && !p.t.whole() {
		text = inside(p.raw(s))
	}
	return text
}

// says adds raw to the text of the kind that the block of the provider has, and likely to
// the log probabilities of that. It goes on in the item at hand, or begins another one.
func (p *passage) says(kind textKind, block int, raw, likely []byte) {
	r := p.t.response
	if p.err != nil || len(raw)+len(likely) == 0 {
		return
	}
	item, on, goes := outputMessage, false, false
	if kind == textSummary {
		item = outputReasoning
	}
	if r.at >= 0 && r.items[r.at].kind == item {
		i := &r.items[r.at]
		n := len(i.texts)
		goes = n > 0 && i.texts[n-1].kind == kind && i.texts[n-1].block == block && i.seal.kind == 0
		// Each block of reasoning has a signature of its own, so it is an item of its own.
		on = goes || item == outputMessage && n < summaryBlock
	}
	if !on {
		p.begins(item, block)
	}
	if !goes {
		p.part(r.at, kind, block)
	}
	p.adds(r.at, raw, likely)
}

// begins starts an item of the kind behind the others, with which the one at hand ends.
// Nobody but the caller knows what a call is of, and so tells the client.
func (p *passage) begins(kind outputKind, block int) {
	r := p.t.response
	if r.at >= 0 {
		p.shuts(r.at, false)
	}
	least := leastItem
	if kind == outputCall {
		least = leastCall
	}
	p.grows(least)
	if r.items = longer(p, r.items, outputItemSize); p.err != nil {
		return
	}
	r.at = len(r.items)
	r.items = append(r.items, outputItem{kind: kind, open: true, block: block})
	if kind != outputCall {
		p.added(r.at)
	}
}

// added tells the client that the item i has begun.
func (p *passage) added(i int) {
	p.event("response.output_item.added", func(w *writer) {
		w.field("output_index").int(int64(i))
		w.field("item").object(func() { p.t.item(w, i, false) })
	})
}

// part begins a text in the item i, with which the one before it ends.
func (p *passage) part(i int, kind textKind, block int) {
	if p.err != nil {
		return
	}
	it := &p.t.response.items[i]
	if len(it.texts) > 0 {
		p.concludes(i)
	}
	p.grows(leastText)
	if it.texts = longer(p, it.texts, outputTextSize); p.err != nil {
		return
	}
	it.texts = append(it.texts, outputText{kind: kind, block: block})
	if words := kind.words(); words.part != "" {
		p.event(words.part+".added", func(w *writer) {
			p.t.place(w, i)
			w.field("part").object(func() { it.texts[len(it.texts)-1].write(w, false) })
		})
	}
}

// adds adds raw to the last text of the item i, and likely to the log probabilities of it.
func (p *passage) adds(i int, raw, likely []byte) {
	if p.err != nil {
		return
	}
	texts := p.t.response.items[i].texts
	x := &texts[len(texts)-1]
	if p.keep(&x.text, raw); len(likely) > 0 {
		if len(x.likely) > 0 {
			p.keep(&x.likely, []byte(","))
		}
		p.keep(&x.likely, likely)
	}
	p.sends(i, likely, false)
}

// sends gives the client of a stream what it does not have yet of the last text of the item
// i, and likely, the log probabilities that come with that. With last the text has ended, so
// half a character at its end has no other half.
func (p *passage) sends(i int, likely []byte, last bool) {
	if p.err != nil || !p.t.in.format.Stream {
		return
	}
	texts := p.t.response.items[i].texts
	x := &texts[len(texts)-1]
	from := x.sent
	if x.sent += mend(x.text[from:], last); x.sent == from && len(likely) == 0 {
		return
	}
	p.event(x.kind.words().event+".delta", func(w *writer) {
		p.t.place(w, i)
		quote(w.field("delta"), x.text[from:x.sent])
		if x.kind == textSaid {
			w.field("logprobs").array(func() { members(w, likely) })
		}
	})
}

// concludes ends the last text of the item i, and gives the client all of it once more.
func (p *passage) concludes(i int) {
	p.sends(i, nil, true)
	texts := p.t.response.items[i].texts
	x := &texts[len(texts)-1]
	words := x.kind.words()
	p.event(words.event+".done", func(w *writer) {
		p.t.place(w, i)
		quote(w.field(words.member), x.text)
		if x.kind == textSaid {
			w.field("logprobs").array(func() { members(w, x.likely) })
		}
	})
	if words.part != "" {
		p.event(words.part+".done", func(w *writer) {
			p.t.place(w, i)
			w.field("part").object(func() { x.write(w, true) })
		})
	}
}

// shuts ends the item i, and gives the client all of it once more. With cut the answer has
// broken off in it. The arguments of a call are a JSON text, so one that has none gets an
// object without members.
func (p *passage) shuts(i int, cut bool) {
	r := p.t.response
	it := &r.items[i]
	if p.err != nil || !it.open {
		return
	}
	if it.kind == outputCall && len(it.texts[0].text) == 0 && !cut {
		if p.adds(i, []byte("{}"), nil); p.err != nil {
			return
		}
	}
	if it.open, it.cut = false, cut; r.at == i {
		r.at = -1
	}
	if len(it.texts) > 0 {
		p.concludes(i)
	}
	if r.trail != nil {
		r.trail.item(it)
	}
	p.event("response.output_item.done", func(w *writer) {
		w.field("output_index").int(int64(i))
		w.field("item").object(func() { p.t.item(w, i, true) })
	})
}

// item adds a message or a call of the model as a client sends it back, which is what
// form.follows adds for that.
func (t *trail) item(it *outputItem) {
	switch it.kind {
	case outputMessage:
		for i := range it.texts {
			if text := it.texts[i].text; !spaced(text) {
				t.say('t', text)
			}
		}
	case outputCall:
		args := it.texts[0].text
		if spaced(args) {
			args = []byte("{}")
		}
		t.call(it.id, it.name, args)
	default:
		// What reasoning adds is known with its signature.
	}
}

// asks adds the part q of a call, which is the part i of the frame.
func (p *passage) asks(i int, q *Part) {
	t := p.t
	if clientCall(q.Type) {
		p.signs(q)
	}
	p.calls = p.calls[:0]
	if p.call(i, q); p.err != nil || len(p.calls) == 0 {
		return
	}
	c := p.calls[0]
	if c.start {
		id := p.string(q.ID)
		if len(id) == 0 || p.repeats(id) {
			id = p.made(0, func(w *writer) { t.makeID(w, "call_", c.index) })
		}
		if p.begins(outputCall, q.Block); p.err != nil {
			return
		}
		it := &t.response.items[c.index]
		it.id, it.name = p.hold(id), p.hold(p.string(q.Name))
		p.added(c.index)
		p.part(c.index, textArguments, q.Block)
		if !t.whole() && t.in.format.API != APIGemini {
			t.response.at = -1
		}
	}
	switch args := p.arguments(q); {
	case len(args) == 0:
	case args[0] == '"' && t.quotes():
		p.adds(c.index, p.piece(q.Value), nil)
	default:
		p.adds(c.index, p.made(0, func(w *writer) { w.condensed(args, true) }), nil)
	}
}

// repeats reports whether the answer has a call with the ID id already, the text of a JSON
// string. A client knows a call by its ID, and the SDKs of OpenAI give an answer up in which
// two have the same.
func (p *passage) repeats(id []byte) bool {
	r := p.t.response
	var sum maphash.Hash
	sum.SetSeed(p.t.seed)
	text := jsonval.Unescaper{Raw: id}
	for piece := text.Next(); piece != nil; piece = text.Next() {
		_, _ = sum.Write(piece)
	}
	name := sum.Sum64()
	if _, had := r.called[name]; had {
		return true
	}
	if p.stays(calledSize, 0); p.err != nil {
		return false
	}
	if r.called == nil {
		r.called = map[uint64]struct{}{}
	}
	r.called[name] = struct{}{}
	return false
}

// ends has the call of the item i be the one at hand, for its provider gives no more of
// it. It is open until another item begins or the answer ends, for nobody knows before
// that whether the answer has broken off in it.
func (p *passage) ends(i int) {
	if r := p.t.response; r.at < 0 {
		r.at = i
	} else {
		p.shuts(i, false)
	}
}

// thinks adds the reasoning q. A client that asks for a summary gets the text of it.
func (p *passage) thinks(q *Part) {
	t := p.t
	raw := p.piece(q.Value)
	switch {
	case !t.in.format.reasons:
		return
	case t.in.format.summary:
		p.says(textSummary, q.Block, raw, nil)
	case t.in.format.API == APIConverse && len(raw) > 0:
		t.response.unsaid = q.Block + 1
	default:
		// Its signature says enough.
	}
	if t.whole() {
		p.sealed(sealThinking, q.Block, p.signatureOf(q.Block))
	}
}

// signs adds the thought signature that Gemini has given with q, if there is one: that of
// a call in front of it, and that of a text behind it. Where the text of the item has more
// than what is signed, the signature is that of a part of its own, for a text without a
// signature is not to be joined with one that has it
// (https://aistudio.google.com/docs/thought-signatures).
func (p *passage) signs(q *Part) {
	r := p.t.response
	if q.signature.End == 0 || p.err != nil {
		return
	}
	kind := sealCall
	if q.Kind == KindText {
		kind = sealPart
		if size := len(p.string(q.Value)); size > 0 && r.at >= 0 && r.items[r.at].kind == outputMessage {
			texts := r.items[r.at].texts
			if len(texts[len(texts)-1].text) == size {
				kind = sealText
			}
		}
	}
	p.sealed(kind, q.Block, p.string(q.signature))
}

// sealed gives the client data, the signature of the reasoning that the block of the
// provider has or all of that encrypted, as the encrypted_content of a reasoning item, if
// it asks for reasoning. It is in the item that has the summary of the same reasoning, or
// in one of its own.
func (p *passage) sealed(kind sealKind, block int, data []byte) {
	r, f := p.t.response, &p.t.in.format
	if p.err != nil || len(data) == 0 || !f.reasons {
		return
	}
	if kind == sealThinking && r.unsaid == block+1 {
		// The client could not give it back with its text, without which Bedrock does not
		// take it, nor any reasoning behind it.
		r.trail.say('g', data)
		return
	}
	on := false
	if r.at >= 0 && r.items[r.at].kind == outputReasoning {
		i := &r.items[r.at]
		switch signed := i.seal.kind != 0; {
		case kind == sealThinking && i.block == block && signed:
			// A block has one signature.
			return
		case kind == sealThinking && i.block == block, kind == sealCall:
			on = !signed
		default:
		}
	}
	if !on {
		p.begins(outputReasoning, block)
	}
	p.grows(sealHead)
	if data = p.hold(data); p.err != nil {
		return
	}
	i := &r.items[r.at]
	i.seal = seal{kind: kind, maker: f.maker, data: data}
	if r.trail != nil {
		var text []byte
		if len(i.texts) > 0 {
			p.sends(r.at, nil, true)
			text = i.texts[0].text
		}
		i.seal.trail = r.trail.thought(f.API, kind, text, data)
	}
}

// signature returns the signature that the event of a stream has for a block of reasoning.
func (p *passage) signature() (block int, data []byte) {
	x := &p.t.in.index
	number, at := jsonval.NoPos, jsonval.NoPos
	switch p.t.in.format.API {
	case APIMessages:
		number, at = x.Get(0, "index"), x.Get(0, "delta", "signature")
	case APIConverse:
		number, at = x.Get(0, "contentBlockIndex"), x.Get(0, "delta", "reasoningContent", "signature")
	default:
		// The others have it beside what it is of, or have none.
	}
	if x.Kind(at) != jsonval.KindString {
		return 0, nil
	}
	n, _ := x.Int(number)
	return int(min(max(n, 0), maxIndex)), inside(p.at(at))
}

// blockCursor goes through the content blocks of a document.
type blockCursor struct {
	list, at jsonval.Pos
	n        int
}

// signatureOf returns the signature that a document has for the block of reasoning with
// this number. The blocks are asked for in their order, so it goes on where it was.
func (p *passage) signatureOf(block int) []byte {
	x, c := &p.t.in.index, &p.blocks
	list, path := []string{"content"}, []string{"signature"}
	switch p.t.in.format.API {
	case APIMessages:
	case APIConverse:
		list, path = []string{"output", "message", "content"}, []string{"reasoningContent", "reasoningText", "signature"}
	default:
		return nil
	}
	if c.list == 0 {
		c.list = x.Get(0, list...)
		c.at = x.First(c.list)
	}
	for ; c.n < block && c.at != jsonval.NoPos; c.n++ {
		c.at = x.Next(c.list, c.at)
	}
	at := x.Get(c.at, path...)
	if x.Kind(at) != jsonval.KindString {
		return nil
	}
	return inside(p.at(at))
}

// answered writes the members of the response, with the whole answer where done is set, and
// as it is before anything of that has come otherwise.
func (t *Translator) answered(w *writer, done bool) {
	r, status, reason := t.response, "in_progress", ""
	if done {
		if status, reason = "completed", t.unfinished(); reason != "" {
			status = "incomplete"
		}
	}
	w.field("id").string(t.o.ID)
	w.field("object").string("response")
	w.field("created_at").int(t.madeAt())
	w.field("status").string(status)
	if w.field("completed_at"); status == "completed" {
		w.int(r.completed)
	} else {
		w.null()
	}
	w.field("error").null()
	if w.field("incomplete_details"); reason != "" {
		w.object(func() { w.field("reason").string(reason) })
	} else {
		w.null()
	}
	w.field("model").string(cmp.Or(t.model, t.in.format.model))
	if t.tier != "" {
		w.field("service_tier").string(t.tier)
	}
	w.field("output").array(func() {
		for i := 0; done && i < len(r.items) && w.err == nil; i++ {
			w.object(func() { t.item(w, i, true) })
		}
	})
	w.field("usage")
	if u, state := t.in.Usage(); done && state != UsageNone {
		w.object(func() { responsesUsage(w, u) })
	} else {
		w.null()
	}
	members(w, t.o.Echo)
}

// responsesUsage writes the members of the usage of Responses that says u.
func responsesUsage(w *writer, u ai.Usage) {
	w.field("input_tokens").int(u.AllInput())
	w.field("input_tokens_details").object(func() {
		w.field("cached_tokens").int(u.CacheRead)
		w.field("cache_write_tokens").int(u.CacheWrite + u.ExtendedCacheWrite)
	})
	w.field("output_tokens").int(u.Output)
	w.field("output_tokens_details").object(func() {
		w.field("reasoning_tokens").int(u.Reasoning)
	})
	w.field("total_tokens").int(u.Tokens())
}

// item writes the members of the item i: all of it where done is set, and what it begins
// with otherwise.
func (t *Translator) item(w *writer, i int, done bool) {
	it := &t.response.items[i]
	texts := func() {
		for i := 0; done && i < len(it.texts) && w.err == nil; i++ {
			w.object(func() { it.texts[i].write(w, true) })
		}
	}
	w.field("id").text(func() { t.itemID(w, i) })
	switch it.kind {
	case outputReasoning:
		w.field("type").string("reasoning")
		if w.field("summary").array(texts); done && it.seal.kind != 0 {
			var head [sealHead]byte
			w.field("encrypted_content").text(func() {
				put(w, it.seal.head(head[:0]))
				put(w, it.seal.data)
			})
		}
		return
	case outputCall:
		w.field("type").string("function_call")
	default:
		w.field("type").string("message")
	}
	switch w.field("status"); {
	case !done:
		w.string("in_progress")
	case it.cut:
		w.string("incomplete")
	default:
		w.string("completed")
	}
	if it.kind != outputCall {
		w.field("role").string("assistant")
		w.field("content").array(texts)
		return
	}
	quote(w.field("call_id"), it.id)
	quote(w.field("name"), it.name)
	if w.field("arguments"); done {
		quote(w, it.texts[0].text)
	} else {
		w.string("")
	}
}

// itemID puts the ID of the item i into the string at hand. A provider that has another
// API has none for it, and nobody has the item in store.
func (t *Translator) itemID(w *writer, i int) {
	start := "msg_"
	switch t.response.items[i].kind {
	case outputReasoning:
		start = "rs_"
	case outputCall:
		start = "fc_"
	default:
	}
	t.makeID(w, start, i)
}

// place writes which text an event is about: the last one of the item i.
func (t *Translator) place(w *writer, i int) {
	w.field("item_id").text(func() { t.itemID(w, i) })
	w.field("output_index").int(int64(i))
	texts := t.response.items[i].texts
	if words := texts[len(texts)-1].kind.words(); words.part != "" {
		w.field(words.index).int(int64(len(texts) - 1))
	}
}

// write writes the members of the part that x is, with its text where done is set.
func (x *outputText) write(w *writer, done bool) {
	words, text, likely := x.kind.words(), x.text, x.likely
	if !done {
		text, likely = nil, nil
	}
	w.field("type").string(words.typ)
	quote(w.field(words.member), text)
	if x.kind == textSaid {
		w.field("annotations").array(nothingIn)
		w.field("logprobs").array(func() { members(w, likely) })
	}
}

// again turns a document of OpenAI into the stream that says the same (Format.Replay).
func (p *passage) again() {
	t, most := p.t, math.MaxInt
	if t.o.MaxEvent > 0 {
		most = int(t.o.MaxEvent)
	}
	stream, err := t.out.format.replay(p.e.Body, most, &budget{max: t.o.MaxCost, memory: p.memory})
	p.err = err
	for len(stream) > 0 && p.err == nil {
		_, rest, _ := bytes.Cut(stream, []byte("\n\n"))
		n := len(stream) - len(rest)
		p.give(stream[:n:n], &budget{max: t.o.MaxCost, memory: p.memory})
		stream = rest
	}
	t.over = true
}
