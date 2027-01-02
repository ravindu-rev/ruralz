// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"fmt"
	"iter"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// errNoStream says why a document has no form as a stream.
func errNoStream(what string) error { return fmt.Errorf("%w: %s", ErrMalformed, what) }

// nothingIn leaves an object or an array empty.
func nothingIn() {}

// chat replays a document of Chat Completions
// (https://developers.openai.com/api/docs/api-reference/chat-streaming). The client
// gets the usage if it asked for it, and that of mistral always, whose last chunk
// has it.
func (r *replay) chat() {
	x := &r.x
	const every = "created model service_tier system_fingerprint"
	head := func(w *writer) {
		r.chosen(w, 0, "id")
		w.field("object").string("chat.completion.chunk")
		r.chosen(w, 0, every)
	}
	usage, mistral := x.Get(0, "usage"), r.f.Dialect == v1alpha1.AIDialectMistral
	var end jsonval.Pos
	for _, c := range x.Elements(x.Get(0, "choices")) {
		end = c
		// The delta gives each call a number, for which it has to be one.
		r.objects(x.Get(c, "message", "tool_calls"))
	}
	for c := range chatChunks(x, r.doc, replayPiece) {
		last := c.last && c.choice == end
		r.event("", func(w *writer) {
			head(w)
			w.field("choices").array(func() { w.object(func() { c.write(w) }) })
			if last {
				r.members(w, 0, "id object choices usage "+every)
			}
			switch {
			case mistral && last && usage != jsonval.NoPos:
				w.field("usage").condense(r.value(usage))
			case !mistral && !r.f.HideUsage:
				w.field("usage").null()
			}
		})
	}
	if !mistral && !r.f.HideUsage && usage != jsonval.NoPos {
		r.event("", func(w *writer) {
			head(w)
			w.field("choices").array(nothingIn)
			w.field("usage").condense(r.value(usage))
		})
	}
	r.put("data: [DONE]\n\n")
}

// chatChunk is what one chunk of a stream of Chat Completions has of a choice in a
// document.
type chatChunk struct {
	x   *jsonval.Index
	doc []byte
	// choice is where the choice is, and index the number that the API gives it.
	choice jsonval.Pos
	index  int64
	// first is set for the first chunk of the choice, and last for the one that says
	// why the choice ended.
	first, last bool
	// The delta has the members of the message from the one with the number from to
	// the one before end, or the piece of a text whose name is at name.
	from, end int
	name      jsonval.Pos
	piece     []byte
}

// chatChunks yields the chunks for the choices of the document doc, whose index is x:
// the message of each in one delta, and why it ended in another. A text of more than
// piece bytes, if that is not 0, has deltas of its own. A chunk is good until the
// next one.
func chatChunks(x *jsonval.Index, doc []byte, piece int) iter.Seq[*chatChunk] {
	return func(yield func(*chatChunk) bool) {
		c := &chatChunk{x: x, doc: doc}
		for i, choice := range x.Elements(x.Get(0, "choices")) {
			*c = chatChunk{x: x, doc: doc, choice: choice, index: int64(i), first: true}
			if n, ok := x.Int(x.Get(choice, "index")); ok {
				c.index = n
			}
			if !c.message(piece, yield) {
				return
			}
			if c.last, c.from = true, c.end; !yield(c) {
				return
			}
		}
	}
}

// message yields the chunks for the message of the choice, and reports whether there
// is to be more. The first one has the role and the log probabilities.
func (c *chatChunk) message(piece int, yield func(*chatChunk) bool) bool {
	next := func() bool {
		more := !c.first && c.piece == nil && c.end == c.from || yield(c)
		c.first = false
		return more
	}
	for k, v := range c.x.Members(c.x.Get(c.choice, "message")) {
		if text := c.value(v); piece > 0 && c.x.Kind(v) == jsonval.KindString && len(text) > piece {
			if !next() {
				return false
			}
			c.name = k
			for c.piece = range pieces(inside(text), piece) {
				if !next() {
					return false
				}
			}
			c.piece, c.from = nil, c.end+1
		}
		c.end++
	}
	return next()
}

// value returns the JSON text of the value or the name at p.
func (c *chatChunk) value(p jsonval.Pos) []byte {
	t := c.x.Token(p)
	return c.doc[t.Offset:t.End]
}

// write writes the members of the choice in the chunk.
func (c *chatChunk) write(w *writer) {
	w.field("index").int(c.index)
	w.field("delta").object(func() { c.delta(w) })
	if v := c.x.Get(c.choice, "logprobs"); c.first && v != jsonval.NoPos {
		w.field("logprobs").condense(c.value(v))
	}
	if !c.last {
		goesOn(w)
		return
	}
	for k, v := range c.x.Members(c.choice) {
		if !c.x.Is(k, "index") && !c.x.Is(k, "message") && !c.x.Is(k, "logprobs") && !c.x.Is(k, "finish_reason") {
			w.member(c.value(k)).condense(c.value(v))
		}
	}
	w.field("finish_reason")
	if v := c.x.Get(c.choice, "finish_reason"); c.x.Kind(v) == jsonval.KindString {
		w.raw(c.value(v))
	} else {
		w.string("stop")
	}
}

// delta writes the members of the delta.
func (c *chatChunk) delta(w *writer) {
	if c.piece != nil {
		quote(w.member(c.value(c.name)), c.piece)
		return
	}
	n := 0
	for k, v := range c.x.Members(c.x.Get(c.choice, "message")) {
		in := n >= c.from && n < c.end
		if c.x.Is(k, "role") {
			in = c.first
		}
		if n++; !in {
			continue
		}
		if w.member(c.value(k)); c.x.Is(k, "tool_calls") && c.x.Kind(v) == jsonval.KindArrayStart {
			w.array(func() { c.calls(w, v) })
		} else {
			w.condense(c.value(v))
		}
	}
}

// calls writes the tool calls in the list at v as a chunk has them, where each one
// says its number.
func (c *chatChunk) calls(w *writer, v jsonval.Pos) {
	for i, call := range c.x.Elements(v) {
		w.object(func() {
			w.field("index").int(int64(i))
			for k, v := range c.x.Members(call) {
				if !c.x.Is(k, "index") {
					w.member(c.value(k)).condense(c.value(v))
				}
			}
		})
		if w.err != nil {
			return
		}
	}
}

// typed adds the event name whose data say their type too, and then what fill
// writes. Each event of InvokeModel says what a guardrail did, if there was one.
func (r *replay) typed(name string, fill func(w *writer)) {
	r.event(name, func(w *writer) {
		w.field("type").string(name)
		if r.f.API == APIResponses {
			w.field("sequence_number").int(r.events)
		}
		if fill(w); r.f.API == APIInvoke {
			r.chosen(w, 0, guardrailAction)
		}
	})
}

// begun writes the member at k with its value at v as it is before anything has been
// added to it.
func (r *replay) begun(w *writer, k, v jsonval.Pos) {
	switch w.member(r.value(k)); r.x.Kind(v) {
	case jsonval.KindString:
		w.string("")
	case jsonval.KindArrayStart:
		w.array(nothingIn)
	case jsonval.KindObjectStart:
		w.object(nothingIn)
	default:
		w.condense(r.value(v))
	}
}

// begins writes the members of the object at p as they are before anything has been
// added to those among late.
func (r *replay) begins(w *writer, p jsonval.Pos, late string) {
	for k, v := range r.x.Members(p) {
		if r.named(k, late) {
			r.begun(w, k, v)
		} else {
			r.member(w, k, v)
		}
	}
}

// responses replays a document of Responses
// (https://developers.openai.com/api/docs/api-reference/responses-streaming).
func (r *replay) responses() {
	x := &r.x
	for _, name := range []string{"response.created", "response.in_progress"} {
		r.typed(name, func(w *writer) {
			w.field("response").object(func() {
				for k, v := range x.Members(0) {
					switch {
					case x.Is(k, "status"):
						w.member(r.value(k)).string("in_progress")
					case x.Is(k, "output"):
						r.begun(w, k, v)
					case r.named(k, "usage error incomplete_details completed_at"):
						w.member(r.value(k)).null()
					case !x.Is(k, "tool_usage"):
						r.member(w, k, v)
					}
				}
			})
		})
	}
	for i, item := range x.Elements(x.Get(0, "output")) {
		r.responsesItem(i, item)
	}
	name := "response.completed"
	if x.Is(x.Get(0, "status"), "incomplete") {
		name = "response.incomplete"
	}
	r.typed(name, func(w *writer) { w.field("response").condense(r.value(0)) })
}

// responsesItem adds the events of the output item at item, the one with the number
// i. A message, thoughts and the calls of the client's own tools come piece by
// piece, and all else at once.
func (r *replay) responsesItem(i int, item jsonval.Pos) {
	x := &r.x
	typ := x.Get(item, "type")
	late, input := "", ""
	switch {
	case x.Is(typ, "message"):
		late = "content"
	case x.Is(typ, "reasoning"):
		late = "content summary"
	case x.Is(typ, "function_call"):
		late, input = "arguments", "function_call_arguments"
	case x.Is(typ, "custom_tool_call"):
		late, input = "input", "custom_tool_call_input"
	default:
	}
	r.typed("response.output_item.added", func(w *writer) {
		w.field("output_index").int(int64(i))
		w.field("item").object(func() {
			for k, v := range x.Members(item) {
				switch {
				case x.Is(k, "status"):
					w.member(r.value(k)).string("in_progress")
				case r.named(k, late):
					r.begun(w, k, v)
				case late == "" || !x.Is(k, "encrypted_content"):
					r.member(w, k, v)
				}
			}
		})
	})
	at := itemReplay{replay: r, item: item, output: i}
	if input == "" && late != "" {
		at.parts("summary")
		at.parts("content")
	} else if input != "" {
		text := x.Get(item, late)
		at.deltas("response."+input, r.text(text), jsonval.NoPos)
		at.event("response."+input+".done", func(w *writer) {
			r.chosen(w, item, "name")
			if text != jsonval.NoPos {
				w.field(late).condense(r.value(text))
			}
		})
	}
	r.typed("response.output_item.done", func(w *writer) {
		w.field("output_index").int(int64(i))
		w.field("item").condense(r.value(item))
	})
}

// itemReplay is an output item of Responses on its way to a stream: the one at item
// with the number output, and the part of it with the number part in the member in.
type itemReplay struct {
	*replay
	item         jsonval.Pos
	output, part int
	in           string
}

// event adds the event name, which says what it is about, and then what fill writes.
func (r *itemReplay) event(name string, fill func(w *writer)) {
	r.typed(name, func(w *writer) {
		if id := r.x.Get(r.item, "id"); id != jsonval.NoPos {
			w.field("item_id").condense(r.value(id))
		}
		w.field("output_index").int(int64(r.output))
		if r.in != "" {
			w.field(r.in + "_index").int(int64(r.part))
		}
		fill(w)
	})
}

// deltas adds text, what stands between the quotes of a string, in events of the
// name. The first one has the log probabilities at likely.
func (r *itemReplay) deltas(name string, text []byte, likely jsonval.Pos) {
	first := true
	for p := range pieces(text, replayPiece) {
		r.event(name+".delta", func(w *writer) {
			quote(w.field("delta"), p)
			switch {
			case r.x.Kind(likely) != jsonval.KindArrayStart:
			case first:
				w.field("logprobs").condense(r.value(likely))
			default:
				w.field("logprobs").array(nothingIn)
			}
		})
		first = false
	}
}

// parts adds the events of the parts in the member in of the item.
func (r *itemReplay) parts(in string) {
	x := &r.x
	r.in = in
	part := "response.content_part"
	if in == "summary" {
		part = "response.reasoning_summary_part"
	}
	for i, p := range x.Elements(x.Get(r.item, in)) {
		r.part = i
		typ := x.Get(p, "type")
		text, late := "", "text annotations logprobs"
		switch {
		case x.Is(typ, "output_text"):
			text = "response.output_text"
		case x.Is(typ, "refusal"):
			text, late = "response.refusal", "refusal"
		case x.Is(typ, "summary_text"):
			text = "response.reasoning_summary_text"
		case x.Is(typ, "reasoning_text"):
			text = "response.reasoning_text"
		default:
			late = ""
		}
		r.event(part+".added", func(w *writer) {
			w.field("part").object(func() { r.begins(w, p, late) })
		})
		if text != "" {
			r.said(p, text, late)
		}
		r.event(part+".done", func(w *writer) { w.field("part").condense(r.value(p)) })
	}
	r.in = ""
}

// said adds the events of the text of the part at p, whose names begin with name.
func (r *itemReplay) said(p jsonval.Pos, name, late string) {
	x := &r.x
	field, likely := "text", x.Get(p, "logprobs")
	if late == "refusal" {
		field = late
	}
	text := x.Get(p, field)
	r.deltas(name, r.text(text), likely)
	for i, a := range x.Elements(x.Get(p, "annotations")) {
		r.event(name+".annotation.added", func(w *writer) {
			w.field("annotation_index").int(int64(i))
			w.field("annotation").condense(r.value(a))
		})
	}
	r.event(name+".done", func(w *writer) {
		if text != jsonval.NoPos {
			w.field(field).condense(r.value(text))
		}
		r.chosen(w, p, "logprobs")
	})
}

// messages replays a document of Messages
// (https://platform.claude.com/docs/en/build-with-claude/streaming).
func (r *replay) messages() {
	x := &r.x
	// What the message knows of itself only at its end.
	const late, beside = "stop_reason stop_sequence stop_details container", "usage context_management"
	r.expect(x.Get(0, "usage"), jsonval.KindObjectStart)
	r.typed("message_start", func(w *writer) {
		w.field("message").object(func() {
			for k, v := range x.Members(0) {
				switch {
				case r.named(k, late):
					w.member(r.value(k)).null()
				case x.Is(k, "content"):
					r.begun(w, k, v)
				case x.Is(k, "usage") && x.Kind(v) == jsonval.KindObjectStart:
					w.member(r.value(k)).object(func() {
						r.members(w, v, "output_tokens output_tokens_details server_tool_use iterations")
						w.field("output_tokens").int(0)
					})
				case r.f.API == APIInvoke && r.named(k, guardrailMembers):
					// The events have them beside the message.
				case !x.Is(k, "context_management"):
					r.member(w, k, v)
				}
			}
		})
	})
	for i, b := range r.objects(x.Get(0, "content")) {
		r.messagesBlock(i, b)
	}
	r.typed("message_delta", func(w *writer) {
		w.field("delta").object(func() { r.chosen(w, 0, late) })
		r.chosen(w, 0, beside)
	})
	r.typed("message_stop", func(w *writer) {
		if r.f.API == APIInvoke {
			r.chosen(w, 0, guardrailTrace)
		}
	})
}

// messagesBlock adds the events of the block at b, the one with the number i. Text,
// thoughts and the input of a tool come in deltas, and all other blocks at once.
func (r *replay) messagesBlock(i int, b jsonval.Pos) {
	x := &r.x
	const text, thinking, input = "text citations", "thinking signature", "input"
	late := ""
	switch typ := x.Get(b, "type"); {
	case x.Is(typ, "text"):
		late = text
	case x.Is(typ, "thinking"):
		late = thinking
	case r.named(typ, "tool_use server_tool_use mcp_tool_use"):
		late = input
	default:
	}
	r.typed("content_block_start", func(w *writer) {
		w.field("index").int(int64(i))
		w.field("content_block").object(func() { r.begins(w, b, late) })
	})
	delta := func(typ, field string, value func(w *writer)) {
		r.typed("content_block_delta", func(w *writer) {
			w.field("index").int(int64(i))
			w.field("delta").object(func() {
				w.field("type").string(typ)
				value(w.field(field))
			})
		})
	}
	switch late {
	case text:
		for p := range pieces(r.words(x.Get(b, "text")), replayPiece) {
			delta("text_delta", "text", func(w *writer) { quote(w, p) })
		}
		for _, c := range r.objects(x.Get(b, "citations")) {
			delta("citations_delta", "citation", func(w *writer) { w.condense(r.value(c)) })
		}
	case thinking:
		for p := range pieces(r.words(x.Get(b, "thinking")), replayPiece) {
			delta("thinking_delta", "thinking", func(w *writer) { quote(w, p) })
		}
		if s := r.words(x.Get(b, "signature")); len(s) > 0 {
			delta("signature_delta", "signature", func(w *writer) { quote(w, s) })
		}
	case input:
		v := x.Get(b, input)
		r.expect(v, jsonval.KindObjectStart)
		for p := range pieces(r.input(v), replayPiece) {
			delta("input_json_delta", "partial_json", func(w *writer) { quote(w, p) })
		}
	default:
	}
	r.typed("content_block_stop", func(w *writer) { w.field("index").int(int64(i)) })
}

// input returns the input of a tool at p as it reads between the quotes of a string,
// and nothing for one that says nothing.
func (r *replay) input(p jsonval.Pos) []byte {
	if empty(&r.x, p) {
		return nil
	}
	return r.inString(p)
}

// gemini replays a document of generateContent
// (https://ai.google.dev/api/generate-content#method:-models.streamgeneratecontent).
// Each part has a chunk of its own, and the last one of a candidate has all else that
// the document says of that.
func (r *replay) gemini() {
	x := &r.x
	const every = "modelVersion responseId createTime"
	list := x.Get(0, "candidates")
	var end jsonval.Pos
	for _, c := range x.Elements(list) {
		end = c
	}
	for i, c := range x.Elements(list) {
		content := x.Get(c, "content")
		parts := x.Get(content, "parts")
		r.expect(content, jsonval.KindObjectStart)
		chunk := func(part, more func(w *writer), last bool) {
			r.event("", func(w *writer) {
				w.field("candidates").array(func() {
					w.object(func() {
						if content != jsonval.NoPos {
							w.field("content").object(func() {
								if parts != jsonval.NoPos {
									w.field("parts").array(func() { w.object(func() { part(w) }) })
								}
								r.members(w, content, "parts")
							})
						}
						if _, ok := x.Int(x.Get(c, "index")); ok || i == 0 {
							r.chosen(w, c, "index")
						} else {
							// A document need not number its candidates.
							w.field("index").int(int64(i))
						}
						more(w)
					})
				})
				if r.chosen(w, 0, every); last {
					r.members(w, 0, "candidates "+every)
				}
			})
		}
		for _, p := range r.objects(parts) {
			text := r.text(x.Get(p, "text"))
			for len(text) > replayPiece {
				piece := text[:cutRaw(text, replayPiece)]
				text = text[len(piece):]
				chunk(func(w *writer) {
					quote(w.field("text"), piece)
					r.chosen(w, p, "thought")
				}, nothing, false)
			}
			chunk(func(w *writer) {
				if v := x.Get(p, "text"); x.Kind(v) == jsonval.KindString {
					quote(w.field("text"), text)
				} else if v != jsonval.NoPos {
					w.field("text").condense(r.value(v))
				}
				r.members(w, p, "text")
			}, nothing, false)
		}
		chunk(func(w *writer) { w.field("text").string("") }, func(w *writer) { r.members(w, c, "content index") }, c == end)
	}
}

// converse replays a document of Converse
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html).
func (r *replay) converse() {
	x := &r.x
	const stop = "stopReason additionalModelResponseFields"
	message := x.Get(0, "output", "message")
	r.only(x.Get(0, "output"), "message")
	r.event("messageStart", func(w *writer) { r.members(w, message, "content") })
	for i, b := range r.objects(x.Get(message, "content")) {
		r.converseBlock(i, b)
	}
	r.event("messageStop", func(w *writer) { r.chosen(w, 0, stop) })
	r.event("metadata", func(w *writer) { r.members(w, 0, "output "+stop) })
}

// converseBlock adds the events of the block at b, the one with the number i. There
// are events for few of the blocks that a document may have
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ContentBlockDelta.html).
func (r *replay) converseBlock(i int, b jsonval.Pos) {
	x := &r.x
	delta := func(write func(w *writer)) {
		r.event("contentBlockDelta", func(w *writer) {
			w.field("contentBlockIndex").int(int64(i))
			w.field("delta").object(func() { write(w) })
		})
	}
	// An empty text has a delta too, for no other event says that the block has one.
	said := func(text jsonval.Pos, write func(w *writer, p []byte)) {
		words := r.words(text)
		if len(words) == 0 && x.Kind(text) == jsonval.KindString {
			delta(func(w *writer) { write(w, nil) })
		}
		for p := range pieces(words, replayPiece) {
			delta(func(w *writer) { write(w, p) })
		}
	}
	plain := func(w *writer, p []byte) { quote(w.field("text"), p) }
	reasoning := func(w *writer, field string, p []byte) {
		w.field("reasoningContent").object(func() { quote(w.field(field), p) })
	}
	for k, v := range x.Members(b) {
		switch {
		case x.Is(k, "text"):
			said(v, plain)
		case x.Is(k, "citationsContent"):
			r.only(v, "content citations")
			for _, c := range r.objects(x.Get(v, "content")) {
				r.only(c, "text")
				said(x.Get(c, "text"), plain)
			}
			for _, c := range r.objects(x.Get(v, "citations")) {
				delta(func(w *writer) { w.field("citation").condense(r.value(c)) })
			}
		case x.Is(k, "reasoningContent"):
			text := x.Get(v, "reasoningText")
			r.only(v, "reasoningText redactedContent")
			r.only(text, "text signature")
			said(x.Get(text, "text"), func(w *writer, p []byte) { reasoning(w, "text", p) })
			if s := r.words(x.Get(text, "signature")); len(s) > 0 {
				delta(func(w *writer) { reasoning(w, "signature", s) })
			}
			if s := r.words(x.Get(v, "redactedContent")); len(s) > 0 {
				delta(func(w *writer) { reasoning(w, "redactedContent", s) })
			}
		case x.Is(k, "toolUse") && x.Kind(v) == jsonval.KindObjectStart:
			r.event("contentBlockStart", func(w *writer) {
				w.field("contentBlockIndex").int(int64(i))
				w.field("start").object(func() {
					w.field("toolUse").object(func() { r.members(w, v, "input") })
				})
			})
			for p := range pieces(r.input(x.Get(v, "input")), replayPiece) {
				delta(func(w *writer) {
					w.field("toolUse").object(func() { quote(w.field("input"), p) })
				})
			}
		case !empty(x, v):
			r.lost("a block that the Node knows no events of")
		default:
		}
	}
	r.event("contentBlockStop", func(w *writer) { w.field("contentBlockIndex").int(int64(i)) })
}

// ollama replays a document of the native API of Ollama
// (https://docs.ollama.com/api/chat).
func (r *replay) ollama() {
	x := &r.x
	message, likely := x.Get(0, "message"), x.Get(0, "logprobs")
	line := func(text []byte, more func(w *writer)) {
		r.event("", func(w *writer) {
			// The last line says all else.
			r.chosen(w, 0, "model created_at remote_model remote_host")
			w.field("message").object(func() {
				r.chosen(w, message, "role")
				quote(w.field("content"), text)
				more(w)
			})
			if w.field("done").bool(false); len(text) > 0 && likely != jsonval.NoPos {
				w.field("logprobs").condense(r.value(likely))
			}
		})
		if len(text) > 0 {
			likely = jsonval.NoPos
		}
	}
	for p := range pieces(r.words(x.Get(message, "thinking")), replayPiece) {
		line(nil, func(w *writer) { quote(w.field("thinking"), p) })
	}
	for p := range pieces(r.words(x.Get(message, "content")), replayPiece) {
		line(p, nothing)
	}
	for k, v := range x.Members(message) {
		if !r.named(k, "role content thinking") && x.Kind(v) != jsonval.KindNull {
			line(nil, func(w *writer) { r.member(w, k, v) })
		}
	}
	r.event("", func(w *writer) {
		for k, v := range x.Members(0) {
			switch {
			case x.Is(k, "message"):
				w.member(r.value(k)).object(func() {
					r.chosen(w, message, "role")
					w.field("content").string("")
				})
			case x.Is(k, "logprobs") && likely == jsonval.NoPos:
			default:
				r.member(w, k, v)
			}
		}
	})
}
