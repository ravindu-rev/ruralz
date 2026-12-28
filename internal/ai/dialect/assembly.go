// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// AssemblyOptions bounds an Assembly.
type AssemblyOptions struct {
	// MaxDocument is the longest document that the caller has a use for, and
	// MaxFrame the longest frame of a stream, in bytes.
	MaxDocument, MaxFrame int
	// MaxCost bounds the memory that the Assembly has in use at any time, the
	// document included.
	MaxCost int64
}

// Assembly makes one JSON document of an answer that a client has got, whether
// that was a stream or a document: the one in which the API gives the same answer
// to a request without a stream. So an entry of the Semantic Cache answers a
// request for either, and Format.Replay makes the stream of it
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache").
//
// It wants the bytes of the answer as the client has got them, and as they come:
// of a stream it keeps what the document says, and not the frames. An answer that
// it cannot tell the whole meaning of, such as one with an event that the Node
// does not know, makes no document.
type Assembly struct {
	format  Format
	framing Framing
	o       AssemblyOptions

	b budget
	// x is the index of the frame at hand, and kept what the budget counts for
	// the storage that it has.
	x      jsonval.Index
	kept   int64
	frames *Splitter
	// buf is the document that the provider has sent, without the space between
	// its tokens, or the frame of a stream that is not whole yet. quoted and
	// escaped say where in the document it ends.
	buf             []byte
	quoted, escaped bool

	// doc is the document as far as a stream has given it, size at most its
	// length, and nodes the number of its nodes.
	doc         *node
	size, nodes int
	// ended is set once the stream has said that the answer is over, and given
	// once an answer of Responses has had an item.
	ended, given bool
	// closed is set after Document.
	closed bool
	err    error
}

// NewAssembly returns an Assembly for an answer in the format f, whose body has
// the framing.
func NewAssembly(f Format, framing Framing, o AssemblyOptions) *Assembly {
	return &Assembly{
		format: f, framing: framing, o: o, b: budget{max: o.MaxCost},
		frames: NewSplitter(framing, o.MaxFrame), doc: &node{kind: nodeObject},
	}
}

// Write adds what the client has got next, in pieces of any size. It has m
// reserve what the Assembly keeps, all of which the caller may give back once it
// lets go of the Assembly.
//
// An error is final. One that matches jsonval.ErrTooLarge says that the answer
// takes more than AssemblyOptions allows, that of m is its own, and any other says
// that the answer makes no document.
func (a *Assembly) Write(p []byte, m Memory) error {
	if a.err != nil || a.closed {
		return a.err
	}
	a.b.memory = m
	if a.framing == FramingNone {
		a.condense(p)
	} else {
		a.split(p)
	}
	return a.settled()
}

// settled lets go of all that an Assembly holds which has failed, and returns the
// error of that.
func (a *Assembly) settled() error {
	a.b.memory = nil
	if a.err != nil {
		*a = Assembly{err: a.err}
	}
	return a.err
}

// fail makes err the error of the Assembly, unless it has one.
func (a *Assembly) fail(err error) {
	if a.err == nil {
		a.err = err
	}
}

// unknown says that the answer makes no document, for the reason in what.
func (a *Assembly) unknown(what string) { a.fail(fmt.Errorf("%w: %s", ErrMalformed, what)) }

// condense keeps the bytes p of a document but for the space between its tokens.
func (a *Assembly) condense(p []byte) {
	from := 0
	for i, c := range p {
		switch {
		case a.escaped:
			a.escaped = false
		case a.quoted && c == '\\':
			a.escaped = true
		case c == '"':
			a.quoted = !a.quoted
		case !a.quoted && isSpace(c):
			a.keep(p[from:i])
			from = i + 1
		}
	}
	a.keep(p[from:])
}

// keep adds p to the document in buf.
func (a *Assembly) keep(p []byte) {
	if a.grows(len(p)); a.err == nil {
		a.buf, a.err = a.b.extend(a.buf, p)
	}
}

// grows counts n bytes more of the document.
func (a *Assembly) grows(n int) {
	if a.size += n; a.size > a.o.MaxDocument {
		a.fail(tooLarge("an answer over the limit of its document"))
	}
}

// split reads the frames that p completes.
func (a *Assembly) split(p []byte) {
	if len(a.buf) > 0 {
		if a.buf, a.err = a.b.extend(a.buf, p); a.err != nil {
			return
		}
		p = a.buf
	}
	for len(p) > 0 && a.err == nil {
		n, _, err := a.frames.Split(p, false)
		if errors.Is(err, ErrFrameTooLarge) {
			err = fmt.Errorf("%w: %w", jsonval.ErrTooLarge, err)
		}
		if a.err = err; n == 0 || err != nil {
			break
		}
		a.frame(p[:n])
		p = p[n:]
	}
	if a.err != nil {
		return
	}
	// What is left may be a part of buf itself.
	if a.buf, a.err = a.b.extend(a.buf[:0], p); len(p) == 0 && cap(a.buf) > keptBytes {
		a.b.cost -= taken(int64(cap(a.buf)))
		a.buf = nil
	}
}

// frame adds one frame of the stream to the document. What the frame alone takes
// is off the budget again when it returns.
func (a *Assembly) frame(frame []byte) {
	before := a.b.cost
	f, err := openFrame(a.framing, frame, &a.b)
	switch {
	case err != nil:
		a.fail(err)
		return
	case f.failure:
		a.unknown("the stream reports a failure")
		return
	case len(f.payload) == 0, a.idle(&f):
		a.b.cost = before
		return
	}
	if _, err = openText(&a.x, f.payload, &a.b); err != nil {
		a.fail(err)
		return
	}
	if a.x.Kind(0) != jsonval.KindObjectStart {
		a.unknown("a frame is no JSON object")
		return
	}
	spent := a.b.cost - before
	if a.stored(); a.err == nil {
		a.add(f.payload, f.name)
	}
	a.b.cost -= spent
	a.x.Clear()
	a.stored()
}

// stored has the budget count the storage of the index as it is.
func (a *Assembly) stored() {
	a.fail(a.b.take(a.x.Kept() - a.kept))
	a.kept = a.x.Kept()
}

// idle reports whether the frame is one that adds nothing to the document, which
// its name tells before anyone has read what is in it.
func (a *Assembly) idle(f *framed) bool {
	switch {
	case a.framing != FramingSSE:
		return false
	case string(bytes.TrimSpace(f.payload)) == "[DONE]":
		return true
	default:
		// An event of Responses says a text piece by piece that the last one has
		// whole.
		return a.format.API == APIResponses && strings.HasSuffix(f.name, ".delta")
	}
}

// Document ends the answer and returns its document. For Chat Completions, whose
// stream says what it used only to a client that asks for it, the document says
// what u does, unless state is UsageNone.
//
// The error is that of Write, or says that the answer has broken off.
func (a *Assembly) Document(u ai.Usage, state UsageState, m Memory) ([]byte, error) {
	if a.err != nil || a.closed {
		return nil, a.err
	}
	a.b.memory = m
	doc := a.buf
	if a.framing != FramingNone {
		doc = a.finish(u, state)
	}
	if a.err == nil {
		a.check(doc)
	}
	if err := a.settled(); err != nil {
		return nil, err
	}
	*a = Assembly{closed: true}
	return doc, nil
}

// finish writes the document of a stream.
func (a *Assembly) finish(u ai.Usage, state UsageState) []byte {
	if len(bytes.TrimSpace(a.buf)) > 0 {
		// The last event may lack its end and is one all the same.
		a.frame(a.buf)
	}
	if a.err == nil {
		a.end()
	}
	switch {
	case a.err != nil:
		return nil
	case !a.ended && a.format.API != APIChat && a.format.API != APIGemini:
		// The end of the other two is that of their choices, which check looks at.
		a.unknown("the stream has broken off")
		return nil
	}
	if a.format.API == APIChat && state != UsageNone && a.doc.member([]byte("usage")) == nil {
		text, err := a.b.written(func(w *writer) { w.object(func() { chatUsage(w, u) }) })
		if a.fail(err); err == nil {
			a.put(a.doc, []byte("usage"), text)
		}
	}
	doc, err := a.b.written(a.doc.write)
	if a.fail(err); err == nil && len(doc) > a.o.MaxDocument {
		a.fail(tooLarge("an answer over the limit of its document"))
	}
	return doc
}

// check makes sure that doc is a whole answer of the API.
func (a *Assembly) check(doc []byte) {
	if err := a.b.index(doc); err != nil {
		a.fail(err)
		return
	}
	o := jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, MaxCost: a.b.left(), AllowDuplicateNames: true}
	switch err := a.x.Reset(doc, o); {
	case errors.Is(err, jsonval.ErrTooLarge):
		a.fail(err)
	case err != nil:
		a.fail(fmt.Errorf("%w: %w", ErrMalformed, err))
	case !a.format.whole(&a.x):
		a.unknown("no whole answer")
	}
}

// whole reports whether the document in x is a whole answer of the API, and not
// an error or something that a Policy has made of one.
func (f Format) whole(x *jsonval.Index) bool {
	switch f.API {
	case APIChat:
		n := 0
		for _, c := range x.Elements(x.Get(0, "choices")) {
			if x.Kind(x.Get(c, "message")) != jsonval.KindObjectStart || !worded(x, x.Get(c, "finish_reason")) {
				return false
			}
			n++
		}
		return n > 0
	case APIResponses:
		status := x.Get(0, "status")
		return x.Kind(x.Get(0, "output")) == jsonval.KindArrayStart && (x.Is(status, "completed") || x.Is(status, "incomplete"))
	case APIMessages:
		return x.Is(x.Get(0, "type"), "message") && x.Kind(x.Get(0, "content")) == jsonval.KindArrayStart && worded(x, x.Get(0, "stop_reason"))
	case APIGemini:
		n := 0
		for _, c := range x.Elements(x.Get(0, "candidates")) {
			if !worded(x, x.Get(c, "finishReason")) {
				return false
			}
			n++
		}
		return n > 0
	case APIConverse:
		m := x.Get(0, "output", "message")
		return worded(x, x.Get(m, "role")) && x.Kind(x.Get(m, "content")) == jsonval.KindArrayStart && worded(x, x.Get(0, "stopReason"))
	case APIOllama:
		return x.Kind(x.Get(0, "message")) == jsonval.KindObjectStart && x.Kind(x.Get(0, "done")) == jsonval.KindTrue
	default:
		return false
	}
}

// empty reports whether the value at p says nothing: there is none, or it is null, or
// a string, a list or an object without anything in it.
func empty(x *jsonval.Index, p jsonval.Pos) bool {
	return x.Kind(p) == jsonval.KindNull || blank(x.Raw(p))
}

// worded reports whether the value at p is a string with something in it.
func worded(x *jsonval.Index, p jsonval.Pos) bool {
	return x.Kind(p) == jsonval.KindString && !blank(x.Raw(p))
}

// extend appends p to dst, and gives the budget back what dst had when that has to
// move.
func (b *budget) extend(dst, p []byte) ([]byte, error) {
	if len(dst)+len(p) <= cap(dst) {
		return append(dst, p...), nil
	}
	room := max(2*cap(dst), len(dst)+len(p), 32)
	if err := b.take(taken(int64(room))); err != nil {
		return dst, err
	}
	b.cost -= taken(int64(cap(dst)))
	return append(append(make([]byte, 0, room), dst...), p...), nil
}

// node is a value of the document that an Assembly puts together.
type node struct {
	kind nodeKind
	// open is set while a string in pieces, or a call whose arguments come so, goes
	// on.
	open bool
	// text is what the node has of its value as text, in the way that its kind
	// says.
	text []byte
	// names are those of the members of an object, as they stand between their
	// quotes, and nodes the values of those, or the elements of a list.
	names []string
	nodes []*node
	// at is the number that the API gives to the element of a list.
	at int
}

// nodeKind says how a node holds its value.
type nodeKind uint8

const (
	// nodeValue is a value that has come whole: the text is its JSON text.
	nodeValue nodeKind = iota
	// nodeText is a string: the text is what stands between its quotes.
	nodeText
	// nodeInput is a value whose JSON text comes in the pieces of a string: the
	// text is what stands between the quotes of that.
	nodeInput
	// nodeItems is an array whose elements have come whole: the text is what
	// stands between its brackets.
	nodeItems
	// nodeObject is an object, and nodeList an array, of nodes.
	nodeObject
	nodeList
)

// nodeSize is the size of a node, in bytes.
const nodeSize = 88

// write writes the value of n.
func (n *node) write(w *writer) {
	switch n.kind {
	case nodeText:
		w.text(func() { put(w, n.text) })
	case nodeItems:
		w.array(func() { put(w, n.text) })
	case nodeObject:
		w.object(func() {
			for i, name := range n.names {
				n.nodes[i].write(w.field(name))
			}
		})
	case nodeList:
		w.array(func() {
			for _, e := range n.nodes {
				e.write(w)
			}
		})
	default:
		w.raw(n.text)
	}
}

// size returns what the node counts for in Assembly.size.
func (n *node) size() int {
	size := len(n.text)
	for _, name := range n.names {
		size += nameSize(name)
	}
	for _, e := range n.nodes {
		size += e.size()
	}
	return size
}

// nameSize returns how long the name of a member is with what stands around it.
func nameSize[T string | []byte](name T) int { return len(name) + len(`"":`) }

// member returns the member name of the object n, and nil where it has none.
func (n *node) member(name []byte) *node {
	for i := range n.names {
		if n.names[i] == string(name) {
			return n.nodes[i]
		}
	}
	return nil
}

// find returns the node at the end of the path of names from n, and nil where one
// of them is missing.
func (n *node) find(path ...string) *node {
	for _, name := range path {
		if n = n.member([]byte(name)); n == nil {
			return nil
		}
	}
	return n
}

// holds reports whether the object n has the member name with the JSON text raw. A
// node of another kind has none.
func (n *node) holds(name string, raw []byte) bool {
	m := n.member([]byte(name))
	return m != nil && m.kind == nodeValue && bytes.Equal(m.text, raw)
}

// last returns the last element of the list n, and nil where it has none.
func (n *node) last() *node {
	if len(n.nodes) == 0 {
		return nil
	}
	return n.nodes[len(n.nodes)-1]
}

// fresh returns a new node, one of all those that the document has.
func (a *Assembly) fresh(kind nodeKind) *node {
	if a.nodes++; a.nodes > maxEntries {
		a.fail(tooLarge("an answer with too many parts"))
	}
	if a.err == nil {
		a.err = a.b.take(taken(nodeSize))
	}
	return &node{kind: kind}
}

// turn makes n a node of the kind, which has nothing in it unless it was one.
func (a *Assembly) turn(n *node, kind nodeKind) *node {
	if n.kind != kind {
		a.size -= n.size()
		a.b.cost -= taken(int64(cap(n.text)))
		*n = node{kind: kind, at: n.at}
	}
	return n
}

// object returns the member name of the object o as a node of the kind, and makes
// it one if it is none.
func (a *Assembly) object(o *node, name []byte, kind nodeKind) *node {
	if n := o.member(name); n != nil {
		return a.turn(n, kind)
	}
	n := a.fresh(kind)
	if a.grows(nameSize(name)); a.err == nil {
		o.names, a.err = grow(&a.b, o.names, 1, 16)
	}
	if a.err == nil {
		o.nodes, a.err = grow(&a.b, o.nodes, 1, 8)
	}
	if a.err == nil {
		a.err = a.b.take(taken(int64(len(name))))
	}
	if a.err == nil {
		o.names, o.nodes = append(o.names, string(name)), append(o.nodes, n)
	}
	return n
}

// element returns the element of the list l with the number at, and makes one of
// the kind if there is none. The elements stand in the order of their numbers.
func (a *Assembly) element(l *node, at int, kind nodeKind) *node {
	i := len(l.nodes)
	for i > 0 && l.nodes[i-1].at > at {
		i--
	}
	if i > 0 && l.nodes[i-1].at == at {
		return a.turn(l.nodes[i-1], kind)
	}
	return a.insert(l, i, at, kind)
}

// insert puts a new element with the number at into the list l, in front of the
// element i.
func (a *Assembly) insert(l *node, i, at int, kind nodeKind) *node {
	n := a.fresh(kind)
	n.at = at
	if a.grows(len(`,`)); a.err == nil {
		l.nodes, a.err = grow(&a.b, l.nodes, 1, 8)
	}
	if a.err == nil {
		l.nodes = slices.Insert(l.nodes, i, n)
	}
	return n
}

// push adds an element of the kind to the end of the list l.
func (a *Assembly) push(l *node, kind nodeKind) *node {
	return a.insert(l, len(l.nodes), len(l.nodes), kind)
}

// pop takes the last element of the list l away again.
func (a *Assembly) pop(l *node) {
	if n := l.last(); n != nil {
		a.size -= n.size() + len(`,`)
		a.b.cost -= taken(nodeSize) + taken(int64(cap(n.text)))
		a.nodes--
		l.nodes = l.nodes[:len(l.nodes)-1]
	}
}

// put gives the object o the member name with the JSON text raw.
func (a *Assembly) put(o *node, name, raw []byte) {
	n := a.object(o, name, nodeValue)
	a.size -= len(n.text)
	n.text = n.text[:0]
	a.extend(n, raw)
}

// extend adds the JSON text raw to that of n, without the space between its
// tokens.
func (a *Assembly) extend(n *node, raw []byte) {
	for run := range runs(raw) {
		a.more(n, run)
	}
}

// more adds p to the text of n as it is.
func (a *Assembly) more(n *node, p []byte) {
	if a.grows(len(p)); a.err == nil {
		n.text, a.err = a.b.extend(n.text, p)
	}
}

// item adds the JSON text raw of an element to the array n.
func (a *Assembly) item(n *node, raw []byte) {
	if len(n.text) > 0 {
		a.more(n, []byte(","))
	}
	a.extend(n, raw)
}
