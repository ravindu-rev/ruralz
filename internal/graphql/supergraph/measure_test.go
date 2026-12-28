// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
)

// entity returns a supergraph whose subgraphs s0, s1 and so on have the type
// T with the keys of stops, as keyed takes them. The subgraph s3 resolves the
// field t3 of Query, which is a T, and the field f3 of T.
func entity(t *testing.T, stops ...string) string {
	t.Helper()
	gs := keyed(t, stops...)
	var names, fields []string
	var query, types strings.Builder
	in := map[string][]string{}
	for i := range gs {
		graph := fmt.Sprintf("S%d", i)
		names = append(names, gs[i].Name)
		fmt.Fprintf(&query, " @join__type(graph: %s)", graph)
		if len(gs[i].Keys) == 0 {
			fmt.Fprintf(&types, " @join__type(graph: %s)", graph)
		}
		for _, k := range gs[i].Keys {
			fmt.Fprintf(&types, " @join__type(graph: %s, key: %q, resolvable: %v)", graph, k.Set, !k.SourceOnly)
			for f := range strings.FieldsSeq(k.Set) {
				if in[f] == nil {
					fields = append(fields, f)
				}
				if !slices.Contains(in[f], graph) {
					in[f] = append(in[f], graph)
				}
			}
		}
	}
	query.WriteString(" {")
	types.WriteString(" {")
	for i := range gs {
		fmt.Fprintf(&query, " t%d: T @join__field(graph: S%d)", i, i)
		fmt.Fprintf(&types, " f%d: Int @join__field(graph: S%d)", i, i)
	}
	for _, f := range fields {
		types.WriteString(" " + f + ": ID!")
		for _, graph := range in[f] {
			types.WriteString(" @join__field(graph: " + graph + ")")
		}
	}
	return compose("", "type Query"+query.String()+" }\ntype T"+types.String()+" }", names...)
}

// own returns a selection of the fields that the subgraphs called by their
// numbers have for themselves.
func own(graphs ...int) string {
	var b strings.Builder
	for _, i := range graphs {
		fmt.Fprintf(&b, "f%d ", i)
	}
	return b.String()
}

// numbers returns the numbers below n.
func numbers(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// told writes the subgraphs of p by their names, each with the keys that the
// planner is not told of, and a minus where it is told that these are returned.
func told(s *Supergraph, p Participants) string {
	var out []string
	for _, i := range p.Subgraphs {
		g := s.Subgraphs[i]
		text := g.Name
		for _, u := range p.Unused {
			if u.Subgraph != i {
				continue
			}
			text += " " + g.Keys[u.Key].Type + "{" + g.Keys[u.Key].Set + "}"
			if u.Returned {
				text += "-"
			}
		}
		out = append(out, text)
	}
	return strings.Join(out, ", ")
}

// planned prepares a document for planning, with no limit in its way.
func planned(t *testing.T, s *Supergraph, document string) *Prepared {
	t.Helper()
	most := graphql.Limits{MaxDepth: graphql.MaxCount, MaxAliases: graphql.MaxCount, MaxFields: graphql.MaxCount, MaxComplexity: graphql.MaxCount, DefaultListSize: 1, Introspection: true}
	p, err := s.PrepareAny(mustOperation(t, document), most, budget())
	if err != nil {
		t.Fatalf("PrepareAny(%.200s): %v", document, err)
	}
	return p
}

// TestParticipants holds which subgraphs an operation is planned with: those
// that resolve what it selects, those that they need something of for it, and
// those that lead from one to another. all is what it is planned with once
// that gives no plan, empty where there is no more.
func TestParticipants(t *testing.T) {
	const (
		all = "books, loans, people"
		// needs has the entity T in the subgraphs a, b and c, where b
		// resolves y with fields of c, one of them on the entity U, whose
		// field q is that of d alone.
		needs = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) @join__type(graph: D) { t: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") {
  id: ID!
  z: Int @join__field(graph: B, external: true) @join__field(graph: C)
  u: U @join__field(graph: B, external: true) @join__field(graph: C)
  x: Int @join__field(graph: A, requires: "id")
  y: Int @join__field(graph: B, requires: "z")
  w: Int @join__field(graph: B, requires: "u { q }")
}
type U @join__type(graph: B) @join__type(graph: C, key: "id") @join__type(graph: D, key: "id") {
  id: ID! @join__field(graph: C) @join__field(graph: D)
  q: Int @join__field(graph: B, external: true) @join__field(graph: D)
}`
		// abstract has an interface whose objects are in different subgraphs.
		abstract = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { n: N @join__field(graph: A) }
interface N @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { id: ID! f: Int g: Int }
type X implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f: Int @join__field(graph: A) g: Int @join__field(graph: B) }
type Y implements N @join__implements(graph: A, interface: "N") @join__implements(graph: C, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: C, key: "id") { id: ID! f: Int @join__field(graph: A) g: Int @join__field(graph: C) }`
		// stands has an interface that an object type of b stands for.
		stands = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { m: M @join__field(graph: A) top: M @join__field(graph: B) }
interface M @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! name: String @join__field(graph: A) stars: Int @join__field(graph: B) }
type X implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") @join__type(graph: C, key: "id") { id: ID! name: String @join__field(graph: A) stars: Int @join__field x: Int @join__field(graph: C) }`
		// united has a union of an entity that b leads from a to c, and an
		// interface of it that c alone has.
		united = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) @join__type(graph: D) { hits: [Hit] @join__field(graph: A) x: Int @join__field(graph: D) }
union Hit @join__type(graph: A) @join__unionMember(graph: A, member: "X") = X
interface Sold @join__type(graph: C) { price: Int }
type X implements Sold @join__implements(graph: C, interface: "Sold") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: B, key: "sku") @join__type(graph: C, key: "sku") {
  id: ID! @join__field(graph: A) @join__field(graph: B)
  sku: ID! @join__field(graph: B) @join__field(graph: C)
  price: Int @join__field(graph: C)
}`
	)
	file, err := os.ReadFile("testdata/v2-three.graphql")
	if err != nil {
		t.Fatal(err)
	}
	library := string(file)
	for _, tc := range []struct {
		name, sdl, document, want, all string
	}{
		{"nothing of a subgraph", library, `{ __typename }`, "", all},
		{"the schema alone", library, `{ __schema { types { name } } }`, "", all},
		{"a field of one subgraph", library, `{ book(isbn: "1") { title } }`, "books", all},
		{"a root field of each subgraph", library, `{ version }`, all, ""},
		{"a key that every subgraph returns", library, `{ overdue { borrower { id } } }`, "loans", all},
		{"fields of an entity in two subgraphs", library, `{ overdue { book { title } } }`, "books, loans", all},
		{"a field with a @requires that another subgraph resolves", library, `{ overdue { book { postage } } }`, "books, loans", all},
		{"a union", library, `{ search(text: "a") { ... on Person { email } } }`, "books, people", all},
		{"fragments of one type", library, `{ search(text: "a") { ... on Book { loans { id } } } }`, "books, loans", all},
		{"a mutation", library, `mutation { lend(isbn: "1", to: "2") { id } }`, "loans", all},
		{"a subscription", library, `subscription { lent { borrower { name } } }`, "loans, people", all},

		{"a @requires on a field of a third subgraph", compose("", needs, "a", "b", "c", "d"), `{ t { y } }`, "a, b, c", "a, b, c, d"},
		{"a @requires on a field of an object of a fourth", compose("", needs, "a", "b", "c", "d"), `{ t { w } }`, "a, b, c, d", ""},
		{"a @requires on what every subgraph returns", compose("", needs, "a", "b", "c", "d"), `{ t { x } }`, "a", "a, b, c, d"},
		{"a field of an interface", compose("", abstract, "a", "b", "c"), `{ n { g } }`, "a, b, c", ""},
		{"a field of one object type of an interface", compose("", abstract, "a", "b", "c"), `{ n { ... on X { g } } }`, "a, b", "a, b, c"},
		{"what each object type has where the interface is", compose("", abstract, "a", "b", "c"), `{ n { id } }`, "a", "a, b, c"},
		{"an object that stands for an interface", compose("", stands, "a", "b", "c"), `{ top { name } }`, "a, b, c", ""},

		{"a way through a third subgraph from a union", compose("", united, "a", "b", "c", "d"), `{ hits { ... on X { price } } }`, "a, b, c", "a, b, c, d"},
		{"one for a fragment that is written for each type", compose("", united, "a", "b", "c", "d"), `{ hits { ... on Sold { price } } }`, "a, b, c", "a, b, c, d"},
		{"a way through a third subgraph", entity(t, "id", "sku", "id, sku"), `{ t0 { f1 } }`, "s0, s1, s2", ""},
		{"ways that need no third subgraph", entity(t, "id", "id, sku", "id, sku", "sku"), `{ t1 { f2 } }`, "s1, s2", "s0, s1, s2, s3"},
		{"a longer key, of which any subgraph may have the rest", entity(t, "id", "id org", "id", "id"), `{ t0 { f1 } }`, "s0, s1, s2, s3", ""},
		{"a longer key that a subgraph leads to", entity(t, "id", "id org", "id, id org", "id"), `{ t0 { f1 } }`, "s0, s1, s2", "s0, s1, s2, s3"},

		{"two keys of a few subgraphs", entity(t, "4 * id, sku", "sku"), `{ t0 { ` + own(numbers(5)...) + `} }`, "s0, s1, s2, s3, s4", ""},
		{
			"a second key that no way needs", entity(t, "7 * id, sku", "id"), `{ t0 { ` + own(numbers(7)...) + `} }`,
			"s0 T{sku}, s1 T{sku}, s2 T{sku}, s3 T{sku}, s4 T{sku}, s5 T{sku}, s6 T{sku}", "s0 T{sku}, s1 T{sku}, s2 T{sku}, s3 T{sku}, s4 T{sku}, s5 T{sku}, s6 T{sku}, s7",
		},
		{
			"a second key that all have", entity(t, "7 * id, sku", "sku"), `{ t0 { ` + own(numbers(8)...) + `} }`,
			"s0 T{id}, s1 T{id}, s2 T{id}, s3 T{id}, s4 T{id}, s5 T{id}, s6 T{id}, s7", "",
		},
		{
			"two keys that one subgraph leads between", entity(t, "7 * id, sku", "2 * sku", "2 * id"), `{ t0 { ` + own(numbers(11)...) + `} }`,
			"s0 T{sku}-, s1 T{sku}-, s2 T{sku}-, s3 T{sku}-, s4 T{sku}-, s5 T{sku}-, s6, s7, s8, s9, s10", "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustRead(t, tc.sdl)
			p := planned(t, s, tc.document)
			got, err := p.Participants()
			if err != nil {
				t.Fatalf("Participants(%s) = %v", tc.document, err)
			}
			if text := told(s, got); text != tc.want {
				t.Errorf("Participants(%s) = %q, want %q", tc.document, text, tc.want)
			}
			more, ok := p.Settled(true)
			if text := told(s, more); text != tc.all || ok != (tc.all != "") {
				t.Errorf("Settled(true) of %s = %q, %v, want %q", tc.document, text, ok, tc.all)
			}
		})
	}
}

// faces returns a supergraph whose subgraph a returns objects of the
// interfaces N, M and K, with n object types each, and of the union U of up to
// three of them. It resolves all their fields but the names, which are in b.
func faces(n int) string {
	var b strings.Builder
	b.WriteString(`
type Query @join__type(graph: A) @join__type(graph: B) { node: N @join__field(graph: A) pair: U @join__field(graph: A) }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! name: String @join__field(graph: B) title: String @join__field(graph: A) next: N @join__field(graph: A) pair: U @join__field(graph: A) below: O @join__field(graph: A) }
interface M @join__type(graph: A) { id: ID! name: String @join__field title: String next: N }
interface K @join__type(graph: A) { id: ID! name: String @join__field title: String }
type O @join__type(graph: A) { node: N title: String }
union U @join__type(graph: A)`)
	of := " ="
	for i := range min(n, 3) {
		fmt.Fprintf(&b, ` @join__unionMember(graph: A, member: "X%d")`, i)
		of += fmt.Sprintf(" | X%d", i)
	}
	b.WriteString(of)
	for i := range n {
		fmt.Fprintf(&b, `
type X%d implements N & M & K @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__implements(graph: A, interface: "M") @join__implements(graph: A, interface: "K") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") {
  id: ID! name: String @join__field(graph: B) title: String @join__field(graph: A) next: N @join__field(graph: A) pair: U @join__field(graph: A) below: O @join__field(graph: A)
}`, i)
	}
	return compose("", b.String(), "a", "b")
}

// TestFields holds how many fields an operation has as the planner gets it,
// with what it selects on an interface or a union once for each object type
// where a subgraph that may return the objects does not resolve all of that. It
// is 0 for an operation with too many.
func TestFields(t *testing.T) {
	next := func(levels int, each, s string) string {
		return "{ node { " + strings.Repeat(each+" next { ", levels) + s + strings.Repeat(" }", levels) + " } }"
	}
	// edge has 1 + 10 * 9 + 100 * 9 + 1000 * 9 fields, and more of Query.
	edge := func(more int) string {
		return "{ node { name " + aliases(7, "title") + "next { name " + aliases(7, "title") + "next { " + aliases(9, "name") + "} } } " + aliases(more, "__typename") + "}"
	}
	const (
		// The interface N has the types X and Y in a, and Y and Z in c, and
		// both return n.
		two = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { n: N @join__field(graph: A) @join__field(graph: C) }
interface N @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { id: ID! f: Int @join__field(graph: B) @join__field(graph: C) g: Int @join__field(graph: B) }
type X implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f: Int @join__field(graph: B) g: Int @join__field(graph: B) }
type Y implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__implements(graph: C, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! f: Int @join__field(graph: B) @join__field(graph: C) g: Int @join__field(graph: B) }
type Z implements N @join__implements(graph: B, interface: "N") @join__implements(graph: C, interface: "N") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! f: Int @join__field(graph: B) @join__field(graph: C) g: Int @join__field(graph: B) }`
		// The field n is an X in the subgraph a, and the clients do not see
		// the type Y.
		one = `
type Query @join__type(graph: A) @join__type(graph: B) { n: N @join__field(graph: A, type: "X") m: N @join__field(graph: A) }
interface N @join__type(graph: A) { id: ID! f: Int @join__field }
type X implements N @join__implements(graph: A, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f: Int @join__field(graph: B) }
type Y implements N @join__implements(graph: A, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @inaccessible { id: ID! f: Int @join__field(graph: B) }`
		// The union U has X in both subgraphs, and Y and Z in one each.
		some = `
type Query @join__type(graph: A) @join__type(graph: B) { u: U }
union U @join__type(graph: A) @join__type(graph: B) @join__unionMember(graph: A, member: "X") @join__unionMember(graph: B, member: "X") @join__unionMember(graph: A, member: "Y") @join__unionMember(graph: B, member: "Z") = X | Y | Z
type X @join__type(graph: A) @join__type(graph: B) { f: Int }
type Y @join__type(graph: A) { f: Int }
type Z @join__type(graph: B) { f: Int }`
		// An object type of b stands for the interface M, and x is that of c.
		stands = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { m: M @join__field(graph: B) }
interface M @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! stars: Int @join__field(graph: B) }
type X implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") @join__type(graph: C, key: "id") { id: ID! stars: Int @join__field x: Int @join__field(graph: C) }
type Y implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") @join__type(graph: C, key: "id") { id: ID! stars: Int @join__field x: Int @join__field(graph: C) }`
	)
	ten := faces(10)
	hidden := `@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`
	for _, tc := range []struct {
		name, sdl, document string
		want                int
	}{
		{"an interface", ten, next(0, "", "id name"), 1 + 10*2},
		{"an interface that the subgraph resolves", ten, next(0, "", "id title"), 1 + 2},
		{"an interface in an interface", ten, next(1, "name", "id name"), 1 + 10*(2+10*2)},
		{"interfaces to a depth of 2", ten, next(2, "name", "id name"), 1 + 10*(2+10*(2+10*2))},
		{"interfaces to a depth of 3", ten, next(3, "name", "id name"), 0},
		{"interfaces to a depth of 6", ten, next(6, "name", "id name"), 0},
		{"interfaces that the subgraph resolves to a depth of 6", ten, next(6, "title", "id title"), 1 + 6*2 + 2},
		{"interfaces of which it resolves all but the last", ten, next(6, "title", "id name"), 1 + 6*2 + 10*2},
		{"three object types to a depth of 6", faces(3), next(6, "name", "name"), 1 + 3*(2+3*(2+3*(2+3*(2+3*(2+3*(2+3))))))},
		{"the most that is planned", ten, edge(9), MaxFields},
		{"one field more", ten, edge(10), 0},

		{"a union", ten, "{ pair { ... on N { name } } }", 1 + 3},
		{"a union that the subgraph resolves", ten, "{ pair { ... on N { title } ... on X1 { id } } }", 1 + 2},
		{"a union with fields of the other subgraph in object types", ten, "{ pair { ... on X0 { name } ... on X1 { name } } }", 1 + 2},
		{"the type of an object of a union", ten, "{ pair { __typename ... on N { name } } }", 1 + 3*2},
		{"the type of an object of an interface", ten, "{ node { __typename name } }", 1 + 10*2},
		{"a union in an interface", ten, "{ node { name pair { ... on N { name } } } }", 1 + 10*(1+1+3)},
		{"a union in an interface that is resolved", ten, "{ node { pair { ... on N { name } } } }", 1 + 1 + 3},
		{"an interface in a union", ten, "{ pair { ... on N { name next { name } } } }", 1 + 3*(1+1+10)},
		{"an object type between two interfaces", ten, "{ node { name below { title node { name } } } }", 1 + 10*(1+1+1+1+10)},
		{"a resolved level between two that are not", ten, "{ node { name next { title next { name } } } }", 1 + 10*(1+1+1+1+10)},

		// Conditions in each other are for the objects that meet all of them.
		{"fragments in each other", ten, "{ node { ... on M { ... on K { name } } } }", 1 + 10},
		{"fragments in each other in an interface", ten, "{ node { ... on K { ... on M { name next { ... on K { ... on M { name } } } } } } }", 1 + 10*(1+1+10)},
		{"a fragment on an interface in a union and in an interface", ten, "{ pair { ... on M { ... on K { title } next { ... on K { title } } } } }", 1 + 1 + 1 + 1},
		{"what two fragments select under one name", ten, "{ node { name ... on M { next { title } } ... on X0 { next { name } } } }", 1 + 9*(1+1+1) + (1 + 1 + 10*2)},
		{"what they select where the subgraph resolves it", ten, "{ node { ... on M { next { title } } ... on X0 { next { name } } } }", 1 + (1 + 1) + (1 + 10)},
		{"a field that the interface has and an object type has again", ten, "{ node { name ... on X0 { name } } }", 1 + 10},

		{"two subgraphs of which one resolves an interface", compose("", two, "a", "b", "c"), "{ n { f } }", 1 + 3},
		{"two subgraphs with other object types each", compose("", two, "a", "b", "c"), "{ n { g } }", 1 + 3},
		{"an object type in the place of the interface", compose("", one, "a", "b"), "{ n { f } }", 1 + 1},
		{"an object type that clients do not see", compose(hidden, one, "a", "b"), "{ m { f } }", 1 + 1},
		{"a union with other object types in each subgraph", compose("", some, "a", "b"), "{ u { ... on X { f } ... on Y { f } } }", 1 + 2},
		{"a union with what each subgraph has", compose("", some, "a", "b"), "{ u { ... on X { f } } }", 1 + 1},
		{"an object type that the subgraph does not return", compose("", two, "a", "b", "c"), "{ n { ... on Z { f a: f } } }", 1 + 2},
		{"an object type that stands for an interface", compose("", stands, "a", "b", "c"), "{ m { stars ... on X { x } } }", 1 + (1 + 2) + (1 + 1)},
		{"its name beside the fragments", compose("", stands, "a", "b", "c"), "{ m { __typename stars ... on X { x } } }", 1 + (1 + 3) + (1 + 2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planned(t, mustRead(t, tc.sdl), tc.document).Participants()
			if got.Fields != tc.want || (err != nil) != (tc.want == 0) {
				t.Errorf("Participants(%.300s).Fields = %d, %v, want %d", tc.document, got.Fields, err, tc.want)
			}
		})
	}
}

// TestPlanBounds holds the bounds on what an operation takes to plan, each
// with an operation that is just within it and one that is beyond it.
func TestPlanBounds(t *testing.T) {
	// many returns the selection s under n names in the field over, and each
	// the same in each of a hundred of these.
	many := func(over string, n int, s string) string { return "{ " + over + " { " + aliases(n, s) + "} }" }
	each := func(over, on string, n int, s, more string) string {
		return "{ " + aliases(100, over+" { ...F }") + more + " } fragment F on " + on + " { " + aliases(n, s) + "}"
	}
	// objects has an interface with eleven object types in the subgraph a.
	// The field f is that of a, and g that of b.
	objects := `
type Query @join__type(graph: A) @join__type(graph: B) { n: N @join__field(graph: A) }
interface N @join__type(graph: A) { id: ID! f: Int g: Int @join__field }`
	for i := range 11 {
		objects += fmt.Sprintf(`
type X%d implements N @join__implements(graph: A, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f: Int @join__field(graph: A) g: Int @join__field(graph: B) }`, i)
	}
	// nested has the type T that seven subgraphs return, one of them with id
	// for its field of that name.
	nested := func(id string) string {
		return compose("", `
type Query @join__type(graph: A) { t: T @join__field(graph: A) }
type T @join__type(graph: A) @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") @join__type(graph: D, key: "id") @join__type(graph: E, key: "id") @join__type(graph: F, key: "id") @join__type(graph: G, key: "id") {
  id: ID! `+id+` @join__field(graph: B) @join__field(graph: C) @join__field(graph: D) @join__field(graph: E) @join__field(graph: F) @join__field(graph: G)
  t: T
  leaf: Int
}`, "a", "b", "c", "d", "e", "f", "g")
	}
	deep := func(levels int) string {
		return "{ " + strings.Repeat("t { ", levels) + "leaf" + strings.Repeat(" }", levels) + " }"
	}
	// wide has the entity T in forty subgraphs. asks also has one entity in
	// each of these, and another one with a field for which all of them are
	// asked.
	var graphs []string
	var typed, askable, needed strings.Builder
	for i := range 40 {
		graphs = append(graphs, fmt.Sprintf("s%d", i))
		fmt.Fprintf(&typed, ` @join__type(graph: S%d, key: "id")`, i)
		fmt.Fprintf(&askable, ` f%d: Int @join__field(graph: S%d)`, i, i)
		if i > 0 {
			fmt.Fprintf(&askable, ` @join__field(graph: S0, external: true)`)
		}
		fmt.Fprintf(&needed, " f%d", i)
	}
	wide := entity(t, "40 * id")
	// below has an interface of eleven object types in the subgraph s0, with
	// g in s1, and each of them has the entity T that forty subgraphs have.
	var eleven strings.Builder
	eleven.WriteString(`
type Query @join__type(graph: S0) @join__type(graph: S1) { n: N @join__field(graph: S0) t: T @join__field(graph: S0) }
interface N @join__type(graph: S0) @join__type(graph: S1) { id: ID! g: Int @join__field(graph: S1) t: T @join__field(graph: S0) }
type T` + typed.String() + ` { id: ID!` + askable.String() + ` }`)
	for i := range 11 {
		fmt.Fprintf(&eleven, `
type X%d implements N @join__implements(graph: S0, interface: "N") @join__implements(graph: S1, interface: "N") @join__type(graph: S0, key: "id") @join__type(graph: S1, key: "id") { id: ID! g: Int @join__field(graph: S1) t: T @join__field(graph: S0) }`, i)
	}
	below := compose("", eleven.String(), graphs...)
	// lost has such an interface over the type T of nested.
	lost := `
type Query @join__type(graph: A) @join__type(graph: B) { n: N @join__field(graph: A) t: T @join__field(graph: A) }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! g: Int @join__field(graph: B) t: T @join__field(graph: A) }
type T @join__type(graph: A) @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") @join__type(graph: D, key: "id") @join__type(graph: E, key: "id") @join__type(graph: F, key: "id") @join__type(graph: G, key: "id") {
  id: ID! @join__field(graph: B) @join__field(graph: C) @join__field(graph: D) @join__field(graph: E) @join__field(graph: F) @join__field(graph: G)
  t: T
  leaf: Int
}`
	for i := range 11 {
		lost += fmt.Sprintf(`
type X%d implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! g: Int @join__field(graph: B) t: T @join__field(graph: A) }`, i)
	}
	// alike returns a supergraph with two interfaces of n object types each in
	// one subgraph.
	alike := func(n int) string {
		var b strings.Builder
		b.WriteString(`
type Query @join__type(graph: A) { n: N }
interface N @join__type(graph: A) { f: Int n: N }
interface M @join__type(graph: A) { f: Int n: N }`)
		for i := range n {
			fmt.Fprintf(&b, `
type X%d implements N & M @join__implements(graph: A, interface: "N") @join__implements(graph: A, interface: "M") @join__type(graph: A) { f: Int n: N }`, i)
		}
		return compose("", b.String(), "a")
	}
	// Each fragment of compared is looked for among the 500 object types, and
	// so are those of M in it, twice: to know whether the selection can stay
	// as it is, and by the planner for the field f.
	const comparison = 500 + 500 + 2*500*500
	compared := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "... on X%d { n { ... on M { f } } } ", i)
		}
		return "{ n { " + b.String() + "} }"
	}
	asks := compose("", `
type Query @join__type(graph: S0) { v: V }
type V @join__type(graph: S0) @join__type(graph: S1) { id: ID @join__field(graph: S0) u: U @join__field(graph: S0) y: Int @join__field(graph: S0, requires: "u {`+needed.String()+` }") z: Int @join__field(graph: S0, requires: "u { f0 }") }
type U`+typed.String()+` { id: ID! `+askable.String()+` }`, graphs...)

	for _, tc := range []struct {
		name, sdl, within, beyond, cause string
	}{
		{
			"fields", entity(t, "id"),
			each("t0", "T", MaxFields/100-1, "f0", ""), each("t0", "T", MaxFields/100-1, "f0", "one: __typename"),
			`it has more than 10000 fields`,
		},
		{
			"fields once an interface is written for each object type", compose("", objects, "a", "b"),
			many("n", MaxFields/11, "g"), many("n", MaxFields/11+1, "g"),
			`it has more than 10000 fields once what it selects on "N" is written for each object type`,
		},
		{
			"objects of a subgraph without their key in each other", nested(""),
			deep(8), deep(9), `it nests types that some subgraphs return without a key`,
		},
		{
			"places of a type that many subgraphs have", wide,
			"{ all: t0 {" + needed.String() + " } " + aliases(175, "t0 { f0 }") + "}",
			"{ all: t0 {" + needed.String() + " } " + aliases(176, "t0 { f0 }") + "}",
			`it has too many places of types that several of 40 subgraphs have`,
		},
		{
			"places of such a type in each object type of an interface", below,
			"{ all: t {" + needed.String() + " } " + aliases(15, "n { g t { f0 } }") + "}",
			"{ all: t {" + needed.String() + " } " + aliases(16, "n { g t { f0 } }") + "}",
			`it has too many places of types that several of 40 subgraphs have`,
		},
		{
			"such objects in each object type of an interface", compose("", lost, "a", "b", "c", "d", "e", "f", "g"),
			"{ n { g " + strings.Trim(deep(7), "{}") + "} }", "{ n { g " + strings.Trim(deep(8), "{}") + "} }",
			`it nests types that some subgraphs return without a key`,
		},
		{
			"object types to compare for the fragments on interfaces", alike(500),
			compared(maxCompared / comparison), compared(maxCompared/comparison + 1),
			`it has too many fragments on interfaces with many object types`,
		},
		{
			"names of object types for the fields of an interface", alike(500),
			many("n", maxListed/500-listMore, "f"), many("n", maxListed/500-listMore+1, "f"),
			`it has too many fields on interfaces with many object types`,
		},
		{
			"names of object types for the fields of a fragment on an interface", alike(100),
			"{ n { ... on M { " + aliases(maxListed/(listMore*100)-1, "f") + "} } }", "{ n { ... on M { " + aliases(maxListed/(listMore*100), "f") + "} } }",
			`it has too many fields on interfaces with many object types`,
		},
		{
			"names of object types for the fields that have an interface", alike(500),
			"{ " + aliases(maxListed/((listMore+1)*500), "n { f }") + "}",
			"{ " + aliases(maxListed/((listMore+1)*500)+1, "n { f }") + "}",
			`it has too many fields on interfaces with many object types`,
		},
		{
			"places of such a type that a @requires is for", asks,
			"{ " + aliases(176, "v { y }") + "}", "{ " + aliases(177, "v { y }") + "}",
			`it has too many places of types that several of 40 subgraphs have`,
		},
		{
			"ways between subgraphs", entity(t, "8 * id", "id, id org", "6 * id org", "id-"),
			"{ t0 { " + own(numbers(15)...) + "} }", "{ t0 { " + own(numbers(16)...) + "} }",
			`16 subgraphs have the type "T", with too many ways between them by its keys`,
		},
		// What is not bounded by these: a selection that the subgraph with
		// the interface resolves as it is, objects that each subgraph returns
		// with their key, and places that few subgraphs are asked for.
		{"fields of an interface where it is", compose("", objects, "a", "b"), each("n", "N", 1, "f", ""), "", ""},
		{"places of such a type in an interface where it is", below, "{ all: t {" + needed.String() + " } " + aliases(160, "n { t { f0 } }") + "}", "", ""},
		{"such objects in an interface where it is", compose("", lost, "a", "b", "c", "d", "e", "f", "g"), "{ n { " + strings.Trim(deep(8), "{}") + "} }", "", ""},
		{"objects with their key in each other", nested("@join__field(graph: A)"), deep(100), "", ""},
		{"places where two of many subgraphs are asked", wide, "{ " + aliases(2000, "t0 { f0 f39 }") + "}", "", ""},
		{"places of such a type that a @requires asks one for", asks, "{ " + aliases(2000, "v { z }") + "}", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustRead(t, tc.sdl)
			if _, err := planned(t, s, tc.within).Participants(); err != nil {
				t.Errorf("Participants(%.300s) = %v: %v, want none", tc.within, err, errors.Unwrap(err))
			}
			if tc.beyond == "" {
				return
			}
			_, err := planned(t, s, tc.beyond).Participants()
			var e *graphql.Error
			if !errors.As(err, &e) || e.Code != graphql.CodeRefused || e.Message != messagePlan || e.Cause == nil || e.Cause.Error() != tc.cause {
				t.Fatalf("Participants(%.300s) = %v: %v, want %s: %s", tc.beyond, err, errors.Unwrap(err), messagePlan, tc.cause)
			}
			if _, at := place(t, tc.beyond, err); at != tc.beyond {
				t.Errorf("Participants(%.300s) is refused at %.300q", tc.beyond, at)
			}
		})
	}
}
