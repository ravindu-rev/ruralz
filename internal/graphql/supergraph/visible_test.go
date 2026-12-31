// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TestHiddenArgumentOfDirective checks that clients neither see nor give an
// argument of a directive that is @inaccessible, and that the subgraphs, which
// see the whole graph, keep it.
func TestHiddenArgumentOfDirective(t *testing.T) {
	s := mustRead(t, compose(`@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`, `
type Query @join__type(graph: A) { a: Int }
scalar Shy @join__type(graph: A) @inaccessible
directive @first(shyA: Int @inaccessible, by: Int) on FIELD
directive @second(shyB: Shy @inaccessible, by: Int) on FIELD
directive @third(shyC: Shy, by: Int) on FIELD
`, "a"))

	const document = `{ __schema { directives { name args { name } } } }`
	p, err := s.Prepare(mustOperation(t, document), nil, limits(), budget())
	if err != nil {
		t.Fatal(err)
	}
	// A directive with an argument that clients see, of a type that they do
	// not, is none of theirs; one whose argument is hidden goes without it.
	for text, want := range map[string]bool{
		`{"name":"first","args":[{"name":"by"}]}`:  true,
		`{"name":"second","args":[{"name":"by"}]}`: true,
		"third": false, "shy": false, "Shy": false,
	} {
		if got := strings.Contains(answer(p), text); got != want {
			t.Errorf("the answer to %s holds %q: %t, want %t\n%s", document, text, got, want, answer(p))
		}
	}
	if api := s.API(); strings.Contains(api, "shy") || strings.Contains(api, "Shy") {
		t.Errorf("API holds what is @inaccessible:\n%s", api)
	}

	for document, want := range map[string]string{
		`{ a @first(by: 1) b: a @second(by: 1) }`: "",
		`{ a @first(shyA: 1) }`:                   messageArgument,
		`{ a @second(shyB: 1) }`:                  messageArgument,
		`{ a @third(by: 1) }`:                     messageDirective,
	} {
		_, err := s.Prepare(mustOperation(t, document), nil, limits(), budget())
		if want == "" {
			if err != nil {
				t.Errorf("Prepare(%s) = %v, want none", document, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("Prepare(%s) = nil, want %q", document, want)
			continue
		}
		if message, _ := place(t, document, err); message != want {
			t.Errorf("Prepare(%s) = %q, want %q", document, message, want)
		}
		if text := strings.ToLower(err.Error()); strings.Contains(text, "shy") {
			t.Errorf("the refusal %q names what is @inaccessible", text)
		}
	}

	for name, sdl := range map[string]string{"Definition": s.Definition, "the schema of the subgraph": s.Subgraphs[0].SDL} {
		schema, err := syntax.ParseSchema(sdl)
		if err != nil {
			t.Fatalf("%s does not parse: %v", name, err)
		}
		got := map[string]string{}
		for i := range schema.Definitions {
			if d := &schema.Definitions[i]; d.Kind == syntax.DirectiveDefinition {
				var as []string
				for j := range d.Arguments {
					as = append(as, d.Arguments[j].Name)
				}
				got[d.Name] = strings.Join(as, " ")
			}
		}
		for directive, want := range map[string]string{"first": "shyA by", "second": "shyB by", "third": "shyC by"} {
			if got[directive] != want {
				t.Errorf("@%s has the arguments %q in %s, want %q", directive, got[directive], name, want)
			}
		}
	}
}

// TestTypes checks the types that a target of a fixed operation is held to: those that
// clients see, the fields and types of introspection among them. A scalar of GraphQL
// itself and an enum are plain, and another scalar is not.
func TestTypes(t *testing.T) {
	s := mustRead(t, compose(`@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`, `
type Query @join__type(graph: A) { items(like: Like): [Item!]! grid: [[Int]] node: Node any: Any shy: Int @inaccessible }
type Mutation @join__type(graph: A) { add: Item }
interface Node @join__type(graph: A) { id: ID! }
type Item implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID! size: Size data: JSON old: Item @inaccessible }
type Shy @join__type(graph: A) @inaccessible { id: ID! }
union Any @join__type(graph: A) @join__unionMember(graph: A, member: "Item") = Item
input Like @join__type(graph: A) { id: ID }
enum Size @join__type(graph: A) { S @join__enumValue(graph: A) L @join__enumValue(graph: A) }
enum Hidden @join__type(graph: A) @inaccessible { S @join__enumValue(graph: A) }
scalar JSON @join__type(graph: A)
`, "a"))
	for op, want := range map[syntax.OperationType]string{syntax.Query: "Query", syntax.Mutation: "Mutation", syntax.Subscription: ""} {
		if got := s.RootType(op); got != want {
			t.Errorf("RootType(%s) = %q, want %q", op, got, want)
		}
	}
	for _, tt := range []struct{ on, name, want string }{
		{"Query", "items", "[Item!]!"},
		{"Query", "grid", "[[Int]]"},
		{"Query", "__schema", "__Schema!"},
		{"Query", "__type", "__Type"},
		{"Query", "__typename", "String!"},
		{"Mutation", "add", "Item"},
		{"Node", "id", "ID!"},
		{"Item", "size", "Size"},
		{"Any", "__typename", "String!"},
		{"__Type", "fields", "[__Field!]"},
		{"Query", "shy", ""},
		{"Item", "old", ""},
		{"Shy", "id", ""},
		{"Shy", "__typename", ""},
		{"Mutation", "__schema", ""},
		{"Any", "id", ""},
		{"Like", "id", ""},
		{"Size", "S", ""},
		{"Size", "__typename", ""},
		{"Person", "name", ""},
		{"", "items", ""},
	} {
		got := ""
		if typ := s.FieldType(tt.on, tt.name); typ != nil {
			got = typ.String()
		}
		if got != tt.want {
			t.Errorf("FieldType(%s, %s) = %q, want %q", tt.on, tt.name, got, tt.want)
		}
	}
	for name, want := range map[string]bool{
		"Int": true, "Float": true, "String": true, "Boolean": true, "ID": true, "Size": true, "__TypeKind": true,
		"JSON": false, "Item": false, "Node": false, "Any": false, "Like": false, "__Type": false, "Hidden": false, "Person": false, "": false,
	} {
		if got := s.PlainType(name); got != want {
			t.Errorf("PlainType(%s) = %t, want %t", name, got, want)
		}
	}
}
