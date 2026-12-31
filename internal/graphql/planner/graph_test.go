// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// becomes is the memory of a request at the default of
// limits.maxRequestBodyBytes.
const becomes = 4 * 10 << 20

// mustOpen returns the Graph of a supergraph without a finding.
func mustOpen(t *testing.T, sdl string) *Graph {
	t.Helper()
	g, fs := Open([]byte(sdl))
	if g == nil || fs != nil {
		t.Fatalf("Open = %v, %+v", g, fs)
	}
	return g
}

// expect compares findings with the beginnings of what they say, each as the
// subgraph, the place and the message.
func expect(t *testing.T, of string, fs []graphql.Finding, want []string) {
	t.Helper()
	if len(fs) != len(want) {
		t.Fatalf("%s gives the findings %+v, want %q", of, fs, want)
	}
	for i, f := range fs {
		got := fmt.Sprintf("%s %v %s", f.Subgraph, f.Position, f.Message)
		if f.Code != supergraph.Code || !strings.HasPrefix(got, want[i]) {
			t.Errorf("finding %d of %s is %s %q, want %s %q", i, of, f.Code, got, supergraph.Code, want[i])
		}
	}
}

// TestOpen reads supergraphs of both versions, and says what of a text is
// wrong and where.
func TestOpen(t *testing.T) {
	t.Parallel()
	two := fixture(t, "v2-two")
	for _, tt := range []struct {
		name, sdl string
		want      []string
	}{
		{"version 2", two, nil},
		{"version 1", fixture(t, "v1-two"), nil},
		{"no text", "", []string{" 1:1 "}},
		{"no GraphQL", "schema {\n  query Query }", []string{" 2:9 the supergraph does not parse: "}},
		{"a text that is no UTF-8", "type Query { a: Int }\n# \xff", []string{" 2:3 the supergraph does not parse: "}},
		{"the schema of a service", "type Query { a: Int }", []string{" 1:1 the document is no supergraph"}},
		{"what Ruralz does not obey", strings.Replace(two, "\n{\n  query: Query", "\n  @link(url: \"https://specs.apollo.dev/authenticated/v0.1\", for: SECURITY)\n{\n  query: Query", 1), []string{" 4:3 "}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g, fs := Open([]byte(tt.sdl))
			if (g != nil) != (tt.want == nil) {
				t.Errorf("Open gives a Graph: %t, want %t", g != nil, tt.want == nil)
			}
			expect(t, "Open", fs, tt.want)
			if g != nil && len(g.Supergraph().Subgraphs) != 2 {
				t.Errorf("the supergraph has %d subgraphs, want 2", len(g.Supergraph().Subgraphs))
			}
		})
	}
}

// TestMapping holds the entries of a Route against the subgraphs, each finding
// with the name that it is about.
func TestMapping(t *testing.T) {
	t.Parallel()
	g := mustOpen(t, fixture(t, "v2-two"))
	for _, tt := range []struct {
		name   string
		mapped []string
		want   []string
	}{
		{"all of them", []string{"reviews", "products"}, nil},
		{"a subgraph without an entry", []string{"products"}, []string{
			`reviews 22:3 the subgraph "reviews" of the supergraph has no entry in graphql.subgraphs`,
		}},
		{"an entry without a subgraph", []string{"products", "stock", "reviews"}, []string{
			`stock 0:0 the supergraph has no subgraph "stock"`,
		}},
		{"a name in another letter case", []string{"products", "Reviews"}, []string{
			`reviews 22:3 the subgraph "reviews" of the supergraph has no entry in graphql.subgraphs`,
			`Reviews 0:0 the supergraph has no subgraph "Reviews"`,
		}},
		{"no entry", nil, []string{
			`products 21:3 the subgraph "products" of the supergraph has no entry in graphql.subgraphs`,
			`reviews 22:3 the subgraph "reviews" of the supergraph has no entry in graphql.subgraphs`,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			expect(t, "Mapping", g.Mapping(tt.mapped), tt.want)
		})
	}
	var many []string
	for i := range 2 * graphql.MaxFindings {
		many = append(many, fmt.Sprintf("s%d", i))
	}
	if fs := g.Mapping(many); len(fs) != graphql.MaxFindings {
		t.Errorf("Mapping of %d entries without a subgraph gives %d findings, want %d", len(many), len(fs), graphql.MaxFindings)
	}
}

// TestCheck checks operations of a Bundle as a Node would run them, with the
// variables of some request: against the supergraph, the limits and the memory
// of the Route, and for a plan of all that a request can select.
func TestCheck(t *testing.T) {
	t.Parallel()
	shop, lists := mustOpen(t, fixture(t, "v2-two")), mustOpen(t, compose(tables, "a", "b"))
	low := graphql.DefaultLimits()
	low.MaxDepth, low.MaxComplexity = 2, 10
	over, end := context.WithCancel(t.Context())
	end()
	for _, tt := range []struct {
		name     string
		g        *Graph
		document string
		limits   graphql.Limits
		most     int64
		// ended is whether the check is over before it began.
		ended bool
		code  string
		want  string
		at    syntax.Position
	}{
		{name: "one subgraph", document: `query ($upc: String!) { product(upc: $upc) { name } }`},
		{name: "two subgraphs", document: `{ topProducts { name reviews { body } } }`},
		{name: "variables without values", document: `query ($u: String!, $n: Int) { product(upc: $u) { reviews(first: $n) { body } } }`},
		{name: "what a variable leaves out", document: `query ($on: Boolean!) { latestReviews { body @skip(if: $on) product @include(if: $on) { name } } }`},
		{name: "a subscription", document: `subscription ($u: String!) { reviewAdded(upc: $u) { body product { price } } }`},
		{name: "the schema", document: `{ __schema { queryType { name } } }`},
		{name: "a field that is not there", document: `{ topProducts { nothing } }`, code: graphql.CodeRefused, want: "the operation selects a field that its type does not have", at: syntax.Position{Line: 1, Column: 17}},
		{name: "a variable of a type that does not fit", document: `query ($upc: Int!) { product(upc: $upc) { name } }`, code: graphql.CodeRefused, want: "a variable stands where its type does not fit", at: syntax.Position{Line: 1, Column: 35}},
		{name: "its depth", document: `{ topProducts { reviews { body } } }`, limits: low, code: graphql.CodeRefused, want: "the operation nests its fields 3 levels deep, over the limit of 2", at: syntax.Position{Line: 1, Column: 27}},
		{name: "its complexity", document: `{ topProducts { name price } }`, limits: low, code: graphql.CodeRefused, want: "the operation costs 11 points, over the limit of 10", at: syntax.Position{Line: 1, Column: 1}},
		{name: "its memory", document: `{ topProducts { name } }`, most: 100, code: graphql.CodeTooLarge, want: "the request takes more memory than one may once each fragment and variable stands wherever it is named"},
		{name: "no plan", g: lists, document: `{ rows { note } }`, code: graphql.CodeRefused, want: messageNoPlan + `: the engine has a wrong plan: at rows it asks "b" for objects in a list of lists, where the engine finds none`, at: syntax.Position{Line: 1, Column: 1}},
		{name: "no plan for what a variable leaves out", g: lists, document: `query ($on: Boolean!) { rows { text note @include(if: $on) } }`, code: graphql.CodeRefused, want: messageNoPlan, at: syntax.Position{Line: 1, Column: 1}},
		{name: "a check that is over", document: `{ topProducts { name } }`, ended: true, want: context.Canceled.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			g, ctx := shop, t.Context() //nolint:contextcheck // a case may have another context, which has ended.
			if tt.g != nil {
				g = tt.g
			}
			if tt.ended {
				ctx = over
			}
			if tt.limits == (graphql.Limits{}) {
				tt.limits = graphql.DefaultLimits()
			}
			if tt.most == 0 {
				tt.most = becomes
			}
			err := g.Check(ctx, mustOperation(t, tt.document), tt.limits, tt.most)
			var e *graphql.Error
			switch {
			case tt.want == "" && err == nil:
			case tt.want == "":
				t.Errorf("Check(%s) = %v", tt.document, err)
			case tt.ended:
				if !errors.Is(err, context.Canceled) || errors.As(err, &e) {
					t.Errorf("Check(%s) = %v, want %s", tt.document, err, tt.want)
				}
			case !errors.As(err, &e) || e.Code != tt.code || !strings.HasPrefix(e.Explain(), tt.want) || e.Position != tt.at:
				t.Errorf("Check(%s) = %v, want %s %s at %v", tt.document, err, tt.code, tt.want, tt.at)
			default:
			}
		})
	}
}

// TestTrustedDocuments gives a finding for each trusted document that does not
// run on the supergraph, and none for a check that was ended.
func TestTrustedDocuments(t *testing.T) {
	t.Parallel()
	g := mustOpen(t, fixture(t, "v2-two"))
	var lines []string
	for _, document := range []string{
		"{ topProducts { name } }",
		"query A { latestReviews { body } } query B { latestReviews { nothing } }",
		"subscription { reviewAdded(upc: \"1\") { body product { name } } }",
		"{ topProducts",
	} {
		lines = append(lines, fmt.Sprintf("%q: %q", graphql.Hash(document), document))
	}
	trusted, fs := graphql.ParseTrusted([]byte("{" + strings.Join(lines, ",\n") + "}"))
	if fs != nil {
		t.Fatalf("ParseTrusted = %+v", fs)
	}
	runs := func(ctx context.Context) []func(*graphql.Operation) error {
		return []func(*graphql.Operation) error{func(o *graphql.Operation) error {
			return g.Check(ctx, o, graphql.DefaultLimits(), becomes)
		}}
	}
	for i, want := range []string{
		"",
		"a trusted document does not run: the operation selects a field that its type does not have (at 1:62 of its text) at 2:1",
		"",
		"a trusted document does not run: expected a selection, found the end of the document (at 1:14 of its text) at 4:1",
	} {
		no, err := trusted.Check(i, graphql.DefaultLimits(), runs(t.Context()))
		got := ""
		if no != nil {
			got = no.Text()
		}
		if err != nil || got != want {
			t.Errorf("Check of the document %d = %q, %v, want %q", i, got, err, want)
		}
	}
	over, end := context.WithCancel(t.Context())
	end()
	if no, err := trusted.Check(0, graphql.DefaultLimits(), runs(over)); no != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("Check on a graph whose context is over = %+v, %v, want no finding and %v", no, err, context.Canceled)
	}
}

// TestCheckAtOnce checks operations of several Routes on one Graph at a time.
func TestCheckAtOnce(t *testing.T) {
	t.Parallel()
	g := mustOpen(t, fixture(t, "v2-two"))
	o := mustOperation(t, `{ topProducts { name reviews { body } } }`)
	var all sync.WaitGroup
	for range 8 {
		all.Go(func() {
			if err := g.Check(t.Context(), o, graphql.DefaultLimits(), becomes); err != nil {
				t.Errorf("Check = %v", err)
			}
		})
	}
	all.Wait()
}

// TestAPIHasNoEngineType looks through all types that a caller of the package
// can name: none is one of the engine's, so the checks of a Bundle and the
// Gateway see Ruralz alone.
func TestAPIHasNoEngineType(t *testing.T) {
	t.Parallel()
	seen := map[reflect.Type]bool{}
	var look func(of reflect.Type, from string)
	look = func(of reflect.Type, from string) {
		if seen[of] {
			return
		}
		seen[of] = true
		from += " > " + of.String()
		if strings.Contains(of.PkgPath(), "wundergraph") {
			t.Errorf("the API has a type of the engine:%s", from)
			return
		}
		for i := range of.NumMethod() {
			if m := of.Method(i); m.IsExported() {
				look(m.Type, from)
			}
		}
		switch of.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Chan:
			look(of.Elem(), from)
		case reflect.Map:
			look(of.Key(), from)
			look(of.Elem(), from)
		case reflect.Func:
			for i := range of.NumIn() {
				look(of.In(i), from)
			}
			for i := range of.NumOut() {
				look(of.Out(i), from)
			}
		case reflect.Struct:
			for i := range of.NumField() {
				if f := of.Field(i); f.IsExported() {
					look(f.Type, from)
				}
			}
		default:
		}
	}
	for _, f := range []any{Open, New, NewCache, NewResolver, Workers} {
		look(reflect.TypeOf(f), "")
	}
	look(reflect.TypeFor[*Errors](), "")
	for _, of := range []reflect.Type{
		reflect.TypeFor[*Graph](), reflect.TypeFor[graphql.Finding](), reflect.TypeFor[*graphql.Operation](), reflect.TypeFor[Leg](),
		reflect.TypeFor[*Call](), reflect.TypeFor[*Plan](), reflect.TypeFor[*Resolver](), reflect.TypeFor[*Result](), reflect.TypeFor[*Cache](),
	} {
		if !seen[of] {
			t.Errorf("the look through the API misses %v", of)
		}
	}
}

// TestCheckPlansOnce checks operations of a Bundle again on the Graph of an
// earlier Revision: neither one with a plan nor one without is planned anew,
// and each request has the place of its own document. The limits hold every
// time.
func TestCheckPlansOnce(t *testing.T) {
	t.Parallel()
	const good, bad = `{ rows { text } }`, `{ rows { note } }`
	g := mustOpen(t, compose(tables, "a", "b"))
	check := func(document string, l graphql.Limits) error {
		return g.Check(t.Context(), mustOperation(t, document), l, becomes)
	}
	if err := check(good, graphql.DefaultLimits()); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if err := check(bad, graphql.DefaultLimits()); err == nil {
		t.Fatal("Check of an operation without a plan = nil")
	}
	// From here on nothing can be planned.
	g.engine = &engine{of: g.engine.of}
	if err := check("query Named "+good, graphql.DefaultLimits()); err != nil {
		t.Errorf("Check again = %v", err)
	}
	var e *graphql.Error
	if err := check("\n  query Named "+bad, graphql.DefaultLimits()); !errors.As(err, &e) || !strings.HasPrefix(e.Explain(), messageNoPlan) || e.Position != (syntax.Position{Line: 2, Column: 3}) {
		t.Errorf("Check of the operation without a plan again = %v", err)
	}
	low := graphql.DefaultLimits()
	low.MaxComplexity = 1
	if err := check(good, low); !errors.As(err, &e) || e.Limit != "maxComplexity" {
		t.Errorf("Check under lower limits = %v, want a refusal by maxComplexity", err)
	}
	if n := g.verdicts.Len(); n != 2 {
		t.Errorf("%d verdicts are kept, want 2", n)
	}
}
