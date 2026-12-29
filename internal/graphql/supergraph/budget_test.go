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

// taken prepares o with the JSON object variables and a budget of most bytes,
// and returns how many of them it took, how many bytes it allocated
// altogether, and its error.
func taken(s *Supergraph, o *graphql.Operation, variables string, most int64) (used, allocated int64, err error) {
	var given []byte
	if variables != "" {
		given = []byte(variables)
	}
	b := graphql.NewBudget(most, nil)
	l := limits()
	l.MaxAliases, l.MaxComplexity = graphql.MaxCount, graphql.MaxCount
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err = s.Prepare(o, given, l, b)
	runtime.ReadMemStats(&after)
	return b.Used(), int64(after.TotalAlloc - before.TotalAlloc), err //nolint:gosec // G115: the bytes of one call.
}

// tooLarge checks that err refuses a request for its memory, which a caller
// tells from an operation past a limit by the code.
func tooLarge(t *testing.T, err error) {
	t.Helper()
	var e *graphql.Error
	if !errors.As(err, &e) || e.Code != graphql.CodeTooLarge {
		t.Errorf("Prepare = %v, want an error with %s", err, graphql.CodeTooLarge)
	}
}

// doubling returns a document whose fragments spread the next one twice each,
// levels times, down to one with the selections last. first is what the
// operation selects, with the spread of the first fragment in it.
func doubling(first, on string, levels int, last string) string {
	var b strings.Builder
	b.WriteString(first)
	for i := range levels {
		fmt.Fprintf(&b, " fragment F%d on %s { ...F%d ...F%d }", i, on, i+1, i+1)
	}
	fmt.Fprintf(&b, " fragment F%d on %s { %s }", levels, on, last)
	return b.String()
}

// TestBudgets prepares requests that become far larger than they are, each
// with as much memory as it needs and with one byte less.
func TestBudgets(t *testing.T) {
	s := rules(t)
	word := strings.Repeat("x", 1000)
	for _, tc := range []struct {
		name, document, variables string
		// least is a lower bound of what the request becomes.
		least int64
	}{
		{"a variable in a list many times", `query ($v: String) { echo(json: [` + strings.Repeat("$v,", 1000) + `]) }`, `{"v":"` + word + `"}`, 1000 * 1000},
		{"a variable in an object many times", `query ($v: String) { echo(json: {` + fields(1000, "$v") + `}) }`, `{"v":"` + word + `"}`, 1000 * 1000},
		{"nested lists of a variable", `query ($v: [Int]) { echo(list: [` + strings.Repeat("$v,", 1000) + `]) }`, `{"v":[` + strings.Repeat("7,", 499) + `7]}`, 1000 * 1000},
		{"lists of lists of a variable", `query ($v: JSON) { echo(json: [` + strings.Repeat("[[$v,$v],[$v,$v]],", 250) + `]) }`, `{"v":"` + word + `"}`, 1000 * 1000},
		{"two variables of a thousand uses together", `query ($v: String, $w: String) { echo(json: [` + strings.Repeat("$v,", 500) + `]) a: echo(json: [` + strings.Repeat("$w,", 500) + `]) }`, `{"v":"` + word + `","w":"` + word + `"}`, 1000 * 1000},
		{"a type of many lists around each value", `query ($v: [[` + strings.Repeat("[", 100) + `Int` + strings.Repeat("]", 100) + `]]) { echo(json: [$v]) }`, `{"v":[` + strings.Repeat("1,", 4999) + `1]}`, 5000 * 200},
		{"a default value many times", `query ($v: String = "` + word + `") { echo(json: [` + strings.Repeat("$v,", 1000) + `]) }`, ``, 1000 * 1000},
		{"fragments that double ten times", doubling(`{ products { ...F0 } }`, "Product", 10, "id"), ``, selectionBytes * 2047},
		{"a fragment of fragments in many places", `{ ` + aliases(250, "node(id: 1) { ...F }") + ` } fragment F on Node { ` + strings.Repeat("... on Node { ", 100) + `id` + strings.Repeat(" }", 100) + ` }`, ``, selectionBytes * 250 * 102},
		{"the longest name in many places", `{ ` + aliases(500, "product(id: 1) { ...F }") + ` } fragment F on Product { ` + word[:longName] + `: title }`, ``, 500 * longName},
		{"the schema many times", `{ ` + aliases(200, "__schema { ...F }") + ` } fragment F on __Schema { types { name fields { name args { name } } } }`, ``, 200 * 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := mustOperation(t, tc.document)
			needs, _, err := taken(s, o, tc.variables, 1<<30)
			if err != nil {
				t.Fatalf("Prepare = %v, want none", err)
			}
			if needs < tc.least {
				t.Errorf("Prepare took %d bytes, want at least %d", needs, tc.least)
			}
			if _, _, err := taken(s, o, tc.variables, needs); err != nil {
				t.Errorf("Prepare with the %d bytes it needs = %v, want none", needs, err)
			}
			used, _, err := taken(s, o, tc.variables, needs-1)
			tooLarge(t, err)
			if used >= needs {
				t.Errorf("Prepare took %d of %d bytes", used, needs-1)
			}
		})
	}
}

// fields returns n fields of an input object with the value v.
func fields(n int, v string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "f%d: %s ", i, v)
	}
	return b.String()
}

// aliases returns the selection s under n names.
func aliases(n int, s string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "a%d: %s ", i, s)
	}
	return b.String()
}

// TestBudgetStopsAtOnce prepares requests that would become gigabytes. Each
// is refused before it takes a memory out of proportion to its budget.
func TestBudgetStopsAtOnce(t *testing.T) {
	const most = 2 << 20
	s := rules(t)
	long := `{"v":"` + strings.Repeat("x", 1<<20) + `"}`
	round := mustRead(t, compose("", "type Query @join__type(graph: A) { a: Query b: Query c: Query d: Query e: Query f: Query g: Query h: Query i: Query j: Query }", "a"))
	for _, tc := range []struct {
		name, document, variables string
		s                         *Supergraph
	}{
		{"7 GiB by a variable of 1 MiB", `query ($v: String) { echo(json: [` + strings.Repeat("$v,", 7000) + `]) }`, long, s},
		{"7 GiB by lists of it", `query ($v: String) { echo(json: [` + strings.Repeat("[$v],", 3500) + `]) }`, long, s},
		{"a list type around each of many numbers", `query ($v: ` + strings.Repeat("[", 150) + "Int" + strings.Repeat("]", 150) + `) { echo(json: [$v]) }`, `{"v":[` + strings.Repeat("1,", 200_000) + `1]}`, s},
		{"2^30 fields", doubling(`{ products { ...F0 } }`, "Product", 30, "id"), ``, s},
		{"2^30 skipped fields", doubling(`{ products { ...F0 } }`, "Product", 30, "id @skip(if: true)"), ``, s},
		{"2^30 fields one below the other", doubled(30), ``, s},
		{"2^30 fields of the schema", doubling(`{ __schema { ...F0 } }`, "__Schema", 30, "description"), ``, s},
		{"a schema whose types hold each other", `{ __type(name: "Query") { ` + aliases(300, "fields { type { ...F } }") + ` } } fragment F on __Type { ` + aliases(300, "fields { name }") + ` }`, ``, round},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := mustOperation(t, tc.document)
			_, allocated, err := taken(tc.s, o, tc.variables, most)
			tooLarge(t, err)
			// A buffer that grows leaves its smaller self behind, and what
			// is read of the request itself is as large as that.
			if bound := int64(8*most + 4*(len(tc.document)+len(tc.variables))); allocated > bound {
				t.Errorf("Prepare allocated %d bytes on a budget of %d, want at most %d", allocated, most, bound)
			}
		})
	}
}

// TestBudgetOfLongNames prepares an operation that has a name of a client's in
// many places, which is no longer there than longName allows.
func TestBudgetOfLongNames(t *testing.T) {
	s := rules(t)
	document := func(name string) string {
		return `{ ` + aliases(500, "product(id: 1) { ...F }") + ` } fragment F on Product { ` + name + `: title }`
	}
	short, _, err := taken(s, mustOperation(t, document(strings.Repeat("x", longName))), "", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	long, _, err := taken(s, mustOperation(t, document(strings.Repeat("x", 50_000))), "", 1<<30)
	if err != nil || long > short {
		t.Errorf("Prepare with a name of 50,000 bytes took %d bytes, %v, want at most the %d of one of %d", long, err, short, longName)
	}
}

// doubled returns a document that selects two objects in each of two objects,
// levels deep, by one fragment per level.
func doubled(levels int) string {
	var b strings.Builder
	b.WriteString("{ products { ...F0 } }")
	for i := range levels {
		fmt.Fprintf(&b, " fragment F%d on Product { a: related { ...F%d } b: related { ...F%d } }", i, i+1, i+1)
	}
	fmt.Fprintf(&b, " fragment F%d on Product { id }", levels)
	return b.String()
}

// bank is the memory of a Node that has none at the call left, counted from 0.
type bank struct {
	left, asked int
}

var errNoMemory = errors.New("no memory")

func (m *bank) Reserve(int64) error {
	if m.asked++; m.asked > m.left {
		return errNoMemory
	}
	return nil
}

func (*bank) Release(int64) {}

// TestBudgetWithoutMemory checks that a Node without memory ends the work
// with its own error, wherever it is asked.
func TestBudgetWithoutMemory(t *testing.T) {
	s := rules(t)
	const document = `query ($v: String) { echo(json: [$v, $v]) __schema { types { name } } }`
	o := mustOperation(t, document)
	variables := []byte(`{"v":"` + strings.Repeat("x", 100<<10) + `"}`)
	all := &bank{left: 1 << 20}
	if _, err := s.Prepare(o, variables, limits(), graphql.NewBudget(1<<30, all)); err != nil {
		t.Fatal(err)
	}
	if all.asked < 3 {
		t.Fatalf("Prepare asked for memory %d times, want more", all.asked)
	}
	for left := range all.asked {
		b := graphql.NewBudget(1<<30, &bank{left: left})
		if _, err := s.Prepare(o, variables, limits(), b); !errors.Is(err, errNoMemory) {
			t.Errorf("Prepare without memory at the %d. time = %v, want the Node's error", left+1, err)
		}
	}
}

// TestBudgetOfPrepareAny checks that a document of a Bundle has the budget of
// a request as well.
func TestBudgetOfPrepareAny(t *testing.T) {
	s := rules(t)
	o := mustOperation(t, doubling(`{ products { ...F0 } }`, "Product", 10, "id"))
	b := budget()
	if _, err := s.PrepareAny(o, limits(), b); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareAny(o, limits(), graphql.NewBudget(b.Used(), nil)); err != nil {
		t.Errorf("PrepareAny with the %d bytes it needs = %v, want none", b.Used(), err)
	}
	_, err := s.PrepareAny(o, limits(), graphql.NewBudget(b.Used()-1, nil))
	tooLarge(t, err)
}

// TestBudgetAfterLimits checks that an operation past a limit is refused by
// the limit, whose message says what to change, and not for its memory.
func TestBudgetAfterLimits(t *testing.T) {
	s := rules(t)
	o := mustOperation(t, doubling(`{ products { ...F0 } }`, "Product", 30, "id"))
	for name, prepare := range map[string]func(*graphql.Budget) error{
		"Prepare":    func(b *graphql.Budget) error { _, err := s.Prepare(o, nil, graphql.DefaultLimits(), b); return err },
		"PrepareAny": func(b *graphql.Budget) error { _, err := s.PrepareAny(o, graphql.DefaultLimits(), b); return err },
	} {
		b := graphql.NewBudget(0, nil)
		var e *graphql.Error
		if err := prepare(b); !errors.As(err, &e) || e.Code != graphql.CodeRefused || !strings.Contains(e.Message, "points") {
			t.Errorf("%s = %v, want the limit of the points", name, err)
		}
	}
}
