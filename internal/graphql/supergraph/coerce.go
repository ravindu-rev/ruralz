// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"errors"
	"math"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The messages of a request whose variables do not fit its operation.
const (
	messageVariables     = "the variables are no JSON object"
	messageVariable      = "a variable has a value that its type does not take"
	messageVariableNull  = "a variable is null, and its type or a place it stands in takes a value"
	messageVariableGiven = "a variable that the operation requires has no value"
)

// coerce reads the JSON object raw of a request's variables, nil for none,
// and keeps those the operation declares as values of their types, the
// default for one the request leaves out (GraphQL specification, September
// 2025, "Coercing Variable Values"). A variable that has neither a value nor
// a default is not among them. Members of raw that the operation does not
// declare say nothing. Its error is a *graphql.Error or the budget's.
func (c *checker) coerce(raw []byte) error {
	defs := c.o.Definition.Variables
	defer c.scan.Reset(nil, jsonval.ScanOptions{})
	if !c.members(raw) {
		return c.refuse(c.o.Definition.Offset, messageVariables)
	}
	c.values = newValues(c.budget, &c.mem)
	w := &c.values.out
	for i := range defs {
		def := &defs[i]
		of := c.variables[def.Name]
		text := of.given
		of.given = nil
		if text == nil && def.Default == nil {
			if def.Type.NonNull {
				return c.refuse(def.Offset, messageVariableGiven)
			}
			continue
		}
		c.values.open(def.Name)
		ok := false
		if text != nil {
			ok = c.variable(w, text, def)
		} else {
			ok = c.literal(w, def.Default, def.Type)
		}
		switch {
		case w.err() != nil:
			return w.err()
		case !ok:
			return c.refuse(def.Offset, messageVariable)
		default:
		}
		c.values.close()
	}
	return c.mem.failure()
}

// scanner returns the scanner of c on text, which it reads until the next call.
func (c *checker) scanner(text []byte) *jsonval.Scanner {
	c.scan.Reset(text, jsonval.ScanOptions{Budget: &c.mem})
	return &c.scan
}

// reads reports whether err, that of a scanner, says that there is a token. One of
// the budget is no fault of the text.
func (c *checker) reads(err error) bool {
	if wrong := (*jsonval.Error)(nil); err != nil && !errors.As(err, &wrong) {
		c.mem.fail(err)
	}
	return err == nil
}

// stringOf returns what the string or the name t reads as that s has read. It is
// valid until the next call.
func (c *checker) stringOf(s *jsonval.Scanner, t jsonval.Token) []byte {
	raw := s.Bytes(t)
	raw = raw[1 : len(raw)-1]
	if !t.Escaped {
		return raw
	}
	c.scratch.Clear()
	c.scratch.Extend(jsonval.UnescapedLen(raw), func(dst []byte) ([]byte, error) { return jsonval.AppendUnescaped(dst, raw), nil })
	return c.scratched()
}

// variable writes the JSON text that the request gives the variable def, and
// reports whether it is a value of its type.
func (c *checker) variable(w *output, text []byte, def *syntax.VariableDefinition) bool {
	s := c.scanner(text)
	t, err := s.Next()
	if !c.reads(err) {
		return false
	}
	if t.Kind == jsonval.KindNull && def.Type.NonNull {
		w.fail(c.refuse(def.Offset, messageVariableNull))
		return false
	}
	return c.json(w, s, t, def.Type)
}

// members has each variable of the operation know its text in the JSON object raw,
// and reports whether raw is one; a nil raw is an empty one.
func (c *checker) members(raw []byte) bool {
	if raw == nil {
		return true
	}
	s := c.scanner(raw)
	if t, err := s.Next(); !c.reads(err) || t.Kind != jsonval.KindObjectStart {
		return false
	}
	for {
		t, err := s.Next()
		if !c.reads(err) {
			return false
		}
		if t.Kind == jsonval.KindObjectEnd {
			return true
		}
		of := c.variables[string(c.stringOf(s, t))]
		if t, err = s.Next(); !c.reads(err) {
			return false
		}
		text, ok := c.valueText(s, t)
		if !ok {
			return false
		}
		if of != nil {
			of.given = text
		}
	}
}

// json writes the JSON value whose first token t was read from s as a value
// of the type typ, and reports whether it is one and was written whole. One
// value stands for a list of it, a whole number for an ID and a Float, and
// 1.0 for an Int.
func (c *checker) json(w *output, s *jsonval.Scanner, t jsonval.Token, typ *syntax.Type) bool {
	if t.Kind == jsonval.KindNull {
		w.text("null")
		return !typ.NonNull && w.err() == nil
	}
	if typ.Elem != nil {
		return c.jsonList(w, s, t, typ.Elem)
	}
	named := c.schema.types[typ.Name]
	switch {
	case named.def.Kind == syntax.InputDefinition:
		return c.jsonObject(w, s, t, named)
	case named.def.Kind == syntax.EnumDefinition:
		if t.Kind != jsonval.KindString || !named.values[string(c.stringOf(s, t))] {
			return false
		}
		w.bytes(s.Bytes(t))
	case !builtin(typ.Name):
		if !c.compact(w, s, t) {
			return false
		}
	default:
		if !jsonScalar(w, s, t, typ.Name) {
			return false
		}
	}
	return w.err() == nil
}

// jsonList is json for a list of values of the type elem.
func (c *checker) jsonList(w *output, s *jsonval.Scanner, t jsonval.Token, elem *syntax.Type) bool {
	w.text("[")
	if t.Kind != jsonval.KindArrayStart {
		ok := c.json(w, s, t, elem)
		w.text("]")
		return ok && w.err() == nil
	}
	for i := 0; ; i++ {
		t, err := s.Next()
		if !c.reads(err) {
			return false
		}
		if t.Kind == jsonval.KindArrayEnd {
			w.text("]")
			return w.err() == nil
		}
		if i > 0 {
			w.text(",")
		}
		if !c.json(w, s, t, elem) {
			return false
		}
	}
}

// jsonObject is json for an input object of the type of.
func (c *checker) jsonObject(w *output, s *jsonval.Scanner, t jsonval.Token, of *typ) bool {
	if t.Kind != jsonval.KindObjectStart {
		return false
	}
	w.text("{")
	needed := 0
	for i := 0; ; i++ {
		t, err := s.Next()
		if !c.reads(err) {
			return false
		}
		if t.Kind == jsonval.KindObjectEnd {
			w.text("}")
			return needed == of.required && (!of.oneOf || i == 1) && w.err() == nil
		}
		def := of.fields[string(c.stringOf(s, t))]
		if def == nil {
			return false
		}
		if required(def) {
			needed++
		}
		w.member(i, def.Name)
		if t, err = s.Next(); !c.reads(err) || of.oneOf && t.Kind == jsonval.KindNull {
			return false
		}
		if !c.json(w, s, t, def.Type) {
			return false
		}
	}
}

// member writes the name of the i-th member of a JSON object, a GraphQL name.
func (o *output) member(i int, name string) {
	if i > 0 {
		o.text(",")
	}
	o.text(`"`)
	o.text(name)
	o.text(`":`)
}

// jsonScalar is json for the scalar of GraphQL called name.
func jsonScalar(w *output, s *jsonval.Scanner, t jsonval.Token, name string) bool {
	switch {
	case name == "Boolean":
		w.bytes(s.Bytes(t))
		return t.Kind == jsonval.KindTrue || t.Kind == jsonval.KindFalse
	case t.Kind == jsonval.KindString:
		if name != "String" && name != "ID" {
			return false
		}
		w.quoted(s.Bytes(t), t.Escaped)
		return true
	case t.Kind != jsonval.KindNumber:
		return false
	default:
	}
	number := s.Bytes(t)
	switch name {
	case "Int":
		n, ok := jsonval.Double(number)
		if !ok || n != math.Trunc(n) || n < math.MinInt32 || n > math.MaxInt32 {
			return false
		}
		w.text(strconv.FormatInt(int64(n), 10))
		return true
	case "Float":
		w.bytes(number)
		return finite(number)
	case "ID":
		id, ok := whole(number)
		w.str(id)
		return ok
	default:
		return false
	}
}

// int64Len is how long the number of 64 bits with the longest text is.
const int64Len = len("-9223372036854775808")

// whole returns the whole number that the JSON number text is without a
// point and an exponent, and whether it is one that a reader of 64-bit
// numbers takes for the same.
func whole(text []byte) (string, bool) {
	if len(text) <= int64Len {
		if _, err := strconv.ParseInt(string(text), 10, 64); err == nil {
			return string(text), true
		}
	}
	n, ok := jsonval.Double(text)
	if !ok || n != math.Trunc(n) || math.Abs(n) > jsonval.MaxSafeInteger {
		return "", false
	}
	return strconv.FormatInt(int64(n), 10), true
}

// compact writes the value whose first token t was read from s as it is,
// without spaces, and reports whether it is one: what a scalar of the graph
// takes is for its subgraph to say. It counts the spaces and the longer
// escapes of the value too.
func (c *checker) compact(w *output, s *jsonval.Scanner, t jsonval.Token) bool {
	text, ok := c.valueText(s, t)
	if !ok || !w.count(len(text)) {
		return false
	}
	ok = false
	w.buf.Extend(len(text), func(dst []byte) ([]byte, error) {
		compactor := jsonval.Compactor{Options: jsonval.ScanOptions{Budget: &c.mem}}
		dst, err := compactor.Append(dst, text)
		ok = c.reads(err)
		return dst, nil
	})
	return ok
}

// valueText returns the text of the value whose first token t was read from
// s, and leaves s behind it.
func (c *checker) valueText(s *jsonval.Scanner, t jsonval.Token) ([]byte, bool) {
	if t.Kind == jsonval.KindObjectStart || t.Kind == jsonval.KindArrayStart {
		for outside := s.Depth() - 1; s.Depth() > outside; {
			if _, err := s.Next(); !c.reads(err) {
				return nil, false
			}
		}
	}
	return s.Bytes(jsonval.Token{Offset: t.Offset, End: s.Offset()}), true
}

// literal writes the value v of a document, which is valid where the schema
// takes one of the type t, as JSON, with the variables of the request in
// their places. It returns false and writes nothing for a variable that has
// no value: what that stands in is then left out. A nil t is for what lies
// within a scalar of the graph. A variable that is null in a place without
// null ends w with the refusal.
func (c *checker) literal(w *output, v *syntax.Value, t *syntax.Type) bool {
	switch v.Kind {
	case syntax.VariableValue:
		text, ok := c.values.get(v.Text)
		if ok && t != nil && t.NonNull && string(text) == "null" {
			w.fail(c.refuse(v.Offset, messageVariableNull))
		}
		if w.count(len(text)) {
			// The value is often in the text that w writes, which moves to where
			// there is room.
			w.buf.Grow(len(text))
			text, _ = c.values.get(v.Text)
			w.buf.Append(text)
		}
		return ok
	case syntax.NullValue:
		w.text("null")
		return true
	default:
	}
	if t != nil && t.Elem != nil {
		if v.Kind == syntax.ListValue {
			c.literalList(w, v, t.Elem)
			return true
		}
		// One value stands for the list of it.
		w.text("[")
		c.literal(w, v, t.Elem)
		w.text("]")
		return true
	}
	switch v.Kind {
	case syntax.ListValue:
		c.literalList(w, v, nil)
	case syntax.ObjectValue:
		c.literalObject(w, v, t)
	case syntax.StringValue, syntax.EnumValue:
		w.str(v.Text)
	default:
		if t != nil && t.Name == "ID" {
			w.str(v.Text)
		} else {
			w.text(v.Text)
		}
	}
	return true
}

// literalList is literal for the list v of values of the type elem. An
// element without a value is null.
func (c *checker) literalList(w *output, v *syntax.Value, elem *syntax.Type) {
	w.text("[")
	for i := 0; i < len(v.List) && w.err() == nil; i++ {
		if i > 0 {
			w.text(",")
		}
		if !c.literal(w, &v.List[i], elem) {
			w.text("null")
		}
	}
	w.text("]")
}

// literalObject is literal for the object v of the type t. A field without a
// value is left out.
func (c *checker) literalObject(w *output, v *syntax.Value, t *syntax.Type) {
	var fields map[string]*syntax.FieldDefinition
	if t != nil {
		fields = c.schema.types[t.Name].fields
	}
	w.text("{")
	n := 0
	for i := 0; i < len(v.Fields) && w.err() == nil; i++ {
		f := &v.Fields[i]
		if f.Value.Kind == syntax.VariableValue {
			if _, ok := c.values.get(f.Value.Text); !ok {
				continue
			}
		}
		var of *syntax.Type
		if def := fields[f.Name]; def != nil {
			of = def.Type
		}
		w.member(n, f.Name)
		c.literal(w, &f.Value, of)
		n++
	}
	w.text("}")
}
