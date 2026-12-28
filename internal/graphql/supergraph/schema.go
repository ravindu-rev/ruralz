// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// The places in an operation where a directive can stand.
const (
	locationField              = "FIELD"
	locationFragmentDefinition = "FRAGMENT_DEFINITION"
	locationFragmentSpread     = "FRAGMENT_SPREAD"
	locationInlineFragment     = "INLINE_FRAGMENT"
	locationVariableDefinition = "VARIABLE_DEFINITION"
)

// schema is a supergraph as its clients see it, with the types and directives
// that every schema has.
type schema struct {
	// root is the schema definition, and own the definitions of the graph's
	// own types and directives, which are what sdl writes.
	root syntax.Definition
	own  []syntax.Definition
	// types are all types by their names, the scalars of GraphQL and those
	// of introspection too, and order the names introspection lists.
	types map[string]*typ
	order []string
	// directives are all directives, in the order introspection lists them.
	directives []*syntax.Definition
	roots      map[syntax.OperationType]string
	// meta are the fields that no definition has: __typename, and those of
	// the query type by which clients read the schema.
	meta map[string]*syntax.FieldDefinition
	// sized are the names of the fields whose lists the @listSize of a field
	// above them gives a size.
	sized map[string]bool
}

// isRoot reports whether name is that of a root type.
func (s *schema) isRoot(name string) bool {
	return name == s.roots[syntax.Query] || name == s.roots[syntax.Mutation] || name == s.roots[syntax.Subscription]
}

// newSchema returns the schema of the definitions types and directives, whose
// root operation types root names.
func newSchema(root syntax.Definition, types, directives []syntax.Definition) *schema {
	s := &schema{
		root: root, own: slices.Concat(types, directives), types: map[string]*typ{},
		roots: map[syntax.OperationType]string{}, sized: map[string]bool{},
	}
	s.meta = map[string]*syntax.FieldDefinition{
		typename:   {Name: typename, Type: &syntax.Type{Name: "String", NonNull: true}},
		"__schema": {Name: "__schema", Type: &syntax.Type{Name: "__Schema", NonNull: true}},
		"__type": {Name: "__type", Type: &syntax.Type{Name: "__Type"}, Arguments: []syntax.FieldDefinition{
			{Name: "name", Type: &syntax.Type{Name: "String", NonNull: true}},
		}},
	}
	for _, r := range root.Roots {
		s.roots[r.Operation] = r.Type
	}
	all := make([]syntax.Definition, 0, len(s.own)+32)
	all = append(all, types...)
	if every, err := syntax.ParseSchema(everySchema); err == nil {
		all = append(all, every.Definitions...)
	}
	all = append(all, directives...)
	named := map[string]bool{}
	for i := range all {
		d := &all[i]
		for j := range d.Fields {
			named[d.Fields[j].Type.Named()] = true
			for k := range d.Fields[j].Arguments {
				named[d.Fields[j].Arguments[k].Type.Named()] = true
			}
		}
		for j := range d.Arguments {
			named[d.Arguments[j].Type.Named()] = true
		}
	}
	for i := range all {
		d := &all[i]
		if d.Kind == syntax.DirectiveDefinition {
			s.directives = append(s.directives, d)
			continue
		}
		s.types[d.Name] = newClientType(d)
		// Introspection lists the scalars of GraphQL that the schema uses.
		if !builtin(d.Name) || named[d.Name] {
			s.order = append(s.order, d.Name)
		}
	}
	findObjects(s.types, s.order)
	for _, t := range s.types {
		if t.composite() {
			t.among = make(map[string]bool, len(t.objects))
			for _, o := range t.objects {
				t.among[o] = true
			}
		}
	}
	return s
}

// newClientType returns the type that d defines, but for its objects.
func newClientType(d *syntax.Definition) *typ {
	t := &typ{def: d, oneOf: syntax.FindDirective(d.Directives, "oneOf") != nil}
	if len(d.Fields) > 0 {
		t.fields = make(map[string]*syntax.FieldDefinition, len(d.Fields))
	}
	for i := range d.Fields {
		f := &d.Fields[i]
		t.fields[f.Name] = f
		if d.Kind == syntax.InputDefinition && required(f) {
			t.required++
		}
	}
	if len(d.Values) > 0 {
		t.values = make(map[string]bool, len(d.Values))
	}
	for i := range d.Values {
		t.values[d.Values[i].Name] = true
	}
	return t
}

// sdl returns the graph's own part of the schema.
func (s *schema) sdl() string {
	return string(syntax.AppendSchema(nil, slices.Concat([]syntax.Definition{s.root}, s.own)))
}

// directive returns the definition of the directive called name, or nil.
func (s *schema) directive(name string) *syntax.Definition {
	for _, d := range s.directives {
		if d.Name == name {
			return d
		}
	}
	return nil
}

// field returns the definition of the field called name on the type called
// on, __typename and those that read the schema among them, or nil.
func (s *schema) field(on, name string) *syntax.FieldDefinition {
	if f := s.types[on].fields[name]; f != nil {
		return f
	}
	if name == typename || on == s.roots[syntax.Query] {
		return s.meta[name]
	}
	return nil
}

// typename is the field that every type with fields has.
const typename = "__typename"

// overlap reports whether a value can be of both types a and b, which have
// fields.
func (t *typ) overlap(o *typ) bool {
	if len(t.objects) > len(o.objects) {
		t, o = o, t
	}
	return slices.ContainsFunc(t.objects, func(name string) bool { return o.among[name] })
}

// everySchema is the part that every schema has: the scalars, the directives
// and the types by which clients read the schema itself (GraphQL
// specification, September 2025, "Scalars", "Directives" and "Schema
// Introspection").
const everySchema = `
scalar Int
scalar Float
scalar String
scalar Boolean
scalar ID
type __Schema { description: String types: [__Type!]! queryType: __Type! mutationType: __Type subscriptionType: __Type directives: [__Directive!]! }
type __Type {
  kind: __TypeKind! name: String description: String specifiedByURL: String
  fields(includeDeprecated: Boolean! = false): [__Field!] interfaces: [__Type!] possibleTypes: [__Type!]
  enumValues(includeDeprecated: Boolean! = false): [__EnumValue!] inputFields(includeDeprecated: Boolean! = false): [__InputValue!]
  ofType: __Type isOneOf: Boolean
}
enum __TypeKind { SCALAR OBJECT INTERFACE UNION ENUM INPUT_OBJECT LIST NON_NULL }
type __Field { name: String! description: String args(includeDeprecated: Boolean! = false): [__InputValue!]! type: __Type! isDeprecated: Boolean! deprecationReason: String }
type __InputValue { name: String! description: String type: __Type! defaultValue: String isDeprecated: Boolean! deprecationReason: String }
type __EnumValue { name: String! description: String isDeprecated: Boolean! deprecationReason: String }
type __Directive { name: String! description: String isRepeatable: Boolean! locations: [__DirectiveLocation!]! args(includeDeprecated: Boolean! = false): [__InputValue!]! }
enum __DirectiveLocation {
  QUERY MUTATION SUBSCRIPTION FIELD FRAGMENT_DEFINITION FRAGMENT_SPREAD INLINE_FRAGMENT VARIABLE_DEFINITION
  SCHEMA SCALAR OBJECT FIELD_DEFINITION ARGUMENT_DEFINITION INTERFACE UNION ENUM ENUM_VALUE INPUT_OBJECT INPUT_FIELD_DEFINITION
}
directive @include(if: Boolean!) on FIELD | FRAGMENT_SPREAD | INLINE_FRAGMENT
directive @skip(if: Boolean!) on FIELD | FRAGMENT_SPREAD | INLINE_FRAGMENT
directive @deprecated(reason: String! = "No longer supported") on FIELD_DEFINITION | ARGUMENT_DEFINITION | INPUT_FIELD_DEFINITION | ENUM_VALUE
directive @specifiedBy(url: String!) on SCALAR
directive @oneOf on INPUT_OBJECT
`
