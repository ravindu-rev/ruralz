// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// answered is what one caller of Cache.get has.
type answered struct {
	out *outcome
	err error
}

// ask calls get for k in a goroutine of its own.
func ask(ctx context.Context, c *Cache, k key, plan func() (*outcome, error)) <-chan answered {
	to := make(chan answered, 1)
	go func() {
		out, err := c.get(ctx, k, plan)
		to <- answered{out, err}
	}()
	return to
}

// TestCacheMakesOnce makes an outcome once for all that ask for it at a time,
// and for those that ask later.
func TestCacheMakesOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewCache(1<<20, 4, nil)
		k := key{graph: &engine{}, operation: [32]byte{1}}
		c.open(k.graph)
		var made atomic.Int32
		on := make(chan struct{})
		want := &outcome{plan: &Plan{size: 5}}
		plan := func() (*outcome, error) {
			made.Add(1)
			<-on
			return want, nil
		}
		var all []<-chan answered
		for range 10 {
			all = append(all, ask(t.Context(), c, k, plan))
		}
		synctest.Wait()
		if n := made.Load(); n != 1 {
			t.Errorf("%d of 10 requests plan the operation", n)
		}
		close(on)
		for i, got := range all {
			if a := <-got; a.out != want || a.err != nil {
				t.Errorf("request %d has %v, %v", i, a.out, a.err)
			}
		}
		if out, err := c.get(t.Context(), k, nil); out != want || err != nil {
			t.Errorf("a request after them has %v, %v", out, err)
		}
		if n, bytes := c.Len(), c.Bytes(); n != 1 || bytes < planBytes+5 || bytes > planBytes+5+500 {
			t.Errorf("the cache has %d plans of %d bytes", n, bytes)
		}
	})
}

// TestCacheAfterTheFirst has requests that wait for one whose client leaves
// before the plan is there. One of them plans the operation then.
func TestCacheAfterTheFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewCache(1<<20, 1, nil)
		k := key{graph: &engine{}, operation: [32]byte{1}}
		c.open(k.graph)
		first, end := context.WithCancel(t.Context())
		one := ask(first, c, k, func() (*outcome, error) {
			<-first.Done()
			return nil, first.Err()
		})
		synctest.Wait()
		var made atomic.Int32
		want := &outcome{refused: &refused{message: messageNoPlan}}
		plan := func() (*outcome, error) {
			made.Add(1)
			return want, nil
		}
		waiting, leave := context.WithCancel(t.Context())
		gone := ask(waiting, c, k, plan)
		others := []<-chan answered{ask(t.Context(), c, k, plan), ask(t.Context(), c, k, plan)}
		synctest.Wait()
		leave()
		if a := <-gone; a.out != nil || !errors.Is(a.err, context.Canceled) {
			t.Errorf("a request that ends while it waits has %v, %v", a.out, a.err)
		}
		if n := made.Load(); n != 0 {
			t.Errorf("%d requests plan the operation beside the first", n)
		}
		end()
		if a := <-one; a.out != nil || !errors.Is(a.err, context.Canceled) {
			t.Errorf("the first request has %v, %v", a.out, a.err)
		}
		for i, got := range others {
			if a := <-got; a.out != want || a.err != nil {
				t.Errorf("request %d has %v, %v", i, a.out, a.err)
			}
		}
		if n := made.Load(); n != 1 {
			t.Errorf("%d requests plan the operation after the first", n)
		}
	})
}

// TestCacheAfterAPanic lets others plan an operation whose first request ended
// with a panic, and gives its slot back.
func TestCacheAfterAPanic(t *testing.T) {
	c := NewCache(1<<20, 1, nil)
	k := key{graph: &engine{}}
	c.open(k.graph)
	func() {
		defer func() {
			if r := recover(); r != "gone" {
				t.Errorf("the panic is %v", r)
			}
		}()
		_, _ = c.get(t.Context(), k, func() (*outcome, error) { panic("gone") })
	}()
	want := &outcome{plan: &Plan{}}
	if out, err := c.get(t.Context(), k, func() (*outcome, error) { return want, nil }); out != want || err != nil {
		t.Errorf("the request after it has %v, %v", out, err)
	}
}

// raise sets most to n where that is higher. Others may do so at the same time.
func raise(most *atomic.Int32, n int32) {
	for {
		if m := most.Load(); n <= m || most.CompareAndSwap(m, n) {
			return
		}
	}
}

// TestCacheSlots plans no more operations at a time than there are workers,
// however many wait.
func TestCacheSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewCache(1<<20, 2, nil)
		of := &engine{}
		c.open(of)
		var now, most atomic.Int32
		on := make(chan struct{})
		plan := func() (*outcome, error) {
			raise(&most, now.Add(1))
			defer now.Add(-1)
			<-on
			return &outcome{}, nil
		}
		var all []<-chan answered
		for i := range byte(5) {
			all = append(all, ask(t.Context(), c, key{of, [32]byte{i}}, plan))
		}
		synctest.Wait()
		waiting, leave := context.WithCancel(t.Context())
		gone := ask(waiting, c, key{of, [32]byte{9}}, plan)
		synctest.Wait()
		if n := now.Load(); n != 2 {
			t.Errorf("%d operations are planned at a time, want 2", n)
		}
		leave()
		if a := <-gone; a.out != nil || !errors.Is(a.err, context.Canceled) {
			t.Errorf("a request that ends while it waits for a slot has %v, %v", a.out, a.err)
		}
		close(on)
		for i, got := range all {
			if a := <-got; a.out == nil || a.err != nil {
				t.Errorf("request %d has %v, %v", i, a.out, a.err)
			}
		}
		if n := most.Load(); n != 2 || c.Len() != 5 {
			t.Errorf("%d operations were planned at a time, and %d are kept, want 2 and 5", n, c.Len())
		}
	})
}

// TestWorkers leaves CPUs to the requests whose plans are there.
func TestWorkers(t *testing.T) {
	for cpus, want := range map[int]int{1: 1, 2: 1, 3: 1, 4: 2, 9: 4} {
		was := runtime.GOMAXPROCS(cpus)
		got := Workers()
		runtime.GOMAXPROCS(was)
		if got != want {
			t.Errorf("Workers() = %d with %d CPUs, want %d", got, cpus, want)
		}
	}
	if n := cap(NewCache(0, 0, nil).slots); n != 1 {
		t.Errorf("a cache without workers has %d slots, want one", n)
	}
}

// TestCacheOfPlanners keeps the plans of a supergraph for all Routes on it, and
// forgets them once the last of their Planners is closed, with those that a
// request makes after that. A supergraph with the same text that was opened
// anew has plans of its own.
func TestCacheOfPlanners(t *testing.T) {
	c := NewCache(1<<20, 1, nil)
	g, other := mustGraph(t, mustRead(t, fixture(t, "v2-two"))), mustGraph(t, mustRead(t, fixture(t, "v2-two")))
	nobody := func(*supergraph.Subgraph) Leg { return Leg{} }
	first, second, third := New(g, nobody, c), New(g, nobody, c), New(other, nobody, c)
	plan := func(p *Planner, document string) *Plan {
		t.Helper()
		call, err := p.Plan(t.Context(), mustOperation(t, document), nil, wide(), memory())
		if err != nil {
			t.Fatal(explained(err))
		}
		return call.Plan
	}
	const one, two = `{ topProducts { name } }`, `{ topProducts { price } }`
	a, b := plan(first, one), plan(third, one)
	if a == b || plan(second, one) != a || plan(third, one) != b || c.Len() != 2 {
		t.Fatalf("the cache has %d plans, want one of each supergraph", c.Len())
	}
	for range 2 {
		// One that is closed twice counts once.
		first.Close()
	}
	if plan(second, one) != a || c.Len() != 2 {
		t.Errorf("the cache has %d plans after the first Planner is closed, want those of the others", c.Len())
	}
	second.Close()
	if n := c.Len(); n != 1 || plan(third, one) != b {
		t.Errorf("the cache has %d plans after both are closed, want that of the other supergraph", n)
	}
	if x, y := plan(second, two), plan(second, two); x == y || c.Len() != 1 {
		t.Errorf("the cache keeps the plans of a supergraph whose Planners are closed: %d", c.Len())
	}
	again := New(g, nobody, c)
	if first := plan(again, one); plan(again, one) != first || c.Len() != 2 {
		t.Errorf("the cache has %d plans once there is a Planner again, want 2", c.Len())
	}
	mustPlanner(t, mustRead(t, fixture(t, "v2-two")), nil, nil).Close()
}

// TestCachedRefusal keeps a refusal as it does a plan. Each document has the
// place of its own operation in the error.
func TestCachedRefusal(t *testing.T) {
	c := NewCache(1<<20, 1, nil)
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) { rows: [[T]] @join__field(graph: A) }
type T @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! b: String @join__field(graph: B) }`, "a", "b"))
	p := mustPlanner(t, s, nil, c)
	refuse := func(document string) *graphql.Error {
		t.Helper()
		_, err := p.Plan(t.Context(), mustOperation(t, document), nil, wide(), memory())
		var e *graphql.Error
		if !errors.As(err, &e) || e.Code != graphql.CodeRefused || e.Message != messageNoPlan || e.Cause == nil || !strings.Contains(e.Cause.Error(), "list of lists") {
			t.Fatalf("Plan(%s) = %v", document, explained(err))
		}
		return e
	}
	first, second := refuse("{ rows { b } }"), refuse("\n  query { rows { b } }")
	if first.Position != (syntax.Position{Line: 1, Column: 1}) || second.Position != (syntax.Position{Line: 2, Column: 3}) {
		t.Errorf("the operations are at %v and %v, want 1:1 and 2:3", first.Position, second.Position)
	}
	if !errors.Is(first.Cause, second.Cause) || c.Len() != 1 {
		t.Errorf("the second refusal is a new one, and %d are kept", c.Len())
	}
}

// TestCacheOfManyRequests plans operations of several requests at a time with
// one Planner, whose plans they share.
func TestCacheOfManyRequests(t *testing.T) {
	c := NewCache(CacheBytes, 4, nil)
	s := mustRead(t, fixture(t, "v2-three"))
	w := newWorld(t, s)
	p := mustPlanner(t, s, nil, c)
	documents := []string{
		`{ book(isbn: "1") { title postage loans { borrower { name email } } } }`,
		`{ overdue { book { title author { name } } borrower { email } } version }`,
		`{ search(text: "a") { __typename ... on Book { title loans { id } } ... on Person { name email loans { id } } } }`,
		`mutation { a1: addBook(book: {isbn: "1", title: "A"}) { title } l: lend(isbn: "1", to: "2") { id borrower { name } } }`,
	}
	plans := make([]map[*Plan]bool, len(documents))
	for i := range plans {
		plans[i] = map[*Plan]bool{}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			j := i % len(documents)
			call, err := p.Plan(t.Context(), mustOperation(t, documents[j]), nil, wide(), memory())
			if err != nil {
				t.Errorf("Plan(%s) = %v", documents[j], explained(err))
				return
			}
			mu.Lock()
			defer mu.Unlock()
			plans[j][call.Plan] = true
		})
	}
	wg.Wait()
	// The plans are right after all of them were made at a time.
	run := mustPlanner(t, s, w, nil)
	for i, document := range documents {
		call, err := run.Plan(t.Context(), mustOperation(t, document), nil, wide(), memory())
		if err != nil {
			t.Fatal(explained(err))
		}
		if len(plans[i]) != 1 {
			t.Errorf("%s has %d plans", document, len(plans[i]))
		}
		for made := range plans[i] {
			if a, b := draw(t, made, p.engine), draw(t, call.Plan, run.engine); a != b {
				t.Errorf("%s has the plan\n%swant\n%s", document, a, b)
			}
		}
	}
}

// begins has a request run the document by p, and returns its budget over a Memory of its
// own, with how many bytes the plan takes.
func begins(t *testing.T, p *Planner, document string) (b *graphql.Budget, plan int64) {
	t.Helper()
	own := &bank{most: 1 << 30}
	b = graphql.NewBudget(1<<30, own)
	call, err := p.Plan(t.Context(), mustOperation(t, document), nil, wide(), b)
	if err != nil {
		t.Fatal(explained(err))
	}
	plan = planBytes + call.size
	if own.held == 0 || own.held > plan/4 {
		t.Errorf("the request has %d bytes of its own, and its plan %d: want some, and not the plan", own.held, plan)
	}
	return b, plan
}

// largely returns a document whose result has the field so often that its plan takes far
// more than all else.
func largely(field string) string {
	return "{ topProducts { " + strings.ReplaceAll(listed(500, func(i int) string { return fmt.Sprintf("a%d: %s", i, field) }), ",", " ") + " } }"
}

// TestPlansAreHeldOnce runs plans in many requests at a time: the Memory of the Cache has
// each once, from the first of its requests until the last, and none that no request runs.
func TestPlansAreHeldOnce(t *testing.T) {
	m := &bank{most: 1 << 30}
	c := NewCache(CacheBytes, 1, m)
	p := mustPlanner(t, mustRead(t, fixture(t, "v2-two")), nil, c)
	holds := func(when string, want int64) {
		t.Helper()
		if m.held != want {
			t.Errorf("%d bytes are held %s, want %d", m.held, when, want)
		}
	}
	names, prices := largely("name"), largely("price")
	for range 2 {
		var running []*graphql.Budget
		var one int64
		for range 10 {
			var b *graphql.Budget
			b, one = begins(t, p, names)
			running = append(running, b)
			holds("while requests run the plan", one)
		}
		other, two := begins(t, p, prices)
		holds("for two plans", one+two)
		for _, b := range running[1:] {
			b.Free()
		}
		holds("for one request of each", one+two)
		running[0].Free()
		holds("after the last request of one", two)
		other.Free()
		holds("after all requests", 0)
	}
	if n := c.Len(); n != 2 {
		t.Errorf("the cache has %d plans, want 2", n)
	}
}

// TestForgottenPlansAreHeld has a Cache let go of plans that requests run: they stay held
// until the end of these, beside those that the next requests make.
func TestForgottenPlansAreHeld(t *testing.T) {
	for _, tc := range []struct {
		name string
		most int64
		// ends closes the Planner once the first request has its plan.
		ends bool
	}{
		{"as no Route has the supergraph any more", CacheBytes, true},
		{"for want of room", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &bank{most: 1 << 30}
			c := NewCache(tc.most, 1, m)
			p := mustPlanner(t, mustRead(t, fixture(t, "v2-two")), nil, c)
			first, plan := begins(t, p, largely("name"))
			if tc.ends {
				p.Close()
			}
			if c.Len() != 0 || m.held != plan {
				t.Errorf("the cache has %d plans, and %d bytes are held, want none and %d", c.Len(), m.held, plan)
			}
			second, _ := begins(t, p, largely("name"))
			if m.held != 2*plan {
				t.Errorf("%d bytes are held for two plans, want %d", m.held, 2*plan)
			}
			if first.Free(); m.held != plan {
				t.Errorf("%d bytes are held after the first request, want %d", m.held, plan)
			}
			if second.Free(); m.held != 0 {
				t.Errorf("%d bytes are held after both", m.held)
			}
		})
	}
}

// TestPlanWithoutRoom has room for one plan alone. A request that needs another one fails
// with the error of the Memory and holds nothing, and any number run the one that is held.
func TestPlanWithoutRoom(t *testing.T) {
	m := &bank{}
	c := NewCache(CacheBytes, 1, m)
	p := mustPlanner(t, mustRead(t, fixture(t, "v2-two")), nil, c)
	fails := func(document string, held int64) {
		t.Helper()
		own := &bank{most: 1 << 30}
		b := graphql.NewBudget(1<<30, own)
		if call, err := p.Plan(t.Context(), mustOperation(t, document), nil, wide(), b); !errors.Is(err, errNoMemory) || call != nil {
			t.Errorf("Plan without room = %v, %v, want %v", call, explained(err), errNoMemory)
		}
		if b.Free(); own.held != 0 || m.held != held {
			t.Errorf("%d bytes of the request and %d of plans are held after it, want none and %d", own.held, m.held, held)
		}
	}
	names := largely("name")
	fails(names, 0)
	if c.Len() != 1 {
		t.Errorf("the cache has %d plans, want the one that there was no room for", c.Len())
	}
	m.most = c.Bytes()
	first, plan := begins(t, p, names)
	fails(largely("price"), plan)
	second, _ := begins(t, p, names)
	first.Free()
	fails(largely("price"), plan)
	if second.Free(); m.held != 0 {
		t.Errorf("%d bytes are held after all requests", m.held)
	}
}

// TestPlansOfRequestsAtOnce has many requests begin and end at the same time, over a few
// plans: never more than these are held, and nothing in the end.
func TestPlansOfRequestsAtOnce(t *testing.T) {
	m := &highest{}
	p := mustPlanner(t, mustRead(t, fixture(t, "v2-two")), nil, NewCache(CacheBytes, 4, m))
	documents := []string{largely("name"), largely("price"), `{ topProducts { name } }`}
	var all int64
	for _, document := range documents {
		b := memory()
		call, err := p.Plan(t.Context(), mustOperation(t, document), nil, wide(), b)
		if err != nil {
			t.Fatal(explained(err))
		}
		all += planBytes + call.size
		b.Free()
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 30 {
				b := memory()
				if _, err := p.Plan(t.Context(), mustOperation(t, documents[(i+j)%len(documents)]), nil, wide(), b); err != nil {
					t.Errorf("Plan = %v", explained(err))
				}
				b.Free()
			}
		})
	}
	wg.Wait()
	if m.held != 0 || m.most > all {
		t.Errorf("%d bytes were held at most, and %d are after all requests, want no more than %d and none", m.most, m.held, all)
	}
}
