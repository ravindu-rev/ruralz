// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// asker makes operations up over the types of a graph.
type asker struct {
	r     *rand.Rand
	types schema
	// fragments are the named fragments, on the types on.
	fragments, on []string
	used          map[string]bool
	// keys is set where fields take the names of keys as aliases.
	keys bool
}

// variables are what the operations of an asker can use, with their values.
func variables() (types map[string]string, values string) {
	return map[string]string{
		"n": "Int = 7", "yes": "Boolean!", "no": "Boolean!", "list": "[String!]", "id": "ID!", "absent": "Int", "absents": "[String!]",
		"e": "E", "i": "I",
	}, `{"n": 8, "yes": true, "no": false, "list": ["a", "b"], "id": 5, "e": "C", "i": {"l": ["A"], "i": {}}}`
}

// document returns an operation with a few fragments.
func (a *asker) document(depth int) string {
	a.begin(depth)
	if a.types["Mutation"] != nil && a.r.IntN(3) == 0 {
		return a.operation("mutation", a.selections("Mutation", depth))
	}
	return a.operation("query", a.selections("Query", depth))
}

// subscription returns a subscription with a few fragments. It has one field,
// without a condition.
func (a *asker) subscription(depth int) string {
	a.begin(depth)
	fields := a.types["Subscription"].Fields
	f := &fields[a.r.IntN(len(fields))]
	body := "{ " + a.name(f)
	if to := f.Type.Named(); a.types[to] != nil && len(a.types.objects(to)) > 0 {
		body += " " + a.selections(to, depth-1)
	}
	return a.operation("subscription", body+" }")
}

// begin makes up the fragments of an operation.
func (a *asker) begin(depth int) {
	a.used = map[string]bool{}
	a.keys = a.r.IntN(4) == 0
	var types []string
	for name, d := range a.types {
		if d.Kind == syntax.ObjectDefinition && !isRoot(name) || d.Kind == syntax.InterfaceDefinition || d.Kind == syntax.UnionDefinition {
			types = append(types, name)
		}
	}
	sort.Strings(types)
	for i := range a.r.IntN(3) {
		on := types[a.r.IntN(len(types))]
		text := a.selections(on, depth/2)
		a.fragments = append(a.fragments, fmt.Sprintf(" fragment F%d on %s %s", i, on, text))
		a.on = append(a.on, on)
	}
}

// operation returns the document of the operation with the selections in body,
// which has the fragments and the variables that it names.
func (a *asker) operation(word, body string) string {
	for changed := true; changed; {
		changed = false
		for i, f := range a.fragments {
			if name := fmt.Sprintf("F%d", i); f != "" && strings.Contains(body, "..."+name) {
				body, a.fragments[i], changed = body+f, "", true
			}
		}
	}
	names, _ := variables()
	var heads []string
	for name, to := range names {
		if strings.Contains(body, "$"+name+" ") || strings.Contains(body, "$"+name+")") || strings.Contains(body, "$"+name+",") {
			heads = append(heads, "$"+name+": "+to)
		}
	}
	sort.Strings(heads)
	if len(heads) > 0 {
		return word + " (" + strings.Join(heads, ", ") + ") " + body
	}
	return word + " " + body
}

func isRoot(name string) bool { return name == "Query" || name == "Mutation" || name == "Subscription" }

func (a *asker) overlap(x, y string) bool {
	return slices.ContainsFunc(a.types.objects(x), func(of string) bool { return slices.Contains(a.types.objects(y), of) })
}

// selections returns a selection set on the type on.
func (a *asker) selections(on string, depth int) string {
	var b strings.Builder
	b.WriteString("{ ")
	d := a.types[on]
	for range 1 + a.r.IntN(4) {
		switch n := a.r.IntN(10); {
		case n < 3 && !isRoot(on) && depth > 0:
			var to []string
			for name, other := range a.types {
				if (other.Kind == syntax.ObjectDefinition || other.Kind == syntax.InterfaceDefinition || other.Kind == syntax.UnionDefinition) && a.overlap(on, name) {
					to = append(to, name)
				}
			}
			sort.Strings(to)
			if len(to) == 0 {
				continue
			}
			over := to[a.r.IntN(len(to))]
			b.WriteString("... on " + over + a.directive() + " " + a.selections(over, depth-1) + " ")
		case n < 4 && len(a.on) > 0:
			if i := a.r.IntN(len(a.on)); a.overlap(on, a.on[i]) {
				fmt.Fprintf(&b, "...F%d%s ", i, a.directive())
			}
		case len(d.Fields) == 0:
			b.WriteString("__typename ")
		default:
			f := &d.Fields[a.r.IntN(len(d.Fields))]
			under := ""
			if to := a.types[f.Type.Named()]; to != nil && len(a.types.objects(f.Type.Named())) > 0 {
				if depth == 0 {
					continue
				}
				under = " " + a.selections(f.Type.Named(), depth-1)
			}
			b.WriteString(a.name(f) + a.directive() + under + " ")
		}
	}
	if b.Len() == 2 {
		b.WriteString("__typename ")
	}
	b.WriteString("}")
	return b.String()
}

// name returns the field f with arguments and, for some, an alias. Two
// selections of one key are always the same field with the same arguments.
func (a *asker) name(f *syntax.FieldDefinition) string {
	name, alias := f.Name, ""
	if a.keys {
		alias = map[string]string{"id": "s0", "s0": "id", "code": "__other", "s1": "code"}[f.Name]
		if f.Name == "code" {
			alias = "s1"
		}
	}
	if len(f.Arguments) > 0 {
		var as []string
		for i, arg := range f.Arguments {
			choices := map[string][]string{
				"Int": {"", "x: 1", "x: $n ", "x: null", "x: $absent "}, "ID!": {"x: 1", "x: \"b\"", "x: $id "}, "[String!]": {"", "y: \"c\"", "y: [\"c\", \"\\u00e9\"]", "y: $list ", "y: $absents "},
				"E": {"", "e: A", "e: $e "}, "I": {"", "i: {n: 1}", "i: {l: A, i: {n: $n , l: [B, A]}}", "i: $i "},
			}[arg.Type.String()]
			n := a.r.IntN(len(choices))
			if choices[n] != "" {
				as = append(as, choices[n])
				alias += fmt.Sprintf("_%d%d", i, n)
			}
		}
		if alias != "" {
			alias = f.Name + alias
		}
		if len(as) > 0 {
			name += "(" + strings.Join(as, ", ") + ")"
		}
	}
	if alias == "" {
		return name
	}
	return alias + ": " + name
}

// directive returns @skip or @include for some selections.
func (a *asker) directive() string {
	return []string{" @skip(if: $yes )", " @include(if: $yes )", " @skip(if: $no )", " @include(if: false)", "", "", "", "", "", "", "", ""}[a.r.IntN(12)]
}

// wide are limits that no operation of a test comes near.
func wide() graphql.Limits {
	l := graphql.DefaultLimits()
	l.MaxDepth, l.MaxAliases, l.MaxComplexity = 1000, 10_000, graphql.MaxCount
	return l
}

// mustOperation returns the operation of a document.
func mustOperation(t testing.TB, document string) *graphql.Operation {
	t.Helper()
	r := &graphql.Request{Query: document}
	o, err := r.Operation()
	if err != nil {
		t.Fatalf("Operation(%s): %v", document, err)
	}
	return o
}

// mustRead reads a supergraph that has no fault.
func mustRead(t testing.TB, sdl string) *supergraph.Supergraph {
	t.Helper()
	s, fs := supergraph.Read(sdl)
	for _, f := range fs {
		t.Errorf("Read: %s: %s", f.Code, f.Text())
	}
	if s == nil {
		t.Fatal(sdl)
	}
	return s
}

// mustGraph returns the Graph of s, which has no fault for the engine.
func mustGraph(t testing.TB, s *supergraph.Supergraph) *Graph {
	t.Helper()
	g, fs := configured(s)
	for _, f := range fs {
		t.Errorf("the engine does not take the supergraph: %s: %s", f.Code, f.Text())
	}
	if g == nil {
		t.FailNow()
	}
	return g
}

// mustPlanner returns a Planner for s whose requests w answers, or nobody for
// nil.
func mustPlanner(t testing.TB, s *supergraph.Supergraph, w http.RoundTripper, cache *Cache) *Planner {
	t.Helper()
	if w == nil {
		w = answers(func(*http.Request) (*http.Response, error) { return nil, errors.New("nobody answers") })
	}
	return New(mustGraph(t, s), func(*supergraph.Subgraph) Leg { return Leg{Transport: w} }, cache)
}

// newResolver returns a Resolver for the results of a test.
func newResolver(t testing.TB) *Resolver {
	t.Helper()
	return NewResolver(t.Context(), 8)
}

// mustCall returns what a request with the document runs. values is the text
// of the variables, empty for none.
func mustCall(t testing.TB, p *Planner, document, values string) *Call {
	t.Helper()
	var given []byte
	if values != "" {
		given = []byte(values)
	}
	c, err := p.Plan(t.Context(), mustOperation(t, document), given, wide(), memory())
	if err != nil {
		t.Fatalf("Plan(%s) = %v", document, explained(err))
	}
	return c
}

// room is a budget that no result of a test comes near.
func room() *graphql.Budget { return graphql.NewResultBudget(1<<30, nil) }

// errNoMemory is the error of a bank that has no more.
var errNoMemory = errors.New("there is no memory left")

// bank is a Memory of most bytes.
type bank struct{ most, held int64 }

func (b *bank) Reserve(n int64) error {
	if n > b.most-b.held {
		return errNoMemory
	}
	b.held += n
	return nil
}

func (b *bank) Release(n int64) { b.held -= n }

// client keeps the results that it gets.
type client struct{ texts []string }

func (c *client) takes(r *Result) error {
	c.texts = append(c.texts, string(r.Text))
	return nil
}

// serve runs c as the Gateway does: next gets each result, and b is freed
// after that.
func serve(ctx context.Context, r *Resolver, c *Call, b *graphql.Budget, next func(*Result) error) error {
	if c.opening != nil {
		return c.Subscribe(ctx, r, b, next)
	}
	made, err := c.Resolve(ctx, r, b)
	if err != nil {
		return err
	}
	defer b.Free()
	return next(made)
}

// resolved returns the result of the query or the mutation c.
func resolved(t testing.TB, r *Resolver, c *Call) ([]byte, error) {
	t.Helper()
	made, err := c.Resolve(t.Context(), r, room())
	if err != nil {
		return nil, err
	}
	return made.Text, nil
}

// mustAnswer runs c, and checks that the subgraphs of w are asked nothing that
// they do not know, and that the response is the one to the document of a
// service with the whole graph.
func mustAnswer(t testing.TB, r *Resolver, w *world, c *Call, document, values string) {
	t.Helper()
	w.asked, w.ran, w.faults = nil, nil, nil
	got, err := resolved(t, r, c)
	if err != nil {
		t.Errorf("%s does not run: %v", document, err)
		return
	}
	for _, f := range w.faults {
		t.Errorf("%s: %s", document, f)
	}
	if want := append(append([]byte(`{"data":`), w.result(t, document, values)...), '}'); !same(t, got, want) {
		t.Errorf("%s has the response %s, want %s", document, got, want)
	}
}

// same reports whether two JSON texts have one value.
func same(t testing.TB, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}
