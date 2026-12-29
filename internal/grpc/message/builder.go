// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"bytes"
	"errors"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The places of a tree that are no node of a field.
const (
	// none is no node.
	none int32 = -1
	// root is the message itself.
	root int32 = 0
)

// node is a field of a message that a request sets outside its JSON body.
type node struct {
	field *descriptor.Field
	// child is the first field that is set inside the message, last the last
	// one, and next the next field of the same message.
	child, last, next int32
	// from and to are the values, by their indexes: one, or those of a list.
	from, to int32
	// path says that the path sets the field.
	path bool
}

// value is a value of a node, as the wire format has it without its tag, and
// for a message without its length: where it lies in the data of the tree. next
// is the next value of the node, or none.
type value struct {
	span
	next int32
}

// edge names a field of a node, or by a number after the last field one of its
// oneofs.
type edge struct{ parent, key int32 }

// tree are the fields that a request sets outside its JSON body. Every field
// that leads to one of them is a node.
type tree struct {
	nodes  []node
	values []value
	data   []byte
	// index finds the children once there are many.
	index table[edge, int32]
}

// first returns the first child of a node.
func (t *tree) first(parent int32) int32 {
	if t == nil || parent == none {
		return none
	}
	return t.nodes[parent].child
}

// linear is the number of nodes up to which children are found one by one.
const linear = 16

// child returns the node of field f of the message parent, or none.
func (t *tree) child(parent int32, f *descriptor.Field) int32 {
	if t == nil || parent == none {
		return none
	}
	if t.index.at != nil {
		if i, ok := t.index.at[edge{parent, position32(f.Index())}]; ok {
			return i
		}
		return none
	}
	for i := t.nodes[parent].child; i != none; i = t.nodes[i].next {
		if t.nodes[i].field == f {
			return i
		}
	}
	return none
}

// rival returns the child of the message parent of type m that sets the oneof
// of f, or none.
func (t *tree) rival(m *descriptor.Message, parent int32, f *descriptor.Field) int32 {
	if f.Oneof() < 0 {
		return none
	}
	if t.index.at != nil {
		if i, ok := t.index.at[edge{parent, position32(m.Len() + f.Oneof())}]; ok {
			return i
		}
		return none
	}
	for i := t.nodes[parent].child; i != none; i = t.nodes[i].next {
		if t.nodes[i].field.Oneof() == f.Oneof() {
			return i
		}
	}
	return none
}

// position32 returns an index of a node, a field or a value.
func position32(n int) int32 {
	return int32(n) //nolint:gosec // G115: a message has fewer fields, and a request fewer bytes.
}

// bytes returns the last value of a node.
func (t *tree) bytes(i int32) []byte {
	v := t.values[t.nodes[i].to]
	return t.data[v.start:v.end]
}

// Builder puts the message of a call together from the parts of an HTTP
// request: fields that its path binds, fields that its query sets, and its
// body. A field has one value: two parts that set it, or two fields of one
// oneof, are an error, but for a field of the path that the body has again
// with the same value.
//
// Bind the path first, then add the query, and then write the message. After
// an error of Bind or Add there is no message, and every method returns that
// error again.
type Builder struct {
	conversion
	shape *Shape
	tree  tree
	// values has the data of the tree.
	values jsonval.Buffer
	// added is how many parameters of the query were added, and err the error
	// that ended the message.
	added int
	err   error
}

// NewBuilder returns a Builder of the message of a request of shape s. The
// message, with what the Builder holds of the path and the query and what
// reading the body holds, has at most limit bytes, or the error is [TooLarge].
// The memory of the Builder is reserved in b, whose error is one of the Builder
// too, until its Drop.
func (c *Codec) NewBuilder(b jsonval.Budget, s *Shape, limit int) *Builder {
	n := &Builder{shape: s}
	n.values.Reset(b, 0)
	n.conversion = newConversion(c, &n.values, limit)
	const nodes = 8
	if !n.take(jsonval.ListSize[Builder](1) + jsonval.ListSize[node](nodes)) {
		n.err = n.tooLarge(-1)
		return n
	}
	n.tree.nodes = append(make([]node, 0, nodes), node{child: none, last: none, next: none, from: none, to: none})
	return n
}

// Drop gives back what is reserved for the Builder, which is done.
func (b *Builder) Drop() {
	if b.out == nil {
		return
	}
	reserved := b.reserved
	b.conversion, b.tree, b.err = conversion{}, tree{}, errDropped
	b.values.Release(reserved)
	b.values.Drop()
}

// errDropped is the error of a Builder after its Drop.
var errDropped = errors.New("message: the Builder was dropped")

// Bind sets the field that path i of the shape leads to, to the value that the
// path of the request has for it: text, decoded.
func (b *Builder) Bind(i int, text []byte) error {
	if b.err == nil {
		b.param, b.places = 0, b.places[:0]
		b.err = b.bind(b.shape.paths[i], text)
	}
	return b.err
}

// bind sets the field that fields lead to.
func (b *Builder) bind(fields []*descriptor.Field, text []byte) error {
	m, at := b.shape.message, root
	last := len(fields) - 1
	for _, f := range fields[:last] {
		b.at(place{field: f})
		var err error
		if at, err = b.inner(m, at, f, true); err != nil {
			return err
		}
		m = f.Message()
	}
	b.at(place{field: fields[last]})
	return b.leaf(m, at, fields[last], text, true)
}

// Add sets the field that name leads to, as a parameter of the query does.
// name are the names of fields, by their JSON name or by that in the .proto
// file, separated by points, and text is the value, both decoded. The value has
// the form that a JSON string has for the field. A field that occurs again gets
// one more element, which is an error for one that is no list.
func (b *Builder) Add(name, text []byte) error {
	if b.err == nil {
		b.added++
		b.param, b.places = b.added, b.places[:0]
		b.err = b.add(name, text)
	}
	return b.err
}

// add sets the field that name leads to.
func (b *Builder) add(name, text []byte) error {
	if b.shape.whole {
		return b.fail(Mismatch, -1, "has every field that the path does not bind in the body, and none")
	}
	m, at := b.shape.message, root
	for {
		part, rest, more := cutName(name)
		f := m.ByJSON(part)
		if f == nil {
			return b.fail(Mismatch, -1, "has no field of the name")
		}
		b.at(place{field: f})
		if at == root && f == b.shape.body {
			return b.fail(Mismatch, -1, "is the body of the request, and no parameter sets it")
		}
		if !more {
			return b.leaf(m, at, f, text, false)
		}
		if len(b.places) >= maxDepth {
			return b.fail(Mismatch, -1, "nests deeper than the 64 levels of a JSON text")
		}
		var err error
		if at, err = b.inner(m, at, f, false); err != nil {
			return err
		}
		m, name = f.Message(), rest
	}
}

// OneField reports whether a query reads name as the name of one field, alone and in
// a path of names: it has no point, which stands between two names, and does not begin
// with the bracket of an extension, whose name has points itself.
func OneField(name string) bool {
	return !strings.Contains(name, ".") && !strings.HasPrefix(name, "[")
}

// cutName cuts the first name off a path of names. The name of an extension
// stands in brackets and has points itself.
func cutName(path []byte) (name, rest []byte, more bool) {
	from := 0
	if len(path) > 0 && path[0] == '[' {
		from = max(0, bytes.IndexByte(path, ']'))
	}
	i := bytes.IndexByte(path[from:], '.')
	if i < 0 {
		return path, nil, false
	}
	return path[:from+i], path[from+i+1:], true
}

// inner returns the node of the message field f of parent, a message of type m,
// which leads to a field that is set.
func (b *Builder) inner(m *descriptor.Message, parent int32, f *descriptor.Field, path bool) (int32, error) {
	switch {
	case f.Map():
		return none, b.fail(Mismatch, -1, "is a map, which no parameter sets")
	case f.Repeated():
		return none, b.fail(Mismatch, -1, "is a list, whose elements have no name")
	case !f.IsMessage():
		return none, b.fail(Mismatch, -1, "is no message, and has no field")
	}
	i := b.tree.child(parent, f)
	if i == none {
		return b.set(m, parent, f, path)
	}
	if b.tree.nodes[i].from != none {
		return none, b.fail(Mismatch, -1, "is set as a whole and by its fields")
	}
	return i, nil
}

// leaf sets field f of parent, a message of type m, to text.
func (b *Builder) leaf(m *descriptor.Message, parent int32, f *descriptor.Field, text []byte, path bool) error {
	switch {
	case f.Map():
		return b.fail(Mismatch, -1, "is a map, which no parameter sets")
	case f.Repeated() && f.IsMessage():
		return b.fail(Mismatch, -1, "is a list of messages, which no parameter sets")
	case f.IsMessage() && !asText(f.Message()):
		return b.fail(Mismatch, -1, "is a message, which parameters set by its fields")
	}
	i := b.tree.child(parent, f)
	switch {
	case i == none:
		var err error
		if i, err = b.set(m, parent, f, path); err != nil {
			return err
		}
	case b.tree.nodes[i].path:
		return b.fail(Mismatch, -1, "is bound by the path")
	case b.tree.nodes[i].from == none:
		return b.fail(Mismatch, -1, "is set as a whole and by its fields")
	case !f.Repeated():
		return b.fail(Mismatch, -1, "is set twice")
	}
	start := b.size()
	if err := b.text(f, text); err != nil {
		return err
	}
	if b.out.Err() != nil {
		return b.tooLarge(-1)
	}
	var ok bool
	v := value{span: span{position(start), position(b.size())}, next: none}
	if b.tree.values, ok = push(&b.conversion, b.tree.values, v, alone); !ok {
		return b.tooLarge(-1)
	}
	at := position32(len(b.tree.values) - 1)
	n := &b.tree.nodes[i]
	if n.from == none {
		n.from = at
	} else {
		b.tree.values[n.to].next = at
	}
	n.to = at
	return nil
}

// set adds the node of field f, which is set, to parent, a message of type m.
func (b *Builder) set(m *descriptor.Message, parent int32, f *descriptor.Field, path bool) (int32, error) {
	t := &b.tree
	if t.rival(m, parent, f) != none {
		return none, b.fail(Mismatch, -1, "is the second field of oneof "+descriptor.Quote(m.Oneof(f.Oneof()))+", which holds one")
	}
	var ok bool
	if t.nodes, ok = push(&b.conversion, t.nodes, node{field: f, child: none, last: none, next: none, from: none, to: none, path: path}, alone); !ok {
		return none, b.tooLarge(-1)
	}
	i := position32(len(t.nodes) - 1)
	p := &t.nodes[parent]
	if p.child == none {
		p.child = i
	} else {
		t.nodes[p.last].next = i
	}
	p.last = i
	return i, b.find(m, parent, i)
}

// find makes the children of the tree quick to find once there are many.
func (b *Builder) find(m *descriptor.Message, parent, i int32) error {
	t := &b.tree
	if len(t.nodes) <= linear {
		return nil
	}
	note := func(m *descriptor.Message, parent, i int32) {
		f := t.nodes[i].field
		t.index.set(&b.conversion, edge{parent, position32(f.Index())}, i)
		if f.Oneof() >= 0 {
			t.index.set(&b.conversion, edge{parent, position32(m.Len() + f.Oneof())}, i)
		}
	}
	// An entry of the map takes some 40 bytes with what the map keeps free.
	if !charge[[5]uint64](&b.conversion, 2) {
		return b.tooLarge(-1)
	}
	if t.index.at != nil {
		note(m, parent, i)
		return b.out.Err()
	}
	var all func(m *descriptor.Message, parent int32)
	all = func(m *descriptor.Message, parent int32) {
		for i := t.nodes[parent].child; i != none; i = t.nodes[i].next {
			note(m, parent, i)
			all(t.nodes[i].field.Message(), i)
		}
	}
	all(b.shape.message, root)
	return b.out.Err()
}

// text appends the value of f that a parameter has as s: a number or a
// boolean as JSON writes it, a string as it is, bytes as base64, an enum value
// by its name or its number, and a message that is one string in JSON as that
// string, or for a wrapper as the scalar.
func (b *Builder) text(f *descriptor.Field, s []byte) error {
	k := f.Kind()
	switch k {
	case protoreflect.StringKind:
		if !utf8.Valid(s) {
			return b.fail(Mismatch, -1, "is no valid UTF-8")
		}
		return b.data(s, -1)
	case protoreflect.BytesKind:
		return b.base64(s, -1, true)
	case protoreflect.BoolKind:
		switch string(s) {
		case "true", "false":
			b.varint(protowire.EncodeBool(string(s) == "true"))
			return nil
		default:
			return b.fail(Mismatch, -1, "is neither true nor false")
		}
	case protoreflect.EnumKind:
		if n, ok := f.Enum().ValueNumber(s); ok {
			b.number(k, signed(n))
			return nil
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return b.whole(f.Message(), s)
	default:
	}
	v, problem, err := b.numberOf(s, k)
	if err != nil {
		return err
	}
	if problem != "" {
		if k == protoreflect.EnumKind {
			problem = "is neither the name of a value of enum " + descriptor.Quote(f.Enum().Name()) + " nor a number"
		}
		return b.fail(Mismatch, -1, problem)
	}
	b.number(k, v)
	return nil
}

// whole appends the content of a message that is one string or one scalar in
// JSON.
func (b *Builder) whole(m *descriptor.Message, s []byte) error {
	if m.WellKnown() != descriptor.Wrapper {
		return b.own(m, s, -1)
	}
	f := m.ByNumber(1)
	start := b.size()
	b.tag(f)
	value := b.size()
	if err := b.text(f, s); err != nil {
		return err
	}
	if zeroValue(f, b.out.Bytes()[value:]) {
		b.cut(start)
	}
	return nil
}

// zeroValue reports whether v, a value of f as the wire format has it, is the
// default value that a field without presence leaves out.
func zeroValue(f *descriptor.Field, v []byte) bool {
	switch wireType(f.Kind()) {
	case protowire.Fixed32Type, protowire.Fixed64Type:
		for _, c := range v {
			if c != 0 {
				return false
			}
		}
		return true
	default:
		// A varint or a length of one byte.
		return len(v) == 1 && v[0] == 0
	}
}

// Write writes the message without a body to to. After an error to has a part of
// it.
func (b *Builder) Write(to *jsonval.Buffer) error { return b.WriteJSON(to, nil) }

// WriteJSON writes the message whose body is the JSON text to to, as [Builder.Write]
// does. An empty text is no body.
func (b *Builder) WriteJSON(to *jsonval.Buffer, text []byte) error {
	var r reader
	defer r.free()
	err := b.reader(&r, to, text)
	switch {
	case err != nil:
	case len(text) == 0:
		err = r.finish(b.shape.message, 0, root)
	default:
		err = r.body(b.shape.message, b.shape.body)
	}
	if err != nil {
		return err
	}
	return to.Err()
}

// reader makes r, which is zero, the reader that finishes the message with the body text.
func (b *Builder) reader(r *reader, to *jsonval.Buffer, text []byte) error {
	if b.err != nil {
		return b.err
	}
	r.reset(b.codec, to, text, b.limit, Refuse)
	n := len(b.tree.nodes)
	if !r.take(jsonval.ListSize[bool](n)) {
		return r.tooLarge(-1)
	}
	b.tree.data = b.out.Bytes()
	r.tree, r.done = &b.tree, make([]bool, n)
	r.beside = b.beside + b.size() + n
	return nil
}

// graft appends the records of node i of the tree, which the JSON text does not
// have.
func (r *reader) graft(i int32) error {
	n := r.tree.nodes[i]
	f := n.field
	if n.from == none {
		r.at(place{field: f})
		r.tag(f)
		if f.Kind() == protoreflect.GroupKind {
			if err := r.finish(f.Message(), len(r.seen), i); err != nil {
				return err
			}
			r.key(protowire.Number(f.Number()), protowire.EndGroupType)
		} else {
			start := r.begin()
			if err := r.finish(f.Message(), len(r.seen), i); err != nil {
				return err
			}
			r.end(start)
		}
		r.back()
		return r.check(-1)
	}
	if f.Packed() {
		size := 0
		for v := n.from; v != none; v = r.tree.values[v].next {
			size += int(r.tree.values[v].end - r.tree.values[v].start)
		}
		r.key(protowire.Number(f.Number()), protowire.BytesType)
		r.varint(uint64(size))
	}
	for v := n.from; v != none; v = r.tree.values[v].next {
		s := r.tree.values[v].span
		if err := r.value(f, r.tree.data[s.start:s.end]); err != nil {
			return err
		}
	}
	return nil
}

// value appends one value of f that a parameter set.
func (r *reader) value(f *descriptor.Field, v []byte) error {
	switch {
	case f.Packed():
	case f.IsMessage():
		r.tag(f)
		if f.Kind() == protoreflect.GroupKind {
			r.out.Append(v)
			r.key(protowire.Number(f.Number()), protowire.EndGroupType)
			return r.check(-1)
		}
		return r.data(v, -1)
	case !f.Repeated() && !f.Presence() && zeroValue(f, v):
		return nil
	default:
		r.tag(f)
	}
	if !r.room(len(v)) {
		return r.tooLarge(-1)
	}
	r.out.Append(v)
	return r.out.Err()
}
