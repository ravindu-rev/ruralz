// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import "strings"

// writer writes the tokens of a document. A tight one leaves out every space
// the grammar can do without; a loose one writes a document to be read.
type writer struct {
	buf   []byte
	loose bool
	// count has the writer count the bytes in size and write none of them.
	count bool
	size  int
	// word is set after a name, a number or a string, which needs a space
	// before another one and before a spread.
	word bool
}

// add writes s as it is.
func (w *writer) add(s string) {
	if w.count {
		w.size += len(s)
		return
	}
	w.buf = append(w.buf, s...)
}

// apart writes the space between two words.
func (w *writer) apart() {
	if w.word {
		w.add(" ")
	}
}

// punct writes a punctuator other than a spread.
func (w *writer) punct(s string) {
	w.add(s)
	w.word = false
}

// spread writes a spread.
func (w *writer) spread() {
	w.apart()
	w.punct("...")
}

// text writes a name or a number.
func (w *writer) text(s string) {
	w.apart()
	w.add(s)
	w.word = true
}

// str writes a string.
func (w *writer) str(s string) {
	w.apart()
	if w.count {
		w.size += stringLen(s)
	} else {
		w.buf = AppendString(w.buf, s)
	}
	w.word = true
}

// space writes a space in a loose document, where a tight one has none.
func (w *writer) space() {
	if w.loose {
		w.punct(" ")
	}
}

// AppendOperation appends the canonical text of op and of the fragments fs,
// in their order: the tokens of the grammar with one space between two names,
// numbers or strings and between one of them and a spread, and no other. An
// operation always has its type, even one the document writes without, a
// string is written between single quotes, a block string too, and a number
// with an exponent has a point.
func AppendOperation(dst []byte, op *Operation, fs []*Fragment) []byte {
	w := writer{buf: dst}
	w.operation(op, fs)
	return w.buf
}

// OperationLen returns how many bytes AppendOperation appends for op and fs.
func OperationLen(op *Operation, fs []*Fragment) int {
	w := writer{count: true}
	w.operation(op, fs)
	return w.size
}

// operation writes an operation and the fragments fs.
func (w *writer) operation(op *Operation, fs []*Fragment) {
	w.text(string(op.Type))
	if op.Name != "" {
		w.text(op.Name)
	}
	if len(op.Variables) > 0 {
		w.punct("(")
		for i := range op.Variables {
			v := &op.Variables[i]
			w.punct("$")
			w.text(v.Name)
			w.punct(":")
			w.typeRef(v.Type)
			w.defaultValue(v.Default)
			w.directives(v.Directives)
		}
		w.punct(")")
	}
	w.directives(op.Directives)
	w.selections(op.Selections)
	for _, f := range fs {
		w.text("fragment")
		w.text(f.Name)
		w.text("on")
		w.text(f.On)
		w.directives(f.Directives)
		w.selections(f.Selections)
	}
}

// selections writes a selection set.
func (w *writer) selections(ss []Selection) {
	w.punct("{")
	for i := range ss {
		s := &ss[i]
		switch s.Kind {
		case Field:
			if s.Alias != "" {
				w.text(s.Alias)
				w.punct(":")
			}
			w.text(s.Name)
			w.arguments(s.Arguments)
		case Spread:
			w.spread()
			w.text(s.Name)
		default:
			w.spread()
			if s.Name != "" {
				w.text("on")
				w.text(s.Name)
			}
		}
		w.directives(s.Directives)
		if len(s.Selections) > 0 {
			w.selections(s.Selections)
		}
	}
	w.punct("}")
}

// typeRef writes a type reference.
func (w *writer) typeRef(t *Type) {
	if t.Elem != nil {
		w.punct("[")
		w.typeRef(t.Elem)
		w.punct("]")
	} else {
		w.text(t.Name)
	}
	if t.NonNull {
		w.punct("!")
	}
}

// defaultValue writes a default value, if there is one.
func (w *writer) defaultValue(v *Value) {
	if v == nil {
		return
	}
	w.space()
	w.punct("=")
	w.space()
	w.value(v)
}

// directives writes the directives ds.
func (w *writer) directives(ds []Directive) {
	for i := range ds {
		w.space()
		w.punct("@")
		w.text(ds[i].Name)
		w.arguments(ds[i].Arguments)
	}
}

// arguments writes arguments between parentheses, if there are any.
func (w *writer) arguments(as []Argument) {
	if len(as) == 0 {
		return
	}
	w.punct("(")
	w.members(as)
	w.punct(")")
}

// members writes names with their values.
func (w *writer) members(as []Argument) {
	for i := range as {
		w.comma(i)
		w.text(as[i].Name)
		w.punct(":")
		w.space()
		w.value(&as[i].Value)
	}
}

// comma writes, in a loose document, what stands before the i-th thing of a
// list.
func (w *writer) comma(i int) {
	if w.loose && i > 0 {
		w.punct(", ")
	}
}

// value writes a value.
func (w *writer) value(v *Value) {
	switch v.Kind {
	case NullValue:
		w.text("null")
	case VariableValue:
		w.punct("$")
		w.text(v.Text)
	case StringValue:
		w.str(v.Text)
	case FloatValue:
		w.float(v.Text)
	case ListValue:
		w.punct("[")
		for i := range v.List {
			w.comma(i)
			w.value(&v.List[i])
		}
		w.punct("]")
	case ObjectValue:
		w.punct("{")
		w.members(v.Fields)
		w.punct("}")
	default:
		w.text(v.Text)
	}
}

// float writes the number lit, which has a point, an exponent or both. One
// without a point gets it with a zero after it, since the engine that plans
// operations does not read 2e-3 and reads 2.0e-3.
func (w *writer) float(lit string) {
	i := strings.IndexAny(lit, ".eE")
	w.text(lit[:i])
	if lit[i] != '.' {
		w.add(".0")
	}
	w.add(lit[i:])
}

// AppendString appends s as a string value on one line: a quote, a backslash
// and the control characters as escapes, every other character as it is.
func AppendString(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := range len(s) {
		c := s[i]
		if c >= ' ' && c != '"' && c != '\\' {
			continue
		}
		dst = append(dst, s[start:i]...)
		start = i + 1
		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\b':
			dst = append(dst, `\b`...)
		case '\f':
			dst = append(dst, `\f`...)
		case '\n':
			dst = append(dst, `\n`...)
		case '\r':
			dst = append(dst, `\r`...)
		case '\t':
			dst = append(dst, `\t`...)
		default:
			dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xF])
		}
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// stringLen returns how many bytes AppendString appends for s.
func stringLen(s string) int {
	n := len(`""`) + len(s)
	for i := range len(s) {
		switch c := s[i]; {
		case c == '"', c == '\\', c == '\b', c == '\f', c == '\n', c == '\r', c == '\t':
			n++
		case c < ' ':
			n += len(`\u0000`) - 1
		default:
		}
	}
	return n
}

// AppendValue appends v as a document writes it, with a comma and a space
// between the values of a list and the fields of an input object.
func AppendValue(dst []byte, v *Value) []byte {
	w := writer{buf: dst, loose: true}
	w.value(v)
	return w.buf
}

// ValueLen returns how many bytes AppendValue appends for v.
func ValueLen(v *Value) int {
	w := writer{loose: true, count: true}
	w.value(v)
	return w.size
}

// AppendType appends t as a document writes it.
func AppendType(dst []byte, t *Type) []byte {
	w := writer{buf: dst}
	w.typeRef(t)
	return w.buf
}

// AppendSchema appends the type system document of the definitions ds, one
// definition, field and enum value to a line.
func AppendSchema(dst []byte, ds []Definition) []byte {
	w := writer{buf: dst, loose: true}
	for i := range ds {
		w.definition(&ds[i])
		w.punct("\n")
	}
	return w.buf
}

// describe writes a description on a line of its own, before what indent
// stands before.
func (w *writer) describe(text, indent string) {
	if text == "" {
		return
	}
	w.str(text)
	w.punct("\n" + indent)
}

// definition writes one definition.
func (w *writer) definition(d *Definition) {
	w.describe(d.Description, "")
	if d.Extend {
		w.text("extend")
	}
	switch d.Kind {
	case SchemaDefinition:
		w.text("schema")
	case ScalarDefinition:
		w.text("scalar")
	case ObjectDefinition:
		w.text("type")
	case InterfaceDefinition:
		w.text("interface")
	case UnionDefinition:
		w.text("union")
	case EnumDefinition:
		w.text("enum")
	case InputDefinition:
		w.text("input")
	default:
		w.directiveDefinition(d)
		return
	}
	if d.Name != "" {
		w.text(d.Name)
	}
	if len(d.Interfaces) > 0 {
		w.text("implements")
		w.space()
		w.names(d.Interfaces, " & ")
	}
	w.directives(d.Directives)
	if len(d.Members) > 0 {
		w.punct(" = ")
		w.names(d.Members, " | ")
	}
	if len(d.Fields)+len(d.Values)+len(d.Roots) == 0 {
		return
	}
	w.punct(" {\n")
	for i := range d.Fields {
		w.punct("  ")
		w.field(&d.Fields[i], "  ")
		w.punct("\n")
	}
	for i := range d.Values {
		v := &d.Values[i]
		w.punct("  ")
		w.describe(v.Description, "  ")
		w.text(v.Name)
		w.directives(v.Directives)
		w.punct("\n")
	}
	for _, r := range d.Roots {
		w.punct("  ")
		w.text(string(r.Operation))
		w.punct(": ")
		w.text(r.Type)
		w.punct("\n")
	}
	w.punct("}")
}

// directiveDefinition writes the definition of a directive after its
// description.
func (w *writer) directiveDefinition(d *Definition) {
	w.text("directive")
	w.punct(" @")
	w.text(d.Name)
	w.inputs(d.Arguments)
	if d.Repeatable {
		w.space()
		w.text("repeatable")
	}
	w.space()
	w.text("on")
	w.space()
	for i, l := range d.Locations {
		if i > 0 {
			w.punct(" | ")
		}
		w.text(l)
	}
}

// names writes ns with separator between them.
func (w *writer) names(ns []NamedType, separator string) {
	for i := range ns {
		if i > 0 {
			w.punct(separator)
		}
		w.text(ns[i].Name)
	}
}

// field writes the definition of a field or an argument.
func (w *writer) field(f *FieldDefinition, indent string) {
	w.describe(f.Description, indent)
	w.text(f.Name)
	w.inputs(f.Arguments)
	w.punct(": ")
	w.typeRef(f.Type)
	w.defaultValue(f.Default)
	w.directives(f.Directives)
}

// inputs writes the definitions of arguments between parentheses, if there
// are any. A description of one stands on the line of its name.
func (w *writer) inputs(fs []FieldDefinition) {
	if len(fs) == 0 {
		return
	}
	w.punct("(")
	for i := range fs {
		w.comma(i)
		if d := fs[i].Description; d != "" {
			w.str(d)
			w.space()
		}
		f := fs[i]
		f.Description = ""
		w.field(&f, "")
	}
	w.punct(")")
}
