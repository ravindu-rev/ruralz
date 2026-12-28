// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for the memory of operations on a supergraph, from the request of the client to
// the result that it takes (docs/architecture/07-multi-protocol.md "What a request
// becomes" and "Results").

// ordered is an operation on the supergraph of a shop.
type ordered struct {
	name string
	r    func() *http.Request
	// written writes what a Policy makes of the normalized request b in onRequestBody, nil
	// for one that no Policy writes.
	written func(to *jsonval.Buffer, b []byte)
	// products and reviews are what the two subgraphs answer to each request, and head the
	// length of a header field beside it.
	products, reviews string
	head              int
	// code is that of a request that has no result.
	code string
}

// orders returns operations that take the most memory for what they are, each by one
// part of them.
func orders() []ordered {
	const (
		bytes = 300 << 10
		many  = 3000
	)
	long := strings.Repeat("x", bytes)
	document := `{ product(upc: "` + long + `") { name reviews { body } } }`
	of := func(document, more string) func() *http.Request {
		text := `{"query":` + quoted(document) + more + `}`
		return func() *http.Request { return post(text) }
	}
	common := of(shopDocument, "")
	target := get("query", document).URL.String()
	listed := func(n int, item func(i int) string) string {
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(item(i))
		}
		return b.String()
	}
	return []ordered{
		{name: "a common operation", r: common, products: productAnswer, reviews: reviewAnswer},
		{name: "a long document", r: of(document, ""), products: productAnswer, reviews: reviewAnswer},
		{name: "a long document in a query string", products: productAnswer, reviews: reviewAnswer, r: func() *http.Request {
			return arrival(http.MethodGet, target, "", nil)
		}},
		{name: "a long document that a Policy writes anew", r: of(document, ""), products: productAnswer, reviews: reviewAnswer, written: func(to *jsonval.Buffer, b []byte) {
			to.Grow(len(b) + 1)
			to.Append(b)
			to.AppendByte(' ')
		}},
		{
			name: "a long variable", products: productAnswer, reviews: reviewAnswer,
			r: of(`query ($u: String!) { product(upc: $u) { name reviews { body } } }`, `,"variables":{"u":"`+long+`"}`),
		},
		{name: "a field that nobody has", r: of(`{ product(upc: "`+long+`") { weight } }`, ""), code: gql.CodeRefused},
		{
			name: "many objects", r: of(`{ topProducts { name reviews { body } } }`, ""),
			products: `{"data":{"topProducts":[` + listed(many, func(i int) string { return `{"__typename":"Product","upc":"` + strconv.Itoa(i) + `","name":"n"}` }) + `]}}`,
			reviews:  `{"data":{"_entities":[` + listed(many, func(int) string { return `{"__typename":"Product","reviews":[{"body":"b"}]}` }) + `]}}`,
		},
		{name: "a long answer", r: common, products: `{"data":{"product":{"name":"` + long + `","__typename":"Product","upc":"1"}}}`, reviews: reviewAnswer},
		{
			name: "many errors", r: common, products: productAnswer,
			reviews: `{"errors":[` + listed(many, func(int) string { return `{"message":"m","path":["_entities",0,"reviews"]}` }) + `],"data":null}`,
		},
		{name: "an answer that is no result", r: common, products: productAnswer, reviews: "<html>" + long},
		{
			// Each product needs a request of its own.
			name: "many answers with long header sections", head: 64 << 10, reviews: reviewAnswer,
			r:        of(`{ `+listed(50, func(i int) string { return "a" + strconv.Itoa(i) + `: product(upc: "1") { name reviews { body } }` })+` }`, ""),
			products: `{"data":{` + listed(50, func(i int) string { return `"a` + strconv.Itoa(i) + `":{"name":"n","__typename":"Product","upc":"1"}` }) + `}}`,
		},
		{name: "many types", r: of(`{ `+listed(500, func(i int) string {
			return "a" + strconv.Itoa(i) + `: __type(name: "Product") { name fields { name } }`
		})+` }`, "")},
	}
}

// wide are the rules of the Policy of the Route.
func wide() gql.Rules {
	return gql.Rules{Limits: gql.Limits{MaxDepth: 100, MaxAliases: 1000, MaxComplexity: 1_000_000, Introspection: true}}
}

// ready is the composition.Leg to a subgraph that has its answer, and keeps nothing.
type ready struct {
	answer string
	head   int
	// look is called for each request.
	look func()
	// turn is what one of the requests to all subgraphs has at a time, until its answer
	// is closed.
	turn chan struct{}
}

// Leg implements composition.Leg.
func (w *ready) Leg(ctx context.Context, _ *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	select {
	case w.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	w.look()
	h := http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"max-age=60"}}
	if w.head > 0 {
		h["X-Long"] = []string{strings.Repeat("h", w.head)}
	}
	answer := struct {
		io.Reader
		io.Closer
	}{strings.NewReader(w.answer), closer(func() { <-w.turn })}
	return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: h, Body: answer, Endpoint: t.Step + ":4000", Attempts: 1}, nil
}

// served is a node with a Route on the supergraph, whose subgraphs answer to one
// operation.
type served struct {
	*node
	of    *Federated
	units *admission.Units
	// look is what the subgraphs call.
	look atomic.Pointer[func()]
}

// serves returns the served of p over a budget of total bytes.
func (p *ordered) serves(tb testing.TB, total int64) (*served, *allocs.Gauge[emit.Stripe]) {
	tb.Helper()
	n, g := measured(tb, total)
	s := &served{node: n, units: admission.NewUnits(100)}
	look := func() {
		if l := s.look.Load(); l != nil {
			(*l)()
		}
	}
	engine, turn := NewEngine(tb.Context(), EngineConfig{Budget: n.budget, Units: s.units}), make(chan struct{}, 1)
	on, err := NewSupergraph(SupergraphConfig{
		Route: "graph", Graph: shopGraph(tb), Engine: engine,
		Limits: snapshot.Limits{MaxRequestBodyBytes: n.limit, MaxResponseBodyBytes: 4 << 20},
		Upstream: func(subgraph string) (string, composition.Leg, bool) {
			answer := p.products
			if subgraph == "reviews" {
				answer = p.reviews
			}
			return subgraph, &ready{answer, p.head, look, turn}, true
		},
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = on.Close() })
	if s.of, err = NewFederated(FederatedConfig{On: on, Store: n.cache, Policies: []*snapshot.Policy{limits(wide())}}); err != nil {
		tb.Fatal(err)
	}
	return s, g
}

// serve has s answer the request of p, the body of which x has, and gives the result to
// take, nil for none. It returns the code of a request without one.
func (p *ordered) serve(tb testing.TB, s *served, x *exchange.Request, take func(u *snapshot.UpstreamResponse)) string {
	tb.Helper()
	ctx, m := tb.Context(), x.Exchange().Message()
	x.Enter(nil, phase.OnRequestBody, nil)
	v, refused := s.of.Decode(ctx, x.Exchange())
	if refused != nil {
		return refused.Code
	}
	x.SetProtocol(v)
	if err := (ruled{wide()}).check(x.Exchange()); err != nil {
		return Refusal(nil, err).Code
	}
	if p.written != nil {
		b, err := m.Body(ctx)
		if err != nil {
			tb.Fatal(err)
		}
		var to jsonval.Buffer
		to.Reset(x.Exchange(), 0)
		p.written(&to, b)
		anew, held, err := to.Take()
		if err == nil {
			err = m.SetReservedBody(ctx, anew, held)
		}
		if err != nil {
			return Refusal(nil, err).Code
		}
	}
	u, err := s.of.Forward(ctx, x.Outbound())
	switch {
	case err != nil:
		code, ok := errcode.CodeOf(err)
		if !ok {
			tb.Fatalf("Forward: %v", err)
		}
		return code
	case u.Generated != nil:
		return u.Generated.Code
	default:
	}
	take(u)
	if err := u.Body.Close(); err != nil {
		tb.Errorf("Close: %v", err)
	}
	return ""
}

// TestFederatedReservesFirst covers the way of an operation from its client to the
// subgraphs and back: the heap is never above what the budget gave out for it, wherever
// it is on that way, and all of it has gone back in the end.
func TestFederatedReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, p := range orders() {
		t.Run(p.name, func(t *testing.T) {
			s, g := p.serves(t, 256<<20)
			serve := func(watch, look func()) {
				x, err := s.read(p.r())
				if err != nil {
					t.Fatal(err)
				}
				watch()
				s.look.Store(&look)
				if code := p.serve(t, s, x, func(*snapshot.UpstreamResponse) { look() }); code != p.code {
					t.Errorf("the request ends with %q, want %q", code, p.code)
				}
				look()
				s.pool.Put(x)
			}
			// The first times leave what is made once.
			serve(func() {}, func() {})
			serve(func() {}, func() {})
			serve(g.Watch, g.Measure)
			if g.Heap.Over > 32<<10 {
				t.Errorf("the heap was %d bytes above what was reserved, with %d reserved at most", g.Heap.Over, g.Peak)
			}
			g.Heap = nil
			if s.budget.Used() != 0 || s.units.InUse() != 0 {
				t.Errorf("%d bytes and %d units stay taken", s.budget.Used(), s.units.InUse())
			}
		})
	}
}

// TestFederatedWithoutMemory covers a Node whose memory ends anywhere on that way: the
// request fails with RZ-RT-004 and has given back all that it had, as one does that has
// its result, that is refused for what it is, or whose client leaves.
func TestFederatedWithoutMemory(t *testing.T) {
	for _, p := range orders() {
		t.Run(p.name, func(t *testing.T) {
			spent := 0
			s, _ := p.serves(t, 256<<20)
			// least is the least room for the body alone.
			for least, room, done := int64(0), int64(1), 0; done < 2 && !t.Failed(); room += 1 + (room-least)/4 {
				s.budget.SetExternal(s.budget.Total() - (room*4+2)/3*body.Increment)
				for _, leaves := range []bool{false, true} {
					x, err := s.read(p.r())
					switch {
					case err != nil && !errors.Is(err, filter.ErrBudget):
						t.Fatal(err)
					case err != nil:
						// The handler answers.
						least = room
					case leaves:
						if v, refused := s.of.Decode(t.Context(), x.Exchange()); refused == nil {
							x.SetProtocol(v)
							ctx, cancel := context.WithCancel(t.Context())
							leave := func() { cancel() }
							s.look.Store(&leave)
							if u, err := s.of.Forward(ctx, x.Outbound()); err == nil {
								_ = u.Body.Close()
							}
							cancel()
							s.look.Store(nil)
						}
					default:
						switch code := p.serve(t, s, x, func(*snapshot.UpstreamResponse) {}); code {
						case body.CodeBudget:
							spent++
						case p.code:
							done++
						default:
							t.Errorf("with room for %d increments the request ends with %q, want %q or %q", room, code, body.CodeBudget, p.code)
						}
					}
					s.pool.Put(x)
					if held := s.budget.Used(); held != 0 || s.units.InUse() != 0 {
						t.Fatalf("with room for %d increments %d bytes and %d units stay taken, of a client that leaves: %t", room, held, s.units.InUse(), leaves)
					}
				}
			}
			if spent == 0 {
				t.Error("no room was too small for the request")
			}
		})
	}
}
