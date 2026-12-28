// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TestConfigureFindings says what of a supergraph the engine does not take,
// each at the subgraph that it is about.
func TestConfigureFindings(t *testing.T) {
	// The subgraphs are on the lines 5 to 7.
	sdl := compose(`
type Query @join__type(graph: A) @join__type(graph: B) @join__type(graph: C) { a: T @join__field(graph: A) b(x: Float): T @join__field(graph: B) c: T @join__field(graph: C) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: C, key: "id") { id: ID! }`, "a", "b", "c")
	for _, tc := range []struct {
		name   string
		change func(s *supergraph.Supergraph)
		want   []string
	}{
		{name: "none", change: func(*supergraph.Supergraph) {}},
		{
			name: "a graph that is none", change: func(s *supergraph.Supergraph) { s.Definition = "type Query {" },
			want: []string{" 1:1 no operation can be planned with it: external: "},
		},
		{
			name: "a field set that is none", change: func(s *supergraph.Supergraph) { s.Subgraphs[1].Keys[0].Set = "id {" },
			want: []string{"b 6:3 no operation can be planned with it: graphql: "},
		},
		{
			name: "two subgraphs with types that are none",
			change: func(s *supergraph.Supergraph) {
				s.Subgraphs[0].SDL, s.Subgraphs[2].SDL = "type Query {", "type Query { c: T c: }"
			},
			want: []string{"a 5:3 no operation can be planned with it: graphql: ", "c 7:3 no operation can be planned with it: graphql: "},
		},
		{
			name: "a schema that only Ruralz reads",
			change: func(s *supergraph.Supergraph) {
				s.Subgraphs[1].SDL = strings.Replace(s.Subgraphs[1].SDL, "b(x: Float)", "b(x: Float = 2e-3)", 1)
			},
			want: []string{"b 6:3 no operation can be planned with it: "},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustRead(t, sdl)
			tc.change(s)
			g, fs := configured(s)
			if (g == nil) != (len(tc.want) > 0) || len(fs) != len(tc.want) {
				t.Fatalf("the engine takes it: %t, with the findings %v, want %d", g != nil, fs, len(tc.want))
			}
			for i, f := range fs {
				if got := fmt.Sprintf("%s %d:%d %s", f.Subgraph, f.Position.Line, f.Position.Column, f.Message); f.Code != supergraph.Code || !strings.HasPrefix(got, tc.want[i]) {
					t.Errorf("finding %d is %s %q, want %s %q", i, f.Code, got, supergraph.Code, tc.want[i])
				}
			}
		})
	}
}

// TestLine bounds what the engine says in a message.
func TestLine(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"a short text", "a b", "a b"},
		{"lines", " a\n\t b\r\n", "a b"},
		{"as long as there can be", strings.Repeat("a", 400), strings.Repeat("a", 400)},
		{"more", strings.Repeat("a", 401), strings.Repeat("a", 400) + "..."},
		{"a character at the end", strings.Repeat("a", 399) + "é", strings.Repeat("a", 399) + "..."},
	} {
		if got := line(tc.text); got != tc.want {
			t.Errorf("%s: line(%q) = %q, want %q", tc.name, tc.text, got, tc.want)
		}
	}
}

// TestSubgraphWithoutTypes plans with a subgraph of which nothing can be asked,
// even once all subgraphs take part.
func TestSubgraphWithoutTypes(t *testing.T) {
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) { all: [V] }
type V @join__type(graph: A) @join__type(graph: B) { of: [T] }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! }`, "a", "b", "none"))
	w := newWorld(t, s)
	p := mustPlanner(t, s, w, nil)
	if s.Subgraphs[2].SDL != "" || p.engine.sources[2] != nil {
		t.Fatalf("the subgraph has the schema %q", s.Subgraphs[2].SDL)
	}
	const document = `{ all { of { __typename id } } }`
	c := mustPlan(t, p, document, "{}")
	mustAnswer(t, newResolver(t), w, c, document, "")
	prepared, _ := mustMeasure(t, p, document, "")
	if all, _ := prepared.Settled(true); !slices.Contains(all.Subgraphs, 2) || len(p.engine.participants(all, &meter{})) != 2 {
		t.Errorf("the engine takes part with %v", all.Subgraphs)
	}
}

// TestSubgraphOfSubscriptions plans with a subgraph that has nothing but a
// subscription.
func TestSubgraphOfSubscriptions(t *testing.T) {
	s := mustRead(t, compose(`
type Query @join__type(graph: A) { now: T }
type Subscription @join__type(graph: B) { later: T }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! a: String @join__field(graph: A) }`, "a", "b"))
	w := newWorld(t, s)
	p := mustPlanner(t, s, w, nil)
	c := mustPlan(t, p, `subscription { later { id a } }`, "{}")
	want := `opens b: subscription{later {id __typename}}
1 a at later: query($representations: [_Any!]!){_entities(representations: $representations){... on T {__typename a}}} {representations:[{__typename/T! id/T!}]}
gives {later{id! a}}
`
	if got := draw(t, c.Plan, p.engine); got != want {
		t.Errorf("the plan is\n%swant\n%s", got, want)
	}
	mustAnswer(t, newResolver(t), w, mustPlan(t, p, `{ now { a } }`, "{}"), `{ now { a } }`, "")
	_, err := p.Plan(t.Context(), mustOperation(t, `{ later { id } }`), nil, wide(), memory())
	var e *graphql.Error
	if !errors.As(err, &e) || e.Code != graphql.CodeRefused || e.Position != (syntax.Position{Line: 1, Column: 3}) {
		t.Errorf("a query for the subscription's field gives %v", explained(err))
	}
}
