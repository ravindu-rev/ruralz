// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// TestRefusals gives what the checks before the plan refuse as it is, and why
// there is no plan with the place of the operation.
func TestRefusals(t *testing.T) {
	s := mustRead(t, fixture(t, "v2-two"))
	p := mustPlanner(t, s, nil, nil)
	low := wide()
	low.MaxComplexity = 3
	many := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, " a%d: addReview(upc: \"1\", body: \"b\") { body }", i)
		}
		return "\nmutation {" + b.String() + " }"
	}
	changes := mustPlanner(t, mustRead(t, compose(`
type Query @join__type(graph: A) { x: Int }
type Mutation @join__type(graph: A) { addReview(upc: ID!, body: String!): Review }
type Review @join__type(graph: A) { body: String }`, "a")), nil, nil)
	for _, tc := range []struct {
		name      string
		p         *Planner
		document  string
		variables []byte
		limits    graphql.Limits
		most      int64
		code      string
		message   string
		cause     string
		at        syntax.Position
	}{
		{name: "a field that is not there", document: `{ nothing }`, code: graphql.CodeRefused, message: "the operation selects a field that its type does not have", at: syntax.Position{Line: 1, Column: 3}},
		{name: "a variable without a value", document: `query ($u: String!) { product(upc: $u) { name } }`, code: graphql.CodeRefused, message: "a variable that the operation requires has no value", at: syntax.Position{Line: 1, Column: 8}},
		{name: "variables that are none", document: `{ topProducts { name } }`, variables: []byte("[]"), code: graphql.CodeRefused, message: "the variables are no JSON object", at: syntax.Position{Line: 1, Column: 1}},
		{name: "a limit", document: `{ topProducts { name } }`, limits: low, code: graphql.CodeRefused, message: "the operation costs 6 points, over the limit of 3", at: syntax.Position{Line: 1, Column: 1}},
		{name: "memory", document: `{ topProducts { name } }`, most: 100, code: graphql.CodeTooLarge, message: "the request takes more memory than one may once each fragment and variable stands wherever it is named"},
		{name: "requests", p: changes, document: many(MaxRequests + 1), code: graphql.CodeRefused, message: messageRequests, cause: "it takes 101 requests, and 100 are allowed", at: syntax.Position{Line: 2, Column: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := p
			if tc.p != nil {
				p = tc.p
			}
			if tc.limits == (graphql.Limits{}) {
				tc.limits = wide()
			}
			if tc.most == 0 {
				tc.most = 1 << 30
			}
			c, err := p.Plan(t.Context(), mustOperation(t, tc.document), tc.variables, tc.limits, graphql.NewBudget(tc.most, nil))
			var e *graphql.Error
			if !errors.As(err, &e) || c != nil {
				t.Fatalf("Plan(%s) = %v, %v, want an error", tc.document, c, err)
			}
			if e.Code != tc.code || e.Message != tc.message || e.Position != tc.at || (e.Cause == nil) != (tc.cause == "") || e.Cause != nil && e.Cause.Error() != tc.cause {
				t.Errorf("Plan(%s) = %s %q at %v, for %v, want %s %q at %v, for %s", tc.document, e.Code, e.Message, e.Position, e.Cause, tc.code, tc.message, tc.at, tc.cause)
			}
		})
	}
	if c, err := changes.Plan(t.Context(), mustOperation(t, many(MaxRequests)), nil, wide(), memory()); err != nil || c.Requests != MaxRequests {
		t.Errorf("Plan with as many requests as there can be = %v", explained(err))
	}
}

// TestOperation takes the steps of Plan one by one, as a Route with several Policies
// does: the plan is that of Plan and in its Cache, and the values are those of the
// request although its bytes are gone.
func TestOperation(t *testing.T) {
	s := mustRead(t, fixture(t, "v2-two"))
	w := newWorld(t, s)
	p := mustPlanner(t, s, w, NewCache(CacheBytes, 1, nil))
	const document, values = `query ($u: String!) { product(upc: $u) { name reviews { body } } topProducts { name } }`, `{"u":"1"}`
	want := mustCall(t, p, document, values)
	variables, b := []byte(values), memory()
	o, err := p.Validate(mustOperation(t, document), variables, b)
	if err != nil {
		t.Fatal(err)
	}
	clear(variables)
	for _, size := range []int{10, 3} {
		l := wide()
		l.DefaultListSize, l.MaxComplexity = size, 0
		var e *graphql.Error
		if err := o.Check(l); !errors.As(err, &e) || e.Limit != "maxComplexity" {
			t.Errorf("Check without a point = %v, want a refusal", err)
		}
		l.MaxComplexity = graphql.MaxCount
		if err := o.Check(l); err != nil {
			t.Errorf("Check = %v", err)
		}
	}
	c, err := o.Plan(t.Context())
	if err != nil {
		t.Fatal(explained(err))
	}
	if c.Plan != want.Plan || c.Bytes != want.Bytes || c.Points >= want.Points || c.Points == 0 {
		t.Errorf("the steps give the plan %p for %d points, want %p, and fewer than %d points", c.Plan, c.Points, want.Plan, want.Points)
	}
	mustAnswer(t, newResolver(t), w, c, document, values)
	if _, err := p.Validate(mustOperation(t, `{ nothing }`), nil, memory()); err == nil {
		t.Error("Validate of a field that is not there = nil, want an error")
	}
	if o, err = p.Validate(mustOperation(t, `{ topProducts { name: upc name } }`), nil, memory()); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Plan(t.Context()); err == nil {
		t.Error("Plan of two fields of one name = nil, want an error")
	}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	// A place to plan in is free each time.
	for range 20 {
		if o, err = p.Validate(mustOperation(t, `{ topProducts { upc } }`), nil, memory()); err != nil {
			t.Fatal(err)
		}
		if _, err := o.Plan(gone); !errors.Is(err, context.Canceled) {
			t.Fatalf("Plan for a client that is gone = %v, want %v", err, context.Canceled)
		}
	}
}

// TestPlannedGoes checks that nothing of what was read is there once an operation has
// its plan, or has got none, while its caller and the Call go on: the memory of it has
// gone back.
func TestPlannedGoes(t *testing.T) {
	p := mustPlanner(t, mustRead(t, fixture(t, "v2-two")), nil, NewCache(CacheBytes, 1, nil))
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name, document string
		ctx            context.Context
		err            error
	}{
		{"with a plan", `query ($u: String!) { a: product(upc: $u) { name reviews { body } } }`, t.Context(), nil},
		{"without one", `query ($u: String!) { a: product(upc: $u) { name } }`, gone, context.Canceled},
	} {
		of, b := mustOperation(t, tc.document), memory()
		o, err := p.Validate(of, []byte(`{"u":"1"}`), b)
		if err != nil {
			t.Fatal(err)
		}
		read, valid := weak.Make(of), weak.Make(o.valid)
		c, err := o.Plan(tc.ctx)
		if !errors.Is(err, tc.err) || (c == nil) != (err != nil) {
			t.Fatalf("%s: Plan = %v, %v", tc.name, c, explained(err))
		}
		runtime.GC()
		if read.Value() != nil || valid.Value() != nil {
			t.Errorf("%s: the document is there: %t, and what was found out about it: %t", tc.name, read.Value() != nil, valid.Value() != nil)
		}
		runtime.KeepAlive(o)
		runtime.KeepAlive(c)
		runtime.KeepAlive(b)
	}
}

// TestPlanTakesMemory takes what the requests to the subgraphs have from the
// budget of the request, whether its plan was there or not.
func TestPlanTakesMemory(t *testing.T) {
	s := mustRead(t, fixture(t, "v2-two"))
	p := mustPlanner(t, s, nil, NewCache(CacheBytes, 1, nil))
	const document = `query ($u: String!) { a: product(upc: $u) { name reviews { body } } b: product(upc: $u) { price } }`
	variables := []byte(`{"u":"` + strings.Repeat("u", 10_000) + `"}`)
	prepared := memory()
	if _, err := s.Prepare(mustOperation(t, document), variables, wide(), prepared); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a new plan", "one that was there"} {
		all := memory()
		c, err := p.Plan(t.Context(), mustOperation(t, document), variables, wide(), all)
		if err != nil {
			t.Fatal(explained(err))
		}
		if all.Used() != prepared.Used()+c.Bytes || c.Bytes < 10_000 || c.Bytes > 30_000 {
			t.Errorf("%s takes %d bytes, %d of them for requests, and what comes before %d", name, all.Used(), c.Bytes, prepared.Used())
		}
		if _, err := p.Plan(t.Context(), mustOperation(t, document), variables, wide(), graphql.NewBudget(all.Used(), nil)); err != nil {
			t.Errorf("%s with as much as it takes: %v", name, explained(err))
		}
		var e *graphql.Error
		if c, err := p.Plan(t.Context(), mustOperation(t, document), variables, wide(), graphql.NewBudget(all.Used()-1, nil)); !errors.As(err, &e) || e.Code != graphql.CodeTooLarge || c != nil {
			t.Errorf("%s with less than it takes: %v", name, explained(err))
		}
	}
	none := &bank{}
	if _, err := p.Plan(t.Context(), mustOperation(t, document), variables, wide(), graphql.NewBudget(1<<30, none)); !errors.Is(err, errNoMemory) {
		t.Errorf("Plan = %v, want the error of the memory", err)
	}
}

// TestBytes holds that the requests of a result have no more bytes than Bytes
// says, without what they take from the answers of others.
func TestBytes(t *testing.T) {
	s := mustRead(t, fixture(t, "v2-three"))
	w := newWorld(t, s)
	var mu sync.Mutex
	var requests, sent, entities int
	p := mustPlanner(t, s, answers(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var parts struct {
			Variables struct{ Representations json.RawMessage }
		}
		if err := json.Unmarshal(body, &parts); err != nil {
			return nil, err
		}
		mu.Lock()
		requests, sent, entities = requests+1, sent+len(body), entities+len(parts.Variables.Representations)
		mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		return w.RoundTrip(r)
	}), nil)
	long := strings.Repeat("9", 1000)
	for _, tc := range [][2]string{
		{`{ version }`, `{}`},
		{`query ($i: ID!) { book(isbn: $i) { title loans(open: true) { borrower { name } } } }`, `{"i":"` + long + `"}`},
		{`query ($i: ID!) { a: book(isbn: $i) { title } b: book(isbn: $i) { title } c: book(isbn: $i) { title } }`, `{"i":"` + long + `"}`},
		{`mutation ($i: ID!) { a1: addBook(book: {isbn: $i, title: "A"}) { title } l: lend(isbn: $i, to: "2") { id borrower { name } } }`, `{"i":"` + long + `"}`},
	} {
		c, err := p.Plan(t.Context(), mustOperation(t, tc[0]), []byte(tc[1]), wide(), memory())
		if err != nil {
			t.Fatal(explained(err))
		}
		requests, sent, entities = 0, 0, 0
		if _, err := resolved(t, newResolver(t), c); err != nil {
			t.Fatal(err)
		}
		if own := int64(sent - entities); requests != c.Requests || c.Bytes < own || c.Bytes > own+100*int64(requests) {
			t.Errorf("Plan(%s).Bytes = %d for %d requests, and %d have %d bytes", tc[0], c.Bytes, c.Requests, requests, own)
		}
	}
}

// TestEngineStops refuses an operation that the engine stumbles over, and goes
// on with the others. The cause has the type of the panic and what the Go runtime
// says about it, and never another value, which may hold a part of the operation.
func TestEngineStops(t *testing.T) {
	s := mustRead(t, fixture(t, "v2-two"))
	p := mustPlanner(t, s, nil, nil)
	sources := p.engine.sources
	p.engine.sources = nil
	_, err := p.Plan(t.Context(), mustOperation(t, `{ topProducts { name } }`), nil, wide(), memory())
	var e *graphql.Error
	if !errors.As(err, &e) || e.Message != messageNoPlan || !strings.HasPrefix(e.Cause.Error(), "the engine stopped: it panicked with a value of type runtime.boundsError: runtime error: index out of range [") {
		t.Errorf("Plan = %v", explained(err))
	}
	p.engine.sources = sources
	if _, err := p.Plan(t.Context(), mustOperation(t, `{ topProducts { name } }`), nil, wide(), memory()); err != nil {
		t.Errorf("Plan after that = %v", explained(err))
	}
}

// TestSharedTypes has the object types of an interface once for all plans.
func TestSharedTypes(t *testing.T) {
	s := mustRead(t, compose(media, "a", "b"))
	p := mustPlanner(t, s, nil, nil)
	of := func(document, field string) map[string]struct{} {
		t.Helper()
		c, err := p.Plan(t.Context(), mustOperation(t, document), nil, wide(), memory())
		if err != nil {
			t.Fatal(explained(err))
		}
		for _, f := range c.response.Data.Fields {
			if string(f.Name) == field {
				return objectOf(f.Value).PossibleTypes
			}
		}
		t.Fatalf("the result of %s has no %s", document, field)
		return nil
	}
	for name, documents := range map[string][2]string{
		"an interface":                  {`{ new { id } }`, `{ x: best { id } new { title } }`},
		"one that an object stands for": {`{ best { id } }`, `{ best { stars } }`},
	} {
		field := strings.Fields(documents[0])[1]
		a, b := of(documents[0], field), of(documents[1], field)
		if len(a) < 2 || reflect.ValueOf(a).Pointer() != reflect.ValueOf(b).Pointer() {
			t.Errorf("%s: two plans have the object types %v and %v", name, a, b)
		}
	}
}

// TestLargestOperation plans the most that is planned: an operation of 10,000
// fields once those of an interface are there for each object type.
func TestLargestOperation(t *testing.T) {
	const types = 10
	var sdl strings.Builder
	sdl.WriteString(`
type Query @join__type(graph: A) @join__type(graph: B) { node: N @join__field(graph: A) }
interface N @join__type(graph: A) @join__type(graph: B) { id: ID! name: String @join__field(graph: B) title: String @join__field(graph: A) next: N @join__field(graph: A) }`)
	for i := range types {
		fmt.Fprintf(&sdl, `
type X%d implements N @join__implements(graph: A, interface: "N") @join__implements(graph: B, interface: "N") @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") { id: ID! name: String @join__field(graph: B) title: String @join__field(graph: A) next: N @join__field(graph: A) }`, i)
	}
	s := mustRead(t, compose(sdl.String(), "a", "b"))
	w := newWorld(t, s)
	p := mustPlanner(t, s, w, nil)
	names := func(field string, n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "a%d: %s ", i, field)
		}
		return b.String()
	}
	// There are 1 + 10 * 9 + 100 * 9 + 1000 * 9 fields, and 9 more.
	document := "{ node { name " + names("title", 7) + "next { name " + names("title", 7) + "next { " + names("name", 9) + "} } } " + names("__typename", 9) + "}"
	_, with := mustMeasure(t, p, document, "")
	if with.Fields != supergraph.MaxFields {
		t.Fatalf("the operation has %d fields, want %d", with.Fields, supergraph.MaxFields)
	}
	c, err := p.Plan(t.Context(), mustOperation(t, document), nil, wide(), memory())
	if err != nil {
		t.Fatal(explained(err))
	}
	if c.Requests != 4 {
		t.Errorf("Plan takes %d requests, want 4", c.Requests)
	}
	mustAnswer(t, newResolver(t), w, c, document, "")
}

// TestHidden has subgraphs return what clients do not see: an object of a type
// and a value of an enum that are inaccessible. The client gets neither, nor
// their names.
func TestHidden(t *testing.T) {
	s := mustRead(t, compose(`
type Query @join__type(graph: A) @join__type(graph: B) { node: Node @join__field(graph: A) nodes: [Node!] @join__field(graph: A) kind: Kind @join__field(graph: A) hit: Hit @join__field(graph: A) }
interface Node @join__type(graph: A) @join__type(graph: B) { id: ID! name: String @join__field(graph: B) }
union Hit @join__type(graph: A) @join__unionMember(graph: A, member: "Open") @join__unionMember(graph: A, member: "Secret") = Open | Secret
enum Kind @join__type(graph: A) { PLAIN @join__enumValue(graph: A) CLASSIFIED @join__enumValue(graph: A) @inaccessible }
type Open implements Node @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__implements(graph: A, interface: "Node") @join__implements(graph: B, interface: "Node") { id: ID! name: String @join__field(graph: B) }
type Secret implements Node @join__type(graph: A, key: "id") @join__type(graph: B, key: "id") @join__implements(graph: A, interface: "Node") @join__implements(graph: B, interface: "Node") @inaccessible { id: ID! name: String @join__field(graph: B) }`, "a", "b"))
	for _, tc := range []struct{ name, document, answer, want string }{
		{"an object of an interface", `{ node { id } }`, `{"node":{"__typename":"Secret","id":"1"}}`, `{"node":null}`},
		{"one with a field of another subgraph", `{ node { name } }`, `{"node":{"__typename":"Secret","id":"1"}}`, `{"node":null}`},
		{"an object of a union", `{ hit { __typename } }`, `{"hit":{"__typename":"Secret"}}`, `{"hit":null}`},
		{"an object in a list", `{ nodes { id } }`, `{"nodes":[{"__typename":"Open","id":"1"},{"__typename":"Secret","id":"2"}]}`, `{"nodes":null}`},
		{"a value of an enum", `{ kind }`, `{"kind":"CLASSIFIED"}`, `{"kind":null}`},
		{"what clients see", `{ node { id } kind }`, `{"node":{"__typename":"Open","id":"1"},"kind":"PLAIN"}`, `{"node":{"id":"1"},"kind":"PLAIN"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mustPlanner(t, s, answers(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "0"+hostEnd {
					return respond(r, []byte(`{"data":{"_entities":[{"__typename":"Secret","name":"n"}]}}`)), nil
				}
				return respond(r, []byte(`{"data":`+tc.answer+`}`)), nil
			}), nil)
			c, err := p.Plan(t.Context(), mustOperation(t, tc.document), nil, wide(), memory())
			if err != nil {
				t.Fatal(explained(err))
			}
			got, err := resolved(t, newResolver(t), c)
			if err != nil {
				t.Fatal(err)
			}
			var response struct{ Data json.RawMessage }
			if err := json.Unmarshal(got, &response); err != nil {
				t.Fatal(err)
			}
			if string(response.Data) != tc.want || strings.Contains(string(got), "Secret") || strings.Contains(string(got), "CLASSIFIED") {
				t.Errorf("the response is %s, want the data %s and no name of what is hidden", got, tc.want)
			}
		})
	}
}
