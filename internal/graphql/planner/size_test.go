// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// TestSize holds that the plans in a Cache take no more memory than it counts,
// and that it counts no more than some times of that.
func TestSize(t *testing.T) {
	const types = 100
	var sdl, values strings.Builder
	for i := range 20 {
		fmt.Fprintf(&values, " VALUE_%d @join__enumValue(graph: A)", i)
	}
	sdl.WriteString(`
type Query @join__type(graph: A) @join__type(graph: B) { node: N @join__field(graph: A) x: X0 @join__field(graph: A) }
type Mutation @join__type(graph: A) { make(id: ID!): X0 }
enum E @join__type(graph: A) {` + values.String() + ` }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! name: String @join__field(graph: B) title: String @join__field(graph: A) next: N @join__field(graph: A) kind: E @join__field(graph: A) }`)
	for i := range types {
		fmt.Fprintf(&sdl, `
type X%d implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: B) title: String @join__field(graph: A) next: N @join__field(graph: A) kind: E @join__field(graph: A) }`, i)
	}
	s := mustRead(t, compose(sdl.String(), "a", "b"))
	// each returns text for each of n numbers.
	each := func(n int, text string) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(strings.ReplaceAll(text, "#", fmt.Sprint(i)) + " ")
		}
		return b.String()
	}
	for _, tc := range []struct {
		name string
		// document makes a document with a name of its own.
		document func(own string) string
		plans    int
	}{
		{"small plans", func(own string) string { return "{ " + own + ": x { title } }" }, 500},
		{"fields of one type", func(own string) string { return "{ " + own + ": x { " + each(1000, "a#: title") + "} }" }, 10},
		{"fields of other kinds", func(own string) string { return "{ " + own + ": x { " + each(300, "a#: kind b#: next { id }") + "} }" }, 10},
		{"an interface", func(own string) string { return "{ " + own + ": node { " + each(300, "a#: title") + "} }" }, 10},
		{"fields for each type", func(own string) string {
			return "{ " + own + ": node { " + each(types, "... on X# { a: title b: id }") + "} }"
		}, 10},
		{"fields for each type below one for each type", func(own string) string {
			return "{ " + own + ": node { " + each(30, "... on X# { next { "+strings.ReplaceAll(each(30, "... on X! { title }"), "!", "#")+"} }") + "} }"
		}, 5},
		{"an interface that is written for each type", func(own string) string { return "{ " + own + ": node { name title kind next { id } } }" }, 10},
		{"requests for entities", func(own string) string {
			return "{ " + own + ": x { name " + each(60, "a#: next { ... on X# { name } }") + "} }"
		}, 10},
		{"one long name at many places", func(own string) string {
			return "{ " + own + ": x { " + each(100, "a#: next { ...F }") + "} } fragment F on N { " + strings.Repeat("long", 10_000) + own + ": title }"
		}, 10},
		{"mutations", func(own string) string {
			return "mutation { " + own + ": make(id: 1) { id } " + each(99, "a#: make(id: 1) { id }") + "}"
		}, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewCache(1<<30, 1, nil)
			p := mustPlanner(t, s, nil, c)
			plan := func(own string) {
				t.Helper()
				if _, err := p.Plan(t.Context(), mustOperation(t, tc.document(own)), nil, wide(), memory()); err != nil {
					t.Fatal(explained(err))
				}
			}
			// What the first one leaves in the engine's pools is no part of
			// a plan.
			plan("first")
			was := c.Bytes()
			took := allocs.Held(func() any {
				for i := range tc.plans {
					plan(fmt.Sprintf("own%d", i))
				}
				return c
			})
			counted := c.Bytes() - was
			t.Logf("%d plans take %d bytes, and the cache counts %d", tc.plans, took/int64(tc.plans), counted/int64(tc.plans))
			if counted < took || counted > 3*took {
				t.Errorf("%d plans take %d bytes, and the cache counts %d", tc.plans, took, counted)
			}
		})
	}
}

// inUse returns how many bytes of the heap are in use.
func inUse() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // The heap of a test is far from as large as an int64 can be.
}
