// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// callPart adds the part at e of a Gemini chunk to list where it is one of the parts that
// make one call of a function, and reports whether it is. Vertex AI streams the
// arguments of a call in pieces, and every part of it but the last says that the call
// goes on. A document has the call in one part, with the arguments that the pieces make
// (https://docs.cloud.google.com/vertex-ai/generative-ai/docs/multimodal/function-calling).
func (p *arrival) callPart(list *node, e jsonval.Pos) bool {
	n, call := list.last(), p.x.Get(e, "functionCall")
	open, calls := n != nil && n.open, p.x.Kind(call) == jsonval.KindObjectStart
	switch {
	case open && !calls:
		p.unknown("a call stops before its end")
		return true
	case !open && (!calls || p.x.Get(call, "partialArgs") == jsonval.NoPos && p.x.Get(call, "willContinue") == jsonval.NoPos):
		return false
	case !open:
		n = p.push(list, nodeObject)
	}
	for k, v := range p.x.Members(e) {
		switch {
		case !p.x.Is(k, "functionCall"):
			// Such as the signature of the call.
			p.same(n, k, v)
		case v == call:
			p.callPiece(n, call)
		default:
			p.unknown("a part has two calls")
		}
	}
	return true
}

// callPiece adds what the functionCall at c says to that of the part n.
func (p *arrival) callPiece(n *node, c jsonval.Pos) {
	call := p.object(n, []byte("functionCall"), nodeObject)
	n.open = false
	for k, v := range p.x.Members(c) {
		switch {
		case p.x.Is(k, "willContinue"):
			n.open = p.x.Kind(v) == jsonval.KindTrue
		case p.x.Is(k, "partialArgs"):
			p.pieces(call, v)
		default:
			p.same(call, k, v)
		}
	}
	if n.open || p.err != nil {
		return
	}
	if args := call.member([]byte("args")); args == nil {
		p.object(call, []byte("args"), nodeObject)
	} else if !args.entire() {
		p.unknown("the arguments of a call stop before their end")
	}
}

// same gives the object o the member at k with its value at v, which any part of a call
// may have, and two of them only if they say the same. A null or a value without
// anything in it says nothing.
func (p *arrival) same(o *node, k, v jsonval.Pos) {
	switch had, raw := o.member(p.text(k)), p.value(v); {
	case empty(&p.x, v):
	case had == nil:
		p.put(o, p.text(k), raw)
	case !bytes.Equal(had.text, raw):
		p.unknown("a call goes on as another one")
	}
}

// pieces adds the partialArgs at v to the arguments of call.
func (p *arrival) pieces(call *node, v jsonval.Pos) {
	if empty(&p.x, v) {
		return
	}
	args := call.member([]byte("args"))
	if args == nil {
		args = p.object(call, []byte("args"), nodeObject)
	}
	if args.kind != nodeObject || p.x.Kind(v) != jsonval.KindArrayStart {
		p.unknown("the arguments of a call are whole and in pieces, or neither")
	}
	for _, e := range p.x.Elements(v) {
		if p.err != nil {
			return
		}
		p.piece(args, e)
	}
}

// piece adds the entry of partialArgs at e to the arguments args: a value, or a piece of
// a string, at the place that a JSONPath says. The entry that ends a string may have no
// value.
func (p *arrival) piece(args *node, e jsonval.Pos) {
	path, value, more := jsonval.NoPos, jsonval.NoPos, false
	for k, v := range p.x.Members(e) {
		known, kind := false, p.x.Kind(v)
		switch {
		case p.x.Is(k, "jsonPath"):
			path = v
			continue
		case p.x.Is(k, "willContinue"):
			more = kind == jsonval.KindTrue
			continue
		case p.x.Is(k, "stringValue"):
			known = kind == jsonval.KindString
		case p.x.Is(k, "numberValue"):
			known = kind == jsonval.KindNumber
		case p.x.Is(k, "boolValue"):
			known = kind == jsonval.KindTrue || kind == jsonval.KindFalse
		case p.x.Is(k, "nullValue"):
			known = kind == jsonval.KindNull
		}
		if !known || value != jsonval.NoPos {
			p.unknown("a piece of an argument that the Node does not know")
			return
		}
		value = v
	}
	n, fresh := p.place(args, path)
	if p.err != nil {
		return
	}
	// A string may come in many pieces, and any other value at once.
	text, once := p.text(value), value != jsonval.NoPos && p.x.Kind(value) != jsonval.KindString
	switch {
	case fresh && once && !more:
		p.extend(p.turn(n, nodeValue), p.value(value))
	case fresh && value == jsonval.NoPos && !more:
		p.unknown("an argument has no value")
	case !once && (fresh || n.open):
		p.more(n, text)
		n.open = more
	case once, more, len(text) > 0, value != jsonval.NoPos && n.kind != nodeText:
		p.unknown("an argument has two values")
	default:
		// What is there has come to its end before.
	}
}

// place returns the node of the arguments args at the place that the JSONPath at path
// says. Where there is none, it makes that of a string, with all that this stands in,
// and fresh is true.
func (p *arrival) place(args *node, path jsonval.Pos) (n *node, fresh bool) {
	raw := p.text(path)
	if !bytes.Equal(p.value(path), p.x.Raw(path)) {
		p.unknown("a path has half a character")
		return args, false
	}
	// The path as it reads, its Normalized Path, and one name of that in a JSON string.
	size := jsonval.UnescapedLen(raw)
	var small [6*maxPlace + 1]byte
	buf := small[:]
	if room := 6*size + 1; room > len(buf) {
		cost := taken(int64(room))
		if err := p.b.take(cost); err != nil {
			p.fail(err)
			return args, false
		}
		defer func() { p.b.cost -= cost }()
		buf = make([]byte, room)
	}
	place, ok := appendPlace(buf[size:size], jsonval.AppendUnescaped(buf[:0:size], raw))
	if !ok {
		p.unknown("a path says no single place")
		return args, false
	}
	quoted := buf[size+len(place):]
	n = args
	for rest := place[len(`$`):]; len(rest) > 0 && p.err == nil; {
		var name []byte
		var index int
		name, index, rest = step(rest)
		// What follows says what stands here.
		kind := nodeText
		if len(rest) > 0 {
			if kind = nodeList; rest[1] == '\'' {
				kind = nodeObject
			}
		}
		var next *node
		switch {
		case name != nil && n.kind == nodeObject:
			name = appendMember(quoted[:0], name)
			if next = n.member(name); next == nil {
				next, fresh = p.object(n, name, kind), true
			}
		case name == nil && n.kind == nodeList && index < maxEntries:
			if next = n.numbered(index); next == nil {
				next, fresh = p.element(n, index, kind), true
			}
		default:
			p.unknown("an argument stands in what has no place for it")
			return n, false
		}
		if n = next; len(rest) > 0 && n.kind != kind {
			p.unknown("an argument stands in what has no place for it")
		}
	}
	return n, fresh
}

// step returns the first step of path, a Normalized Path from behind its $, and what
// follows it: the name of a member as it is between its quotes, or the index of an
// element, and no name then. An index that no int has is the largest one.
func step(path []byte) (name []byte, index int, rest []byte) {
	if path[1] != '\'' {
		at := bytes.IndexByte(path, ']')
		index, _ = strconv.Atoi(string(path[1:at]))
		return nil, index, path[at+1:]
	}
	at := len(`['`)
	for ; path[at] != '\''; at++ {
		if path[at] == '\\' {
			at++
		}
	}
	return path[len(`['`):at], 0, path[at+len(`']`):]
}

// appendMember appends name, that of a member in a Normalized Path, to out as it is
// between the quotes of a JSON string. The two have the same escape sequences but for
// those of the quotes.
func appendMember(out, name []byte) []byte {
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case c == '"':
			out = append(out, '\\', c)
		case c != '\\':
			out = append(out, c)
		case name[i+1] == '\'':
			i++
			out = append(out, '\'')
		default:
			i++
			out = append(out, c, name[i])
		}
	}
	return out
}

// numbered returns the element of the list n with the number at, and nil where it has
// none.
func (n *node) numbered(at int) *node {
	i, ok := slices.BinarySearchFunc(n.nodes, at, func(e *node, at int) int { return e.at - at })
	if !ok {
		return nil
	}
	return n.nodes[i]
}

// entire reports whether every string in n has come to its end, and every list has all
// elements up to its last one.
func (n *node) entire() bool {
	if n.open {
		return false
	}
	for i, e := range n.nodes {
		if n.kind == nodeList && e.at != i || !e.entire() {
			return false
		}
	}
	return true
}
