// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// sound is a supergraph whose operations have plans that TestProof breaks.
const sound = `
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) u: T @join__field(graph: B) node: Node @join__field(graph: B) }
type Mutation @join__type(graph: A) @join__type(graph: B) { one: T @join__field(graph: A) two: T @join__field(graph: B) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") {
  id: ID!
  a(x: Int): String @join__field(graph: A)
  c: String @join__field(graph: A) @join__field(graph: B, external: true)
  b: String @join__field(graph: B)
  r: String @join__field(graph: B, requires: "c")
}
interface Node @join__type(graph: A, key: "id") @join__type(graph: B, key: "id", isInterfaceObject: true) { id: ID! title: String @join__field(graph: A) stars: Int @join__field(graph: B) }
type Film implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") { id: ID! title: String stars: Int @join__field }`

// broken is what the engine plans for an operation, for a test to break.
type broken struct {
	*finisher
	data *resolve.Object
}

// mustBreak returns the plan for the document before it is proved.
func mustBreak(t testing.TB, p *Planner, document string) *broken {
	t.Helper()
	prepared, with := mustMeasure(t, p, document, "")
	raw, err := p.engine.arrange(prepared, with, &meter{})
	if err != nil {
		t.Fatalf("arrange(%s) = %v", document, err)
	}
	f, err := p.engine.collect(prepared, raw)
	if err != nil {
		t.Fatalf("collect(%s) = %v", document, err)
	}
	return &broken{f, responseOf(raw).Data}
}

// field returns the field of the result at the path, whose names dots
// separate.
func (b *broken) field(t testing.TB, path string) (in *resolve.Object, f *resolve.Field) {
	t.Helper()
	in = b.data
	for name := range strings.SplitSeq(path, ".") {
		if f != nil {
			in = objectOf(f.Value)
		}
		i := slices.IndexFunc(in.Fields, func(f *resolve.Field) bool { return string(f.Name) == name })
		if i < 0 {
			t.Fatalf("the result has no %s", path)
		}
		f = in.Fields[i]
	}
	return in, f
}

// under returns the selections below the first of ss, those that a request
// has of an object.
func (r *request) under() *[]syntax.Selection { return &r.selects[0].Selections }

// without drops what a request says of an entity under the name.
func (r *request) without(name string) {
	r.given.Fields = slices.DeleteFunc(r.given.Fields, func(f *resolve.Field) bool { return string(f.Name) == name })
}

// TestProof breaks plans that are right in one way each, and holds that none of
// them is taken for right then.
func TestProof(t *testing.T) {
	field := func(alias, name string) syntax.Selection {
		return syntax.Selection{Kind: syntax.Field, Alias: alias, Name: name}
	}
	s := mustRead(t, compose(sound, "a", "b"))
	p := mustPlanner(t, s, nil, nil)
	for _, tc := range []struct {
		name, operation string
		breaks          func(t *testing.T, b *broken)
		want            string
	}{
		{
			"a request for a root type that the subgraph does not have", `{ t { c } }`,
			func(_ *testing.T, b *broken) { b.requests[0].on = "Subscription" },
			`it asks "a" for a "Subscription", which it does not have`,
		},
		{
			"one for an object type that it does not have", `{ t { c } }`,
			func(_ *testing.T, b *broken) {
				on := b.requests[0].under()
				*on = append(*on, syntax.Selection{Kind: syntax.Inline, Name: "Gone", Selections: []syntax.Selection{field("", "x")}})
			},
			`it asks "a" for the type "Gone", which it does not have`,
		},
		{
			"one for a field that it does not have", `{ t { c } }`,
			func(_ *testing.T, b *broken) { on := b.requests[0].under(); *on = append(*on, field("", "b")) },
			`it asks "a" for the field "b", which it does not have`,
		},
		{
			"one for a field that it only knows", `{ u { b } }`,
			func(_ *testing.T, b *broken) { on := b.requests[0].under(); *on = append(*on, field("", "c")) },
			`it asks "b" for "T.c", which it does not resolve`,
		},
		{
			"one for a field without what that requires", `{ u { b } }`,
			func(_ *testing.T, b *broken) { on := b.requests[0].under(); *on = append(*on, field("", "r")) },
			`it asks "b" for "T.r" without what that requires`,
		},
		{
			"an entity without what a field requires", `{ t { r } }`,
			func(_ *testing.T, b *broken) { b.requests[1].without("c") },
			`at t it asks "b" for "T.r" without what that requires`,
		},
		{
			"an entity without a field of the key", `{ t { b } }`,
			func(_ *testing.T, b *broken) { b.requests[1].without("id") },
			`at t it asks "b" for the entity "T" by what is no key of it there`,
		},
		{
			"an entity by a field that no request asks for", `{ t { b } }`,
			func(_ *testing.T, b *broken) {
				on := b.requests[0].under()
				*on = slices.DeleteFunc(*on, func(s syntax.Selection) bool { return s.Name == "id" })
			},
			`at t nothing gives "b" of an object of the type "T" in time`,
		},
		{
			"one that is sent before there is an object", `{ t { b } }`,
			func(_ *testing.T, b *broken) { b.requests[1].turn = 0 },
			`at t nothing gives "b" of an object of the type "T" in time`,
		},
		{
			"no request for a field", `{ t { c b } }`,
			func(_ *testing.T, b *broken) { b.requests = b.requests[:1] },
			`at t nothing gives "b" of an object of the type "T" in time`,
		},
		{
			"two requests for different fields by one key", `{ t { x: a(x: 1) b } }`,
			func(_ *testing.T, b *broken) { on := b.requests[1].under(); *on = append(*on, field("x", "b")) },
			`at t one request asks for "a" as "x" and another for "b"`,
		},
		{
			"another field in the place of one", `{ t { x: c b } }`,
			func(_ *testing.T, b *broken) { (*b.requests[0].under())[0] = field("x", "a") },
			`at t it takes "c" from "a"`,
		},
		{
			"another value for an argument", `{ t { a(x: 1) } }`,
			func(_ *testing.T, b *broken) {
				for name := range b.requests[0].variables {
					b.requests[0].variables[name] = "other"
				}
			},
			`at t it asks for "a" with other arguments`,
		},
		{
			"an argument that is left out", `{ t { a(x: 1) } }`,
			func(_ *testing.T, b *broken) { (*b.requests[0].under())[0].Arguments = nil },
			`at t it asks for "a" with other arguments`,
		},
		{
			"a result without a field", `{ t { c id } }`,
			func(t *testing.T, b *broken) { in, _ := b.field(t, "t.id"); in.Fields = in.Fields[:1] },
			`at t the result has no "id" of an object of the type "T"`,
		},
		{
			"one with a field for no type", `{ t { c } }`,
			func(t *testing.T, b *broken) { _, f := b.field(t, "t.c"); f.OnTypeNames = [][]byte{[]byte("Film")} },
			`at t the result has no "c" of an object of the type "T"`,
		},
		{
			"one with a field twice", `{ t { c } }`,
			func(t *testing.T, b *broken) { in, f := b.field(t, "t.c"); in.Fields = append(in.Fields, f) },
			`at t the result has "c" twice`,
		},
		{
			"one with a field more", `{ t { b } }`,
			func(t *testing.T, b *broken) {
				in, _ := b.field(t, "t.b")
				in.Fields = append(in.Fields, &resolve.Field{Name: []byte("id"), Value: &resolve.Scalar{Path: []string{"id"}}})
			},
			`at t the result has "id", which nobody asked for`,
		},
		{
			"one with another field under a key", `{ t { c b } }`,
			func(t *testing.T, b *broken) { _, f := b.field(t, "t.c"); f.Info.Name = "a" },
			`at t the result has "c", which nobody asked for`,
		},
		{
			"one with a value from inside another", `{ t { c } }`,
			func(t *testing.T, b *broken) {
				_, f := b.field(t, "t.c")
				f.Value = &resolve.Scalar{Path: []string{"c", "d"}, Nullable: true}
			},
			`at t it takes "c" from more than one field`,
		},
		{
			"one with an object that the engine gave up", `{ t { c } }`,
			func(t *testing.T, b *broken) { _, f := b.field(t, "t"); objectOf(f.Value).Unresolvable = true },
			`at t no subgraph has something of what is selected of an object of the type "T"`,
		},
		{
			"the name of an interface for that of a type", `{ node { __typename } }`,
			func(_ *testing.T, b *broken) { b.requests = b.requests[:1] },
			`at node an object of the type "Film" is called "Node"`,
		},
		{
			"two names of a type at one time", `{ node { __typename title } }`,
			func(_ *testing.T, b *broken) {
				more := *b.requests[1]
				more.graph, more.selects = 1, []syntax.Selection{{Kind: syntax.Inline, Name: "Node", Selections: []syntax.Selection{field("", "__typename")}}}
				b.requests = append(b.requests, &more)
			},
			`at node two requests of one turn give an object of the type "Film" different names`,
		},
		{
			"a mutation at the time of what the one ahead waits for", `mutation { one { b } two { b } }`,
			func(_ *testing.T, b *broken) { b.requests[2].turn = b.requests[1].turn },
			`it runs the mutation "two" before it has what is selected of the one ahead`,
		},
		{
			"a mutation at the time of the one ahead", `mutation { one { c } again: one { c } }`,
			func(_ *testing.T, b *broken) { b.requests[1].turn = b.requests[0].turn },
			`it runs the mutation "again" before it has what is selected of the one ahead`,
		},
		{
			"a mutation twice", `mutation { one { c } }`,
			func(_ *testing.T, b *broken) {
				again := *b.requests[0]
				again.turn++
				b.requests = append(b.requests, &again)
			},
			`it runs the mutation "one" more than once`,
		},
		{
			"a mutation below another", `mutation { one { b } }`,
			func(_ *testing.T, b *broken) {
				b.requests[1].given, b.requests[1].on = nil, "Mutation"
				b.requests[1].selects = []syntax.Selection{{Kind: syntax.Field, Name: "two", Selections: []syntax.Selection{field("", "b")}}}
			},
			`it asks "b" for a mutation below another`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := mustBreak(t, p, tc.operation)
			if err := b.prove(b.data); err != nil {
				t.Fatalf("the plan for %s is wrong before it is broken: %v", tc.operation, err)
			}
			tc.breaks(t, b)
			if err := b.prove(b.data); err == nil || err.Error() != "the engine has a wrong plan: "+tc.want {
				t.Errorf("prove = %v\nwant %s", err, tc.want)
			}
		})
	}
}

// TestNarrow has a plan whose request does not say below which types of a list
// its objects are, two of which are there for a fragment on an interface of
// both. The proof goes below that fragment once, and leads the request to the
// objects of both types.
func TestNarrow(t *testing.T) {
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) { nodes: [Node] @join__field(graph: A) }
interface Node @join__type(graph: A) { of: T }
interface Some @join__type(graph: A) { of: T }
type W implements Node & Some @join__type(graph: A) @join__implements(graph: A, interface: "Node") @join__implements(graph: A, interface: "Some") { of: T w: Int }
type X implements Node & Some @join__type(graph: A) @join__implements(graph: A, interface: "Node") @join__implements(graph: A, interface: "Some") { of: T }
type Y implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { of: T }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID a: String @join__field(graph: A) b: String @join__field(graph: B) }`, "a", "b"))
	b := mustBreak(t, mustPlanner(t, s, nil, nil), `{ nodes { ... on W { w } ... on Some { of { b } } ... on Y { of { a } } } }`)
	selects, err := selectionsOf("nodes { __typename ... on W { w } ... on Some { of { __typename id } } ... on Y { of { __typename a } } }")
	if err != nil {
		t.Fatal(err)
	}
	b.p.Text = `{ nodes { ... on W { w } ... on Some { of { b } } ... on Y { of { a } } } }`
	b.requests[0].selects = selects
	nodes, _ := b.field(t, "nodes.of")
	var of resolve.Node
	for _, f := range nodes.Fields {
		switch name := string(f.OnTypeNames[0]); {
		case string(f.Name) != "of" || name == "Y":
		case of == nil:
			of = f.Value
		default:
			f.Value = of
		}
	}
	h := &b.requests[1].path[1]
	if !slices.Equal(h.types, []string{"W", "X"}) {
		t.Fatalf("the engine has a request below the types %q", h.types)
	}
	h.types, h.element.TypeNames = nil, nil
	if err := b.prove(b.data); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.element.TypeNames, []string{"W", "X"}) {
		t.Errorf("the request is led to the objects below the types %q, want W and X", h.element.TypeNames)
	}
}

// TestNestedProof plans an operation with one interface at each of many levels
// and something of its own for each type there. A proof that went down anew for
// each type would take four times as long for each level.
func TestNestedProof(t *testing.T) {
	const levels = 60
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) { node: Node @join__field(graph: A) }
interface Node @join__type(graph: A) { id: ID! up: Node }
type W implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID! up: Node w: Int }
type X implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID! up: Node x: Int }
type Y implements Node @join__type(graph: A) @join__implements(graph: A, interface: "Node") { id: ID! up: Node y: Int }
type Z implements Node @join__type(graph: A, key: "id") @join__implements(graph: A, interface: "Node") @join__type(graph: B, key: "id") { id: ID! up: Node @join__field(graph: A) z: Int @join__field(graph: B) }`, "a", "b"))
	w := newWorld(t, s)
	p := mustPlanner(t, s, w, nil)
	document := "{ id }"
	for i := range levels {
		of := "z"
		if i > 5 {
			of = "id"
		}
		document = "{ id ... on W { w } ... on X { x } ... on Y { y } ... on Z { " + of + " } up " + document + " }"
	}
	document = "{ node " + document + " }"
	c := mustPlan(t, p, document, "{}")
	if c.Requests != 7 {
		t.Errorf("Plan takes %d requests, want one, and one more for each of the last six levels", c.Requests)
	}
	mustAnswer(t, newResolver(t), w, c, document, "{}")
}

// TestLongProof refuses an operation whose plan takes more looks to prove than
// one may, for that and not for a wrong plan.
func TestLongProof(t *testing.T) {
	const types = 1000
	var sdl, over strings.Builder
	sdl.WriteString("\ntype Query @join__type(graph: A) { node: Node }\ninterface Node @join__type(graph: A) { id: ID! }")
	for i := range types {
		fmt.Fprintf(&sdl, "\ntype X%d implements Node @join__type(graph: A) @join__implements(graph: A, interface: \"Node\") { id: ID! }", i)
	}
	s := mustRead(t, compose(sdl.String(), "a"))
	p := mustPlanner(t, s, nil, nil)
	b := mustBreak(t, p, `{ node { id } }`)
	for range maxProved/types + 1 {
		over.WriteString("...on Node{id}")
	}
	b.p.Text = "{node{" + over.String() + "}}"
	err := b.prove(b.data)
	var no *refused
	if !errors.As(err, &no) || no.message != messageWork || !errors.Is(err, errLongProof) {
		t.Errorf("prove = %v, want a refusal for %q", err, errLongProof)
	}
}
