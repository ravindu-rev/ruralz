// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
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
	given, ok := c.members(raw)
	if !ok {
		return c.refuse(c.o.Definition.Offset, messageVariables)
	}
	c.values = newValues(c.budget)
	w := &c.values.out
	for i := range defs {
		def := &defs[i]
		text, ok := given[def.Name]
		if !ok && def.Default == nil {
			if def.Type.NonNull {
				return c.refuse(def.Offset, messageVariableGiven)
			}
			continue
		}
		c.values.open(def.Name)
		if ok {
			ok = c.variable(w, text, def)
		} else {
			ok = c.literal(w, def.Default, def.Type)
		}
		switch {
		case w.err != nil:
			return w.err
		case !ok:
			return c.refuse(def.Offset, messageVariable)
		default:
		}
		c.values.close()
	}
	return nil
}

// variable writes the JSON text that the request gives the variable def, and
// reports whether it is a value of its type.
func (c *checker) variable(w *output, text []byte, def *syntax.VariableDefinition) bool {
	s := jsonval.NewScanner(text, jsonval.ScanOptions{})
	t, err := s.Next()
	if err != nil {
		return false
	}
	if t.Kind == jsonval.KindNull && def.Type.NonNull {
		w.fail(c.refuse(def.Offset, messageVariableNull))
		return false
	}
	return c.json(w, s, t, def.Type)
}

// members returns the texts of the members of the JSON object raw that are
// variables of the operation, and whether raw is one; a nil raw is an empty
// one.
func (c *checker) members(raw []byte) (map[string][]byte, bool) {
	if raw == nil {
		return nil, true
	}
	out := make(map[string][]byte, len(c.variables))
	s := jsonval.NewScanner(raw, jsonval.ScanOptions{})
	if t, err := s.Next(); err != nil || t.Kind != jsonval.KindObjectStart {
		return nil, false
	}
	for {
		t, err := s.Next()
		if err != nil {
			return nil, false
		}
		if t.Kind == jsonval.KindObjectEnd {
			return out, true
		}
		name := s.Text(t)
		if t, err = s.Next(); err != nil {
			return nil, false
		}
		text, ok := valueText(s, t)
		if !ok {
			return nil, false
		}
		if c.variables[name] != nil {
			out[name] = text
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
		return !typ.NonNull && w.err == nil
	}
	if typ.Elem != nil {
		return c.jsonList(w, s, t, typ.Elem)
	}
	named := c.schema.types[typ.Name]
	switch {
	case named.def.Kind == syntax.InputDefinition:
		return c.jsonObject(w, s, t, named)
	case named.def.Kind == syntax.EnumDefinition:
		if t.Kind != jsonval.KindString || !named.values[s.Text(t)] {
			return false
		}
		w.bytes(s.Bytes(t))
	case !builtin(typ.Name):
		if !compact(w, s, t) {
			return false
		}
	default:
		if !jsonScalar(w, s, t, typ.Name) {
			return false
		}
	}
	return w.err == nil
}

// jsonList is json for a list of values of the type elem.
func (c *checker) jsonList(w *output, s *jsonval.Scanner, t jsonval.Token, elem *syntax.Type) bool {
	w.text("[")
	if t.Kind != jsonval.KindArrayStart {
		ok := c.json(w, s, t, elem)
		w.text("]")
		return ok && w.err == nil
	}
	for i := 0; ; i++ {
		t, err := s.Next()
		if err != nil {
			return false
		}
		if t.Kind == jsonval.KindArrayEnd {
			w.text("]")
			return w.err == nil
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
		if err != nil {
			return false
		}
		if t.Kind == jsonval.KindObjectEnd {
			w.text("}")
			return needed == of.required && (!of.oneOf || i == 1) && w.err == nil
		}
		def := of.fields[s.Text(t)]
		if def == nil {
			return false
		}
		if required(def) {
			needed++
		}
		w.member(i, def.Name)
		if t, err = s.Next(); err != nil || of.oneOf && t.Kind == jsonval.KindNull {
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
		w.str(s.Text(t))
		return true
	case t.Kind != jsonval.KindNumber:
		return false
	default:
	}
	number := string(s.Bytes(t))
	switch name {
	case "Int":
		n, err := strconv.ParseFloat(number, 64)
		if err != nil || n != math.Trunc(n) || n < math.MinInt32 || n > math.MaxInt32 {
			return false
		}
		w.text(strconv.FormatInt(int64(n), 10))
		return true
	case "Float":
		w.text(number)
		return finite(number)
	case "ID":
		id, ok := whole(number)
		w.str(id)
		return ok
	default:
		return false
	}
}

// whole returns the whole number that the JSON number text is without a
// point and an exponent, and whether it is one that a reader of 64-bit
// numbers takes for the same.
func whole(text string) (string, bool) {
	if _, err := strconv.ParseInt(text, 10, 64); err == nil {
		return text, true
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || n != math.Trunc(n) || math.Abs(n) > jsonval.MaxSafeInteger {
		return "", false
	}
	return strconv.FormatInt(int64(n), 10), true
}

// compact writes the value whose first token t was read from s as it is,
// without spaces, and reports whether it is one: what a scalar of the graph
// takes is for its subgraph to say. It counts the spaces and the longer
// escapes of the value too.
func compact(w *output, s *jsonval.Scanner, t jsonval.Token) bool {
	text, ok := valueText(s, t)
	if !ok || !w.take(len(text)) {
		return false
	}
	var c jsonval.Compactor
	buf, err := c.Append(w.buf, text)
	if err != nil {
		return false
	}
	w.buf = buf
	return true
}

// valueText returns the text of the value whose first token t was read from
// s, and leaves s behind it.
func valueText(s *jsonval.Scanner, t jsonval.Token) ([]byte, bool) {
	if t.Kind == jsonval.KindObjectStart || t.Kind == jsonval.KindArrayStart {
		for outside := s.Depth() - 1; s.Depth() > outside; {
			if _, err := s.Next(); err != nil {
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
		w.bytes(text)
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
	for i := 0; i < len(v.List) && w.err == nil; i++ {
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
	for i := 0; i < len(v.Fields) && w.err == nil; i++ {
		f := &v.Fields[i]
		var of *syntax.Type
		if def := fields[f.Name]; def != nil {
			of = def.Type
		}
		before := len(w.buf)
		w.member(n, f.Name)
		if !c.literal(w, &f.Value, of) {
			w.buf = w.buf[:before]
			continue
		}
		n++
	}
	w.text("}")
}
