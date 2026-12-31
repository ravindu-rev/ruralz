// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// each returns what one returns for the numbers from 0 to n-1, one behind the other.
func each(n int, one func(i int) string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(one(i))
	}
	return b.String()
}

// heavy is an operation of these tests with the variables of a request.
type heavy struct{ name, document, variables string }

// operations returns operations that take the most memory for what they are, each by
// one part of them, and one as clients send them. Texts that may have any length have
// long bytes, and the others as many as a document can hold.
func operations(long int) []heavy {
	const tokens = graphql.MaxTokens
	text := strings.Repeat("x", long)
	members := each(long/40, func(i int) string { return fmt.Sprintf(`,"a%d":1`, i) })
	return []heavy{
		{"a common one", `query ($v: String) { products(first: 3) { id name title related { id } } echo(string: $v) }`, `{"v":"abc"}`},
		{"a variable in a list many times", `query ($v: String) { echo(json: [` + strings.Repeat("$v,", 1000) + `]) }`, `{"v":"` + text[:long/1000] + `"}`},
		{"a long variable", `query ($v: String) { echo(string: $v) }`, `{"v":"` + text + `"}`},
		{"a long variable of escapes", `query ($v: String) { echo(string: $v) }`, `{"v":"` + strings.Repeat(`\u0022`, long/6) + `"}`},
		{"a long variable of a scalar of the graph", `query ($v: JSON) { echo(json: $v) }`, `{"v":{"a":"` + text + `"}}`},
		{"many members", `query ($v: JSON) { echo(json: $v) }`, `{"v":{"a":1` + members + `}}`},
		{"many members that are no variables", `query ($v: Int) { echo(int: $v) }`, `{"v":1` + members + `}`},
		{"a long name that is no variable", `query ($v: Int) { echo(int: $v) }`, `{"v":1,"` + text + `":1}`},
		{"a list of numbers", `query ($v: [[Int]]) { echo(list: $v) }`, `{"v":[1` + strings.Repeat(",1", long/2) + `]}`},
		{"a long number", `query ($v: Float) { echo(float: $v) }`, `{"v":1.` + strings.Repeat("0", long) + `}`},
		{"a long ID", `query ($v: ID) { echo(id: $v) }`, `{"v":1.` + strings.Repeat("0", long) + `}`},
		{"variables with defaults", `query (` + each(1800, func(i int) string { return fmt.Sprintf("$v%d: Int = 1 ", i) }) + `) { echo(json: [` + each(1800, func(i int) string { return fmt.Sprintf("$v%d ", i) }) + `]) }`, ``},

		{"fields with aliases", `{ ` + aliases(tokens/4, "echo") + ` }`, ``},
		{"fields with an argument", `{ ` + each(tokens/9, func(i int) string { return fmt.Sprintf("a%d: echo(int: %d) ", i, i) }) + ` }`, ``},
		{"fields with one long argument each", `{ ` + each(100, func(i int) string { return fmt.Sprintf(`a%d: echo(string: "%s%d") `, i, text[:long/100], i) }) + ` }`, ``},
		{"equal fields", `{ ` + strings.Repeat("echo ", tokens-10) + ` }`, ``},
		{"fields below each other", `{ products ` + strings.Repeat("{ related ", 150) + `{ id }` + strings.Repeat(" }", 150) + ` }`, ``},
		{"long aliases", `{ ` + each(100, func(i int) string { return fmt.Sprintf("%s%d: echo ", text[:long/100], i) }) + ` }`, ``},
		{"many spreads", `{ products { ` + strings.Repeat("...F ", tokens/3) + ` } } fragment F on Product { id }`, ``},
		{"fragments that double ten times", doubling(`{ products { ...F0 } }`, "Product", 10, "id"), ``},
		{"a fragment of fragments in many places", `{ ` + aliases(250, "node(id: 1) { ...F }") + ` } fragment F on Node { ` + strings.Repeat("... on Node { ", 100) + `id` + strings.Repeat(" }", 100) + ` }`, ``},
		{"the longest name in many places", `{ ` + aliases(500, "product(id: 1) { ...F }") + ` } fragment F on Product { ` + text[:longName] + `: title }`, ``},

		{"the schema many times", `{ ` + aliases(200, "__schema { ...F }") + ` } fragment F on __Schema { types { name fields { name args { name } } } }`, ``},
		{"a type by a long name", `{ __type(name: "` + text + `") { name } }`, ``},
		{"the name of the type many times", `{ ` + aliases(tokens/4, "__typename") + ` }`, ``},

		{"a list", `{ echo(json: [` + strings.Repeat("1 ", tokens-20) + `]) }`, ``},
		{"an object", `{ echo(json: {` + each(tokens/4, func(i int) string { return fmt.Sprintf("a%d: 1 ", i) }) + `}) }`, ``},
		{"a long string", `{ echo(json: "` + text + `") }`, ``},
		{"a long block string", `{ echo(json: """` + strings.Repeat("x\n", long/2) + `""") }`, ``},
	}
}

// prepared prepares the operation with the memory of m, which alone bounds it.
func (h *heavy) prepared(t *testing.T, s *Supergraph, o *graphql.Operation, m graphql.Memory) (*Prepared, *graphql.Budget, error) {
	t.Helper()
	var variables []byte
	if h.variables != "" {
		variables = []byte(h.variables)
	}
	l := limits()
	l.MaxAliases, l.MaxComplexity, l.MaxDepth = graphql.MaxCount, graphql.MaxCount, graphql.MaxCount
	b := graphql.NewBudget(1<<40, m)
	p, err := s.Prepare(o, variables, l, b)
	return p, b, err
}

// TestPrepareReservesFirst: whatever becomes of an operation is reserved before it is
// there. Once the operation is planned, only what the request keeps is, and Free gives
// that back too.
func TestPrepareReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector gives each small allocation a block of its own")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	// beside is what a request has of its own outside the budget, and ahead what the
	// budget may have more than is in use.
	const beside, ahead = 2 << 10, 32 << 10
	s := rules(t)
	for _, tt := range operations(1 << 20) {
		t.Run(tt.name, func(t *testing.T) {
			o := mustOperation(t, tt.document)
			prepare := func(m *allocs.Ledger) (*Prepared, *graphql.Budget) {
				p, b, err := tt.prepared(t, s, o, m)
				if err != nil {
					t.Fatal(err)
				}
				return p, b
			}
			// The first time leaves what the runtime makes once.
			prepare(&allocs.Ledger{})

			m := &allocs.Ledger{}
			m.Heap = allocs.Watch()
			p, b := prepare(m)
			m.Heap.Measure(m.Reserved)
			runtime.KeepAlive(p)
			// The variables are made anew each time, and are the caller's.
			if over := m.Heap.Over - jsonval.AllocSize(int64(len(tt.variables)), false); over > beside {
				t.Errorf("the heap was %d bytes above what was reserved", over)
			}
			whole := m.Reserved
			if b.Free(); m.Reserved != 0 {
				t.Errorf("%d bytes are reserved after Free", m.Reserved)
			}

			m = &allocs.Ledger{}
			live := allocs.Held(func() any {
				p, b := prepare(m)
				p.Drop()
				return []any{p, b}
			})
			runtime.KeepAlive(o)
			t.Logf("%d bytes of the document and %d of variables: %d reserved at most, %d at the end, %d for the %d that are kept", len(tt.document), len(tt.variables), m.Peak, whole, m.Reserved, live)
			// A large map can have twice the room that its entries need.
			if live > m.Reserved+beside || m.Reserved > 2*live+ahead {
				t.Errorf("%d bytes are reserved for the %d that are kept", m.Reserved, live)
			}
		})
	}
}

// TestPrepareWithoutRoom: wherever the memory of a request ends, the error of the
// memory comes back as it is and no refusal of the request, and nothing is reserved
// once the budget is freed.
func TestPrepareWithoutRoom(t *testing.T) {
	const runs = 30
	s := rules(t)
	for _, tt := range operations(100 << 10) {
		t.Run(tt.name, func(t *testing.T) {
			o, all := mustOperation(t, tt.document), &allocs.Ledger{}
			whole, _, err := tt.prepared(t, s, o, all)
			if err != nil {
				t.Fatal(err)
			}
			ended := 0
			for i := range int64(runs) {
				m := &allocs.Ledger{Limit: 1 + all.Peak*i/runs, Refusal: errNoMemory}
				p, b, err := tt.prepared(t, s, o, m)
				switch {
				case err == nil && p.Text != whole.Text:
					t.Errorf("with %d of %d bytes the operation is %s, want %s", m.Limit, all.Peak, p.Text, whole.Text)
				case err == nil:
				case err != errNoMemory: //nolint:errorlint // the error of the memory itself, not one that wraps it
					t.Errorf("with %d of %d bytes Prepare = %v, want the error of the memory", m.Limit, all.Peak, err)
				default:
					ended++
				}
				if b.Free(); m.Reserved != 0 {
					t.Errorf("with %d of %d bytes, %d are reserved after Free", m.Limit, all.Peak, m.Reserved)
				}
			}
			// What the budget has ahead is no part of what the operation needs.
			if ended == 0 || all.Peak > 1<<20 && ended < runs/2 {
				t.Errorf("Prepare ends without its memory in %d of %d runs", ended, runs)
			}
		})
	}
}
