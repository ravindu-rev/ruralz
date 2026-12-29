// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgraph"
)

// sizes is a supergraph with the lists that the points of an operation count.
func sizes(t *testing.T) *Supergraph {
	t.Helper()
	return mustRead(t, compose(`@link(url: "https://specs.apollo.dev/cost/v0.1")`, `
type Query @join__type(graph: A) {
  one: Item
  all: [Item]
  first(first: Int): [Item!]!
  usual(first: Int = 20, last: Int): [Item]
  limit(limit: Int!): [Item]
  big(first: Big): [Item]
  names(first: Int): [String]
  grid(first: Int): [[Item]]
  items(first: Int, last: Int): Items
  assumed: [Item] @cost__listSize(assumedSize: 7)
  sliced(first: Int, take: Int): [Item] @cost__listSize(slicingArguments: ["take"], assumedSize: 8)
  either(a: Int, b: Int): [Item] @cost__listSize(slicingArguments: ["a", "b"])
  page(take: Int): Items @listSize(slicingArguments: ["take"], sizedFields: ["edges"])
  node: Node
}
type Items @join__type(graph: A) { edges: [Edge] nodes: [Item] count: Int info: Info }
type Edge @join__type(graph: A) { cursor: String item: Item }
type Info @join__type(graph: A) { tags: [Item] }
interface Node @join__type(graph: A) { id: ID }
type Item implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID name: String all: [Item] one: Item first(first: Int): [Item] }
scalar Big @join__type(graph: A)
`, "a"))
}

// TestComplexity holds the points of operations
// (docs/architecture/07-multi-protocol.md "Complexity"), with 10 elements in
// a list of no size.
func TestComplexity(t *testing.T) {
	s := sizes(t)
	for _, tc := range []struct {
		name, document, variables string
		want                      int
	}{
		{"a field", `{ __typename }`, ``, 1},
		{"fields of one object", `{ one { id name } }`, ``, 3},
		{"a field twice", `{ one { id id } one { id } }`, ``, 5},
		{"a list of scalars", `{ names(first: 1000) }`, ``, 1},
		{"a list without a size", `{ all { id name } }`, ``, 1 + 10*2},
		{"a list in a list", `{ all { all { id } } }`, ``, 1 + 10*(1+10)},
		{"an object in a list", `{ all { one { id } } }`, ``, 1 + 10*2},

		{"a size in the text", `{ first(first: 3) { id } }`, ``, 1 + 3},
		{"no size where there could be one", `{ first { id } }`, ``, 1 + 10},
		{"a size of zero", `{ first(first: 0) { id } }`, ``, 1 + 10},
		{"a size below zero", `{ first(first: -5) { id } }`, ``, 1 + 10},
		{"a size of null", `{ first(first: null) { id } }`, ``, 1 + 10},
		{"a size by the schema", `{ usual { id } }`, ``, 1 + 20},
		{"a size in place of the schema's", `{ usual(first: 2) { id } }`, ``, 1 + 2},
		{"the greater of two sizes", `{ usual(first: 2, last: 5) { id } }`, ``, 1 + 5},
		{"a limit", `{ limit(limit: 6) { id } }`, ``, 1 + 6},
		{"sizes within sizes", `{ first(first: 3) { first(first: 4) { id } } }`, ``, 1 + 3*(1+4)},
		{"a size of a scalar of the graph", `{ big(first: 1e3) { id } }`, ``, 1 + 1000},
		{"a size as a string", `{ big(first: "30") { id } }`, ``, 1 + 30},
		{"lists of lists", `{ grid(first: 3) { id } }`, ``, 1 + 3*10},
		{"lists of lists without a size", `{ grid { id } }`, ``, 1 + 10*10},

		{"a size by a variable", `query ($n: Int) { first(first: $n) { id } }`, `{"n": 4}`, 1 + 4},
		{"no value of the variable", `query ($n: Int) { first(first: $n) { id } }`, `{}`, 1 + 10},
		{"null of the variable", `query ($n: Int) { first(first: $n) { id } }`, `{"n": null}`, 1 + 10},
		{"no value of the variable and a size by the schema", `query ($n: Int) { usual(first: $n) { id } }`, `{}`, 1 + 20},
		{"the default of the variable", `query ($n: Int = 5) { first(first: $n) { id } }`, `{}`, 1 + 5},
		{"a value for the default of the variable", `query ($n: Int = 5) { first(first: $n) { id } }`, `{"n": 6}`, 1 + 6},
		{"a string by a variable", `query ($n: Big) { big(first: $n) { id } }`, `{"n": "40"}`, 1 + 40},

		{"a connection", `{ items(first: 4) { edges { cursor item { id } } count } }`, ``, 1 + 1 + 4*3 + 1},
		{"a connection without a size", `{ items { edges { cursor } } }`, ``, 1 + 1 + 10},
		{"two lists of a connection", `{ items(first: 4) { edges { cursor } nodes { id } } }`, ``, 1 + 2 + 4 + 4},
		{"a list below a connection", `{ items(first: 4) { info { tags { id } } } }`, ``, 1 + 1 + 1 + 10},
		{"a connection by a fragment", `{ items(first: 4) { ...F } } fragment F on Items { edges { cursor } }`, ``, 1 + 1 + 4},

		{"an assumed size", `{ assumed { id } }`, ``, 1 + 7},
		{"another argument for the size", `{ sliced(take: 3) { id } }`, ``, 1 + 3},
		{"an assumed size without the argument", `{ sliced(first: 100) { id } }`, ``, 1 + 8},
		{"two arguments for the size", `{ either(a: 2, b: 3) { id } }`, ``, 1 + 3},
		{"one of the lists of an object", `{ page(take: 3) { edges { cursor } nodes { id } } }`, ``, 1 + 2 + 3 + 10},

		{"a fragment twice", `{ one { ...F ...F } } fragment F on Item { all { id } }`, ``, 1 + 2*(1+10)},
		{"fragments on an interface", `{ node { id ... on Item { name } } }`, ``, 3},
		{"what is skipped", `{ all { id name @skip(if: true) } }`, ``, 1 + 10*2},
		{"the schema", `{ __schema { types { name } } }`, ``, 1},
		{"a type", `{ __type(name: "Item") { name fields { name type { name } } } }`, ``, 1},
		{"a type under two names", `{ a: __type(name: "Item") { name } b: __type(name: "Node") { name } }`, ``, 2},
		{"the schema by a fragment twice", `{ ...F ...F } fragment F on Query { __schema { types { ...T } } } fragment T on __Type { fields { name } }`, ``, 2},
		{"fields beside the schema", `{ __typename __schema { types { name } } all { __typename } }`, ``, 1 + 1 + 1 + 10},
		{"the operation that client tools send", mockgraph.Introspection(9), ``, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := s.Prepare(mustOperation(t, tc.document), []byte(tc.variables), limits(), budget())
			if tc.variables == "" {
				p, err = s.Prepare(mustOperation(t, tc.document), nil, limits(), budget())
			}
			if err != nil {
				t.Fatalf("Prepare(%s, %s) = %v, want none", tc.document, tc.variables, err)
			}
			if p.Points != tc.want {
				t.Errorf("Prepare(%s, %s).Points = %d, want %d", tc.document, tc.variables, p.Points, tc.want)
			}
		})
	}

	// Without a request the default of a variable is its size, and one
	// without a default says nothing.
	for document, want := range map[string]int{
		`query ($n: Int = 5) { first(first: $n) { id } }`: 1 + 5,
		`query ($n: Int) { first(first: $n) { id } }`:     1 + 10,
		`query ($n: Int) { usual(first: $n) { id } }`:     1 + 20,
	} {
		p, err := s.PrepareAny(mustOperation(t, document), limits(), budget())
		if err != nil {
			t.Fatal(err)
		}
		if p.Points != want {
			t.Errorf("PrepareAny(%s).Points = %d, want %d", document, p.Points, want)
		}
	}
}

// TestComplexityWork counts operations whose points are past every number: at
// once, and as the greatest count there is.
func TestComplexityWork(t *testing.T) {
	s := sizes(t)
	count := func(document string) int {
		t.Helper()
		o := mustOperation(t, document)
		c := newChecker(s.schema, o, budget())
		if err := c.document(); err != nil {
			t.Fatal(err)
		}
		points, _, err := c.complexity(10)
		if err != nil {
			t.Fatal(err)
		}
		return points
	}
	var doubling strings.Builder
	doubling.WriteString("{ one { ...F0 } }")
	const levels = 150
	for i := range levels {
		fmt.Fprintf(&doubling, " fragment F%d on Item { ...F%d ...F%d }", i, i+1, i+1)
	}
	fmt.Fprintf(&doubling, " fragment F%d on Item { id }", levels)
	if got := count(doubling.String()); got != graphql.MaxCount {
		t.Errorf("points of fragments spread twice in each other = %d, want %d", got, graphql.MaxCount)
	}
	deep := "{ all { " + strings.Repeat("all { ", 100) + "id" + strings.Repeat(" }", 101) + " }"
	if got := count(deep); got != graphql.MaxCount {
		t.Errorf("points of a hundred lists in each other = %d, want %d", got, graphql.MaxCount)
	}
	greatest := "{ first(first: 2147483647) { first(first: 2147483647) { id } } }"
	if got := count(greatest); got != graphql.MaxCount {
		t.Errorf("points of the greatest sizes = %d, want %d", got, graphql.MaxCount)
	}
}
