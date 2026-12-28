// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"bytes"
	"cmp"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// box collects the parts that one attribute shows, as many as its limit has room
// for (docs/architecture/10-observability.md "Content capture").
//
// Where they do not fit, every value of a part may be as long as any other, and
// what is longer loses its end: so a long document does not push out the
// question that follows it, nor a long reasoning the answer. Where that would
// leave less than leastValue for each, there is no room for one more.
type box struct {
	purse *purse
	// vendor is what the type of a part starts with that only its API knows.
	vendor string
	limit  int
	// slack is what stays free each time that values are cut.
	slack int
	// whole refuses a part instead of cutting any.
	whole  bool
	pieces []piece
	// fixed is the length of all but the values, and values that of these.
	fixed, values int
	// cut reports that a value was cut or a part had no room.
	cut bool
}

const (
	// leastValue is the length below which values are not cut for one more part.
	leastValue = 1 << 10
	// maxLabel bounds the ID and the name of a tool call.
	maxLabel = 256
	// unknown is a role, a type or a modality that nobody tells.
	unknown = "unknown"
)

// newBox returns the box for one attribute with parts of the API with the
// dialect d.
func newBox(p *purse, d v1alpha1.AIDialect, slack int) box {
	return box{purse: p, vendor: dialectName(d), limit: maxText, slack: slack, fixed: len("[]")}
}

// piece is one part of a message as a span shows it, or the message itself, whose
// kind is 0 and which may have no part to show.
type piece struct {
	// message, block and kind name the part of an answer whose text comes in
	// many events.
	message, block int
	kind           dialect.Kind
	role           dialect.Role
	// server marks a tool that the provider runs.
	server bool
	// form is that of the value, cut is set once it has lost its end, single for
	// one that came as one array or object, which nothing goes on with, and list
	// for the pieces of the arguments of a call, which more pieces go on with.
	form              form
	cut, single, list bool
	// fixed is the length of all but the value.
	fixed int
	// typ is what the API calls the part, and for media their modality.
	typ string
	// id and name are written as between the quotes of a JSON string.
	id, name []byte
	value    []byte
}

// pieceBytes is what a piece takes in a list of them.
const pieceBytes = 128

// shows reports whether a span shows the parts of a kind. The others are no part
// of the chat: definitions of tools, schemas, and fields such as a label or the
// title of a citation.
func shows(k dialect.Kind) bool {
	switch k {
	case dialect.KindText, dialect.KindReasoning, dialect.KindRefusal, dialect.KindToolCall,
		dialect.KindToolResult, dialect.KindMedia, dialect.KindReference:
		return true
	case dialect.KindToolDefinition, dialect.KindSchema, dialect.KindOther, dialect.KindTokens:
		return false
	default:
		return false
	}
}

// message adds the last message before the position end of the parts of c, its
// newest part first, as long as there is room, and returns where it starts.
func (x *box) message(c *dialect.Content, end int) int {
	number := -1
	for ; end > 0; end-- {
		p := &c.Parts[end-1]
		if p.Message < 0 {
			// The definition of a tool may stand between the parts of a message.
			continue
		}
		if number >= 0 && p.Message != number {
			break
		}
		if number < 0 && !x.open(p.Message, p.Role) || !x.add(c, end-1) {
			break
		}
		number = p.Message
	}
	return end
}

// open adds a message, whose parts follow.
func (x *box) open(number int, role dialect.Role) bool {
	return x.put(piece{message: number, role: role}, value{})
}

// add adds the part i of c, and reports false where there is no room for it.
func (x *box) add(c *dialect.Content, i int) bool {
	p := &c.Parts[i]
	if !shows(p.Kind) || answered(c, i) {
		return true
	}
	v := x.value(c, i)
	return blank(p.Kind, v) || x.put(newPiece(c, p), v)
}

// answered reports a part that only ends the result of a tool call: it has the ID
// and the name, which the parts before it show with what the tool answered.
func answered(c *dialect.Content, i int) bool {
	p := &c.Parts[i]
	if p.Kind != dialect.KindToolResult || p.Value != (dialect.Span{}) || p.ID == p.Name {
		return false
	}
	for i--; i >= 0 && c.Parts[i].ID == p.ID && c.Parts[i].Name == p.Name; i-- {
		if c.Parts[i].Kind == dialect.KindToolResult {
			return true
		}
	}
	return false
}

// blank reports a text without a character.
func blank(k dialect.Kind, v value) bool {
	return len(v.text) == 0 && (k == dialect.KindText || k == dialect.KindReasoning || k == dialect.KindRefusal)
}

// newPiece returns the part p of c without its value.
func newPiece(c *dialect.Content, p *dialect.Part) piece {
	out := piece{message: p.Message, block: p.Block, kind: p.Kind, role: p.Role, server: p.ServerTool(), typ: p.Type}
	switch p.Kind {
	case dialect.KindToolCall, dialect.KindToolResult:
		out.id, out.name = label(c, p.ID), label(c, p.Name)
	case dialect.KindMedia:
		out.typ = p.Modality()
	default:
	}
	return out
}

// label returns the start of the string at s as it stands between its quotes.
func label(c *dialect.Content, s dialect.Span) []byte {
	raw := c.Raw(s)
	if len(raw) < 2 {
		return nil
	}
	return dialect.Head(raw[1:len(raw)-1], maxLabel)
}

// follow adds the part i of an event c of a stream: to the piece that it goes on
// with, or as a piece of its own.
func (x *box) follow(c *dialect.Content, i int) {
	p := &c.Parts[i]
	if !shows(p.Kind) {
		return
	}
	v, next, taken := x.value(c, i), newPiece(c, p), false
	if at, opened := x.find(&next, v); at >= 0 {
		taken = x.extend(at, v)
	} else if !blank(p.Kind, v) && (opened || x.open(p.Message, p.Role)) {
		taken = x.put(next, v)
	}
	if v.owned && !taken {
		x.purse.free(v.text)
	}
}

// find returns the last piece that next with the value v goes on with, or -1, and
// whether the message is there.
func (x *box) find(next *piece, v value) (at int, opened bool) {
	other := func(a, b []byte) bool { return len(a) > 0 && len(b) > 0 && !bytes.Equal(a, b) }
	for i := len(x.pieces) - 1; i >= 0; i-- {
		p := &x.pieces[i]
		if p.message != next.message {
			continue
		}
		opened = true
		if p.block != next.block || p.kind != next.kind {
			continue
		}
		switch nothing := len(next.id)+len(next.name) == 0 && v.form == formNone; {
		case other(p.id, next.id), other(p.name, next.name):
			return -1, true
		case p.form == formNone, p.list && v.list, nothing:
			// A part that has nothing may end a call.
			return i, true
		case p.single, p.list, v.owned:
			// Calls that come whole may all have one number, and no ID.
			return -1, true
		default:
			return i, true
		}
	}
	return -1, opened
}

// put adds p with the value v, and reports false where there is no room.
func (x *box) put(p piece, v value) bool {
	p.fixed = x.overhead(&p)
	length, ok := x.fit(p.fixed, 0, len(v.text))
	if !ok || x.whole && v.cut || !x.grow() || !x.purse.take(int64(len(p.typ))+16) {
		x.cut = true
		return false
	}
	p.id, p.name = x.purse.copied(p.id), x.purse.copied(p.name)
	x.pieces = append(x.pieces, p)
	x.fixed += p.fixed
	x.fill(len(x.pieces)-1, v, length)
	return !x.purse.spent
}

// extend adds v, a part of a stream, to the value of the piece at. It reports false
// where there is no room for it, and where p has a copy of it.
func (x *box) extend(at int, v value) bool {
	p := &x.pieces[at]
	if p.cut || len(v.text) == 0 {
		return false
	}
	length, ok := x.fit(0, len(p.value), len(p.value)+len(v.text))
	if !ok {
		p.cut, x.cut = true, true
		return false
	}
	copies := p.list
	if copies {
		// The two lists become one.
		p.value[len(p.value)-1] = ','
		v.text, v.owned = v.text[len("["):], false
	}
	x.fill(at, v, length)
	return !copies && !x.purse.spent
}

// fill adds v to the value of the piece at, once every value is cut to a length.
func (x *box) fill(at int, v value, length int) {
	x.shorten(length)
	p := &x.pieces[at]
	switch {
	case p.cut:
		return
	case v.owned:
		p.value, p.single, p.list, p.cut = v.text, !v.list, v.list, v.cut
		x.values += len(v.text)
	default:
		text := dialect.Head(v.text, length-len(p.value))
		x.purse.extend(&p.value, text)
		p.cut = v.cut || len(text) < len(v.text)
		x.values += len(text)
	}
	p.form, x.cut = max(p.form, v.form), x.cut || p.cut
	x.shorten(length)
}

// grow makes room for one more piece.
func (x *box) grow() bool {
	n := cap(x.pieces)
	if len(x.pieces) < n {
		return true
	}
	more := max(2*n, 8)
	if !x.purse.take(int64(more) * pieceBytes) {
		return false
	}
	x.pieces = append(make([]piece, 0, more), x.pieces...)
	x.purse.give(int64(n) * pieceBytes)
	return true
}

// fit returns the length that every value may have, once there are fixed bytes
// more around the values, and one that has old bytes has n. It reports false
// where there is no room for them.
func (x *box) fit(fixed, old, n int) (length int, ok bool) {
	if x.fixed+fixed+x.values-old+n <= x.limit {
		return x.limit, true
	}
	if x.whole {
		return 0, false
	}
	room := x.limit - x.slack - x.fixed - fixed
	fits := func(length int) bool {
		sum := min(n, length)
		for i := range x.pieces {
			sum += min(len(x.pieces[i].value), length)
		}
		return sum-min(old, length) <= room
	}
	if !fits(leastValue) {
		return 0, false
	}
	// The largest length that fits, between one that does and one that does not.
	length = leastValue
	for step := x.limit / 2; step > 0; step /= 2 {
		if fits(length + step) {
			length += step
		}
	}
	return length, true
}

// shorten cuts the values to a length.
func (x *box) shorten(length int) {
	for i := range x.pieces {
		p := &x.pieces[i]
		if len(p.value) <= length || x.purse.spent {
			continue
		}
		x.values -= len(p.value)
		if p.form == formValue {
			// A part of a JSON value is none, so what is left is a text.
			text := p.value
			p.value = nil
			p.value = x.escaped(text, length)
		}
		p.form, p.cut, x.cut = formText, true, true
		p.value = dialect.Head(p.value, length)
		if len(p.value) <= cap(p.value)/2 {
			// The memory goes with the text.
			old := int64(cap(p.value))
			p.value = x.purse.copied(p.value)
			x.purse.give(old)
		}
		x.values += len(p.value)
	}
}

// answer returns the pieces of an answer as its messages: one for each choice,
// with its parts in the order in which they started.
func (x *box) answer() []byte {
	slices.SortStableFunc(x.pieces, func(a, b piece) int { return cmp.Compare(a.message, b.message) })
	return x.messages()
}

// messages returns the pieces as an array of messages, and nil where there are
// none.
func (x *box) messages() []byte {
	out := x.page()
	if out == nil {
		return nil
	}
	for i := range x.pieces {
		p := &x.pieces[i]
		if i == 0 || p.message != x.pieces[i-1].message {
			if i > 0 {
				out = append(out, `]},`...)
			}
			out = appendAll(out, `{"role":"`, roleName(p.role), `","parts":[`)
		}
		if p.kind != 0 {
			out = x.write(out, p)
		}
	}
	return append(out, `]}]`...)
}

// parts returns the pieces as an array of parts, and nil where there are none.
func (x *box) parts() []byte {
	out := x.page()
	if out == nil {
		return nil
	}
	for i := range x.pieces {
		out = x.write(out, &x.pieces[i])
	}
	return append(out, ']')
}

// page returns the start of an array in a buffer that has room for every piece.
func (x *box) page() []byte {
	if len(x.pieces) == 0 {
		return nil
	}
	size := len("[]")
	for i := range x.pieces {
		size += x.pieces[i].fixed + len(x.pieces[i].value)
	}
	out := x.purse.buffer(size)
	if x.purse.spent {
		return nil
	}
	return append(out, '[')
}

// write appends p to the array that dst ends in.
func (x *box) write(dst []byte, p *piece) []byte {
	if dst[len(dst)-1] != '[' {
		dst = append(dst, ',')
	}
	dst, end := x.around(dst, p)
	switch {
	case p.kind == dialect.KindMedia, p.kind == dialect.KindReference, p.kind == dialect.KindToolCall && p.form == formNone:
	case p.form == formValue:
		dst = append(dst, p.value...)
	default:
		dst = x.quoted(dst, p)
	}
	return append(dst, end...)
}

// quoted appends the value of p, the text of a JSON string: as the JSON value
// that it is itself where that shows as one, and otherwise as the string.
func (x *box) quoted(dst []byte, p *piece) []byte {
	if p.form == formJSON && !p.cut && len(p.value) > 0 {
		text := x.purse.buffer(len(p.value))
		if x.purse.spent {
			return dst
		}
		text = jsonval.AppendUnescaped(text, p.value)
		out, c, err := compact(dst, text, nil, len(text))
		x.purse.free(text)
		if err == nil && !c.nested {
			return out
		}
	}
	dst = append(append(dst, '"'), p.value...)
	return append(dst, '"')
}

// overhead returns the length of all that p takes but its value, with the quotes
// around that and the comma before p.
func (x *box) overhead(p *piece) int {
	if p.kind == 0 {
		return len(`{"role":"","parts":[]},`) + len(roleName(p.role))
	}
	var buf [1 << 10]byte
	full := *p
	full.form = formText
	out, end := x.around(buf[:0], &full)
	return len(out) + len(end) + len(`"",`)
}

// around appends what stands before the value of p, and returns what stands
// behind it.
func (x *box) around(dst []byte, p *piece) (out []byte, end string) {
	typ := p.typ
	if typ == "" || typ == "*" {
		typ = unknown
	}
	switch p.kind {
	case dialect.KindReasoning:
		return appendAll(dst, `{"type":"`, catalog.GenAIPartReasoning, `","content":`), `}`
	case dialect.KindMedia:
		return appendAll(dst, `{"type":"`, catalog.GenAIPartBlob, `","modality":"`, typ, `"`), `}`
	case dialect.KindReference:
		return appendAll(dst, `{"type":"`, x.vendor, `.`, typ, `"`), `}`
	case dialect.KindToolCall, dialect.KindToolResult:
		return p.tool(dst, typ)
	default:
		return appendAll(dst, `{"type":"`, catalog.GenAIPartText, `","content":`), `}`
	}
}

// tool is around for a tool call or a tool result. The conventions leave what a
// tool of the provider takes and answers to that, beside its type.
func (p *piece) tool(dst []byte, typ string) (out []byte, end string) {
	call := p.kind == dialect.KindToolCall
	part, field := catalog.GenAIPartToolCall, `,"arguments":`
	switch {
	case call && p.server:
		part = catalog.GenAIPartServerToolCall
	case !call:
		part, field = catalog.GenAIPartToolResponse, `,"response":`
		if p.server {
			part = catalog.GenAIPartServerToolResponse
		}
	}
	dst = appendAll(dst, `{"type":"`, part, `"`)
	if len(p.id) > 0 {
		dst = append(append(appendAll(dst, `,"id":"`), p.id...), '"')
	}
	if call {
		// Every call needs a name, and a tool of the provider may have none but
		// its type.
		dst = appendAll(dst, `,"name":"`)
		if len(p.name) > 0 {
			dst = append(dst, p.name...)
		} else {
			dst = append(dst, typ...)
		}
		dst = append(dst, '"')
	}
	end = `}`
	if p.server {
		dst, end = appendAll(dst, `,"`, part, `":{"type":"`, typ, `"`), `}}`
	}
	if !call || p.form != formNone {
		dst = append(dst, field...)
	}
	return dst, end
}

// appendAll appends each of texts.
func appendAll(dst []byte, texts ...string) []byte {
	for _, t := range texts {
		dst = append(dst, t...)
	}
	return dst
}

// roleName returns the role of a message in the word of the conventions.
func roleName(r dialect.Role) string { return cmp.Or(r.String(), unknown) }
