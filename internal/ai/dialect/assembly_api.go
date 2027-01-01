// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"fmt"
	"iter"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// arrival is a frame of a stream on its way into the document of an Assembly. The
// index of that is of the frame, and raw is the text of it as the provider has
// written it: where it has cut a character in two between two events, the pieces
// make the character again one behind the other.
type arrival struct {
	*Assembly
	raw []byte
}

// add adds the frame with the payload raw and the event name to the document.
func (a *Assembly) add(raw []byte, name string) {
	p := arrival{Assembly: a, raw: raw}
	if p.has(p.x.Get(0, "error")) || p.x.Is(p.x.Get(0, "type"), errorEvent) {
		a.unknown("the stream reports an error")
		return
	}
	switch a.format.API {
	case APIChat:
		p.chat()
	case APIResponses:
		p.responses()
	case APIMessages:
		p.messages()
	case APIGemini:
		p.gemini()
	case APIConverse:
		p.converse(name)
	case APIOllama:
		p.ollama()
	case APIInvoke:
		p.invoke(name)
	default:
		a.unknown("its API is none that the Node knows")
	}
}

// end brings the document into the form that the API gives one, once the stream is
// over.
func (a *Assembly) end() {
	switch a.format.API {
	case APIChat:
		if list := a.doc.member([]byte("choices")); list != nil {
			for _, c := range list.nodes {
				if m := a.object(c, []byte("message"), nodeObject); m.member([]byte("content")) == nil {
					a.put(m, []byte("content"), []byte("null"))
				}
			}
		}
	case APIGemini:
		if list := a.doc.member([]byte("candidates")); list != nil {
			for _, c := range list.nodes {
				if parts := c.find("content", "parts"); parts != nil && parts.last() != nil && parts.last().open {
					a.unknown("a call stops before its end")
				}
			}
		}
	case APIConverse:
		if m := a.doc.find("output", "message", "content"); m != nil {
			for _, block := range m.nodes {
				a.cited(block)
			}
		}
	default:
	}
	a.settle(a.doc)
}

// settle makes a value of every input in n that has come in pieces: the JSON text
// that they are, or an object without members where there was none.
func (a *Assembly) settle(n *node) {
	for _, m := range n.nodes {
		if a.settle(m); a.err != nil {
			return
		}
	}
	if n.kind != nodeInput {
		return
	}
	text, err := a.joined(n.text)
	if err != nil {
		a.fail(err)
		return
	}
	a.extend(a.turn(n, nodeValue), text)
}

// joined returns the JSON text that the pieces of an input make, of which inside is
// what stood between their quotes. Each piece was a string, but nobody has read what
// they are together: the last one may end in the middle of a character, and the text
// anywhere. So the pieces have to make one string first, and that one JSON value.
func (a *Assembly) joined(inside []byte) ([]byte, error) {
	o := jsonval.ScanOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true}
	quoted, err := a.b.room(len(inside) + len(`""`))
	if err != nil {
		return nil, err
	}
	quoted = append(append(append(quoted, '"'), inside...), '"')
	if err = jsonval.Validate(quoted, o); err != nil {
		return nil, fmt.Errorf("%w: the input of a tool: %w", ErrMalformed, err)
	}
	text, err := a.b.room(jsonval.UnescapedLen(inside))
	if err != nil {
		return nil, err
	}
	if text = jsonval.AppendUnescaped(text, inside); len(bytes.TrimSpace(text)) == 0 {
		return []byte("{}"), nil
	}
	if err = jsonval.Validate(text, o); err != nil {
		return nil, fmt.Errorf("%w: the input of a tool: %w", ErrMalformed, err)
	}
	return text, nil
}

// text returns what stands between the quotes of the name or the string at v, and
// nothing for any other value.
func (p *arrival) text(v jsonval.Pos) []byte {
	if k := p.x.Kind(v); k != jsonval.KindString && k != jsonval.KindName {
		return nil
	}
	return inside(p.value(v))
}

// value returns the JSON text of the value or the name at v, and nothing where there
// is none.
func (p *arrival) value(v jsonval.Pos) []byte {
	t := p.x.Token(v)
	return p.raw[t.Offset:t.End]
}

// need is value for one that the event has to have.
func (p *arrival) need(v jsonval.Pos) []byte {
	raw := p.value(v)
	if len(raw) == 0 {
		p.unknown("an event lacks what it is about")
	}
	return raw
}

// expect refuses an event that says something at v in another kind than kind, the only
// one that the API has there.
func (p *arrival) expect(v jsonval.Pos, kind jsonval.Kind) {
	if p.x.Kind(v) != kind && !empty(&p.x, v) {
		p.unknown("a value of a kind that the Node does not know")
	}
}

// members returns the members of the object at v with their values. What is no object
// makes no document unless it says nothing.
func (p *arrival) members(v jsonval.Pos) iter.Seq2[jsonval.Pos, jsonval.Pos] {
	p.expect(v, jsonval.KindObjectStart)
	return p.x.Members(v)
}

// objects returns the elements of the list at v with their numbers, all of which are
// objects or say nothing.
func (p *arrival) objects(v jsonval.Pos) iter.Seq2[int, jsonval.Pos] {
	p.expect(v, jsonval.KindArrayStart)
	for _, e := range p.x.Elements(v) {
		p.expect(e, jsonval.KindObjectStart)
	}
	return p.x.Elements(v)
}

// has reports whether there is a value at v, and not null.
func (p *arrival) has(v jsonval.Pos) bool {
	return v != jsonval.NoPos && p.x.Kind(v) != jsonval.KindNull
}

// number returns the number at v, and without where there is none.
func (p *arrival) number(v jsonval.Pos, without int) int {
	n, ok := p.x.Int(v)
	if !ok {
		return without
	}
	if n < 0 || n >= maxIndex {
		p.unknown("a number is out of its range")
		return without
	}
	return int(n)
}

// member returns the member of the object o that has the name at k, as a node of
// the kind.
func (p *arrival) member(o *node, k jsonval.Pos, kind nodeKind) *node {
	return p.object(o, p.text(k), kind)
}

// set gives the object o the member at k with its value at v.
func (p *arrival) set(o *node, k, v jsonval.Pos) { p.put(o, p.text(k), p.value(v)) }

// last is set for a member that several events have, of which the last one counts that
// says something.
func (p *arrival) last(o *node, k, v jsonval.Pos) {
	if !empty(&p.x, v) || o.member(p.text(k)) == nil {
		p.set(o, k, v)
	}
}

// says adds the string at v to the text name of the object o, or any other value that
// says nothing where the object has no such member.
func (p *arrival) says(o *node, name []byte, v jsonval.Pos) {
	p.expect(v, jsonval.KindString)
	if p.x.Kind(v) == jsonval.KindString {
		p.more(p.object(o, name, nodeText), p.text(v))
	} else if o.member(name) == nil && v != jsonval.NoPos {
		p.put(o, name, p.value(v))
	}
}

// items adds the elements of the array at v to those of the array n.
func (p *arrival) items(n *node, v jsonval.Pos) {
	for _, e := range p.x.Elements(v) {
		if p.item(n, p.value(e)); p.err != nil {
			return
		}
	}
}

// lists adds the members of the object at v to those of o: the elements of a list
// go on, and of anything else the last one counts.
func (p *arrival) lists(o *node, v jsonval.Pos) {
	for k, v := range p.members(v) {
		if p.x.Kind(v) == jsonval.KindArrayStart {
			p.items(p.member(o, k, nodeItems), v)
		} else {
			p.last(o, k, v)
		}
	}
}

// chat adds a chunk of Chat Completions
// (https://developers.openai.com/api/docs/api-reference/chat-streaming).
func (p *arrival) chat() {
	for k, v := range p.x.Members(0) {
		switch {
		case p.x.Is(k, "choices"):
			list := p.member(p.doc, k, nodeList)
			for i, c := range p.objects(v) {
				p.choice(p.element(list, p.number(p.x.Get(c, "index"), i), nodeObject), c)
			}
		case p.x.Is(k, "object"):
			p.put(p.doc, p.text(k), []byte(`"chat.completion"`))
		case p.x.Is(k, "obfuscation"), p.x.Is(k, "p"):
			// They hide how long the text of the chunk is.
		default:
			p.last(p.doc, k, v)
		}
	}
}

// choice adds what the chunk says of the choice n, which is at c.
func (p *arrival) choice(n *node, c jsonval.Pos) {
	for k, v := range p.x.Members(c) {
		switch {
		case p.x.Is(k, "delta"):
			p.delta(p.object(n, []byte("message"), nodeObject), v)
		case p.x.Is(k, "message"):
			// Some servers repeat here what the deltas have said so far.
		case p.x.Is(k, "logprobs") && p.x.Kind(v) == jsonval.KindObjectStart:
			p.lists(p.member(n, k, nodeObject), v)
		default:
			p.last(n, k, v)
		}
	}
}

// delta adds the members of the object at v to those of o as the libraries of
// OpenAI do: a text goes on, and so does a list
// (https://github.com/openai/openai-python/blob/main/src/openai/lib/streaming/_deltas.py).
func (p *arrival) delta(o *node, v jsonval.Pos) {
	for k, v := range p.members(v) {
		if p.err != nil {
			return
		}
		name := p.text(k)
		if empty(&p.x, v) && o.member(name) != nil {
			continue
		}
		switch p.x.Kind(v) {
		case jsonval.KindString:
			switch had := o.member(name); {
			case had != nil && had.kind == nodeList:
				p.words(had, p.text(v))
			case has("role id type name", name):
				// Many chunks may repeat what a message, a part or a call is.
				p.last(o, k, v)
			default:
				p.says(o, name, v)
			}
		case jsonval.KindArrayStart:
			switch {
			case has("tool_calls", name):
				p.calls(p.object(o, name, nodeList), v)
			case has("content thinking", name):
				p.parts(o, name, v)
			default:
				p.items(p.object(o, name, nodeItems), v)
			}
		case jsonval.KindObjectStart:
			if has("function custom function_call audio", name) {
				p.delta(p.object(o, name, nodeObject), v)
			} else {
				p.set(o, k, v)
			}
		default:
			if !has("index", name) {
				p.last(o, k, v)
			}
		}
	}
}

// calls adds the pieces of tool calls in the array at v to the calls in list.
func (p *arrival) calls(list *node, v jsonval.Pos) {
	for i, c := range p.objects(v) {
		at := p.number(p.x.Get(c, "index"), i)
		n := p.element(list, at, nodeObject)
		had, id := n.member([]byte("id")), p.x.Get(c, "id")
		if had != nil && worded(&p.x, id) && !bytes.Equal(had.text, p.value(id)) {
			// Some servers give every call the same number.
			n = p.insert(list, slices.Index(list.nodes, n)+1, at, nodeObject)
		}
		if p.delta(n, c); p.err != nil {
			return
		}
	}
}

// parts adds the parts in the array at v to the text name of o. Mistral gives a
// list in its place where there is more to it than words, and writes the words
// between two parts as a string all the same
// (https://docs.mistral.ai/capabilities/reasoning).
func (p *arrival) parts(o *node, name []byte, v jsonval.Pos) {
	var said []byte
	if had := o.member(name); had != nil && had.kind == nodeText {
		said = had.text
	}
	list := p.object(o, name, nodeList)
	p.words(list, said)
	for _, e := range p.x.Elements(v) {
		if p.err != nil {
			return
		}
		typ := p.x.Get(e, "type")
		if !p.x.Is(typ, "text") && !p.x.Is(typ, "thinking") {
			p.extend(p.push(list, nodeValue), p.value(e))
			continue
		}
		n := list.last()
		if n == nil || n.member([]byte("closed")) != nil || !n.holds("type", p.value(typ)) {
			n = p.push(list, nodeObject)
		}
		p.delta(n, e)
	}
}

// words adds text to the last part of the list, or a part of its own where that has
// no text to go on with.
func (p *arrival) words(list *node, text []byte) {
	if len(text) == 0 {
		return
	}
	n := list.last()
	if n == nil || !n.holds("type", []byte(`"text"`)) {
		n = p.push(list, nodeObject)
		p.put(n, []byte("type"), []byte(`"text"`))
	}
	p.more(p.object(n, []byte("text"), nodeText), text)
}

// responses adds an event of Responses. The one that ends the stream has the whole
// answer
// (https://developers.openai.com/api/docs/api-reference/responses-streaming).
func (p *arrival) responses() {
	switch typ := p.x.Get(0, "type"); {
	case p.x.Is(typ, "response.output_item.done"):
		p.given = true
	case p.x.Is(typ, "response.failed"):
		p.unknown("the answer has failed")
	case p.x.Is(typ, "response.completed"), p.x.Is(typ, "response.incomplete"):
		r := p.x.Get(0, "response")
		if p.given && p.x.First(p.x.Get(r, "output")) == jsonval.NoPos {
			p.unknown("its last event does not have the answer")
			return
		}
		for k, v := range p.x.Members(r) {
			p.set(p.doc, k, v)
		}
		p.ended = true
	default:
		// What it says is in the last one too.
	}
}

// messages adds an event of Messages
// (https://platform.claude.com/docs/en/build-with-claude/streaming).
func (p *arrival) messages() {
	x := &p.x
	switch typ := x.Get(0, "type"); {
	case x.Is(typ, "message_start"):
		for k, v := range x.Members(x.Get(0, "message")) {
			switch {
			case x.Is(k, "content"):
				if p.member(p.doc, k, nodeList); !empty(x, v) {
					p.unknown("a message begins with content")
				}
			case x.Is(k, "usage"):
				p.lists(p.member(p.doc, k, nodeObject), v)
			default:
				p.set(p.doc, k, v)
			}
		}
	case x.Is(typ, "content_block_start"):
		block := p.block("index")
		for k, v := range p.members(x.Get(0, "content_block")) {
			switch {
			case x.Is(k, "text"), x.Is(k, "thinking"):
				p.says(block, p.text(k), v)
			case x.Is(k, "citations") && x.Kind(v) == jsonval.KindArrayStart:
				p.items(p.member(block, k, nodeItems), v)
			default:
				p.set(block, k, v)
			}
		}
	case x.Is(typ, "content_block_delta"):
		p.blockDelta(p.block("index"), x.Get(0, "delta"))
	case x.Is(typ, "message_delta"):
		for k, v := range x.Members(0) {
			switch {
			case x.Is(k, "type"), x.Is(k, invokeMetrics):
			case x.Is(k, "delta"):
				for k, v := range p.members(v) {
					p.last(p.doc, k, v)
				}
			case x.Is(k, "usage"):
				for k, v := range p.members(v) {
					p.last(p.object(p.doc, []byte("usage"), nodeObject), k, v)
				}
			default:
				p.last(p.doc, k, v)
			}
		}
	case x.Is(typ, "message_stop"):
		p.ended = true
	case x.Is(typ, "content_block_stop"), x.Is(typ, "ping"):
	default:
		p.unknown("an event that the Node does not know")
	}
}

// blockDelta adds the delta at d to a block of Messages.
func (p *arrival) blockDelta(block *node, d jsonval.Pos) {
	x := &p.x
	switch typ := x.Get(d, "type"); {
	case x.Is(typ, "text_delta"):
		p.says(block, []byte("text"), x.Get(d, "text"))
	case x.Is(typ, "thinking_delta"):
		p.says(block, []byte("thinking"), x.Get(d, "thinking"))
	case x.Is(typ, "signature_delta"):
		p.put(block, []byte("signature"), p.need(x.Get(d, "signature")))
	case x.Is(typ, "citations_delta"):
		p.item(p.object(block, []byte("citations"), nodeItems), p.need(x.Get(d, "citation")))
	case x.Is(typ, "input_json_delta") && x.Kind(x.Get(d, "partial_json")) == jsonval.KindString:
		p.more(p.object(block, []byte("input"), nodeInput), p.text(x.Get(d, "partial_json")))
	default:
		p.unknown("a delta that the Node does not know")
	}
}

// block returns the block of the message whose number the member name of the frame
// says.
func (p *arrival) block(name string) *node {
	message := p.doc
	if p.format.API == APIConverse {
		message = p.object(p.object(p.doc, []byte("output"), nodeObject), []byte("message"), nodeObject)
	}
	return p.element(p.object(message, []byte("content"), nodeList), p.number(p.x.Get(0, name), 0), nodeObject)
}

// gemini adds a chunk of generateContent
// (https://ai.google.dev/api/generate-content#method:-models.streamgeneratecontent).
func (p *arrival) gemini() {
	for k, v := range p.x.Members(0) {
		if !p.x.Is(k, "candidates") {
			p.last(p.doc, k, v)
			continue
		}
		list := p.member(p.doc, k, nodeList)
		for i, c := range p.objects(v) {
			p.candidate(p.element(list, p.number(p.x.Get(c, "index"), i), nodeObject), c)
		}
	}
}

// candidate adds what the chunk says of the candidate n, which is at c.
func (p *arrival) candidate(n *node, c jsonval.Pos) {
	for k, v := range p.x.Members(c) {
		if p.err != nil {
			return
		}
		object := p.x.Kind(v) == jsonval.KindObjectStart
		if p.x.Is(k, "content") {
			p.expect(v, jsonval.KindObjectStart)
		}
		switch {
		case p.x.Is(k, "content") && object:
			content := p.member(n, k, nodeObject)
			for k, v := range p.x.Members(v) {
				if p.x.Is(k, "parts") {
					p.geminiParts(p.member(content, k, nodeList), v)
				} else {
					p.last(content, k, v)
				}
			}
		case p.x.Is(k, "citationMetadata") && object:
			sources := p.member(n, k, nodeObject)
			for k, v := range p.x.Members(v) {
				if p.x.Kind(v) == jsonval.KindArrayStart {
					p.distinct(p.member(sources, k, nodeList), v)
				} else {
					p.last(sources, k, v)
				}
			}
		case p.x.Is(k, "logprobsResult") && object:
			p.lists(p.member(n, k, nodeObject), v)
		default:
			p.last(n, k, v)
		}
	}
}

// geminiParts adds the parts in the array at v to list. A text goes on in the next
// part that has nothing but text, thoughts and the answer apart from each other, and a
// call in the next part where it says so. Any other part with a signature stays as it
// is, for the client gives it back in the next turn
// (https://ai.google.dev/gemini-api/docs/thought-signatures).
func (p *arrival) geminiParts(list *node, v jsonval.Pos) {
	p.expect(v, jsonval.KindArrayStart)
	for _, e := range p.x.Elements(v) {
		if p.err != nil {
			return
		}
		plain, thought := p.x.Kind(p.x.Get(e, "text")) == jsonval.KindString, p.x.Kind(p.x.Get(e, "thought")) == jsonval.KindTrue
		for k, v := range p.x.Members(e) {
			plain = plain && (p.x.Is(k, "text") || p.x.Is(k, "thought") && (thought || empty(&p.x, v) || p.x.Kind(v) == jsonval.KindFalse))
		}
		text, n := p.text(p.x.Get(e, "text")), list.last()
		switch {
		case plain && len(text) == 0 && n != nil:
			// It says nothing.
		case p.callPart(list, e):
		case !plain:
			p.extend(p.push(list, nodeValue), p.value(e))
		default:
			if n == nil || n.member([]byte("text")) == nil || n.holds("thought", []byte("true")) != thought {
				n = p.push(list, nodeObject)
			}
			if p.more(p.object(n, []byte("text"), nodeText), text); thought {
				p.put(n, []byte("thought"), []byte("true"))
			}
		}
	}
}

// distinct adds the elements of the array at v to list that it does not have, for a
// chunk may say again what one before it has said.
func (p *arrival) distinct(list *node, v jsonval.Pos) {
	for _, e := range p.x.Elements(v) {
		if p.err != nil {
			return
		}
		n := p.push(list, nodeValue)
		p.extend(n, p.value(e))
		if slices.ContainsFunc(list.nodes, func(o *node) bool { return o != n && bytes.Equal(o.text, n.text) }) {
			p.pop(list)
		}
	}
}

// converse adds the event name of ConverseStream
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ConverseStream.html).
func (p *arrival) converse(name string) {
	switch name {
	case "messageStart":
		message := p.object(p.object(p.doc, []byte("output"), nodeObject), []byte("message"), nodeObject)
		for k, v := range p.x.Members(0) {
			switch {
			case p.x.Is(k, "p"):
			case p.x.Is(k, "content"):
				p.unknown("a message begins with content")
			default:
				p.set(message, k, v)
			}
		}
		p.object(message, []byte("content"), nodeList)
	case "contentBlockStart":
		for k, v := range p.members(p.x.Get(0, "start")) {
			if !p.x.Is(k, "toolUse") {
				p.unknown("a block that the Node does not know")
				return
			}
			call := p.member(p.block("contentBlockIndex"), k, nodeObject)
			for k, v := range p.members(v) {
				p.set(call, k, v)
			}
			p.object(call, []byte("input"), nodeInput)
		}
	case "contentBlockDelta":
		block := p.block("contentBlockIndex")
		for k, v := range p.members(p.x.Get(0, "delta")) {
			p.converseDelta(block, k, v)
		}
	case "contentBlockStop":
	case "messageStop", "metadata":
		for k, v := range p.x.Members(0) {
			if !p.x.Is(k, "p") {
				p.set(p.doc, k, v)
			}
		}
		p.ended = true
	default:
		p.unknown("an event that the Node does not know")
	}
}

// converseDelta adds the member at k of a delta, with its value at v, to a block of
// Converse.
func (p *arrival) converseDelta(block *node, k, v jsonval.Pos) {
	switch {
	case p.x.Is(k, "text"):
		p.says(block, p.text(k), v)
	case p.x.Is(k, "citation"):
		// The block has a form of its own with them, which cited gives it.
		p.item(p.object(block, []byte("citations"), nodeItems), p.value(v))
	case p.x.Is(k, "toolUse") && p.x.Kind(p.x.Get(v, "input")) == jsonval.KindString:
		p.more(p.object(p.member(block, k, nodeObject), []byte("input"), nodeInput), p.text(p.x.Get(v, "input")))
	case p.x.Is(k, "reasoningContent"):
		reasoning := p.member(block, k, nodeObject)
		for k, v := range p.members(v) {
			switch {
			case p.x.Is(k, "text"):
				p.says(p.object(reasoning, []byte("reasoningText"), nodeObject), p.text(k), v)
			case p.x.Is(k, "signature"):
				// A document has the text also where the model keeps that to itself.
				said := p.object(reasoning, []byte("reasoningText"), nodeObject)
				p.object(said, []byte("text"), nodeText)
				p.set(said, k, v)
			default:
				p.set(reasoning, k, v)
			}
		}
	default:
		p.unknown("a delta that the Node does not know")
	}
}

// cited gives a block of Converse whose text has citations the form that it has in
// a document
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_CitationsContentBlock.html).
func (a *Assembly) cited(block *node) {
	citations := block.member([]byte("citations"))
	if citations == nil {
		return
	}
	var said []byte
	if text := block.member([]byte("text")); text != nil {
		said = text.text
	}
	a.size -= block.size()
	*block = node{kind: nodeObject, at: block.at}
	content := a.object(block, []byte("citationsContent"), nodeObject)
	if part := a.push(a.object(content, []byte("content"), nodeList), nodeObject); a.err == nil {
		a.more(a.object(part, []byte("text"), nodeText), said)
	}
	a.more(a.object(content, []byte("citations"), nodeItems), citations.text)
}

// ollama adds a line of the native API of Ollama
// (https://docs.ollama.com/api/chat).
func (p *arrival) ollama() {
	for k, v := range p.x.Members(0) {
		if p.x.Is(k, "message") {
			p.expect(v, jsonval.KindObjectStart)
		}
		switch {
		case p.x.Is(k, "message") && p.x.Kind(v) == jsonval.KindObjectStart:
			message := p.member(p.doc, k, nodeObject)
			for k, v := range p.x.Members(v) {
				switch {
				case p.x.Is(k, "content"), p.x.Is(k, "thinking"):
					p.says(message, p.text(k), v)
				case p.x.Kind(v) == jsonval.KindArrayStart:
					p.items(p.member(message, k, nodeItems), v)
				default:
					p.last(message, k, v)
				}
			}
		case p.x.Is(k, "logprobs") && p.x.Kind(v) == jsonval.KindArrayStart:
			p.items(p.member(p.doc, k, nodeItems), v)
		default:
			p.last(p.doc, k, v)
		}
	}
	p.ended = p.ended || p.x.Kind(p.x.Get(0, "done")) == jsonval.KindTrue
}
