// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

// ParseSchema reads a type system document, such as a supergraph. It checks
// the grammar and that no definition repeats a name within itself; what the
// definitions say together is the caller's. Its error is an *Error.
func ParseSchema(src string) (*Schema, error) {
	var p parser
	p.mem.Begin(nil)
	if err := p.start(src, 0); err != nil {
		return nil, err
	}
	if p.tok.kind == kEOF {
		return nil, fault(p.tok.start, "the document is empty")
	}
	s := &Schema{Source: src}
	for p.tok.kind != kEOF {
		d, err := p.definition()
		if err != nil {
			return nil, err
		}
		s.Definitions = append(s.Definitions, d)
	}
	return s, nil
}

// ParseType reads a type reference that stands alone, such as "[Int!]!". Its
// error is an *Error.
func ParseType(src string) (*Type, error) {
	var p parser
	p.mem.Begin(nil)
	if err := p.start(src, 0); err != nil {
		return nil, err
	}
	t, err := p.typeRef()
	if err != nil {
		return nil, err
	}
	if p.tok.kind != kEOF {
		return nil, p.want("the end of the type")
	}
	return t, nil
}

// text reads the description that is next, if there is one.
func (p *parser) text() (string, error) {
	if p.tok.kind != kString && p.tok.kind != kBlock {
		return "", nil
	}
	v, err := p.str()
	if err != nil {
		return "", err
	}
	return v, p.advance()
}

// definition reads one type system definition or extension.
func (p *parser) definition() (Definition, error) {
	var d Definition
	at := p.tok.start
	described := p.tok.kind == kString || p.tok.kind == kBlock
	var err error
	if d.Description, err = p.text(); err != nil {
		return d, err
	}
	d.Offset = p.tok.start
	if p.keyword("extend") {
		if described {
			return d, fault(at, "an extension has a description")
		}
		d.Extend = true
		if err := p.advance(); err != nil {
			return d, err
		}
	}
	if p.tok.kind != kName {
		return d, p.want("a type system definition")
	}
	switch p.word() {
	case "schema":
		d.Kind = SchemaDefinition
	case "scalar":
		d.Kind = ScalarDefinition
	case "type":
		d.Kind = ObjectDefinition
	case "interface":
		d.Kind = InterfaceDefinition
	case "union":
		d.Kind = UnionDefinition
	case "enum":
		d.Kind = EnumDefinition
	case "input":
		d.Kind = InputDefinition
	case "directive":
		if d.Extend {
			return d, fault(p.tok.start, "a directive definition takes no extension")
		}
		d.Kind = DirectiveDefinition
		if err := p.advance(); err != nil {
			return d, err
		}
		err := p.directiveDefinition(&d)
		return d, err
	default:
		return d, p.want("a type system definition")
	}
	if err := p.advance(); err != nil {
		return d, err
	}
	if d.Kind != SchemaDefinition {
		if d.Name, err = p.name(); err != nil {
			return d, err
		}
	}
	if d.Kind == ObjectDefinition || d.Kind == InterfaceDefinition {
		if d.Interfaces, err = p.implements(); err != nil {
			return d, err
		}
	}
	if d.Directives, err = p.directives(true); err != nil {
		return d, err
	}
	switch d.Kind {
	case SchemaDefinition:
		err = p.roots(&d)
	case ObjectDefinition, InterfaceDefinition:
		d.Fields, err = p.fields(false)
	case InputDefinition:
		d.Fields, err = p.fields(true)
	case UnionDefinition:
		d.Members, err = p.members()
	case EnumDefinition:
		d.Values, err = p.values()
	default:
	}
	if err == nil && d.Extend && len(d.Interfaces)+len(d.Directives)+len(d.Roots)+len(d.Fields)+len(d.Members)+len(d.Values) == 0 {
		return d, fault(d.Offset, "an extension adds nothing")
	}
	return d, err
}

// directiveDefinition reads a directive definition from its @ on.
func (p *parser) directiveDefinition(d *Definition) error {
	err := p.expect(kAt)
	if err != nil {
		return err
	}
	if d.Name, err = p.name(); err != nil {
		return err
	}
	if p.tok.kind == kParenL {
		if d.Arguments, err = p.inputs(kParenL, kParenR); err != nil {
			return err
		}
	}
	if p.keyword("repeatable") {
		d.Repeatable = true
		if err = p.advance(); err != nil {
			return err
		}
	}
	if !p.keyword("on") {
		return p.want("on and the places of the directive")
	}
	if err = p.advance(); err != nil {
		return err
	}
	if _, err = p.skip(kPipe); err != nil {
		return err
	}
	for {
		at := p.tok.start
		l, err := p.name()
		if err != nil {
			return err
		}
		if !isLocation(l) {
			return fault(at, "a directive is defined for a place that GraphQL does not have")
		}
		d.Locations = append(d.Locations, l)
		if more, err := p.skip(kPipe); err != nil || !more {
			return err
		}
	}
}

// isLocation reports whether l is the name of a place where a directive can
// stand.
func isLocation(l string) bool {
	switch l {
	case "QUERY", "MUTATION", "SUBSCRIPTION", "FIELD", "FRAGMENT_DEFINITION", "FRAGMENT_SPREAD", "INLINE_FRAGMENT", "VARIABLE_DEFINITION",
		"SCHEMA", "SCALAR", "OBJECT", "FIELD_DEFINITION", "ARGUMENT_DEFINITION", "INTERFACE", "UNION", "ENUM", "ENUM_VALUE", "INPUT_OBJECT", "INPUT_FIELD_DEFINITION":
		return true
	default:
		return false
	}
}

// implements reads the interfaces of an object type or interface.
func (p *parser) implements() ([]NamedType, error) {
	if !p.keyword("implements") {
		return nil, nil
	}
	if err := p.advance(); err != nil {
		return nil, err
	}
	return p.names(kAmp)
}

// members reads the types of a union.
func (p *parser) members() ([]NamedType, error) {
	if ok, err := p.skip(kEquals); !ok || err != nil {
		return nil, err
	}
	return p.names(kPipe)
}

// names reads type names that separator stands between, and before the first
// one if the document likes.
func (p *parser) names(separator kind) ([]NamedType, error) {
	if _, err := p.skip(separator); err != nil {
		return nil, err
	}
	var ns []NamedType
	for {
		n := NamedType{Offset: p.tok.start}
		var err error
		if n.Name, err = p.name(); err != nil {
			return nil, err
		}
		ns = append(ns, n)
		if more, err := p.skip(separator); err != nil {
			return nil, err
		} else if !more {
			break
		}
	}
	if off, ok := repeated(len(ns), func(i int) (string, int) { return ns[i].Name, ns[i].Offset }); ok {
		return nil, fault(off, "a type is listed twice")
	}
	return ns, nil
}

// roots reads the root operation types of a schema.
func (p *parser) roots(d *Definition) error {
	if p.tok.kind != kBraceL {
		if d.Extend {
			return nil
		}
		return p.want("{")
	}
	err := p.advance()
	if err != nil {
		return err
	}
	for {
		r := RootType{Offset: p.tok.start}
		if p.tok.kind != kName {
			return p.want("an operation type")
		}
		if r.Operation = operationType(p.word()); r.Operation == "" {
			return fault(p.tok.start, "expected query, mutation or subscription")
		}
		if err = p.advance(); err != nil {
			return err
		}
		if err = p.expect(kColon); err != nil {
			return err
		}
		if r.Type, err = p.name(); err != nil {
			return err
		}
		d.Roots = append(d.Roots, r)
		if done, err := p.skip(kBraceR); err != nil {
			return err
		} else if done {
			break
		}
	}
	if off, ok := repeated(len(d.Roots), func(i int) (string, int) { return string(d.Roots[i].Operation), d.Roots[i].Offset }); ok {
		return fault(off, "an operation type is listed twice")
	}
	return nil
}

// fields reads the fields of an object type or interface, or, with input,
// those of an input object, if any follow.
func (p *parser) fields(input bool) ([]FieldDefinition, error) {
	if input {
		if p.tok.kind != kBraceL {
			return nil, nil
		}
		return p.inputs(kBraceL, kBraceR)
	}
	if ok, err := p.skip(kBraceL); !ok || err != nil {
		return nil, err
	}
	var fs []FieldDefinition
	for {
		var f FieldDefinition
		var err error
		if f.Description, err = p.text(); err != nil {
			return nil, err
		}
		f.Offset = p.tok.start
		if f.Name, err = p.name(); err != nil {
			return nil, err
		}
		if p.tok.kind == kParenL {
			if f.Arguments, err = p.inputs(kParenL, kParenR); err != nil {
				return nil, err
			}
		}
		if err = p.expect(kColon); err != nil {
			return nil, err
		}
		if f.Type, err = p.typeRef(); err != nil {
			return nil, err
		}
		if f.Directives, err = p.directives(true); err != nil {
			return nil, err
		}
		fs = append(fs, f)
		if done, err := p.skip(kBraceR); err != nil {
			return nil, err
		} else if done {
			break
		}
	}
	return fs, distinctFields(fs)
}

// inputs reads input values between open and end: the arguments of a field
// or directive, or the fields of an input object.
func (p *parser) inputs(open, end kind) ([]FieldDefinition, error) {
	if err := p.expect(open); err != nil {
		return nil, err
	}
	var fs []FieldDefinition
	for {
		var f FieldDefinition
		var err error
		if f.Description, err = p.text(); err != nil {
			return nil, err
		}
		f.Offset = p.tok.start
		if f.Name, err = p.name(); err != nil {
			return nil, err
		}
		if err = p.expect(kColon); err != nil {
			return nil, err
		}
		if f.Type, err = p.typeRef(); err != nil {
			return nil, err
		}
		if f.Default, err = p.defaultValue(); err != nil {
			return nil, err
		}
		if f.Directives, err = p.directives(true); err != nil {
			return nil, err
		}
		fs = append(fs, f)
		if done, err := p.skip(end); err != nil {
			return nil, err
		} else if done {
			break
		}
	}
	return fs, distinctFields(fs)
}

// distinctFields refuses two fields or arguments of one name.
func distinctFields(fs []FieldDefinition) error {
	if off, ok := repeated(len(fs), func(i int) (string, int) { return fs[i].Name, fs[i].Offset }); ok {
		return fault(off, "two fields or arguments have one name")
	}
	return nil
}

// values reads the values of an enum, if any follow.
func (p *parser) values() ([]EnumValueDefinition, error) {
	if ok, err := p.skip(kBraceL); !ok || err != nil {
		return nil, err
	}
	var vs []EnumValueDefinition
	for {
		var v EnumValueDefinition
		var err error
		if v.Description, err = p.text(); err != nil {
			return nil, err
		}
		v.Offset = p.tok.start
		if p.keyword("true") || p.keyword("false") || p.keyword("null") {
			return nil, fault(p.tok.start, "an enum value is called true, false or null")
		}
		if v.Name, err = p.name(); err != nil {
			return nil, err
		}
		if v.Directives, err = p.directives(true); err != nil {
			return nil, err
		}
		vs = append(vs, v)
		if done, err := p.skip(kBraceR); err != nil {
			return nil, err
		} else if done {
			break
		}
	}
	if off, ok := repeated(len(vs), func(i int) (string, int) { return vs[i].Name, vs[i].Offset }); ok {
		return nil, fault(off, "two values of an enum have one name")
	}
	return vs, nil
}
