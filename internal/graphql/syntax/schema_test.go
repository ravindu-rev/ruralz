// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"errors"
	"strings"
	"testing"
)

// TestSchemaRoundTrip: every form of a type system document is read, and
// written so that it reads the same.
func TestSchemaRoundTrip(t *testing.T) {
	const src = `"the schema" schema @link(url: "https://a.example/b/v1.0", import: ["@c", {name: "@d", as: "@e"}]) {
  query: Query
  mutation: Mutation
}
extend schema @x
"""
A scalar.
"""
scalar Date @specifiedBy(url: "https://a.example")
interface Node implements & Base { id: ID! }
type Product implements Node & Base @key(fields: "id") {
  "the key"
  id: ID!
  reviews("how many" first: Int = 10, after: String @deprecated): [Review!]! @join__field(graph: A)
}
type Bare
extend type Product { sku: String }
union Item = | Product | Review
union None
enum Color { "warm" RED @deprecated(reason: "no") GREEN }
input Filter { color: Color = RED, tags: [String!] = ["a", "b"] }
directive @a on FIELD
directive @key(fields: String!, resolvable: Boolean = true) repeatable on | OBJECT | INTERFACE
`
	const want = `"the schema"
schema @link(url: "https://a.example/b/v1.0", import: ["@c", {name: "@d", as: "@e"}]) {
  query: Query
  mutation: Mutation
}
extend schema @x
"A scalar."
scalar Date @specifiedBy(url: "https://a.example")
interface Node implements Base {
  id: ID!
}
type Product implements Node & Base @key(fields: "id") {
  "the key"
  id: ID!
  reviews("how many" first: Int = 10, after: String @deprecated): [Review!]! @join__field(graph: A)
}
type Bare
extend type Product {
  sku: String
}
union Item = Product | Review
union None
enum Color {
  "warm"
  RED @deprecated(reason: "no")
  GREEN
}
input Filter {
  color: Color = RED
  tags: [String!] = ["a", "b"]
}
directive @a on FIELD
directive @key(fields: String!, resolvable: Boolean = true) repeatable on OBJECT | INTERFACE
`
	s, err := ParseSchema(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(AppendSchema(nil, s.Definitions)); got != want {
		t.Fatalf("written schema:\n%s\nwant\n%s", got, want)
	}
	again, err := ParseSchema(want)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(AppendSchema(nil, again.Definitions)); got != want {
		t.Errorf("the written schema reads differently:\n%s", got)
	}
	// An offset points at the definition itself, past its description.
	for _, c := range []struct {
		off  int
		want string
	}{
		{s.Definitions[0].Offset, "schema @link"},
		{s.Definitions[1].Offset, "extend schema"},
		{s.Definitions[2].Offset, "scalar Date"},
		{s.Definitions[4].Fields[0].Offset, "id: ID!"},
		{s.Definitions[4].Fields[1].Arguments[0].Offset, "first: Int"},
		{s.Definitions[4].Interfaces[1].Offset, "Base @key"},
		{s.Definitions[7].Members[1].Offset, "Review"},
		{s.Definitions[9].Values[0].Offset, "RED @dep"},
		{s.Definitions[0].Roots[1].Offset, "mutation: M"},
	} {
		if !strings.HasPrefix(src[c.off:], c.want) {
			t.Errorf("offset %d is before %q, want %q", c.off, src[c.off:c.off+10], c.want)
		}
	}
	if d := s.Definitions[11]; d.Kind != DirectiveDefinition || d.Repeatable || len(d.Locations) != 1 {
		t.Errorf("@a = %+v", d)
	}
	if d := s.Definitions[12]; d.Name != "key" || !d.Repeatable || len(d.Arguments) != 2 || d.Arguments[1].Default.Text != "true" {
		t.Errorf("@key = %+v", d)
	}
}

// TestSchemaRefusals: every rule that refuses a type system document, with
// its message and the offset of its cause, marked by a ▮ before it.
func TestSchemaRefusals(t *testing.T) {
	for _, c := range []struct{ name, src, msg string }{
		{"empty", `▮`, "the document is empty"},
		{"an operation", `▮query Q{a}`, "expected a type system definition, found a name"},
		{"a brace", `▮{a}`, "expected a type system definition, found {"},
		{"a described extension", `▮"d" extend type T`, "an extension has a description"},
		{"an extended directive", `extend ▮directive @a on FIELD`, "a directive definition takes no extension"},
		{"an extension of nothing", `extend ▮foo T`, "expected a type system definition, found a name"},
		{"an extension of a type with nothing", `▮extend type T`, "an extension adds nothing"},
		{"an extension of a scalar with nothing", `▮extend scalar T`, "an extension adds nothing"},
		{"an extension of the schema with nothing", `type T ▮extend schema type U`, "an extension adds nothing"},
		{"a type without a name", `type ▮{a:Int}`, "expected a name, found {"},
		{"no fields", `type T{▮}`, "expected a name, found }"},
		{"no input fields", `input T{▮}`, "expected a name, found }"},
		{"no enum values", `enum T{▮}`, "expected a name, found }"},
		{"no arguments", `type T{a(▮):Int}`, "expected a name, found )"},
		{"a field without a type", `type T{a▮}`, "expected :, found }"},
		{"no interfaces", `type T implements▮`, "expected a name, found the end of the document"},
		{"interfaces without a separator", `type T implements A ▮B{a:Int}`, "expected a type system definition, found a name"},
		{"no members", `union U=▮`, "expected a name, found the end of the document"},
		{"a schema without operations", `schema▮`, "expected {, found the end of the document"},
		{"an unknown operation", `schema{▮quary:Q}`, "expected query, mutation or subscription"},
		{"an operation that is no name", `schema{▮1:Q}`, "expected an operation type, found a number"},
		{"an operation listed twice", `schema{query:Q ▮query:R}`, "an operation type is listed twice"},
		{"a member listed twice", `union U=A|B|▮A`, "a type is listed twice"},
		{"an interface listed twice", `type T implements A&▮A`, "a type is listed twice"},
		{"two fields of one name", `type T{a:Int b:Int ▮a:Int}`, "two fields or arguments have one name"},
		{"two input fields of one name", `input T{a:Int ▮a:Int}`, "two fields or arguments have one name"},
		{"two arguments of one name", `type T{a(b:Int ▮b:Int):Int}`, "two fields or arguments have one name"},
		{"two values of one name", `enum T{A ▮A}`, "two values of an enum have one name"},
		{"a value called true", `enum T{▮true}`, "an enum value is called true, false or null"},
		{"a value called null", `enum T{A ▮null}`, "an enum value is called true, false or null"},
		{"a directive without places", `directive @a▮`, "expected on and the places of the directive, found the end of the document"},
		{"a directive without a name", `directive ▮a on FIELD`, "expected @, found a name"},
		{"a directive for a place that does not exist", `directive @a on FIELD|▮FIELDS`, "a directive is defined for a place that GraphQL does not have"},
		{"a directive for a place in small letters", `directive @a on ▮field`, "a directive is defined for a place that GraphQL does not have"},
		{"a variable in a directive", `type T@a(b:▮$c)`, "a variable stands where only a constant may"},
		{"a control character", "type T▮\x00", "the document holds a control character"},
		{"invalid UTF-8", "type T ▮\xff", "the document is not valid UTF-8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			at := strings.Index(c.src, "▮")
			src := strings.Replace(c.src, "▮", "", 1)
			_, err := ParseSchema(src)
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("ParseSchema(%q) = %v, want an *Error", src, err)
			}
			if e.Msg != c.msg || e.Offset != at {
				t.Errorf("ParseSchema(%q) refuses at %d: %s\nwant at %d: %s", src, e.Offset, e.Msg, at, c.msg)
			}
		})
	}
}

// TestDirectiveLocations: a directive is defined for any of the places that
// the specification names, and written with them.
func TestDirectiveLocations(t *testing.T) {
	const src = "directive @a on QUERY | MUTATION | SUBSCRIPTION | FIELD | FRAGMENT_DEFINITION | FRAGMENT_SPREAD | INLINE_FRAGMENT | VARIABLE_DEFINITION" +
		" | SCHEMA | SCALAR | OBJECT | FIELD_DEFINITION | ARGUMENT_DEFINITION | INTERFACE | UNION | ENUM | ENUM_VALUE | INPUT_OBJECT | INPUT_FIELD_DEFINITION\n"
	s, err := ParseSchema(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(AppendSchema(nil, s.Definitions)); got != src {
		t.Errorf("written %q, want %q", got, src)
	}
}

// TestDefinitionKind: each kind has a name for a message.
func TestDefinitionKind(t *testing.T) {
	want := map[DefinitionKind]string{
		SchemaDefinition: "schema", ScalarDefinition: "scalar", ObjectDefinition: "object type", InterfaceDefinition: "interface",
		UnionDefinition: "union", EnumDefinition: "enum", InputDefinition: "input object", DirectiveDefinition: "directive",
	}
	for k, w := range want {
		if got := k.String(); got != w {
			t.Errorf("%d = %q, want %q", k, got, w)
		}
	}
}

// TestParseType: a type reference that stands alone is read whole or not at
// all.
func TestParseType(t *testing.T) {
	for _, src := range []string{"Int", "Int!", "[Int]", "[Int!]!", "[[a_1]!]"} {
		typ, err := ParseType(src)
		if err != nil || typ.String() != src {
			t.Errorf("ParseType(%q) = %v, %v, want the same", src, typ, err)
		}
	}
	if typ, err := ParseType(" [ Int ! ] # a list\n"); err != nil || typ.String() != "[Int!]" {
		t.Errorf("ParseType with spaces = %v, %v, want [Int!]", typ, err)
	}
	for src, at := range map[string]int{"": 0, "!": 0, "[Int": 4, "[]": 1, "Int!!": 4, "Int Int": 4, "$a": 0, "1": 0, "[Int]]": 5, "Int = 1": 4, `"Int"`: 0} {
		typ, err := ParseType(src)
		var e *Error
		if !errors.As(err, &e) || e.Offset != at {
			t.Errorf("ParseType(%q) = %v, %v, want an *Error at %d", src, typ, err, at)
		}
	}
	if _, err := ParseType(strings.Repeat("[", 1000) + "Int" + strings.Repeat("]", 1000)); err == nil {
		t.Error("ParseType of a thousand lists = nil, want an error")
	}
}

// TestAppendValue: a value is written as a document writes it.
func TestAppendValue(t *testing.T) {
	for src, want := range map[string]string{
		`1`: `1`, `-0.50e3`: `-0.50e3`, `true`: `true`, `null`: `null`, `RED`: `RED`, `$a`: `$a`,
		`"a\u00e9\n"`: `"aé\n"`, `"""` + "\n  a\n  b\n" + `"""`: `"a\nb"`,
		`[ ]`: `[]`, `[1 2,3]`: `[1, 2, 3]`, `{ }`: `{}`, `{b:{c:[$d]} a:1}`: `{b: {c: [$d]}, a: 1}`,
	} {
		d, err := ParseExecutable("{f(a:"+src+")}", 100)
		if err != nil {
			t.Fatalf("ParseExecutable(%s): %v", src, err)
		}
		v := &d.Operations[0].Selections[0].Arguments[0].Value
		if n := ValueLen(v); n != len(want) {
			t.Errorf("ValueLen(%s) = %d, want %d", src, n, len(want))
		}
		if got := string(AppendValue([]byte("="), v)); got != "="+want {
			t.Errorf("AppendValue(%s) = %s, want =%s", src, got, want)
		}
	}
}
