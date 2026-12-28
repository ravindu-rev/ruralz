// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

// OperationType is what an operation does.
type OperationType string

// The operation types.
const (
	Query        OperationType = "query"
	Mutation     OperationType = "mutation"
	Subscription OperationType = "subscription"
)

// operationType returns the operation type that a document names with the word w, or
// the empty string for any other word. It is no part of the document, so whoever
// keeps it keeps nothing of that.
func operationType(w string) OperationType {
	for _, t := range [...]OperationType{Query, Mutation, Subscription} {
		if w == string(t) {
			return t
		}
	}
	return ""
}

// Document is an executable document: its operations and fragments, each in
// the order the document has them.
type Document struct {
	// Source is the text the document was read from, into which every Offset
	// points, and Tokens how many tokens it has, comments and commas aside.
	Source     string
	Tokens     int
	Operations []Operation
	Fragments  []Fragment
}

// Fragment returns the fragment called name, or nil.
func (d *Document) Fragment(name string) *Fragment {
	for i := range d.Fragments {
		if d.Fragments[i].Name == name {
			return &d.Fragments[i]
		}
	}
	return nil
}

// Operation is one operation.
type Operation struct {
	Type OperationType
	// Name is empty for an anonymous operation.
	Name       string
	Variables  []VariableDefinition
	Directives []Directive
	Selections []Selection
	Offset     int
}

// VariableDefinition declares one variable of an operation.
type VariableDefinition struct {
	Name string
	Type *Type
	// Default is nil without a default value.
	Default    *Value
	Directives []Directive
	Offset     int
}

// Fragment is one fragment definition.
type Fragment struct {
	Name string
	// On is the type the fragment applies to.
	On         string
	Directives []Directive
	Selections []Selection
	Offset     int
}

// SelectionKind says which of its forms a Selection is.
type SelectionKind uint8

// The forms of a selection.
const (
	// Field selects a field.
	Field SelectionKind = iota
	// Spread selects what the fragment called Name does.
	Spread
	// Inline is an inline fragment on the type Name, or on none.
	Inline
)

// Selection is one selection of a selection set.
type Selection struct {
	Kind SelectionKind
	// Alias is the alias of a field that has one.
	Alias string
	// Name is a field's name, a spread's fragment or an inline fragment's
	// type, which may be empty.
	Name       string
	Arguments  []Argument
	Directives []Directive
	// Selections is what a field or an inline fragment selects; nil without
	// a selection set, which then is a field's or a spread's.
	Selections []Selection
	Offset     int
}

// ResponseKey is the name a field has in a result: its alias, else its name.
func (s *Selection) ResponseKey() string {
	if s.Alias != "" {
		return s.Alias
	}
	return s.Name
}

// Argument is one argument of a field or directive.
type Argument struct {
	Name   string
	Value  Value
	Offset int
}

// Directive is one directive applied to a part of a document.
type Directive struct {
	Name      string
	Arguments []Argument
	Offset    int
}

// Argument returns the value of the directive's argument name, or nil.
func (d *Directive) Argument(name string) *Value {
	for i := range d.Arguments {
		if d.Arguments[i].Name == name {
			return &d.Arguments[i].Value
		}
	}
	return nil
}

// ValueKind is the kind of a Value.
type ValueKind uint8

// The kinds of a value.
const (
	// NullValue is null.
	NullValue ValueKind = iota
	// VariableValue is the variable called Text.
	VariableValue
	// IntValue is the integer that Text writes.
	IntValue
	// FloatValue is the number that Text writes.
	FloatValue
	// StringValue is the string Text, its escapes decoded.
	StringValue
	// BooleanValue is Text, true or false.
	BooleanValue
	// EnumValue is the enum value called Text.
	EnumValue
	// ListValue is the list List.
	ListValue
	// ObjectValue is the input object of the members Fields.
	ObjectValue
)

// Value is one input value.
type Value struct {
	Kind   ValueKind
	Text   string
	List   []Value
	Fields []Argument
	Offset int
}

// Field returns the value of the input object's member name, or nil.
func (v *Value) Field(name string) *Value {
	for i := range v.Fields {
		if v.Fields[i].Name == name {
			return &v.Fields[i].Value
		}
	}
	return nil
}

// Type is a type reference: a named type, or a list of Elem.
type Type struct {
	// Name is empty for a list.
	Name    string
	Elem    *Type
	NonNull bool
	Offset  int
}

// Named returns the name of the type under every list of t.
func (t *Type) Named() string {
	for t.Elem != nil {
		t = t.Elem
	}
	return t.Name
}

// String returns t as a document writes it.
func (t *Type) String() string { return string(AppendType(nil, t)) }

// Schema is a type system document: its definitions and extensions in the
// order the document has them.
type Schema struct {
	// Source is the text the document was read from, into which every Offset
	// points.
	Source      string
	Definitions []Definition
}

// DefinitionKind is what a Definition defines.
type DefinitionKind uint8

// The kinds of a definition.
const (
	SchemaDefinition DefinitionKind = iota
	ScalarDefinition
	ObjectDefinition
	InterfaceDefinition
	UnionDefinition
	EnumDefinition
	InputDefinition
	DirectiveDefinition
)

// String names k in a message.
func (k DefinitionKind) String() string {
	switch k {
	case SchemaDefinition:
		return "schema"
	case ScalarDefinition:
		return "scalar"
	case ObjectDefinition:
		return "object type"
	case InterfaceDefinition:
		return "interface"
	case UnionDefinition:
		return "union"
	case EnumDefinition:
		return "enum"
	case InputDefinition:
		return "input object"
	default:
		return "directive"
	}
}

// Definition is one definition of a type system document, or one extension
// of a definition.
type Definition struct {
	Kind DefinitionKind
	// Extend is set for an extension, extend type and its like.
	Extend      bool
	Description string
	// Name is empty for a schema.
	Name       string
	Directives []Directive
	// Interfaces are the interfaces an object type or interface implements,
	// and Members the types of a union.
	Interfaces []NamedType
	Members    []NamedType
	// Fields are those of an object type, an interface or an input object.
	Fields []FieldDefinition
	// Values are those of an enum.
	Values []EnumValueDefinition
	// Roots are the root operation types of a schema.
	Roots []RootType
	// Arguments, Repeatable and Locations are a directive's.
	Arguments  []FieldDefinition
	Repeatable bool
	Locations  []string
	Offset     int
}

// NamedType names a type where a document lists types.
type NamedType struct {
	Name   string
	Offset int
}

// RootType is the type of one kind of operation in a schema.
type RootType struct {
	Operation OperationType
	Type      string
	Offset    int
}

// FieldDefinition is one field of an object type, an interface or an input
// object, or one argument of a field or directive.
type FieldDefinition struct {
	Description string
	Name        string
	// Arguments are those of an object type's or interface's field.
	Arguments []FieldDefinition
	Type      *Type
	// Default is an argument's or input field's default value, or nil.
	Default    *Value
	Directives []Directive
	Offset     int
}

// EnumValueDefinition is one value of an enum.
type EnumValueDefinition struct {
	Description string
	Name        string
	Directives  []Directive
	Offset      int
}

// FindDirective returns the first directive called name among ds, or nil.
func FindDirective(ds []Directive, name string) *Directive {
	for i := range ds {
		if ds[i].Name == name {
			return &ds[i]
		}
	}
	return nil
}
