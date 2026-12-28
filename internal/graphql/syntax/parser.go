// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"strconv"
	"unicode/utf8"
)

// MaxNesting is how many levels the selection sets, the list and object
// values and the list types of a document may nest together
// (docs/architecture/07-multi-protocol.md "Reading a document").
const MaxNesting = 200

// indexed is the size from which the names of a list are compared through an
// index instead of with each other, so a long list costs no quadratic work.
const indexed = 16

// parser reads one document. tok is the token under the reader, which every
// method leaves at the first token it did not read.
type parser struct {
	lex   lexer
	tok   token
	depth int
	// selections is the stack of the selection sets under way, from which
	// each set is copied at its exact size once it is complete.
	selections []Selection
}

// start checks the text and reads the first token.
func (p *parser) start(src string, maxTokens int) error {
	if !utf8.ValidString(src) {
		off := 0
		for off < len(src) {
			r, n := utf8.DecodeRuneInString(src[off:])
			if r == utf8.RuneError && n == 1 {
				break
			}
			off += n
		}
		return fault(off, "the document is not valid UTF-8")
	}
	p.lex = lexer{src: src, max: maxTokens}
	return p.advance()
}

// advance reads the next token.
func (p *parser) advance() error {
	t, err := p.lex.next()
	if err != nil {
		return err
	}
	p.tok = t
	return nil
}

// want is the error of a token that is not what, a description of what the
// grammar has here.
func (p *parser) want(what string) error {
	return fault(p.tok.start, "expected "+what+", found "+p.tok.kind.String())
}

// expect reads one token of kind k.
func (p *parser) expect(k kind) error {
	if p.tok.kind != k {
		return p.want(k.String())
	}
	return p.advance()
}

// skip reads the next token if it is of kind k.
func (p *parser) skip(k kind) (bool, error) {
	if p.tok.kind != k {
		return false, nil
	}
	return true, p.advance()
}

// word returns the text of the current token, a name.
func (p *parser) word() string { return p.lex.src[p.tok.start:p.tok.end] }

// keyword reports whether the current token is the name w.
func (p *parser) keyword(w string) bool { return p.tok.kind == kName && p.word() == w }

// name reads one name.
func (p *parser) name() (string, error) {
	if p.tok.kind != kName {
		return "", p.want("a name")
	}
	n := p.word()
	return n, p.advance()
}

// enter goes one level down, which leave takes back.
func (p *parser) enter() error {
	if p.depth == MaxNesting {
		return fault(p.tok.start, "the document nests more than "+strconv.Itoa(MaxNesting)+" levels")
	}
	p.depth++
	return nil
}

func (p *parser) leave() { p.depth-- }

// ParseExecutable reads an executable document of at most maxTokens tokens,
// or of any number for 0. Its error is an *Error.
func ParseExecutable(src string, maxTokens int) (*Document, error) {
	var p parser
	if err := p.start(src, maxTokens); err != nil {
		return nil, err
	}
	d := &Document{Source: src}
	if p.tok.kind == kEOF {
		return nil, fault(p.tok.start, "the document is empty")
	}
	anonymous := -1
	for p.tok.kind != kEOF {
		at := p.tok.start
		described, err := p.description()
		if err != nil {
			return nil, err
		}
		switch {
		case p.keyword("query"), p.keyword("mutation"), p.keyword("subscription"), p.tok.kind == kBraceL && !described:
			op, err := p.operation()
			if err != nil {
				return nil, err
			}
			if op.Name == "" && anonymous < 0 {
				anonymous = op.Offset
			}
			d.Operations = append(d.Operations, op)
		case p.keyword("fragment"):
			f, err := p.fragment()
			if err != nil {
				return nil, err
			}
			d.Fragments = append(d.Fragments, f)
		case p.tok.kind == kName && isTypeSystem(p.word()):
			return nil, fault(p.tok.start, "the document holds a type system definition, and only operations and fragments run")
		case described:
			return nil, fault(at, "a description stands before something other than an operation or a fragment")
		default:
			return nil, p.want("an operation or a fragment")
		}
	}
	if anonymous >= 0 && len(d.Operations) > 1 {
		return nil, fault(anonymous, "an operation without a name stands beside another one")
	}
	if off, ok := repeated(len(d.Operations), func(i int) (string, int) { return d.Operations[i].Name, d.Operations[i].Offset }); ok {
		return nil, fault(off, "two operations have one name")
	}
	if off, ok := repeated(len(d.Fragments), func(i int) (string, int) { return d.Fragments[i].Name, d.Fragments[i].Offset }); ok {
		return nil, fault(off, "two fragments have one name")
	}
	return d, nil
}

// isTypeSystem reports whether w starts a type system definition.
func isTypeSystem(w string) bool {
	switch w {
	case "schema", "scalar", "type", "interface", "union", "enum", "input", "directive", "extend":
		return true
	default:
		return false
	}
}

// repeated returns the offset of the first of n named things whose name an
// earlier one has; thing returns the name and offset of each.
func repeated(n int, thing func(int) (string, int)) (int, bool) {
	if n < indexed {
		for i := 1; i < n; i++ {
			name, off := thing(i)
			for j := range i {
				if other, _ := thing(j); other == name {
					return off, true
				}
			}
		}
		return 0, false
	}
	seen := make(map[string]struct{}, n)
	for i := range n {
		name, off := thing(i)
		if _, ok := seen[name]; ok {
			return off, true
		}
		seen[name] = struct{}{}
	}
	return 0, false
}

// repeatedArgument is repeated for arguments and input object fields.
func repeatedArgument(as []Argument) (int, bool) {
	return repeated(len(as), func(i int) (string, int) { return as[i].Name, as[i].Offset })
}

// description reads the description before a definition, which says nothing
// to a service, and reports whether there was one.
func (p *parser) description() (bool, error) {
	if p.tok.kind != kString && p.tok.kind != kBlock {
		return false, nil
	}
	return true, p.advance()
}

// operation reads an operation whose keyword or selection set is next.
func (p *parser) operation() (Operation, error) {
	op := Operation{Type: Query, Offset: p.tok.start}
	if p.tok.kind == kName {
		op.Type = OperationType(p.word())
		err := p.advance()
		if err != nil {
			return op, err
		}
		if p.tok.kind == kName {
			if op.Name, err = p.name(); err != nil {
				return op, err
			}
		}
		if op.Variables, err = p.variables(); err != nil {
			return op, err
		}
		if op.Directives, err = p.directives(false); err != nil {
			return op, err
		}
	}
	var err error
	op.Selections, err = p.selectionSet()
	return op, err
}

// variables reads the variable definitions of an operation, if it has any.
func (p *parser) variables() ([]VariableDefinition, error) {
	if ok, err := p.skip(kParenL); !ok || err != nil {
		return nil, err
	}
	var vs []VariableDefinition
	for {
		if _, err := p.description(); err != nil {
			return nil, err
		}
		v := VariableDefinition{Offset: p.tok.start}
		if p.tok.kind != kDollar {
			return nil, p.want("a variable")
		}
		if err := p.advance(); err != nil {
			return nil, err
		}
		var err error
		if v.Name, err = p.name(); err != nil {
			return nil, err
		}
		if err = p.expect(kColon); err != nil {
			return nil, err
		}
		if v.Type, err = p.typeRef(); err != nil {
			return nil, err
		}
		if v.Default, err = p.defaultValue(); err != nil {
			return nil, err
		}
		if v.Directives, err = p.directives(true); err != nil {
			return nil, err
		}
		vs = append(vs, v)
		if done, err := p.skip(kParenR); err != nil {
			return nil, err
		} else if done {
			break
		}
	}
	if off, ok := repeated(len(vs), func(i int) (string, int) { return vs[i].Name, vs[i].Offset }); ok {
		return nil, fault(off, "two variables have one name")
	}
	return vs, nil
}

// defaultValue reads a default value, if one is next.
func (p *parser) defaultValue() (*Value, error) {
	if ok, err := p.skip(kEquals); !ok || err != nil {
		return nil, err
	}
	v, err := p.value(true)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// typeRef reads a type reference.
func (p *parser) typeRef() (*Type, error) {
	t := &Type{Offset: p.tok.start}
	switch p.tok.kind {
	case kBracketL:
		if err := p.enter(); err != nil {
			return nil, err
		}
		err := p.advance()
		if err != nil {
			return nil, err
		}
		if t.Elem, err = p.typeRef(); err != nil {
			return nil, err
		}
		if err = p.expect(kBracketR); err != nil {
			return nil, err
		}
		p.leave()
	case kName:
		var err error
		if t.Name, err = p.name(); err != nil {
			return nil, err
		}
	default:
		return nil, p.want("a type")
	}
	var err error
	t.NonNull, err = p.skip(kBang)
	return t, err
}

// directives reads the directives that are next; constant ones take no
// variable.
func (p *parser) directives(constant bool) ([]Directive, error) {
	var ds []Directive
	for p.tok.kind == kAt {
		d := Directive{Offset: p.tok.start}
		err := p.advance()
		if err != nil {
			return nil, err
		}
		if d.Name, err = p.name(); err != nil {
			return nil, err
		}
		if d.Arguments, err = p.arguments(constant); err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	return ds, nil
}

// arguments reads the arguments of a field or directive, if it has any.
func (p *parser) arguments(constant bool) ([]Argument, error) {
	if ok, err := p.skip(kParenL); !ok || err != nil {
		return nil, err
	}
	var as []Argument
	for {
		a, err := p.argument(constant)
		if err != nil {
			return nil, err
		}
		as = append(as, a)
		if done, err := p.skip(kParenR); err != nil {
			return nil, err
		} else if done {
			break
		}
	}
	if off, ok := repeatedArgument(as); ok {
		return nil, fault(off, "two arguments have one name")
	}
	return as, nil
}

// argument reads one name, its colon and its value.
func (p *parser) argument(constant bool) (Argument, error) {
	a := Argument{Offset: p.tok.start}
	var err error
	if a.Name, err = p.name(); err != nil {
		return a, err
	}
	if err = p.expect(kColon); err != nil {
		return a, err
	}
	a.Value, err = p.value(constant)
	return a, err
}

// value reads one value; a constant one holds no variable.
func (p *parser) value(constant bool) (Value, error) {
	v := Value{Offset: p.tok.start}
	switch p.tok.kind {
	case kDollar:
		if constant {
			return v, fault(p.tok.start, "a variable stands where only a constant may")
		}
		if err := p.advance(); err != nil {
			return v, err
		}
		v.Kind = VariableValue
		var err error
		v.Text, err = p.name()
		return v, err
	case kInt:
		v.Kind, v.Text = IntValue, p.word()
	case kFloat:
		v.Kind, v.Text = FloatValue, p.word()
	case kString, kBlock:
		v.Kind, v.Text = StringValue, stringText(p.lex.src, p.tok)
	case kName:
		switch w := p.word(); w {
		case "null":
			v.Kind = NullValue
		case "true", "false":
			v.Kind, v.Text = BooleanValue, w
		default:
			v.Kind, v.Text = EnumValue, w
		}
	case kBracketL:
		return p.list(constant)
	case kBraceL:
		return p.object(constant)
	default:
		return v, p.want("a value")
	}
	return v, p.advance()
}

// list reads a list value.
func (p *parser) list(constant bool) (Value, error) {
	v := Value{Kind: ListValue, Offset: p.tok.start}
	if err := p.enter(); err != nil {
		return v, err
	}
	if err := p.advance(); err != nil {
		return v, err
	}
	for p.tok.kind != kBracketR {
		e, err := p.value(constant)
		if err != nil {
			return v, err
		}
		v.List = append(v.List, e)
	}
	p.leave()
	return v, p.advance()
}

// object reads an input object value.
func (p *parser) object(constant bool) (Value, error) {
	v := Value{Kind: ObjectValue, Offset: p.tok.start}
	if err := p.enter(); err != nil {
		return v, err
	}
	if err := p.advance(); err != nil {
		return v, err
	}
	for p.tok.kind != kBraceR {
		f, err := p.argument(constant)
		if err != nil {
			return v, err
		}
		v.Fields = append(v.Fields, f)
	}
	if off, ok := repeatedArgument(v.Fields); ok {
		return v, fault(off, "two fields of an input object have one name")
	}
	p.leave()
	return v, p.advance()
}

// fragment reads a fragment definition whose keyword is next.
func (p *parser) fragment() (Fragment, error) {
	f := Fragment{Offset: p.tok.start}
	err := p.advance()
	if err != nil {
		return f, err
	}
	if p.keyword("on") {
		return f, fault(p.tok.start, "a fragment is called on, which starts a type condition")
	}
	if f.Name, err = p.name(); err != nil {
		return f, err
	}
	if !p.keyword("on") {
		return f, p.want("on and the type of the fragment")
	}
	if err = p.advance(); err != nil {
		return f, err
	}
	if f.On, err = p.name(); err != nil {
		return f, err
	}
	if f.Directives, err = p.directives(false); err != nil {
		return f, err
	}
	f.Selections, err = p.selectionSet()
	return f, err
}

// selectionSet reads a selection set, which holds at least one selection.
func (p *parser) selectionSet() ([]Selection, error) {
	if p.tok.kind != kBraceL {
		return nil, p.want("{")
	}
	if err := p.enter(); err != nil {
		return nil, err
	}
	if err := p.advance(); err != nil {
		return nil, err
	}
	base := len(p.selections)
	for {
		s, err := p.selection()
		if err != nil {
			return nil, err
		}
		p.selections = append(p.selections, s)
		if p.tok.kind == kBraceR {
			break
		}
	}
	set := make([]Selection, len(p.selections)-base)
	copy(set, p.selections[base:])
	clear(p.selections[base:])
	p.selections = p.selections[:base]
	p.leave()
	return set, p.advance()
}

// selection reads one field, fragment spread or inline fragment.
func (p *parser) selection() (Selection, error) {
	s := Selection{Offset: p.tok.start}
	var err error
	switch p.tok.kind {
	case kName:
		if s.Name, err = p.name(); err != nil {
			return s, err
		}
		if ok, err := p.skip(kColon); err != nil {
			return s, err
		} else if ok {
			s.Alias = s.Name
			if s.Name, err = p.name(); err != nil {
				return s, err
			}
		}
		if s.Arguments, err = p.arguments(false); err != nil {
			return s, err
		}
		if s.Directives, err = p.directives(false); err != nil {
			return s, err
		}
		if p.tok.kind == kBraceL {
			s.Selections, err = p.selectionSet()
		}
		return s, err
	case kSpread:
	default:
		return s, p.want("a selection")
	}
	if err = p.advance(); err != nil {
		return s, err
	}
	if p.tok.kind == kName && !p.keyword("on") {
		s.Kind = Spread
		if s.Name, err = p.name(); err != nil {
			return s, err
		}
		s.Directives, err = p.directives(false)
		return s, err
	}
	s.Kind = Inline
	if p.keyword("on") {
		if err = p.advance(); err != nil {
			return s, err
		}
		if s.Name, err = p.name(); err != nil {
			return s, err
		}
	}
	if s.Directives, err = p.directives(false); err != nil {
		return s, err
	}
	s.Selections, err = p.selectionSet()
	return s, err
}
