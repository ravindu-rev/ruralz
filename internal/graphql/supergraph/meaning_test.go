// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// TestPreparedMeansTheSame runs operations made up from fixed seeds, as the
// client sent them and as Prepare and Participants write them, over the same
// made-up data: all give the same result, once the renamed keys have their
// names again. In the second supergraph another subgraph resolves some of the
// fields, so that more of what is selected on interfaces and unions is written
// for each object type.
func TestPreparedMeansTheSame(t *testing.T) {
	for _, tc := range []struct{ name, sdl string }{
		{"one subgraph", compose("", `
type Query @join__type(graph: G) { i(n: Int): I is(n: Int = 2): [I!] u: U w: W a: A key: Int }
interface I @join__type(graph: G) { x: Int i(n: Int): I }
interface J @join__type(graph: G) { y(n: Int): Int us: [U] key: Int }
interface K implements I @join__type(graph: G) @join__implements(graph: G, interface: "I") { x: Int i(n: Int): I z: Int }
type A implements I & J @join__type(graph: G, key: "key") @join__implements(graph: G, interface: "I") @join__implements(graph: G, interface: "J") { x: Int i(n: Int): A y(n: Int): Int us: [U] key: Int a(n: Int): Int }
type B implements I & K @join__type(graph: G) @join__implements(graph: G, interface: "I") @join__implements(graph: G, interface: "K") { x: Int i(n: Int): B z: Int b: [[J]] }
type C implements J @join__type(graph: G) @join__implements(graph: G, interface: "J") { y(n: Int): Int us: [U] key: Int c: C }
union U @join__type(graph: G) @join__unionMember(graph: G, member: "A") @join__unionMember(graph: G, member: "B") @join__unionMember(graph: G, member: "C") = A | B | C
union W @join__type(graph: G) @join__unionMember(graph: G, member: "B") @join__unionMember(graph: G, member: "C") = B | C
`, "g")},
		{"two subgraphs", compose("", `
type Query @join__type(graph: G) @join__type(graph: H) { i(n: Int): I @join__field(graph: G) is(n: Int = 2): [I!] @join__field(graph: G) u: U @join__field(graph: G) w: W @join__field(graph: G) a: A @join__field(graph: G) key: Int @join__field(graph: H) }
interface I @join__type(graph: G) { x: Int i(n: Int): I }
interface J @join__type(graph: G) @join__type(graph: H) { y(n: Int): Int us: [U] @join__field(graph: G) key: Int }
interface K implements I @join__type(graph: G) @join__type(graph: H) @join__implements(graph: G, interface: "I") { x: Int @join__field(graph: G) i(n: Int): I @join__field(graph: G) z: Int @join__field(graph: H) }
type A implements I & J @join__type(graph: G, key: "key") @join__type(graph: H, key: "key") @join__implements(graph: G, interface: "I") @join__implements(graph: G, interface: "J") @join__implements(graph: H, interface: "J") {
  x: Int @join__field(graph: G, external: true) @join__field(graph: H) i(n: Int): A @join__field(graph: G) y(n: Int): Int us: [U] @join__field(graph: G) key: Int a(n: Int): Int @join__field(graph: H)
}
type B implements I & K @join__type(graph: G, key: "key") @join__type(graph: H, key: "key") @join__implements(graph: G, interface: "I") @join__implements(graph: G, interface: "K") @join__implements(graph: H, interface: "K") {
  x: Int @join__field(graph: G) i(n: Int): B @join__field(graph: G) z: Int @join__field(graph: H) b: [[J]] @join__field(graph: G) key: Int
}
type C implements J @join__type(graph: G, key: "key") @join__type(graph: H, key: "key") @join__implements(graph: G, interface: "J") @join__implements(graph: H, interface: "J") {
  y(n: Int): Int @join__field(graph: G, external: true) @join__field(graph: H) us: [U] @join__field(graph: G) key: Int c: C @join__field(graph: G)
}
union U @join__type(graph: G) @join__unionMember(graph: G, member: "A") @join__unionMember(graph: G, member: "B") @join__unionMember(graph: G, member: "C") = A | B | C
union W @join__type(graph: G) @join__unionMember(graph: G, member: "B") @join__unionMember(graph: G, member: "C") = B | C
`, "g", "h")},
	} {
		t.Run(tc.name, func(t *testing.T) { meansTheSame(t, mustRead(t, tc.sdl)) })
	}
}

// meansTheSame is TestPreparedMeansTheSame for one supergraph.
func meansTheSame(t *testing.T, s *Supergraph) {
	variables := []byte(`{"n": 7, "yes": true, "no": false}`)
	l := limits()
	l.MaxComplexity = graphql.MaxCount
	const runs = 4000
	ran, renamed, shorter, spread := 0, 0, 0, 0
	for seed := range uint64(runs) {
		g := &maker{rand: rand.New(rand.NewPCG(seed, 1)), s: s.schema} //nolint:gosec // G404: documents that a seed gives again.
		document := g.document()
		o := mustOperation(t, document)
		p, err := s.Prepare(o, variables, l, budget())
		var e *graphql.Error
		if errors.As(err, &e) && e.Message == messageMerge {
			continue
		}
		if err != nil {
			t.Fatalf("seed %d: Prepare(%s) = %v, want none", seed, document, err)
		}
		ran++
		with, err := p.Participants()
		if err != nil {
			t.Fatalf("seed %d: Participants(%s) = %v, want none", seed, document, err)
		}
		want := run(t, s.schema, o.Document, string(variables), nil)
		for _, text := range []string{p.Text, with.Text} {
			d, err := syntax.ParseExecutable(text, 0)
			if err != nil {
				t.Fatalf("seed %d: %s does not parse: %v", seed, text, err)
			}
			if got := run(t, s.schema, d, object(t, p), p.Renames); !reflect.DeepEqual(got, want) {
				t.Fatalf("seed %d: the result of\n%s\nis\n%v\nand that of\n%s\nis\n%v", seed, document, want, text, got)
			}
		}
		if with.Text != p.Text {
			spread++
		}
		if len(p.Renames) > 0 {
			renamed++
		}
		if len(p.Text) < len(document)/2 {
			shorter++
		}
	}
	if ran < runs/2 || renamed < runs/20 || shorter < runs/20 || spread < runs/20 {
		t.Errorf("%d of %d operations ran, %d with renamed keys, %d much shorter and %d written for each object type, want more", ran, runs, renamed, shorter, spread)
	}
}

// maker makes documents up.
type maker struct {
	rand      *rand.Rand
	s         *schema
	fragments []string
	// on are the types of the fragments.
	on []string
}

// document returns an operation with a few fragments. A fragment spreads
// only those made before it.
func (g *maker) document() string {
	types := []string{"Query", "I", "J", "K", "U", "W", "A", "B", "C"}
	for i := range g.rand.IntN(5) {
		on := types[g.rand.IntN(len(types))]
		text := g.selections(on, 2)
		g.fragments = append(g.fragments, fmt.Sprintf("fragment F%d on %s %s", i, on, text))
		g.on = append(g.on, on)
	}
	return "query ($n: Int = 7, $yes: Boolean!, $no: Boolean!) { all: is(n: $n) { __typename } a @skip(if: $yes) { __typename } u @include(if: $no) { __typename } ... " +
		g.selections("Query", 4) + " } " + strings.Join(g.used(), " ")
}

// used returns the fragments; one that nothing spreads says nothing.
func (g *maker) used() []string { return g.fragments }

// selections returns a selection set on the type on.
func (g *maker) selections(on string, depth int) string {
	var b strings.Builder
	b.WriteString("{ ")
	t := g.s.types[on]
	for range 1 + g.rand.IntN(4) {
		switch n := g.rand.IntN(10); {
		case n < 3 && depth > 0:
			// An inline fragment that can stand here.
			to := []string{"", "I", "J", "K", "U", "W", "A", "B", "C"}[g.rand.IntN(9)]
			switch {
			case to == "":
				b.WriteString("..." + g.directive() + " " + g.selections(on, depth-1) + " ")
			case t.overlap(g.s.types[to]):
				b.WriteString("... on " + to + g.directive() + " " + g.selections(to, depth-1) + " ")
			default:
			}
		case n < 5 && len(g.on) > 0:
			if i := g.rand.IntN(len(g.on)); t.overlap(g.s.types[g.on[i]]) {
				fmt.Fprintf(&b, "...F%d%s ", i, g.directive())
			}
		case len(t.def.Fields) == 0:
			b.WriteString("__typename ")
		default:
			f := &t.def.Fields[g.rand.IntN(len(t.def.Fields))]
			under := ""
			if g.s.types[f.Type.Named()].composite() {
				if depth == 0 {
					continue
				}
				under = " " + g.selections(f.Type.Named(), depth-1)
			}
			b.WriteString(g.name(f) + g.directive() + under + " ")
		}
	}
	b.WriteString("__typename }")
	return b.String()
}

// name returns the field f with an argument and, for some, an alias, which
// is one that a plan needs for itself now and then.
func (g *maker) name(f *syntax.FieldDefinition) string {
	name, alias := f.Name, ""
	if len(f.Arguments) > 0 {
		argument := []string{"", "(n: 1)", "(n: $n)", "(n: null)"}[g.rand.IntN(4)]
		alias = map[string]string{"": "", "(n: 1)": f.Name + "One", "(n: $n)": f.Name + "N", "(n: null)": f.Name + "Null"}[argument]
		name += argument
	}
	if f.Name == "x" && g.rand.IntN(3) == 0 {
		alias = "key"
	}
	if alias == "" {
		return name
	}
	return alias + ": " + name
}

// directive returns @skip or @include for some selections.
func (g *maker) directive() string {
	return []string{" @skip(if: $yes)", " @include(if: $yes)", " @skip(if: $no)", " @include(if: false)", "", "", "", "", "", "", "", ""}[g.rand.IntN(12)]
}

// runner runs an operation by the algorithms of the GraphQL specification,
// September 2025, "Executing Requests".
type runner struct {
	s         *schema
	fragments map[string]*syntax.Fragment
	values    map[string]string
	renames   map[string]string
}

// run returns the result of the only operation of d, with each value made up
// from where it stands and from the arguments on the way there.
func run(t *testing.T, s *schema, d *syntax.Document, variables string, renames []Rename) map[string]any {
	t.Helper()
	r := &runner{s: s, fragments: map[string]*syntax.Fragment{}, values: map[string]string{}, renames: map[string]string{}}
	for i := range d.Fragments {
		r.fragments[d.Fragments[i].Name] = &d.Fragments[i]
	}
	for _, rename := range renames {
		r.renames[rename.Key] = rename.Client
	}
	sc := jsonval.NewScanner([]byte(variables), jsonval.ScanOptions{})
	for name := ""; ; {
		token, err := sc.Next()
		if err != nil {
			break
		}
		switch token.Kind {
		case jsonval.KindName:
			name = sc.Text(token)
		case jsonval.KindObjectStart, jsonval.KindObjectEnd:
		default:
			r.values[name] = string(sc.Bytes(token))
		}
	}
	return r.object("Query", "", [][]syntax.Selection{d.Operations[0].Selections})
}

// object returns the value of the selection sets on an object of the type
// on.
func (r *runner) object(on, path string, sets [][]syntax.Selection) map[string]any {
	keys := []string{}
	fields := map[string][]*syntax.Selection{}
	var collect func(ss []syntax.Selection)
	collect = func(ss []syntax.Selection) {
		for i := range ss {
			s := &ss[i]
			if !r.included(s.Directives) {
				continue
			}
			switch s.Kind {
			case syntax.Field:
				if fields[s.ResponseKey()] == nil {
					keys = append(keys, s.ResponseKey())
				}
				fields[s.ResponseKey()] = append(fields[s.ResponseKey()], s)
			case syntax.Spread:
				if f := r.fragments[s.Name]; r.s.types[f.On].among[on] {
					collect(f.Selections)
				}
			default:
				if s.Name == "" || r.s.types[s.Name].among[on] {
					collect(s.Selections)
				}
			}
		}
	}
	for _, ss := range sets {
		collect(ss)
	}
	out := map[string]any{}
	for _, key := range keys {
		f := fields[key][0]
		if key == placeholder {
			continue
		}
		if client := r.renames[key]; client != "" {
			key = client
		}
		if f.Name == typename {
			out[key] = on
			continue
		}
		var under [][]syntax.Selection
		at := path + "." + f.Name
		for _, s := range fields[f.ResponseKey()] {
			under = append(under, s.Selections)
		}
		for i := range f.Arguments {
			v := &f.Arguments[i].Value
			text := v.Text
			switch v.Kind {
			case syntax.VariableValue:
				text = r.values[v.Text]
			case syntax.NullValue:
				text = "null"
			default:
			}
			at += "(" + text + ")"
		}
		out[key] = r.complete(r.s.field(on, f.Name).Type, at, under)
	}
	return out
}

// complete returns the value of the type t at path.
func (r *runner) complete(t *syntax.Type, path string, sets [][]syntax.Selection) any {
	h := fnv.New32a()
	_, _ = h.Write([]byte(path))
	switch of := r.s.types[t.Named()]; {
	case t.Elem != nil:
		return []any{r.complete(t.Elem, path+"0", sets), r.complete(t.Elem, path+"1", sets)}
	case of.composite():
		return r.object(of.objects[int(h.Sum32()%uint32(len(of.objects)))], path, sets) //nolint:gosec // a schema of a test has a few types
	default:
		return strconv.Itoa(int(h.Sum32()))
	}
}

// included reports whether @skip and @include leave a selection in.
func (r *runner) included(ds []syntax.Directive) bool {
	for i := range ds {
		v := ds[i].Argument("if")
		if v == nil {
			continue
		}
		text := v.Text
		if v.Kind == syntax.VariableValue {
			text = r.values[v.Text]
		}
		if (text == "true") == (ds[i].Name == "skip") {
			return false
		}
	}
	return true
}
