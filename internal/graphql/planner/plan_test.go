// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
)

var update = flag.Bool("update", false, "rewrite the golden files under testdata")

// compose returns a supergraph of federation version 2 with the subgraphs
// called graphs, whose enum values are their names in capitals. body holds
// the types.
func compose(body string, graphs ...string) string {
	var b strings.Builder
	b.WriteString("schema @link(url: \"https://specs.apollo.dev/link/v1.0\") @link(url: \"https://specs.apollo.dev/join/v0.5\", for: EXECUTION)" +
		" @link(url: \"https://specs.apollo.dev/inaccessible/v0.2\", for: SECURITY) {\n  query: Query\n")
	for _, op := range [...]string{"Mutation", "Subscription"} {
		if strings.Contains(body, "type "+op) {
			b.WriteString("  " + strings.ToLower(op) + ": " + op + "\n")
		}
	}
	b.WriteString("}\nenum join__Graph {\n")
	for _, g := range graphs {
		b.WriteString("  " + strings.ToUpper(g) + " @join__graph(name: \"" + g + "\", url: \"http://" + g + ".example/graphql\")\n")
	}
	b.WriteString("}\n" + body)
	return b.String()
}

// fixture returns a supergraph of the tests of package supergraph.
func fixture(t testing.TB, name string) string {
	t.Helper()
	sdl, err := os.ReadFile(filepath.Join("..", "supergraph", "testdata", name+".graphql")) //nolint:gosec // The path is one of that package's testdata.
	if err != nil {
		t.Fatal(err)
	}
	return string(sdl)
}

// memory is a budget that no operation of a test comes near.
func memory() *graphql.Budget { return graphql.NewBudget(1<<30, nil) }

// mustPlan plans a document with the values of variables, and checks that the
// plan is as short with every subgraph there is.
func mustPlan(t testing.TB, p *Planner, document, values string) *Call {
	t.Helper()
	o := mustOperation(t, document)
	c, err := p.Plan(t.Context(), o, []byte(values), wide(), memory())
	if err != nil {
		t.Fatalf("Plan(%s) = %v", document, explained(err))
	}
	prepared, err := p.engine.of.Prepare(o, []byte(values), wide(), memory())
	if err != nil {
		t.Fatal(err)
	}
	with, err := prepared.Participants()
	if err != nil {
		t.Fatal(err)
	}
	all := supergraph.Participants{Text: with.Text, Fields: with.Fields}
	for i := range p.engine.of.Subgraphs {
		all.Subgraphs = append(all.Subgraphs, i)
	}
	if other, err := p.engine.attempt(prepared, all, &meter{}); err == nil && other.Requests < c.Requests {
		t.Errorf("Plan(%s) takes %d requests, and %d with all subgraphs", document, c.Requests, other.Requests)
	}
	return c
}

// explained returns err with its cause.
func explained(err error) string {
	if err == nil {
		return "no error"
	}
	text := err.Error()
	if e, ok := errors.AsType[*graphql.Error](err); ok && e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}

// TestPlans holds the plans for operations on supergraphs of both versions of
// federation: what each subgraph is asked and when, by which keys for the
// objects of another one, and what the result is made of. A supergraph that
// both versions can write has the same plans in either.
func TestPlans(t *testing.T) {
	shop := [][2]string{
		{"a field of one subgraph", `{ topProducts(first: 2) { name price } }`},
		{"one with its default", `{ topProducts { name } }`},
		{"a field that another subgraph resolves", `{ product(upc: "1") { name reviews(first: 3) { body } } }`},
		{"a way there and back", `{ latestReviews { body product { name reviews { author } } } }`},
		{"a key that the operation asks for as well", `{ latestReviews { product { upc name } } }`},
		{"a key in the place of another field", `{ latestReviews { product { upc: name code: upc price } } }`},
		{"two subgraphs at a time", `{ topProducts { name } latestReviews { body } }`},
		{"one field twice", `{ a: product(upc: "1") { price } b: product(upc: "2") { price reviews { body } } }`},
		{"fields that a variable leaves out", `query ($on: Boolean!) { product(upc: "1") { name reviews @include(if: $on) { body } } }`},
		{"nothing that is left", `query ($on: Boolean!) { product(upc: "1") @include(if: $on) { name } }`},
		{"a subscription", `subscription { reviewAdded(upc: "1") { body product { upc price } } }`},
	}
	old := [][2]string{
		{"three subgraphs in turn", `{ book(isbn: "1") { title loans(open: true) { borrower { name email } } } }`},
		{"what a field requires", `{ overdue { book { postage } } }`},
		{"what is provided", `{ book(isbn: "1") { author { id name } } }`},
		{"more than what is provided", `{ book(isbn: "1") { author { name email } } }`},
		{"a mutation in each subgraph", `mutation { a: addBook(book: {isbn: "1", title: "A"}) { title } lend(isbn: "1", to: "2") { id borrower { name } } b: addBook(book: {isbn: "2", title: "B"}) { title loans { id } } }`},
	}
	library := [][2]string{
		{"what fields of an object type require", `{ book(isbn: "1") { title postage loans { borrower { name email } } } }`},
		{"a field that every subgraph resolves", `{ overdue { book { title author { name } } borrower { email } } version }`},
		{"a union", `{ search(text: "a") { __typename ... on Book { title loans { id } } ... on Person { name email loans { id } } } }`},
		{"an interface in it", `{ search(text: "a") { ... on Item { isbn title } } }`},
		{"a field that has another subgraph since", `{ book(isbn: "1") { rating wear } }`},
		{"mutations of two subgraphs in turn", `mutation { a1: addBook(book: {isbn: "1", title: "A"}) { title } l: lend(isbn: "1", to: "2") { id borrower { name } } a2: addBook(book: {isbn: "2", title: "B", tags: ["x"]}) { title loans { id } } }`},
		{"a subscription", `subscription { lent { id book { title } borrower { name } } }`},
		{"a directive for a subgraph", `{ me { name @cached(maxAge: 5) } }`},
		{"the schema beside a field", `{ __schema { queryType { name } } version t: __type(name: "Book") { name } }`},
		{"the schema alone", `{ __type(name: "Book") { name } }`},
		{"the names of types", `{ __typename me { __typename loans { __typename book { __typename title } } } }`},
	}
	for _, tc := range []struct {
		graph, plans string
		cases        [][2]string
	}{
		{"v1-two", "two.txt", shop},
		{"v2-two", "two.txt", shop},
		{"v1-three", "v1-three.txt", old},
		{"v2-three", "v2-three.txt", slices.Concat(old, library)},
	} {
		t.Run(tc.graph, func(t *testing.T) {
			s := mustRead(t, fixture(t, tc.graph))
			p := mustPlanner(t, s, newWorld(t, s), nil)
			var out strings.Builder
			for _, c := range tc.cases {
				call := mustPlan(t, p, c[1], `{"on":false}`)
				fmt.Fprintf(&out, "# %s\n%s\n%s", c[0], c[1], draw(t, call.Plan, p.engine))
				for _, key := range slices.Sorted(maps.Keys(call.introspected)) {
					fmt.Fprintf(&out, "with %s: %s\n", key, call.introspected[key])
				}
				out.WriteByte('\n')
			}
			golden(t, tc.plans, out.String())
		})
	}
}

// The supergraphs of TestPlansOfTypes, by what is hard to plan in them.
const (
	// shipping has a field of b that needs another one with an argument.
	shipping = `
type Query @join__type(graph: A) @join__type(graph: B) { item: Item @join__field(graph: A) }
type Item @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") {
  id: ID!
  price(in: String = "USD"): Int @join__field(graph: A) @join__field(graph: B, external: true)
  shipping(fast: Boolean): Int @join__field(graph: B, requires: "price(in: \"EUR\")")
}`
	// media has an interface for which an object type of b stands.
	media = `
type Query @join__type(graph: A) @join__type(graph: B) { new: Media @join__field(graph: A) best: [Media!] @join__field(graph: B) }
interface Media @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! title: String @join__field(graph: A) stars: Int @join__field(graph: B) }
type Film implements Media @join__implements(graph: A, interface: "Media") @join__type(graph: A, key: "id") { id: ID! title: String stars: Int @join__field minutes: Int }
type Song implements Media @join__implements(graph: A, interface: "Media") @join__type(graph: A, key: "id") { id: ID! title: String stars: Int @join__field }`
	// mixed has an interface and a union with other object types in each
	// subgraph, and names that only b has.
	mixed = `
type Query @join__type(graph: A) @join__type(graph: B) { node: Node @join__field(graph: A) hits: [Hit!] }
interface Node @join__type(graph: A) @join__type(graph: B) { id: ID! name: String @join__field(graph: B) next: Node @join__field(graph: A) }
interface Shown @join__type(graph: A) { id: ID! }
type Book implements Node & Shown @join__implements(graph: A, interface: "Node") @join__implements(graph: A, interface: "Shown") @join__implements(graph: B, interface: "Node") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: B) next: Node @join__field(graph: A) pages: Int @join__field(graph: A) }
type Film implements Node @join__implements(graph: A, interface: "Node") @join__implements(graph: B, interface: "Node") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: B) next: Node @join__field(graph: A) }
type Song @join__type(graph: B, key: "id") { id: ID! name: String }
union Hit @join__type(graph: A) @join__type(graph: B) @join__unionMember(graph: A, member: "Book") @join__unionMember(graph: B, member: "Book") @join__unionMember(graph: B, member: "Film") @join__unionMember(graph: B, member: "Song") = Book | Film | Song`
	// keys has a type whose keys lead from one subgraph to the next, and one
	// with a key of several fields.
	keys = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) @join__type(graph: D) { t: T @join__field(graph: A) place: Place @join__field(graph: A) }
type T @join__type(graph: A, key: "a") @join__type(graph: B, key: "a") @join__type(graph: B, key: "b") @join__type(graph: C, key: "b") @join__type(graph: C, key: "c") @join__type(graph: D, key: "c") {
  a: ID! @join__field(graph: A) @join__field(graph: B)
  b: ID! @join__field(graph: B) @join__field(graph: C)
  c: ID! @join__field(graph: C) @join__field(graph: D)
  last: Int @join__field(graph: D)
}
type Place @join__type(graph: A, key: "hall { id floor { n } } shelf") @join__type(graph: B, key: "hall { id floor { n } } shelf") { hall: Hall shelf: String! books: Int @join__field(graph: B) }
type Hall @join__type(graph: A) @join__type(graph: B) { id: ID! floor: Floor }
type Floor @join__type(graph: A) @join__type(graph: B) { n: ID! }`
	// tables has objects in a list of lists, and a field that leads back to
	// all others.
	tables = `
type Query @join__type(graph: A) @join__type(graph: B) { rows: [[Cell]!] @join__field(graph: A) viewer: Viewer! @join__field(graph: A) perhaps: Viewer @join__field(graph: A) version: Int @join__field(graph: A) @join__field(graph: B) build: Int @join__field(graph: B) }
type Cell @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! text: String @join__field(graph: A) note: String @join__field(graph: B) }
type Viewer @join__type(graph: A) { query: Query! name: String }`
	// payload has a subgraph without a query, whose mutation leads back to the
	// queries.
	payload = `
type Query @join__type(graph: A) @join__type(graph: B) { me: String @join__field(graph: A) }
type Mutation @join__type(graph: A) @join__type(graph: B) { add: Added @join__field(graph: B) }
type Added @join__type(graph: B) { ok: Boolean query: Query }`
	// partial has a field that two subgraphs resolve and one of them provides
	// a field below.
	partial = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { p: P @join__field(graph: A, provides: "name") @join__field(graph: B) }
type P @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! name: String @join__field(graph: A, external: true) @join__field(graph: C) rank: Int @join__field(graph: B) }`
)

// TestPlansOfTypes holds the plans for what is hard to plan of the types of a
// supergraph, and what is refused of it, and runs them.
func TestPlansOfTypes(t *testing.T) {
	for _, tc := range []struct {
		name, sdl string
		graphs    []string
		cases     [][2]string
	}{
		{"shipping", shipping, []string{"a", "b"}, [][2]string{
			{"a field that requires another with an argument", `{ item { shipping } }`},
			{"the same with other arguments beside it", `{ item { price(in: "GBP") shipping(fast: true) } }`},
			{"under the same name", `{ item { price shipping } }`},
		}},
		{"media", media, []string{"a", "b"}, [][2]string{
			{"a field of the type that stands for an interface", `{ new { title stars } }`},
			{"objects of that type", `{ best { id stars } }`},
			{"what the interface has", `{ best { stars title } }`},
			{"what one object type has", `{ best { __typename stars ... on Film { minutes } } }`},
		}},
		{"mixed", mixed, []string{"a", "b"}, [][2]string{
			{"an interface that the subgraph resolves", `{ node { __typename id } }`},
			{"one that another subgraph has to add to", `{ node { name } }`},
			{"interfaces in each other", `{ node { name next { name } } }`},
			{"fragments in each other", `{ node { ... on Shown { ... on Node { id name } } ... on Film { next { id } } } }`},
			{"a union that each subgraph knows more or less of", `{ hits { __typename ... on Book { pages name } ... on Song { name } } }`},
		}},
		{"keys", keys, []string{"a", "b", "c", "d"}, [][2]string{
			{"a way of three keys", `{ t { last } }`},
			{"a key of several fields", `{ place { books } }`},
		}},
		{"tables", tables, []string{"a", "b"}, [][2]string{
			{"a list of lists", `{ rows { id text } }`},
			{"one with fields of another subgraph", `{ rows { note } }`},
			{"a query below a field", `{ viewer { name query { version } } }`},
			{"one with fields of another subgraph", `{ viewer { query { version build } } }`},
			{"one that may not be there", `{ perhaps { query { build } } }`},
		}},
		{"payload", payload, []string{"a", "b"}, [][2]string{
			{"a mutation", `mutation { add { ok } }`},
			{"one that goes on with a query", `mutation { add { ok query { me } } }`},
		}},
		{"partial", partial, []string{"a", "b", "c"}, [][2]string{
			{"what is provided", `{ p { id name } }`},
			{"what is provided where the other subgraph is asked", `{ p { rank name } }`},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustRead(t, compose(tc.sdl, tc.graphs...))
			w := newWorld(t, s)
			p := mustPlanner(t, s, w, nil)
			r := newResolver(t)
			var out strings.Builder
			for _, c := range tc.cases {
				fmt.Fprintf(&out, "# %s\n%s\n", c[0], c[1])
				call, err := p.Plan(t.Context(), mustOperation(t, c[1]), nil, wide(), memory())
				if err != nil {
					fmt.Fprintf(&out, "refused: %s\n\n", explained(err))
					continue
				}
				out.WriteString(draw(t, call.Plan, p.engine) + "\n")
				mustAnswer(t, r, w, call, c[1], "")
			}
			golden(t, tc.name+".txt", out.String())
		})
	}
}

// golden compares got with a file under testdata.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path) //nolint:gosec // The path is one of this directory's testdata.
	if err != nil {
		t.Fatal(err)
	}
	if string(want) == got {
		return
	}
	a, b := strings.Split(string(want), "\n"), strings.Split(got, "\n")
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			t.Fatalf("%s:%d: got %s\nwant %s", path, i+1, b[i], a[i])
		}
	}
	t.Fatalf("%s has %d lines, and there are %d", path, len(a), len(b))
}
