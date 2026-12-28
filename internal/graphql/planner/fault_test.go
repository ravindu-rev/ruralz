// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
)

// TestFaults has a case for each thing that the engine alone plans wrongly or
// not at all. Ruralz plans the operation, and the plan answers rightly, or it
// is refused for what the plan of the engine would do.
func TestFaults(t *testing.T) {
	for _, tc := range []struct {
		name, graphs, sdl, operation string
		// refused is part of the cause where the operation has no plan.
		refused string
	}{
		{
			name:   "two ways that are four keys long",
			graphs: "a b c d e f",
			sdl: `
type Query @join__type(graph: A) { t: T }
type T @join__type(graph: A, key: "k1") @join__type(graph: B, key: "k1") @join__type(graph: B, key: "k2") @join__type(graph: C, key: "k2") @join__type(graph: C, key: "k3") @join__type(graph: D, key: "k3") @join__type(graph: D, key: "k4") @join__type(graph: D, key: "k5") @join__type(graph: E, key: "k4") @join__type(graph: F, key: "k5") {
  k1: ID! @join__field(graph: A) @join__field(graph: B)
  k2: ID! @join__field(graph: B) @join__field(graph: C)
  k3: ID! @join__field(graph: C) @join__field(graph: D)
  k4: ID! @join__field(graph: D) @join__field(graph: E)
  k5: ID! @join__field(graph: D) @join__field(graph: F)
  e: Int @join__field(graph: E)
  f: Int @join__field(graph: F)
}`,
			operation: `{ t { e f } }`,
			refused:   "the engine has a wrong plan",
		},
		{
			name:   "an object type that only one subgraph has of a union",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { hits: [Hit] }
union Hit @join__type(graph: A) @join__type(graph: B) @join__unionMember(graph: A, member: "Book") @join__unionMember(graph: B, member: "Book") @join__unionMember(graph: B, member: "Film") = Book | Film
type Book @join__type(graph: A) @join__type(graph: B) { title: String }
type Film @join__type(graph: B) { minutes: Int }`,
			operation: `{ hits { ... on Film { minutes } } }`,
		},
		{
			name:   "fragments on interfaces in each other",
			graphs: "a",
			sdl: `
type Query @join__type(graph: A) { node: Node }
interface Node @join__type(graph: A) { id: ID! }
interface Shown @join__type(graph: A) { id: ID! }
interface Sold @join__type(graph: A) { id: ID! price: Int }
type Book implements Node & Shown & Sold @join__type(graph: A) @join__implements(graph: A, interface: "Node") @join__implements(graph: A, interface: "Shown") @join__implements(graph: A, interface: "Sold") { id: ID! price: Int }
type Film implements Node & Shown @join__type(graph: A) @join__implements(graph: A, interface: "Node") @join__implements(graph: A, interface: "Shown") { id: ID! }
type Song implements Node & Sold @join__type(graph: A) @join__implements(graph: A, interface: "Node") @join__implements(graph: A, interface: "Sold") { id: ID! price: Int }`,
			operation: `{ node { ... on Shown { ... on Node { ... on Sold { price } } } } }`,
		},
		{
			name:   "one request below two types that waits for others",
			graphs: "a b c",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { nodes: [Node!]! @join__field(graph: A) }
interface Node @join__type(graph: A) { of: T }
type X implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: B, key: "id") { id: ID! of: T @join__field(graph: A) }
type Y implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: B, key: "id") { id: ID! of: T @join__field(graph: B) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! c: String @join__field(graph: C) }`,
			operation: `{ nodes { of { c } } }`,
		},
		{
			name:   "a field of an interface that the subgraph only knows on one type",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { node: Node @join__field(graph: A) }
interface Node @join__type(graph: A) @join__type(graph: B) { id: ID! name: String }
type X implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: B, key: "id") @join__implements(graph: B, interface: "Node") { id: ID! name: String @join__field(graph: A, external: true) @join__field(graph: B) }
type Y implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") { id: ID! name: String }`,
			operation: `{ node { name } }`,
		},
		{
			name:   "a field that the interface of the subgraph does not have",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { node: Node @join__field(graph: A) }
interface Node @join__type(graph: A) @join__type(graph: B) { id: ID! name: String @join__field(graph: B) }
type X implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: B, key: "id") @join__implements(graph: B, interface: "Node") { id: ID! name: String @join__field(graph: B) }
type Y implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") { id: ID! name: String }`,
			operation: `{ node { name } }`,
		},
		{
			name:   "a field that one of two subgraphs provides",
			graphs: "a b c",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { t: T @join__field(graph: A, provides: "name") @join__field(graph: B) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! name: String @join__field(graph: A, external: true) @join__field(graph: C) rank: Int @join__field(graph: B) }`,
			operation: `{ t { rank name } }`,
		},
		{
			name:   "a field that is provided and required",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) @join__field(graph: B, provides: "name") }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: A) @join__field(graph: B, external: true) rank: Int @join__field(graph: A) label: String @join__field(graph: B, requires: "name") }`,
			operation: `{ t { label rank } }`,
		},
		{
			name:   "a field that two subgraphs resolve with other object types",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { node: Node }
interface Node @join__type(graph: A) @join__type(graph: B) { id: ID! }
type X implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: B, key: "id") @join__implements(graph: B, interface: "Node") { id: ID! x: Int @join__field(graph: A) y: Int @join__field(graph: B) }
type Y implements Node @join__type(graph: B, key: "id") @join__implements(graph: B, interface: "Node") { id: ID! y: Int }`,
			operation: `{ node { ... on X { x y } ... on Y { y } } }`,
		},
		{
			name:   "a mutation of that kind",
			graphs: "a b c",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { x: Int }
type Mutation @join__type(graph: A) @join__type(graph: B) { make: [Node!]! }
interface Node @join__type(graph: A) @join__type(graph: B) { id: ID! }
type X implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: B, key: "id") @join__implements(graph: B, interface: "Node") { id: ID! }
type Y implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: C, key: "id") { id: ID! c: String @join__field(graph: C) }
type Z implements Node @join__type(graph: B, key: "id") @join__implements(graph: B, interface: "Node") @join__type(graph: C, key: "id") { id: ID! c: String @join__field(graph: C) }`,
			operation: `mutation { make { ... on Y { c } ... on Z { c } id } }`,
		},
		{
			name:   "a request for the objects in a list of one type",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { nodes: [Node] @join__field(graph: A) }
interface Node @join__type(graph: A) { of: [T] }
type X implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { of: [T] }
type Y implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { of: [T] }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID a: String @join__field(graph: A) b: String @join__field(graph: B) }`,
			operation: `{ nodes { ... on X { of { b } } ... on Y { of { __typename a } } } }`,
		},
		{
			name:   "the names of types of which nothing is selected",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { node: Node @join__field(graph: B) }
interface Node @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! stars: Int @join__field(graph: B) }
type X implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") { id: ID! stars: Int @join__field x: Int }
type Y implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") { id: ID! stars: Int @join__field }`,
			operation: `{ node { stars ... on X { x } } }`,
		},
		{
			name:   "a request below a type that stands for an interface",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { nodes: [Node] @join__field(graph: B) }
interface Node @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! }
type X implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") { id: ID! of: T }
type Y implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") { id: ID! }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! b: String @join__field(graph: B) }`,
			operation: `{ nodes { ... on X { of { b } } } }`,
		},
		{
			name:   "a field of a type whose key resolves nothing",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", resolvable: false) { id: ID! b: String @join__field(graph: B) }`,
			operation: `{ t { b } }`,
			refused:   `Cannot query field "b"`,
		},
		{
			name:   "objects in a list of lists",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { rows: [[T]] @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! b: String @join__field(graph: B) }`,
			operation: `{ rows { b } }`,
			refused:   `at rows it asks "b" for objects in a list of lists, where the engine finds none`,
		},
		{
			name:   "the queries of another subgraph below the objects of a list",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { all: [Viewer] @join__field(graph: A) a: Int @join__field(graph: A) b: Int @join__field(graph: B) }
type Viewer @join__type(graph: A) { query: Query! }`,
			operation: `{ all { query { a b } } }`,
			refused:   `it asks "b" for fields of the type "Query" below an object that may not be there`,
		},
		{
			name:   "those below an object that may be null",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { viewer: Viewer @join__field(graph: A) a: Int @join__field(graph: A) b: Int @join__field(graph: B) }
type Viewer @join__type(graph: A) { query: Query! }`,
			operation: `{ viewer { query { a b } } }`,
			refused:   `it asks "b" for fields of the type "Query" below an object that may not be there`,
		},
		{
			name:   "a mutation whose value two subgraphs have in part",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { x: Int }
type Mutation @join__type(graph: A) @join__type(graph: B) { do: Done }
type Done @join__type(graph: A) @join__type(graph: B) { a: String @join__field(graph: A) b: String @join__field(graph: B) }`,
			operation: `mutation { do { a b } }`,
			refused:   `it runs the mutation "do" more than once`,
		},
		{
			name:   "the same with an entity",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { x: Int }
type Mutation @join__type(graph: A) @join__type(graph: B) { do: Done }
type Done @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! a: String @join__field(graph: A) b: String @join__field(graph: B) }`,
			operation: `mutation { do { a b } }`,
		},
		{
			name:   "a mutation after one that another subgraph adds to",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { x: Int }
type Mutation @join__type(graph: A) @join__type(graph: B) { one: Done @join__field(graph: A) two: Done @join__field(graph: A) }
type Done @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! b: String @join__field(graph: B) }`,
			operation: `mutation { one { b } two { b } again: one { id } }`,
		},
		{
			name:   "nothing but names of types that two subgraphs have",
			graphs: "a b",
			sdl: `
type Query @join__type(graph: A) @join__type(graph: B) { all: [V] }
type V @join__type(graph: A) @join__type(graph: B) { of: [T] }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! }`,
			operation: `{ all { of { __typename } } }`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustRead(t, compose(tc.sdl, strings.Fields(tc.graphs)...))
			w := newWorld(t, s)
			p := mustPlanner(t, s, w, nil)
			c, err := p.Plan(t.Context(), mustOperation(t, tc.operation), nil, wide(), memory())
			if tc.refused != "" {
				var e *graphql.Error
				if !errors.As(err, &e) || e.Code != graphql.CodeRefused || e.Message != messageNoPlan || !strings.Contains(explained(err), tc.refused) {
					t.Errorf("Plan(%s) = %v, want a refusal with %q", tc.operation, explained(err), tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatalf("Plan(%s) = %v", tc.operation, explained(err))
			}
			t.Log("\n" + draw(t, c.Plan, p.engine))
			mustAnswer(t, newResolver(t), w, c, tc.operation, "")
		})
	}
}
