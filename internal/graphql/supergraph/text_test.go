// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
)

const (
	// apart has the interface N, which a returns with the object types X and
	// Y, and c with Y and Z. The field f of N is that of b and c, g that of b
	// alone, and h that of a, which has it for each object type and not for
	// N. The object types stand in the order Z, X, Y.
	apart = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { n: N @join__field(graph: A) @join__field(graph: C) a: N @join__field(graph: A) x: X @join__field(graph: A) }
interface N @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) {
  id: ID! f: Int @join__field(graph: B) @join__field(graph: C) g: Int @join__field(graph: B) h: Int @join__field(graph: B) next: N @join__field(graph: A)
}
type Z implements N @join__implements(graph: B, interface: "N") @join__implements(graph: C, interface: "N") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") {
  id: ID! f: Int @join__field(graph: B) @join__field(graph: C) g: Int @join__field(graph: B) h: Int @join__field(graph: B) next: N @join__field(graph: B)
}
type X implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") {
  id: ID! f: Int @join__field(graph: B) g: Int @join__field(graph: B) h: Int @join__field(graph: A) @join__field(graph: B) next: X @join__field(graph: A)
}
type Y implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__implements(graph: C, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") {
  id: ID! f: Int @join__field(graph: B) @join__field(graph: C) g: Int @join__field(graph: B) h: Int @join__field(graph: A) @join__field(graph: B) next: N @join__field(graph: A)
}`
	// partly has the interface N in a, which knows the field f of Y and does
	// not resolve it. The clients do not see the object type H. The field x
	// has the object type X in a.
	partly = `
type Query @join__type(graph: A) @join__type(graph: B) { n: N @join__field(graph: A) x: N @join__field(graph: A, type: "X") }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! f: Int }
type X implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f: Int o: Int @join__field(graph: B) }
type Y implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f: Int @join__field(graph: A, external: true) @join__field(graph: B) more: Int @join__field(graph: A, requires: "f") }
type H implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @inaccessible { id: ID! f: Int }`
	// instead has the interface M, for which an object type of b stands. The
	// field top is that of b, and m that of a.
	instead = `
type Query @join__type(graph: A) @join__type(graph: B) { m: M @join__field(graph: A) top: M @join__field(graph: B) }
interface M @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! name: String @join__field(graph: A) stars: Int @join__field(graph: B) next: M @join__field(graph: B) }
type X implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") { id: ID! name: String @join__field(graph: A) stars: Int @join__field next: M @join__field x: Int }
type Y implements M @join__implements(graph: A, interface: "M") @join__type(graph: A, key: "id") { id: ID! name: String @join__field(graph: A) stars: Int @join__field next: M @join__field }`
	// provides has the field n of T, which a resolves with the object types
	// X and Y, and which b provides below its field t with Y and Z.
	provides = `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: B, provides: "n { id }") u: T @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! n: N @join__field(graph: A) @join__field(graph: B, external: true) }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! f: Int @join__field(graph: A) }
type X implements N @join__implements(graph: A, interface: "N") @join__type(graph: A, key: "id") { id: ID! f: Int }
type Y implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f: Int @join__field(graph: A) }
type Z implements N @join__implements(graph: B, interface: "N") @join__type(graph: B, key: "id") { id: ID! f: Int @join__field(graph: B) }`

	inaccessible = `@link(url: "https://specs.apollo.dev/inaccessible/v0.2", for: SECURITY)`
)

// TestText holds what the planner gets of an operation. What is selected on an
// interface or a union stays as it is where every subgraph that may return the
// objects resolves all of it by itself, and is written for each object type
// that one of them returns otherwise.
func TestText(t *testing.T) {
	two, three := faces(2), faces(3)
	for _, tc := range []struct{ name, sdl, document, text string }{
		{"an interface that is resolved", three, `{ node { id title } }`, `{ node { id title } }`},
		{"an interface that is not", three, `{ node { id name } }`, `{ node { ... on X0 { id name } ... on X1 { id name } ... on X2 { id name } } }`},
		{"a union that is resolved", three, `{ pair { ... on N { title } ... on X1 { name } } }`, `{ pair { ... on N { title } ... on X1 { name } } }`},
		{"a union that is not", three, `{ pair { ... on N { name } ... on X1 { title } } }`, `{ pair { ... on X0 { name } ... on X1 { name title } ... on X2 { name } } }`},
		{
			"fields and fragments in the order of their first places", two, `{ node { name ... on X1 { title } id ... on M { title next { id } } } }`,
			`{ node { ... on X0 { name id title next { id } } ... on X1 { name title id next { id } } } }`,
		},
		{
			"what comes together from several places", two, `{ node { name next { id } ... on M { next { title } } ... on X1 { next { name } } } }`,
			`{ node { ... on X0 { name next { id title } } ... on X1 { name next { ... on X0 { id title name } ... on X1 { id title name } } } } }`,
		},
		{
			"interfaces in each other", two, `{ node { name next { title next { name } } } }`,
			`{ node { ... on X0 { name next { title next { ... on X0 { name } ... on X1 { name } } } } ... on X1 { name next { title next { ... on X0 { name } ... on X1 { name } } } } } }`,
		},
		{"two fragments on interfaces in each other", two, `{ node { ... on M { ... on K { title } } } }`, `{ node { ... on M { ... on K { title } } } }`},
		{"three of them", three, `{ pair { ... on N { ... on M { ... on K { title } } } } }`, `{ pair { ... on X0 { title } ... on X1 { title } ... on X2 { title } } }`},
		{"a key that is renamed", two, `{ node { id: title name } }`, `{ node { ... on X0 { id_1: title name } ... on X1 { id_1: title name } } }`},
		{"arguments and the schema", three, `{ __schema { description } pair { ... on N { name } } }`, `{ __schema: __typename pair { ... on X0 { name } ... on X1 { name } ... on X2 { name } } }`},
		{"nothing that is left", three, `{ node { ... on X1 { name @skip(if: true) } } }`, `{ node { __internal_typename: __typename } }`},

		{"two subgraphs that resolve an interface", compose("", apart, "a", "b", "c"), `{ n { id } }`, `{ n { id } }`},
		{"two of which one does", compose("", apart, "a", "b", "c"), `{ n { f } }`, `{ n { ... on Z { f } ... on X { f } ... on Y { f } } }`},
		{"one of the two alone", compose("", apart, "a", "b", "c"), `{ a { f } }`, `{ a { ... on X { f } ... on Y { f } } }`},
		{"an object type that one of two returns", compose("", apart, "a", "b", "c"), `{ n { ... on Z { id } ... on Y { id } } }`, `{ n { ... on Z { id } ... on Y { id } } }`},
		{"an object type that the subgraph does not return", compose("", apart, "a", "b", "c"), `{ a { id ... on Z { id } } }`, `{ a { ... on X { id } ... on Y { id } } }`},
		{"a field that it has for the object types alone", compose("", apart, "a", "b", "c"), `{ a { h } }`, `{ a { ... on X { h } ... on Y { h } } }`},
		{"a field with an object type of its own on one", compose("", apart, "a", "b", "c"), `{ a { next { g } } }`, `{ a { next { ... on X { g } ... on Y { g } } } }`},
		{
			"the same once it is written for each", compose("", apart, "a", "b", "c"), `{ a { g next { g } } }`,
			`{ a { ... on X { g next { g } } ... on Y { g next { ... on X { g } ... on Y { g } } } } }`,
		},

		{"a field that it knows and does not resolve on one", compose(inaccessible, partly, "a", "b"), `{ n { f } }`, `{ n { ... on X { f } ... on Y { f } } }`},
		{"a field with an object type in place of the interface", compose(inaccessible, partly, "a", "b"), `{ x { id } }`, `{ x { ... on X { id } } }`},

		{"an object type that stands for the interface", compose("", instead, "a", "b"), `{ top { stars next { id } } }`, `{ top { stars next { id } } }`},
		{
			"a field that it does not have", compose("", instead, "a", "b"), `{ top { stars name } }`,
			`{ top { ... on X { __internal_typename: __typename stars name } ... on Y { __internal_typename: __typename stars name } } }`,
		},
		{
			"one of its object types", compose("", instead, "a", "b"), `{ top { ... on X { name } } }`,
			`{ top { ... on X { __internal_typename: __typename name } ... on Y { __internal_typename: __typename } } }`,
		},
		{"the interface from the other subgraph", compose("", instead, "a", "b"), `{ m { name } }`, `{ m { name } }`},
		{"a field of the one that stands", compose("", instead, "a", "b"), `{ m { stars } }`, `{ m { ... on X { stars } ... on Y { stars } } }`},

		{"objects that are provided", compose("", provides, "a", "b"), `{ t { n { id } } }`, `{ t { n { id } } }`},
		{"objects that are provided without the field", compose("", provides, "a", "b"), `{ t { n { f } } }`, `{ t { n { ... on X { f } ... on Y { f } ... on Z { f } } } }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := planned(t, mustRead(t, tc.sdl), tc.document)
			got, err := p.Participants()
			if err != nil {
				t.Fatalf("Participants(%s) = %v", tc.document, err)
			}
			if want := canonical(t, tc.text); got.Text != want {
				t.Errorf("Participants(%s).Text = %s, want %s", tc.document, got.Text, want)
			}
			if want := strings.Count(strings.NewReplacer("{", " { ", "}", " } ").Replace(got.Text), " "); got.Fields < 1 || got.Fields > want {
				t.Errorf("Participants(%s).Fields = %d, want some number up to %d", tc.document, got.Fields, want)
			}
			if got.Elsewhere != nil || got.Unprovided != nil {
				t.Errorf("Participants(%s) settles %v and %v, want nothing", tc.document, got.Elsewhere, got.Unprovided)
			}
		})
	}
}

// TestSettled holds what an operation is planned with once the planner found
// no right plan, with the subgraphs that it can need and then with all: of
// those that return objects of different types for a field one is left, and
// what a field provides that another subgraph resolves too is left out. It is
// empty where that is nothing new.
func TestSettled(t *testing.T) {
	const (
		// most has the field n in three subgraphs, which return one, two and
		// two of the object types.
		most = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { n: N }
interface N @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { id: ID! next: N }
type X implements N @join__implements(graph: A, interface: "N") @join__implements(graph: C, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: C, key: "id") { id: ID! next: N }
type Y implements N @join__implements(graph: B, interface: "N") @join__type(graph: B, key: "id") { id: ID! next: N }
type Z implements N @join__implements(graph: B, interface: "N") @join__implements(graph: C, interface: "N") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! next: N }`
		// value has such a field on a type without a key, so that no request
		// can begin at it.
		value = `
type Query @join__type(graph: A) @join__type(graph: B) { v: V }
type V @join__type(graph: A) @join__type(graph: B) { n: N }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! }
type X implements N @join__implements(graph: A, interface: "N") @join__type(graph: A) { id: ID! }
type Y implements N @join__implements(graph: B, interface: "N") @join__type(graph: B) { id: ID! }`
		// alike has the field n in two subgraphs with the same object types.
		alike = `
type Query @join__type(graph: A) @join__type(graph: B) { n: N }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! }
type X implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! }`
		// place has an object type for the field n in a, and the interface
		// in b.
		place = `
type Query @join__type(graph: A) @join__type(graph: B) { n: N @join__field(graph: A, type: "X") @join__field(graph: B) }
interface N @join__type(graph: B) { id: ID! }
type X implements N @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! }
type Y implements N @join__implements(graph: B, interface: "N") @join__type(graph: B, key: "id") { id: ID! }`
		// gives has the field p in two subgraphs, one of which provides a
		// field of c below it.
		gives = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { p: P @join__field(graph: A, provides: "name") @join__field(graph: B) q: P @join__field(graph: A, provides: "name") }
type P @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! name: String @join__field(graph: A, external: true) @join__field(graph: C) }`
		// names has the field v in three subgraphs, of which two resolve the
		// field x below it.
		names = `
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { v: V }
type Mutation @join__type(graph: B) @join__type(graph: C) { do: V }
type V @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { w: W x: W @join__field(graph: B) @join__field(graph: C) q: Query @join__field(graph: A) }
type W @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { s: String }`
	)
	deep := func(levels int) string {
		return "{ " + strings.Repeat("n { ", 1) + strings.Repeat("next { ", levels) + "id" + strings.Repeat(" }", levels+1) + " }"
	}
	describe := func(s *Supergraph, p Participants, ok bool) string {
		if !ok {
			return ""
		}
		var b strings.Builder
		b.WriteString(told(s, p) + ": " + p.Text)
		for kind, of := range map[string][]Coordinate{"asks no": p.Elsewhere, "provides nothing by": p.Unprovided} {
			if len(of) == 0 {
				continue
			}
			b.WriteString(", " + kind)
			for _, c := range of {
				b.WriteString(" " + s.Subgraphs[c.Subgraph].Name + ":" + c.Type + "." + c.Field)
			}
		}
		return b.String()
	}
	for _, tc := range []struct{ name, sdl, document, first, all string }{
		{
			"other object types in each of two subgraphs", compose("", apart, "a", "b", "c"), `{ n { f } }`,
			`a, b, c: query{n{...on X{f}...on Y{f}}}, asks no c:Query.n`, "",
		},
		{
			"such a field that the operation does not have", compose("", apart, "a", "b", "c"), `{ a { id } }`,
			"", `a, b, c: query{a{id}}, asks no c:Query.n`,
		},
		{
			"the subgraph with the most object types", compose("", most, "a", "b", "c"), `{ n { id } }`,
			`a, b, c: query{n{id}}, asks no a:Query.n c:Query.n`, "",
		},
		{
			"such a field on each object type", compose("", most, "a", "b", "c"), `{ n { next { id } } }`,
			`a, b, c: query{n{...on Y{next{id}}...on Z{next{id}}}}, asks no a:Query.n a:X.next c:Query.n c:Z.next`, "",
		},
		{"an operation that is too large then", compose("", most, "a", "b", "c"), deep(20), "", ""},
		{"a type that no request begins at", compose("", value, "a", "b"), `{ v { n { id } } }`, "", ""},
		{"the same object types", compose("", alike, "a", "b"), `{ n { id } }`, "", ""},
		{
			"an object type in place of the interface", compose("", place, "a", "b"), `{ n { id } }`,
			`a, b: query{n{id}}, asks no a:Query.n`, "",
		},
		{
			"a field that provides what the other subgraph does not", compose("", gives, "a", "b", "c"), `{ p { name } }`,
			`a, b, c: query{p{name}}, provides nothing by a:Query.p`, "",
		},
		{
			"objects of other types that are provided", compose("", provides, "a", "b"), `{ t { n { id } } }`,
			`a, b: query{t{n{id}}}, provides nothing by b:Query.t`, "",
		},
		{"a field with a value below it", compose("", names, "a", "b", "c"), `{ v { w { s __typename } } }`, "", ""},
		{
			"nothing but the names of types", compose("", names, "a", "b", "c"), `{ v { w { __typename } } }`,
			`a, b, c: query{v{w{__typename}}}, asks no b:Query.v c:Query.v`, "",
		},
		{
			"nothing that is left", compose("", names, "a", "b", "c"), `{ v { w { s @skip(if: true) } } }`,
			`a, b, c: query{v{w{__internal_typename:__typename}}}, asks no b:Query.v c:Query.v`, "",
		},
		{
			"names of types that not all resolve", compose("", names, "a", "b", "c"), `{ v { x { __typename } } }`,
			`a, b, c: query{v{x{__typename}}}, asks no a:Query.v c:Query.v`, "",
		},
		{
			"names of types where another place has more", compose("", names, "a", "b", "c"), `{ v { w { __typename } } more: v { x { s } } }`,
			`a, b, c: query{v{w{__typename}}more:v{x{s}}}, asks no a:Query.v c:Query.v`, "",
		},
		{
			"names of types in a mutation", compose("", names, "a", "b", "c"), `mutation { do { w { __typename } } }`,
			`a, b, c: mutation{do{w{__typename}}}, asks no c:Mutation.do`, "",
		},
		{
			"names of types below a query in the operation", compose("", names, "a", "b", "c"), `{ v { q { v { __typename } } } }`,
			`a, b, c: query{v{q{v{__typename}}}}, asks no b:Query.v c:Query.v`, "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustRead(t, tc.sdl)
			p := planned(t, s, tc.document)
			if _, err := p.Participants(); err != nil {
				t.Fatalf("Participants(%s) = %v", tc.document, err)
			}
			got, ok := p.Settled(false)
			if text := describe(s, got, ok); text != tc.first {
				t.Errorf("Settled(false) of %s = %q, want %q", tc.document, text, tc.first)
			}
			got, ok = p.Settled(true)
			if text := describe(s, got, ok); text != tc.all {
				t.Errorf("Settled(true) of %s = %q, want %q", tc.document, text, tc.all)
			}
		})
	}
}

// TestLengthOfText holds the bound on the length of what the planner gets, at
// its edge.
func TestLengthOfText(t *testing.T) {
	name := strings.Repeat("x", 250)
	s := mustRead(t, compose("", `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) n: N @join__field(graph: A) }
type T @join__type(graph: A) { f(`+name+`: Int): Int }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! f(`+name+`: Int): Int @join__field(graph: B) }
type X implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f(`+name+`: Int): Int @join__field(graph: B) }
type Y implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! f(`+name+`: Int): Int @join__field(graph: B) }`, "a", "b"))
	// document has the field f of T in many places, and names that are longer
	// by more altogether besides.
	document := func(more int) string {
		var b strings.Builder
		b.WriteString("{ " + aliases(79, "t { ...F }"))
		for i := range 500 {
			long := min(more, longName-len("p499"))
			fmt.Fprintf(&b, "p%d%s: __typename ", i, strings.Repeat("y", long))
			more -= long
		}
		return b.String() + "} fragment F on T { " + aliases(100, "f("+name+": 1)") + "}"
	}
	rest := maxText - len(planned(t, s, document(0)).Text)
	p := planned(t, s, document(rest))
	if got, err := p.Participants(); err != nil || len(got.Text) != maxText || len(p.Text) != maxText {
		t.Errorf("Participants of %d bytes = %d bytes, %v, want %d", len(p.Text), len(got.Text), err, maxText)
	}
	cause := func(document string) string {
		t.Helper()
		_, err := planned(t, s, document).Participants()
		var e *graphql.Error
		if !errors.As(err, &e) || e.Code != graphql.CodeRefused || e.Message != messagePlan || e.Cause == nil {
			t.Fatalf("Participants = %v, want a refusal", err)
		}
		return e.Cause.Error()
	}
	if got, want := cause(document(rest+1)), "it has more than 2097152 bytes"; got != want {
		t.Errorf("Participants of %d bytes is refused for %q, want %q", maxText+1, got, want)
	}
	if got, want := cause("{ "+aliases(45, "n { ...F }")+"} fragment F on N { "+aliases(100, "f("+name+": 1)")+"}"),
		`it has more than 2097152 bytes once what it selects on "N" is written for each object type`; got != want {
		t.Errorf("Participants of an interface is refused for %q, want %q", got, want)
	}
}

// TestTextStopsAtOnce checks that an operation which would become a trillion
// fields for the planner is refused before it takes a memory of that kind.
func TestTextStopsAtOnce(t *testing.T) {
	s := mustRead(t, faces(10))
	p := planned(t, s, "{ node { "+strings.Repeat("name next { ", 60)+"name"+strings.Repeat(" }", 60)+" } }")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := p.Participants()
	runtime.ReadMemStats(&after)
	if err == nil {
		t.Error("Participants of 10^60 fields = nil, want an error")
	}
	if got, most := after.TotalAlloc-before.TotalAlloc, uint64(16*maxText); got > most {
		t.Errorf("Participants allocated %d bytes, want at most %d", got, most)
	}
}
