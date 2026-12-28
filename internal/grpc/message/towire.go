// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"bytes"
	"encoding/base64"
	"errors"
	"hash/maphash"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Unknown says what a reader does with a member that the message type does not
// declare, and with a string that is no name of an enum's value.
type Unknown uint8

// The choices for what is not known.
const (
	// Refuse makes it an error, the default of the ProtoJSON mapping.
	Refuse Unknown = iota
	// Ignore leaves it out, as a reader does that must take what a newer
	// version of the type writes.
	Ignore
)

// WriteWire writes the message of type m whose JSON form is text to to, in the
// wire format.
//
// The error is an [*Error]: [NotJSON] for a text that is not strict JSON
// whatever else is wrong with it, [Mismatch], or [TooLarge] for a message that
// has, with what the conversion holds beside it, more than limit bytes. Or it is
// that of the budget of to, from which all memory is taken. After an error to has
// a part of the message.
func (c *Codec) WriteWire(to *jsonval.Buffer, m *descriptor.Message, text []byte, limit int, unknown Unknown) error {
	return c.read(to, m, nil, text, limit, unknown)
}

// AppendWire is [Codec.WriteWire] for a caller without a budget: it appends the
// message to dst, which it returns as it was with an error.
func (c *Codec) AppendWire(dst []byte, m *descriptor.Message, text []byte, limit int, unknown Unknown) ([]byte, error) {
	return appended(dst, func(to *jsonval.Buffer) error { return c.WriteWire(to, m, text, limit, unknown) })
}

// WriteFieldWire writes the message of type m that has only field f set, to the
// value whose JSON form is text. limit and the errors are those of
// [Codec.WriteWire].
func (c *Codec) WriteFieldWire(to *jsonval.Buffer, m *descriptor.Message, f *descriptor.Field, text []byte, limit int, unknown Unknown) error {
	return c.read(to, m, f, text, limit, unknown)
}

// read writes the message of type m, whose JSON form or that of whose field f is
// text.
func (c *Codec) read(to *jsonval.Buffer, m *descriptor.Message, f *descriptor.Field, text []byte, limit int, unknown Unknown) error {
	var r reader
	defer r.free()
	r.reset(c, to, text, limit, unknown)
	if err := r.body(m, f); err != nil {
		return err
	}
	return to.Err()
}

// seen is a member of an object that is open: its field, where it stands, and
// whether it sets the field.
type seen struct {
	field  *descriptor.Field
	offset uint32
	set    bool
}

// reader reads JSON text by the type of a message. It reads the text twice:
// first by the rules of strict JSON alone, and then by the type.
type reader struct {
	conversion
	text    []byte
	scan    jsonval.Scanner
	unknown Unknown
	// names are the hash tables of the objects that are open in the first
	// reading, and seed is that of their hashes.
	names []slot
	seed  maphash.Seed
	// typed are the objects with a member @type in the order of the text, and
	// next is the first of them that the second reading has not passed.
	typed []typed
	next  int
	// boxes is how many google.protobuf.Any are open.
	boxes int
	// seen are the members of the objects that are open.
	seen []seen
	// marked holds for each field of a message type, and then for each of its
	// oneofs, whether the object that ends had it.
	marked []bool
	// tree are the fields that stand outside the text, or nil, and done says
	// for each of its nodes that the text has the field too.
	tree *tree
	done []bool
	// unescaped is the last name or short string that had an escape.
	unescaped []byte
}

// reset makes r, which is zero, a reader of text that appends at most limit bytes to to.
// The caller has it on its stack, and frees it.
func (r *reader) reset(c *Codec, to *jsonval.Buffer, text []byte, limit int, unknown Unknown) {
	r.conversion = newConversion(c, to, limit)
	r.text, r.unknown = text, unknown
}

// free gives back what is reserved for the reader, of which nothing is needed any
// more. It may come again.
func (r *reader) free() {
	if r.out != nil {
		out, reserved := r.out, r.reserved
		*r = reader{}
		out.Release(reserved)
	}
}

// body reads the text as the message m, or as its field f when that is not
// nil, together with the fields of the tree.
func (r *reader) body(m *descriptor.Message, f *descriptor.Field) error {
	if err := r.strict(); err != nil {
		return err
	}
	r.scan.Reset(r.text, jsonval.ScanOptions{MaxDepth: maxDepth, AllowDuplicateNames: true})
	t := r.token()
	if f == nil {
		return r.message(m, t, root)
	}
	if err := r.member(f, t, t.Offset, root); err != nil {
		return err
	}
	return r.finish(m, 0, root)
}

// token returns the next token. The text was read before, so it has no error.
func (r *reader) token() jsonval.Token {
	r.steps++
	t, _ := r.scan.Next()
	return t
}

// skip passes the rest of the value that begins with t.
func (r *reader) skip(t jsonval.Token) {
	if t.Kind != jsonval.KindObjectStart && t.Kind != jsonval.KindArrayStart {
		return
	}
	for depth := r.scan.Depth() - 1; r.scan.Depth() > depth; {
		if r.token().Kind == jsonval.KindInvalid {
			return
		}
	}
}

// string returns the value of a name or a string, which is valid until the
// next call. Its error is that of the budget.
func (r *reader) string(t jsonval.Token) ([]byte, error) {
	raw := r.text[t.Offset+1 : t.End-1]
	if !t.Escaped {
		return raw, nil
	}
	size := cap(r.unescaped)
	var ok bool
	if r.unescaped, ok = r.widen(r.unescaped[:0], jsonval.UnescapedLen(raw)); !ok {
		return nil, r.out.Err()
	}
	r.beside += cap(r.unescaped) - size
	r.unescaped = jsonval.AppendUnescaped(r.unescaped, raw)
	return r.unescaped, nil
}

// mismatch returns the error of a value that does not fit.
func (r *reader) mismatch(t jsonval.Token, msg string) error {
	return r.fail(Mismatch, t.Offset, msg)
}

// undeclared returns the error of a member, whose name is t, that the message
// type m does not declare.
func (r *reader) undeclared(m *descriptor.Message, t jsonval.Token) error {
	err := r.fail(Mismatch, t.Offset, "has a member that is no field of message "+descriptor.Quote(m.Name()))
	if e, ok := errors.AsType[*Error](err); ok {
		e.Unknown = true
	}
	return err
}

// message reads the value that begins with t as a message of type m, and
// appends the content of the message. node is the message in the tree, or
// none.
func (r *reader) message(m *descriptor.Message, t jsonval.Token, node int32) error {
	switch m.WellKnown() {
	case descriptor.NotWellKnown, descriptor.HTTPBody:
		if t.Kind != jsonval.KindObjectStart {
			return r.mismatch(t, "is no object")
		}
		return r.members(m, node, false)
	default:
	}
	if r.tree.first(node) != none {
		return r.mismatch(t, "has a value here and fields in the path")
	}
	switch m.WellKnown() {
	case descriptor.Any:
		return r.any(t)
	case descriptor.Struct:
		return r.entries(m.ByNumber(1), t)
	case descriptor.ListValue:
		return r.list(m.ByNumber(1), t)
	case descriptor.Value:
		return r.dynamic(m, t)
	case descriptor.Wrapper:
		if t.Kind == jsonval.KindNull {
			return r.mismatch(t, "is null")
		}
		_, err := r.field(m.ByNumber(1), t, none)
		return err
	default:
		if t.Kind != jsonval.KindString {
			return r.mismatch(t, "is no string")
		}
		s, err := r.string(t)
		if err != nil {
			return err
		}
		return r.own(m, s, t.Offset)
	}
}

// members reads the members of the object that is open as the fields of m.
// typed says that the object is a google.protobuf.Any.
func (r *reader) members(m *descriptor.Message, node int32, typed bool) error {
	base := len(r.seen)
	for {
		t := r.token()
		if t.Kind != jsonval.KindName {
			return r.finish(m, base, node)
		}
		name, err := r.string(t)
		if err != nil {
			return err
		}
		isType := typed && string(name) == typeMember
		f := m.ByJSON(name)
		v := r.token()
		switch {
		case isType:
			r.skip(v)
		case f != nil:
			if err := r.member(f, v, t.Offset, node); err != nil {
				return err
			}
		case r.unknown == Ignore:
			r.skip(v)
		default:
			return r.undeclared(m, t)
		}
	}
}

// member reads the value that begins with v as field f of the message node of
// the tree. Its name stands at offset.
func (r *reader) member(f *descriptor.Field, v jsonval.Token, offset int, node int32) error {
	r.at(place{field: f})
	set, err := r.field(f, v, r.tree.child(node, f))
	if err != nil {
		return err
	}
	var ok bool
	if r.seen, ok = push(&r.conversion, r.seen, seen{field: f, offset: position(offset), set: set}, alone); !ok {
		return r.tooLarge(offset)
	}
	r.back()
	return nil
}

// finish ends the object of a message of type m, whose members are those of
// r.seen from base on, and adds the fields that only the tree has. No protobuf
// library looks for the required fields of a message that lies in a
// google.protobuf.Any before somebody unpacks it, so it may lack them here too.
func (r *reader) finish(m *descriptor.Message, base int, node int32) error {
	if n := m.Len() + m.Oneofs(); n > len(r.marked) && !blank(&r.conversion, &r.marked, n) {
		return r.tooLarge(-1)
	}
	required := 0
	for _, s := range r.seen[base:] {
		if r.marked[s.field.Index()] {
			r.at(place{field: s.field})
			return r.fail(Mismatch, int(s.offset), "occurs twice, by two of its names")
		}
		r.marked[s.field.Index()] = true
		if !s.set {
			continue
		}
		if !r.choose(m, s.field) {
			return r.second(m, s.field, int(s.offset))
		}
		if s.field.Required() {
			required++
		}
	}
	for i := r.tree.first(node); i != none; i = r.tree.nodes[i].next {
		if r.done[i] {
			continue
		}
		f := r.tree.nodes[i].field
		if !r.choose(m, f) {
			return r.second(m, f, -1)
		}
		if f.Required() {
			required++
		}
	}
	if required < m.Required() && r.boxes == 0 && !r.codec.partial {
		return r.lacks(m, base, node)
	}
	for _, s := range r.seen[base:] {
		r.unmark(m, s.field)
	}
	r.seen = r.seen[:base]
	for i := r.tree.first(node); i != none; i = r.tree.nodes[i].next {
		r.unmark(m, r.tree.nodes[i].field)
	}
	for i := r.tree.first(node); i != none; i = r.tree.nodes[i].next {
		if !r.done[i] {
			if err := r.graft(i); err != nil {
				return err
			}
		}
	}
	return r.check(-1)
}

// choose marks the oneof of f, which is set, and reports whether no other
// field of it is.
func (r *reader) choose(m *descriptor.Message, f *descriptor.Field) bool {
	if f.Oneof() < 0 {
		return true
	}
	mark := &r.marked[m.Len()+f.Oneof()]
	if *mark {
		return false
	}
	*mark = true
	return true
}

// unmark clears the marks of f and of its oneof.
func (r *reader) unmark(m *descriptor.Message, f *descriptor.Field) {
	r.marked[f.Index()] = false
	if f.Oneof() >= 0 {
		r.marked[m.Len()+f.Oneof()] = false
	}
}

// second returns the error of f, the second field of its oneof that is set.
func (r *reader) second(m *descriptor.Message, f *descriptor.Field, offset int) error {
	r.at(place{field: f})
	return r.fail(Mismatch, offset, "is the second field of oneof "+descriptor.Quote(m.Oneof(f.Oneof()))+", which holds one")
}

// lacks returns the error of a message of type m that lacks a required field.
// Its fields are marked, those too that the object has without a value.
func (r *reader) lacks(m *descriptor.Message, base int, node int32) error {
	for _, s := range r.seen[base:] {
		r.marked[s.field.Index()] = s.set
	}
	for i := r.tree.first(node); i != none; i = r.tree.nodes[i].next {
		r.marked[r.tree.nodes[i].field.Index()] = true
	}
	for f := range m.Fields() {
		if f.Required() && !r.marked[f.Index()] {
			r.at(place{field: f})
			break
		}
	}
	return r.fail(Mismatch, -1, "is required, and is not set")
}

// field reads the value that begins with v as that of field f, and appends the
// records of the field. It returns false when the value leaves the field
// unset. node is the field in the tree, or none.
func (r *reader) field(f *descriptor.Field, v jsonval.Token, node int32) (set bool, err error) {
	switch {
	case v.Kind == jsonval.KindNull && (f.Repeated() || !isNull(f)):
		return false, nil
	case f.Map():
		return true, r.entries(f, v)
	case f.Repeated():
		return true, r.list(f, v)
	}
	start := r.size()
	r.tag(f)
	if f.IsMessage() {
		return true, r.embedded(f, v, node)
	}
	value := r.size()
	zero, known, err := r.scalar(f, v)
	switch {
	case err != nil:
		return false, err
	case !known:
		r.cut(start)
		return false, nil
	case node != none:
		if !bytes.Equal(r.out.Bytes()[value:], r.tree.bytes(node)) {
			return false, r.mismatch(v, "has another value in the path")
		}
		r.done[node] = true
	}
	if zero && !f.Presence() {
		r.cut(start)
	}
	return true, r.check(v.Offset)
}

// embedded reads the value that begins with v as the message of f, whose tag
// is written.
func (r *reader) embedded(f *descriptor.Field, v jsonval.Token, node int32) error {
	if node != none {
		r.done[node] = true
	}
	if f.Kind() == protoreflect.GroupKind {
		if err := r.message(f.Message(), v, node); err != nil {
			return err
		}
		r.key(protowire.Number(f.Number()), protowire.EndGroupType)
		return r.check(v.Offset)
	}
	start := r.begin()
	if err := r.message(f.Message(), v, node); err != nil {
		return err
	}
	r.end(start)
	return r.check(v.Offset)
}

// list reads the value that begins with v as the elements of f.
func (r *reader) list(f *descriptor.Field, v jsonval.Token) error {
	if v.Kind != jsonval.KindArrayStart {
		return r.mismatch(v, "is no list")
	}
	before, content := r.size(), 0
	if f.Packed() {
		r.key(protowire.Number(f.Number()), protowire.BytesType)
		content = r.begin()
	}
	for i := 0; ; i++ {
		t := r.token()
		if t.Kind == jsonval.KindArrayEnd {
			break
		}
		r.at(place{index: i})
		if err := r.single(f, t, f.Packed()); err != nil {
			return err
		}
		r.back()
	}
	switch {
	case !f.Packed():
	case r.size() == content+1:
		r.cut(before)
	default:
		r.end(content)
	}
	return r.check(v.Offset)
}

// single reads the value that begins with t as an element of f. packed says
// that it has no tag. The name of an enum value that is not known leaves it
// out, unless that is an error.
func (r *reader) single(f *descriptor.Field, t jsonval.Token, packed bool) error {
	if t.Kind == jsonval.KindNull && !isNull(f) {
		return r.mismatch(t, "is null, which stands for a field that is not set")
	}
	start := r.size()
	if !packed {
		r.tag(f)
	}
	if f.IsMessage() {
		return r.embedded(f, t, none)
	}
	_, known, err := r.scalar(f, t)
	if err != nil {
		return err
	}
	if !known {
		r.cut(start)
	}
	return r.check(t.Offset)
}

// entries reads the value that begins with v as the entries of the map f.
func (r *reader) entries(f *descriptor.Field, v jsonval.Token) error {
	if v.Kind != jsonval.KindObjectStart {
		return r.mismatch(v, "is no object")
	}
	key, value := f.MapKey(), f.MapValue()
	for i := 0; ; i++ {
		t := r.token()
		if t.Kind != jsonval.KindName {
			return nil
		}
		r.at(place{index: i, entry: true})
		before := r.size()
		r.tag(f)
		start := r.begin()
		r.tag(key)
		if err := r.entryKey(key, t); err != nil {
			return err
		}
		content := r.size()
		if err := r.single(value, r.token(), false); err != nil {
			return err
		}
		if r.size() == content {
			// The value is the name of an enum value that is not known.
			r.cut(before)
		} else {
			r.end(start)
		}
		if err := r.check(t.Offset); err != nil {
			return err
		}
		r.back()
	}
}

// entryKey reads the name t as the key f of a map entry.
func (r *reader) entryKey(f *descriptor.Field, t jsonval.Token) error {
	if f.Kind() == protoreflect.StringKind {
		return r.quoted(t)
	}
	s, err := r.string(t)
	if err != nil {
		return err
	}
	if f.Kind() == protoreflect.BoolKind {
		yes := string(s) == "true"
		if !yes && string(s) != "false" {
			return r.mismatch(t, "has a key that is neither true nor false")
		}
		r.varint(protowire.EncodeBool(yes))
		return nil
	}
	// A key has one spelling, so that no two members are one entry.
	if !canonical(s) {
		return r.mismatch(t, "has a key that is no integer in decimal digits")
	}
	v, problem := integerOf(s, f.Kind())
	if problem != "" {
		return r.mismatch(t, "has a key that "+problem)
	}
	r.number(f.Kind(), v)
	return nil
}

// canonical reports whether s is the shortest decimal form of an integer.
func canonical(s []byte) bool {
	if string(s) == "0" {
		return true
	}
	if len(s) > 0 && s[0] == '-' {
		s = s[1:]
	}
	if len(s) == 0 || s[0] == '0' {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// scalar reads the value t as a scalar or an enum value of the kind of f, and
// appends it without its tag. zero is set for the default value of a field
// without presence. known is false for the name of an enum value that is not
// known, when that is no error.
func (r *reader) scalar(f *descriptor.Field, t jsonval.Token) (zero, known bool, err error) {
	var v uint64
	var problem string
	k := f.Kind()
	switch k {
	case protoreflect.StringKind, protoreflect.BytesKind:
		if t.Kind != jsonval.KindString {
			return false, false, r.mismatch(t, "is no string")
		}
		start := r.size()
		if k == protoreflect.StringKind {
			err = r.quoted(t)
		} else {
			err = r.bytes(t, true)
		}
		return r.size() == start+1, true, err
	case protoreflect.BoolKind:
		if t.Kind != jsonval.KindTrue && t.Kind != jsonval.KindFalse {
			return false, false, r.mismatch(t, "is neither true nor false")
		}
		v = protowire.EncodeBool(t.Kind == jsonval.KindTrue)
	case protoreflect.EnumKind:
		switch t.Kind {
		case jsonval.KindNumber:
			v, problem = integerOf(r.scan.Bytes(t), k)
		case jsonval.KindString:
			name, err := r.string(t)
			if err != nil {
				return false, false, err
			}
			n, ok := f.Enum().ValueNumber(name)
			if !ok {
				if r.unknown == Ignore {
					return false, false, nil
				}
				problem = "is no name of a value of enum " + descriptor.Quote(f.Enum().Name())
			}
			v = signed(n)
		case jsonval.KindNull:
		default:
			problem = "is neither the name nor the number of an enum value"
		}
	default:
		switch {
		case t.Kind == jsonval.KindString:
			var s []byte
			if s, err = r.string(t); err == nil {
				v, problem, err = r.numberOf(s, k)
			}
		case t.Kind != jsonval.KindNumber:
			problem = "is no number"
		case isFloat(k):
			v, problem, err = r.floatOf(r.scan.Bytes(t), k)
		default:
			v, problem = integerOf(r.scan.Bytes(t), k)
		}
	}
	switch {
	case err != nil:
		return false, false, err
	case problem != "":
		return false, false, r.mismatch(t, problem)
	}
	r.number(k, v)
	return v == 0, true, nil
}

// bytes appends the bytes whose base64 text the string t is, and with length their
// length before them.
func (r *reader) bytes(t jsonval.Token, length bool) error {
	s, err := r.string(t)
	if err != nil {
		return err
	}
	return r.base64(s, t.Offset, length)
}

// quoted appends the value of a name or a string and its length.
func (r *reader) quoted(t jsonval.Token) error {
	s := r.text[t.Offset+1 : t.End-1]
	if !t.Escaped {
		return r.data(s, t.Offset)
	}
	start, n := r.begin(), jsonval.UnescapedLen(s)
	if !r.room(n) {
		return r.tooLarge(t.Offset)
	}
	if out, ok := r.out.Spare(n); ok {
		r.out.Set(jsonval.AppendUnescaped(out, s))
	}
	r.end(start)
	return r.check(t.Offset)
}

// data appends s and its length.
func (c *conversion) data(s []byte, offset int) error {
	c.varint(uint64(len(s)))
	if !c.room(len(s)) {
		return c.tooLarge(offset)
	}
	c.out.Append(s)
	return c.out.Err()
}

// base64 appends the bytes whose base64 text is s, and with length their
// length before them. The text is in the standard alphabet or in that of URLs,
// with its padding or without (https://www.rfc-editor.org/rfc/rfc4648).
func (c *conversion) base64(s []byte, offset int, length bool) error {
	const msg = "is no base64 text"
	if len(s)%4 == 0 {
		for range 2 {
			s = bytes.TrimSuffix(s, []byte("="))
		}
	}
	alphabet := base64.RawStdEncoding
	if bytes.ContainsAny(s, "-_") {
		alphabet = base64.RawURLEncoding
	}
	// The decoder would pass over a line break.
	if bytes.ContainsAny(s, "\r\n") {
		return c.fail(Mismatch, offset, msg)
	}
	n := alphabet.DecodedLen(len(s))
	if length {
		c.varint(uint64(n)) //nolint:gosec // G115: a length.
	}
	if !c.room(n) {
		return c.tooLarge(offset)
	}
	out, ok := c.out.Spare(n)
	if !ok {
		return c.out.Err()
	}
	out, err := alphabet.AppendDecode(out, s)
	if c.out.Set(out); err != nil {
		return c.fail(Mismatch, offset, msg)
	}
	return nil
}
