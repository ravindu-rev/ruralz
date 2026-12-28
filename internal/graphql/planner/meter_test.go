// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/ast"
	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/plan"

	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
)

// attempts is a supergraph with an operation that takes two attempts to plan.
const attempts, twice = `
type Query @join__type(graph: A) @join__type(graph: B) { all: [V] }
type V @join__type(graph: A) @join__type(graph: B) { of: [T] }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! }`, `{ all { of { __typename } } }`

// TestMeter stops the engine at each bound of the meter, whichever attempt it
// is at.
func TestMeter(t *testing.T) {
	const most = maxSteps / askSteps
	s := mustRead(t, compose(attempts, "a", "b"))
	p := mustPlanner(t, s, nil, nil)
	prepared, with := mustMeasure(t, p, twice, "")
	first := &meter{}
	if _, err := p.engine.attempt(prepared, with, first); err == nil {
		t.Fatalf("the first attempt at %s gives a plan", twice)
	}
	both := &meter{}
	if _, err := p.engine.plan(t.Context(), prepared, both); err != nil {
		t.Fatalf("plan(%s) = %v", twice, explained(err))
	}
	if first, both := first.asked.Load(), both.asked.Load(); both < first+first/2 || both > 10_000 {
		t.Fatalf("the first attempt asks %d times, and both %d times", first, both)
	}
	over, end := context.WithCancel(t.Context())
	end()
	steps := fmt.Sprintf("it takes more than %d steps", maxSteps)
	for _, tc := range []struct {
		name string
		m    *meter
		// asked is where the count begins.
		asked int64
		// ended is whether the request is over.
		ended bool
		want  string
	}{
		{"as many steps as there can be", &meter{}, most - both.asked.Load(), false, ""},
		{"more in the second attempt", &meter{}, most - both.asked.Load() + 1, false, steps},
		{"more in the first attempt", &meter{}, most - 1, false, steps},
		{"the walk that writes the requests", &meter{planners: maxSteps}, 0, false, steps},
		{"many requests that are written", &meter{planners: 20_000}, 0, false, steps},
		{"too many fields", stoppedFor(tooLarge), 0, false, "it has more than 100000 fields with those that lead from one subgraph to another"},
		{"a request that goes on", &meter{over: t.Context().Done()}, asksPerLook - 1, false, ""},
		{"a request that is over", &meter{over: over.Done()}, asksPerLook - 1, true, context.Canceled.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context() //nolint:contextcheck // a case may have another context, which has ended.
			if tc.ended {
				ctx = over
			}
			tc.m.asked.Store(tc.asked)
			made, err := p.engine.plan(ctx, prepared, tc.m)
			no := (*refused)(nil)
			switch refuses := errors.As(err, &no); {
			case tc.want == "":
				if err != nil {
					t.Errorf("plan = %v", explained(err))
				}
			case tc.ended:
				if !errors.Is(err, context.Canceled) || refuses || made != nil {
					t.Errorf("plan = %v, %v, want the error of the request", made, err)
				}
			case !refuses || no.message != messageWork || no.cause.Error() != tc.want || made != nil:
				t.Errorf("plan = %v, %v, want a refusal for work: %s", made, err, tc.want)
			default:
			}
		})
	}
}

// stoppedFor returns a meter that stopped the engine.
func stoppedFor(why stop) *meter {
	m := &meter{}
	m.reason.Store(uint32(why))
	return m
}

// TestAsked counts each question to a subgraph's configuration, and stops the
// engine at any of them once the operation has too many fields.
func TestAsked(t *testing.T) {
	s := mustRead(t, compose(attempts, "a", "b"))
	e := mustPlanner(t, s, nil, nil).engine
	most := &ast.Document{Fields: make([]ast.Field, maxWritten)}
	more := &ast.Document{Fields: make([]ast.Field, maxWritten+1)}
	for name, ask := range map[string]func(ds plan.DataSource){
		"FederationConfiguration": func(ds plan.DataSource) { ds.FederationConfiguration() },
		"RequiredFieldsByKey":     func(ds plan.DataSource) { ds.RequiredFieldsByKey("T") },
		"HasKeyRequirement":       func(ds plan.DataSource) { ds.HasKeyRequirement("T", "id") },
		"HasRootNode":             func(ds plan.DataSource) { ds.HasRootNode("T", "id") },
		"HasExternalRootNode":     func(ds plan.DataSource) { ds.HasExternalRootNode("T", "id") },
		"HasRootNodeWithTypename": func(ds plan.DataSource) { ds.HasRootNodeWithTypename("T") },
		"HasChildNode":            func(ds plan.DataSource) { ds.HasChildNode("V", "of") },
		"HasExternalChildNode":    func(ds plan.DataSource) { ds.HasExternalChildNode("V", "of") },
		"HasChildNodeWithTypename": func(ds plan.DataSource) {
			ds.HasChildNodeWithTypename("V")
		},
		"HasEntity":      func(ds plan.DataSource) { ds.HasEntity("T") },
		"Hash":           func(ds plan.DataSource) { ds.Hash() },
		"UpstreamSchema": func(ds plan.DataSource) { ds.UpstreamSchema() },
	} {
		m := &meter{operation: most}
		ds := e.participants(supergraph.Participants{Subgraphs: []int{0}}, m)[0]
		if ask(ds); m.asked.Load() != 1 || m.reason.Load() != uint32(goesOn) {
			t.Errorf("%s: the meter counts %d questions and stops for %d, want 1 and no stop", name, m.asked.Load(), m.reason.Load())
		}
		m.operation = more
		func() {
			defer func() {
				if r := recover(); r != errStopped || stop(m.reason.Load()) != tooLarge { //nolint:errorlint // the value that the meter panics with, itself.
					t.Errorf("%s of an operation with too many fields ends with %v, for %d", name, r, m.reason.Load())
				}
			}()
			ask(ds)
		}()
	}
}

// TestMeterStopsForAll stops every goroutine that asks, once one of them was
// stopped, and keeps the reason of that.
func TestMeterStopsForAll(t *testing.T) {
	m := &meter{operation: &ast.Document{}}
	m.asked.Store(maxSteps/askSteps - 1000)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			defer func() {
				if r := recover(); r != errStopped { //nolint:errorlint // the value that the meter panics with, itself.
					t.Errorf("a goroutine ends with %v, want %v", r, errStopped)
				}
			}()
			for {
				m.ask()
			}
		})
	}
	wg.Wait()
	if why, asked := stop(m.reason.Load()), m.asked.Load(); why != tooLong || asked > maxSteps/askSteps+8 {
		t.Errorf("the meter stopped for %d after %d questions", why, asked)
	}
}

// TestTold holds what the engine is told of a subgraph that is asked for less
// than it resolves.
func TestTold(t *testing.T) {
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) { t: T @join__field(graph: A) @join__field(graph: B, provides: "name") own: T @join__field(graph: B, provides: "name") }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__type(graph: B, key: "sku") @join__type(graph: B, key: "code") {
  id: ID!
  sku: ID! @join__field(graph: B)
  code: ID! @join__field(graph: B)
  name: String @join__field(graph: A) @join__field(graph: B, external: true)
}`, "a", "b"))
	p := mustPlanner(t, s, nil, nil)
	key := func(set string) int {
		return slices.IndexFunc(s.Subgraphs[1].Keys, func(k supergraph.FieldSet) bool { return k.Set == set })
	}
	with := supergraph.Participants{
		Subgraphs: []int{0, 1},
		Unused: []supergraph.UnusedKey{
			{Subgraph: 1, Key: key("sku")}, {Subgraph: 1, Key: key("code"), Returned: true}, {Subgraph: 0, Key: 5},
		},
		Elsewhere:  []supergraph.Coordinate{{Subgraph: 1, Type: "Query", Field: "t"}, {Subgraph: 0, Type: "Query", Field: "own"}},
		Unprovided: []supergraph.Coordinate{{Subgraph: 1, Type: "Query", Field: "t"}, {Subgraph: 0, Type: "Query", Field: "own"}},
	}
	m := &meter{operation: &ast.Document{}}
	b := p.engine.participants(with, m)[1]
	names := func(fs plan.FederationFieldConfigurations) string {
		var out []string
		for _, f := range fs {
			text := f.FieldName + "{" + f.SelectionSet + "}"
			if f.DisableEntityResolver {
				text += "-"
			}
			out = append(out, text)
		}
		return strings.Join(out, " ")
	}
	told := b.FederationConfiguration()
	for _, tc := range []struct{ name, got, want string }{
		{"keys", names(told.Keys), "{id} {code}-"},
		{"keys that resolve entities", names(b.RequiredFieldsByKey("T")), "{id}"},
		{"provided fields", names(told.Provides), "own{name}"},
		{"a key that it has", fmt.Sprint(b.HasKeyRequirement("T", "id")), "true"},
		{"a key that it returns", fmt.Sprint(b.HasKeyRequirement("T", "code")), "true"},
		{"a key that is left out", fmt.Sprint(b.HasKeyRequirement("T", "sku")), "false"},
		{"a field for another subgraph", fmt.Sprint(b.HasRootNode("Query", "t")), "false"},
		{"a field of its own", fmt.Sprint(b.HasRootNode("Query", "own")), "true"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: the engine is told %s, want %s", tc.name, tc.got, tc.want)
		}
	}
	// What is held back is so for this operation alone.
	all := p.engine.participants(supergraph.Participants{Subgraphs: []int{0, 1}}, m)[1]
	if got := names(all.FederationConfiguration().Keys) + ", " + names(all.FederationConfiguration().Provides); got != "{id} {sku} {code}, t{name} own{name}" || !all.HasRootNode("Query", "t") {
		t.Errorf("the engine is told %s of the subgraph for another operation", got)
	}
}

// TestUnusedKeys plans operations with so many subgraphs that have several
// keys of one type, that the planner is not told of all of these.
func TestUnusedKeys(t *testing.T) {
	// linked has the type T with the keys of each of stops in one subgraph.
	linked := func(stops ...string) string {
		var graphs, fields []string
		in := map[string][]string{}
		var query, types, own strings.Builder
		for i, stop := range stops {
			graphs = append(graphs, fmt.Sprintf("s%d", i))
			fmt.Fprintf(&query, " @join__type(graph: S%d)", i)
			for key := range strings.SplitSeq(stop, " ") {
				fmt.Fprintf(&types, " @join__type(graph: S%d, key: %q)", i, key)
				if in[key] == nil {
					fields = append(fields, key)
				}
				in[key] = append(in[key], fmt.Sprintf(" @join__field(graph: S%d)", i))
			}
			fmt.Fprintf(&own, " f%d: String @join__field(graph: S%d)", i, i)
		}
		for _, f := range fields {
			own.WriteString(" " + f + ": ID!" + strings.Join(in[f], ""))
		}
		return compose("type Query"+query.String()+" { t: T @join__field(graph: S0) }\ntype T"+types.String()+" {"+own.String()+" }", graphs...)
	}
	for _, tc := range []struct {
		name     string
		stops    []string
		document string
		unused   int
	}{
		{
			"one key of two is enough",
			[]string{"id sku", "id sku", "id sku", "id sku", "id sku", "id sku", "id sku", "id"},
			`{ t { f0 f1 f2 f3 f4 f5 f6 f7 } }`, 7,
		},
		{
			"one subgraph leads from one key to the other",
			[]string{"id sku", "id sku", "id sku", "id sku", "id sku", "id sku", "id sku", "sku", "sku", "id", "id"},
			`{ t { f0 f1 f2 f3 f4 f5 f6 f7 f8 f9 f10 } }`, 6,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := mustRead(t, linked(tc.stops...))
			w := newWorld(t, s)
			p := mustPlanner(t, s, w, nil)
			_, with := mustMeasure(t, p, tc.document, "")
			if len(with.Unused) != tc.unused {
				t.Fatalf("the planner is not told of %v, want %d keys", with.Unused, tc.unused)
			}
			c, err := p.Plan(t.Context(), mustOperation(t, tc.document), nil, wide(), memory())
			if err != nil {
				t.Fatal(explained(err))
			}
			if c.Requests != len(tc.stops) {
				t.Errorf("Plan(%s) takes %d requests, want one for each of %d subgraphs", tc.document, c.Requests, len(tc.stops))
			}
			mustAnswer(t, newResolver(t), w, c, tc.document, "")
		})
	}
}
