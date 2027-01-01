// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// The operation of the tests of this file, and what the two subgraphs answer to it:
// "products" is asked first, and "reviews" for the product that it knows.
const (
	shopDocument  = `{ product(upc: "1") { name reviews { body } } }`
	productAnswer = `{"data":{"product":{"name":"Table","__typename":"Product","upc":"1"}}}`
	reviewAnswer  = `{"data":{"_entities":[{"__typename":"Product","reviews":[{"body":"fine"}]}]}}`
	shopResult    = `{"data":{"product":{"name":"Table","reviews":[{"body":"fine"}]}}}`
)

// taken is what the leg to a subgraph was given for one request.
type taken struct {
	o    snapshot.Outbound
	to   upstream.Target
	text string
}

// way is the composition.Leg to one subgraph: it keeps what it is given, and answers
// with a body whose Close it counts.
type way struct {
	tb testing.TB
	// answer is the text of each body, and then what comes after it, nil for the end.
	answer string
	then   io.Reader
	// hangs, unless it is nil, gets a value for each request, which is not answered then.
	hangs chan struct{}

	got   []taken
	ended atomic.Int64
}

// Leg implements composition.Leg.
func (w *way) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	rc, err := o.Body.Open()
	if err != nil {
		w.tb.Errorf("Open: %v", err)
		return nil, err
	}
	text, err := io.ReadAll(rc)
	if err != nil {
		w.tb.Errorf("reading the request: %v", err)
	}
	w.got = append(w.got, taken{*o, t, string(text)})
	if w.hangs != nil {
		w.hangs <- struct{}{}
		<-ctx.Done()
		return nil, context.Cause(ctx)
	}
	body := io.Reader(strings.NewReader(w.answer))
	if w.then != nil {
		body = io.MultiReader(body, w.then)
	}
	return &snapshot.UpstreamResponse{
		Status: http.StatusOK, Header: http.Header{}, Body: &attempt{Reader: body, w: w}, Endpoint: t.Step + ":4000", Attempts: 2,
	}, nil
}

// attempt is the body of the answer of a way.
type attempt struct {
	io.Reader
	w *way
}

// Close implements io.Closer.
func (a *attempt) Close() error {
	a.w.ended.Add(1)
	return nil
}

// broken is a reader that fails with err, or panics with it.
type broken struct {
	err    error
	panics bool
}

func (b broken) Read([]byte) (int, error) {
	if b.panics {
		panic(b.err)
	}
	return 0, b.err
}

// shop is a node with a supergraph of two subgraphs.
type shop struct {
	*node
	clk    *clocktest.Fake
	engine *Engine
	graph  *planner.Graph
	// on is the supergraph of the Route "graph".
	on                *Supergraph
	products, reviews *way
	// live, unless it is nil, stands in the place of reviews.
	live  *line
	units *admission.Units
}

// shopGraph returns the supergraph of a shop.
func shopGraph(tb testing.TB) *planner.Graph {
	tb.Helper()
	sdl, err := os.ReadFile(filepath.Join("..", "..", "graphql", "supergraph", "testdata", "v2-two.graphql"))
	if err != nil {
		tb.Fatal(err)
	}
	graph, findings := planner.Open(sdl)
	if len(findings) > 0 {
		tb.Fatalf("the supergraph has %v", findings)
	}
	return graph
}

// newShop returns a shop whose subgraphs answer.
func newShop(tb testing.TB) *shop {
	tb.Helper()
	s := &shop{
		node: newNode(tb, 1<<20), clk: clocktest.New(epoch()), graph: shopGraph(tb), units: admission.NewUnits(10),
		products: &way{tb: tb, answer: productAnswer}, reviews: &way{tb: tb, answer: reviewAnswer},
	}
	s.engine = NewEngine(tb.Context(), EngineConfig{
		Clock: s.clk, Budget: s.budget, Units: s.units, Logger: s.logger(),
	})
	s.on = s.route("graph")
	return s
}

// route returns the supergraph of another Route.
func (s *shop) route(name string) *Supergraph {
	s.tb.Helper()
	legs := map[string]composition.Leg{"products": s.products, "reviews": s.reviews}
	if s.live != nil {
		legs["reviews"] = s.live
	}
	on, err := NewSupergraph(SupergraphConfig{
		Route: name, Graph: s.graph, Engine: s.engine, Sockets: websocket.NewEngine(s.clk),
		Limits: snapshot.Limits{MaxRequestBodyBytes: s.limit, MaxResponseBodyBytes: 1 << 16, MaxChunkBytes: chunkBytes},
		Upstream: func(subgraph string) (string, composition.Leg, bool) {
			return subgraph + "-upstream", legs[subgraph], true
		},
	})
	if err != nil {
		s.tb.Fatal(err)
	}
	s.tb.Cleanup(func() { _ = on.Close() })
	return on
}

// federated returns the Federated of a Route on the supergraph.
func (s *shop) federated(policies ...*snapshot.Policy) *Federated {
	s.tb.Helper()
	f, err := NewFederated(FederatedConfig{On: s.on, Policies: policies, Store: s.cache})
	if err != nil {
		s.tb.Fatal(err)
	}
	return f
}

// arrives returns the Outbound of a request with shopDocument once f has read it.
func (s *shop) arrives(f *Federated) *snapshot.Outbound {
	s.tb.Helper()
	x := s.begin(post(`{"query":` + quoted(shopDocument) + `}`))
	x.Enter(nil, phase.OnRequestBody, nil)
	v, refused := f.Decode(s.tb.Context(), x.Exchange())
	if refused != nil {
		s.tb.Fatalf("Decode refuses the request with %d %s: %s", refused.Status, refused.Code, refused.Body)
	}
	x.SetProtocol(v)
	return x.Outbound()
}

// text reads the response u to its end and closes it.
func (s *shop) text(u *snapshot.UpstreamResponse, err error) string {
	s.tb.Helper()
	switch {
	case err != nil:
		s.tb.Fatalf("Forward: %v", err)
	case u.Generated != nil:
		return string(u.Generated.Body)
	default:
	}
	b, err := io.ReadAll(u.Body)
	if err != nil {
		s.tb.Errorf("reading the result: %v", err)
	}
	if err := u.Body.Close(); err != nil {
		s.tb.Errorf("Close: %v", err)
	}
	return string(b)
}

// TestSubgraphLeg covers what the leg of a subgraph's Upstream gets: a request that the
// Node has worded, for the subgraph and at its path, with all that the client's request
// has to say about its legs, such as the credentials that no Upstream may get, and
// nothing that is for the one leg of a Route with upstreams.
func TestSubgraphLeg(t *testing.T) {
	s := newShop(t)
	f := s.federated()
	o := s.arrives(f)
	o.Withheld, o.Replay, o.Via, o.Reached = map[string]int{"Authorization": 1}, true, "2 ruralz", &atomic.Bool{}
	o.Deadline = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	o.Trailer, o.Hints, o.Mirror = http.Header{"X-Sum": {"1"}}, struct{ snapshot.EarlyHints }{}, struct{ snapshot.MirrorSink }{}
	o.Admit = func(int, http.Header) bool { return false }
	before := *o
	if got := s.text(f.Forward(t.Context(), o)); got != shopResult {
		t.Errorf("the result is %s, want %s", got, shopResult)
	}
	for name, tt := range map[string]struct {
		w              *way
		path, contains string
	}{
		"products": {s.products, "/graphql", `product(upc: `},
		"reviews":  {s.reviews, "/api/graph", `_entities(`},
	} {
		if len(tt.w.got) != 1 {
			t.Fatalf("%s got %d requests, want 1", name, len(tt.w.got))
		}
		got := tt.w.got[0]
		if want := (upstream.Target{Step: name, Method: http.MethodPost, Path: tt.path, MaxBodyBytes: 1 << 16}); got.to != want {
			t.Errorf("the leg of %s goes to %+v, want %+v", name, got.to, want)
		}
		if !strings.Contains(got.text, tt.contains) {
			t.Errorf("%s got %s, want a request with %q", name, got.text, tt.contains)
		}
		own := &got.o
		if own.Withheld["Authorization"] != 1 || !own.Replay || own.Via != o.Via || own.Reached != o.Reached || !own.Deadline.Equal(o.Deadline) || own.Stripe != o.Stripe {
			t.Errorf("the leg of %s has lost what the client's request says of its legs: %+v", name, own)
		}
		if own.Trailer != nil || own.Hints != nil || own.Mirror != nil || own.Admit != nil {
			t.Errorf("the leg of %s has what is for the leg of a Route with upstreams", name)
		}
		if !own.Own || !own.Readable || own.X == o.X {
			t.Errorf("the request to %s is the Node's own: %t, for an answer that the Node can read: %t, on a view of its own: %t", name, own.Own, own.Readable, own.X != o.X)
		}
	}
	if o.X != before.X || o.Body != before.Body || o.Own || o.Trailer == nil || o.Admit == nil {
		t.Error("a leg has changed the client's request")
	}
}

// TestSubgraphIdempotency covers which requests to subgraphs may come there twice at the
// same time: every query, be it for what a mutation returns, and never the mutation.
func TestSubgraphIdempotency(t *testing.T) {
	sdl, err := os.ReadFile(filepath.Join("..", "..", "graphql", "supergraph", "testdata", "v2-three.graphql"))
	if err != nil {
		t.Fatal(err)
	}
	graph, findings := planner.Open(sdl)
	if len(findings) > 0 {
		t.Fatalf("the supergraph has %v", findings)
	}
	const person, loan = `{"data":{"_entities":[{"__typename":"Person","name":"Ann"}]}}`, `{"id":"1","borrower":{"__typename":"Person","id":"2"}}`
	for _, tt := range []struct {
		name, document string
		// answer is that of "loans", and first what it may get twice.
		answer string
		first  snapshot.Idempotency
	}{
		{"a mutation", `mutation { lend(isbn: "1", to: "2") { id borrower { name } } }`, `{"data":{"lend":` + loan + `}}`, snapshot.NotIdempotent},
		{"a query", `{ overdue { id borrower { name } } }`, `{"data":{"overdue":[` + loan + `]}}`, snapshot.Idempotent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newShop(t)
			ways := map[string]*way{"books": {tb: t}, "loans": {tb: t, answer: tt.answer}, "people": {tb: t, answer: person}}
			if s.on, err = NewSupergraph(SupergraphConfig{
				Route: "library", Graph: graph, Engine: s.engine, Sockets: websocket.NewEngine(s.clk),
				Limits:   snapshot.Limits{MaxRequestBodyBytes: s.limit, MaxResponseBodyBytes: 1 << 16, MaxChunkBytes: chunkBytes},
				Upstream: func(subgraph string) (string, composition.Leg, bool) { return subgraph, ways[subgraph], true },
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.on.Close() })
			f := s.federated()
			x := s.begin(post(`{"query":` + quoted(tt.document) + `}`))
			x.Enter(nil, phase.OnRequestBody, nil)
			v, refused := f.Decode(t.Context(), x.Exchange())
			if refused != nil {
				t.Fatalf("Decode refuses the request with %d %s: %s", refused.Status, refused.Code, refused.Body)
			}
			x.SetProtocol(v)
			if got := s.text(f.Forward(t.Context(), x.Outbound())); !strings.Contains(got, `"borrower":{"name":"Ann"}`) {
				t.Errorf("the result is %s, want the name of the borrower", got)
			}
			for name, want := range map[string]snapshot.Idempotency{"loans": tt.first, "people": snapshot.Idempotent} {
				if got := ways[name].got; len(got) != 1 || got[0].o.Idempotency != want {
					t.Errorf("%s got %d requests, want one with the idempotency %d", name, len(got), want)
				}
			}
		})
	}
}

// TestSubgraphAnswerFails covers an answer whose body cannot be read to its end: it is
// the failure of its request, with the code of what went wrong, whose attempt ends and
// whose in-flight unit comes back. The rest of the operation goes on.
func TestSubgraphAnswerFails(t *testing.T) {
	const secret = "of the client"
	for _, tt := range []struct {
		name string
		body broken
		code string
	}{
		{"cut short", broken{err: io.ErrUnexpectedEOF}, "RZ-UP-004"},
		{"not there in time", broken{err: context.DeadlineExceeded}, "RZ-UP-003"},
		{"more than a Policy may read", broken{err: filter.ErrTooLarge}, "RZ-RT-015"},
		{"no memory for a message of it", broken{err: filter.ErrBudget}, "RZ-RT-004"},
		{"ended by a Policy", broken{err: errcode.Errorf("RZ-PLG-003", "the Plugin trapped")}, "RZ-PLG-003"},
		{"a fault of the Node", broken{err: errors.New(secret), panics: true}, "RZ-RT-015"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newShop(t)
			s.reviews.answer, s.reviews.then = `{"data":`, tt.body
			f := s.federated()
			o := s.arrives(f)
			u, err := f.Forward(t.Context(), o)
			if err == nil && (u.Upstream != "reviews-upstream" || u.Endpoint != "reviews:4000" || u.Attempts != 2) {
				t.Errorf("the response is of %s at %s after %d attempts, want the last leg", u.Upstream, u.Endpoint, u.Attempts)
			}
			want := `{"errors":[{"message":"a subgraph did not answer","path":["product"],"extensions":{"code":"` + tt.code + `"}}],"data":{"product":{"name":"Table","reviews":null}}}`
			if got := s.text(u, err); got != want {
				t.Errorf("the result is %s, want %s", got, want)
			}
			if a, b := s.products.ended.Load(), s.reviews.ended.Load(); a != 1 || b != 1 || s.units.InUse() != 0 {
				t.Errorf("the attempts ended %d and %d times, want once each, and %d units stay taken", a, b, s.units.InUse())
			}
			log := s.log.String()
			if !strings.Contains(log, `msg="a GraphQL result has errors"`) || strings.Contains(log, secret) {
				t.Errorf("the log has %q, want why the result has errors and no text of a fault", log)
			}
			if fault := strings.Contains(log, `msg="subgraph request panic recovered"`) && strings.Contains(log, "upstream=reviews-upstream panic_type=*errors.errorString"); fault != tt.body.panics {
				t.Errorf("the log has a line of a fault: %t, want %t: %s", fault, tt.body.panics, log)
			}
		})
	}
}

// TestSubgraphNotAsked covers a request of the engine that belongs to no operation, a
// fault of the Node: it goes nowhere, and takes nothing.
func TestSubgraphNotAsked(t *testing.T) {
	s := newShop(t)
	g := &subgraph{of: s.on, name: "products", leg: s.products}
	stray, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://0.subgraph.invalid/", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]*http.Request{
		"without an operation":            stray,
		"that is none of the operation's": stray.WithContext(context.WithValue(t.Context(), runKey{}, &run{fetches: make([]fetch, 1)})),
	} {
		answer, err := g.RoundTrip(r)
		if answer != nil {
			_ = answer.Body.Close()
		}
		if !errors.Is(err, errNoRun) || answer != nil {
			t.Errorf("a request %s has the answer %v and the error %v, want %v", name, answer, err, errNoRun)
		}
	}
	if len(s.products.got) != 0 || s.units.InUse() != 0 {
		t.Errorf("the subgraph got %d requests, and %d units are taken, want none", len(s.products.got), s.units.InUse())
	}
}

// TestUnreadAnswersEnd covers answers that the engine leaves unread, as those of an
// operation whose time is over: their attempts end with the operation, once, and their
// units come back.
func TestUnreadAnswersEnd(t *testing.T) {
	var ended, released int
	of := &run{fetches: make([]fetch, 3)}
	for i := range 2 {
		of.fetches[i] = fetch{ran: true, answer: closer(func() { ended++ }), unit: func() { released++ }}
	}
	of.close(t.Context())
	of.close(t.Context())
	if ended != 2 || released != 2 {
		t.Errorf("%d attempts ended and %d units came back, want 2 of each", ended, released)
	}
}

// closer is an io.Closer that calls itself.
type closer func()

// Close implements io.Closer.
func (c closer) Close() error {
	c()
	return nil
}

// TestForwardWithoutDecode covers a request that this Forwarder's Decoder has not read,
// a fault of the Node and no answer to a client.
func TestForwardWithoutDecode(t *testing.T) {
	s := newShop(t)
	f := s.federated()
	p, _ := s.passThrough()
	x := s.begin(post(`{"query":"{me{id}}"}`))
	x.Enter(nil, phase.OnRequestBody, nil)
	for _, name := range []string{"nothing", "a request of a Route without a supergraph"} {
		if u, err := f.Forward(t.Context(), x.Outbound()); u != nil || !errors.Is(err, errNotDecoded) {
			t.Errorf("Forward of %s = %v, %v, want %v", name, u, err, errNotDecoded)
		}
		v, refused := p.Decode(t.Context(), x.Exchange())
		if refused != nil {
			t.Fatalf("Decode refuses the request with %s", refused.Body)
		}
		x.SetProtocol(v)
	}
}

// TestRecheckMemory covers the memory of a request that the Response Cache has kept,
// beside its body: one that no longer goes takes none, and neither does one that the
// Node has no memory for at any point; one that goes gives all of it back.
func TestRecheckMemory(t *testing.T) {
	for _, tt := range []struct {
		name, document string
		policies       []*snapshot.Policy
		// code is that of the refusal, "" for none.
		code string
	}{
		{"it goes", shopDocument, nil, ""},
		{"it goes by the rules of a Policy", shopDocument, []*snapshot.Policy{limits(gql.Rules{Limits: gql.Limits{MaxDepth: 3, MaxAliases: 1, MaxComplexity: 100}})}, ""},
		{"a Policy allows less", shopDocument, []*snapshot.Policy{limits(gql.Rules{Limits: gql.Limits{MaxDepth: 2, MaxAliases: 1, MaxComplexity: 100}})}, "RZ-RT-033"},
		{"the supergraph has no such field", `{ product(upc: "1") { weight } }`, nil, "RZ-RT-033"},
		{"nothing to run", ``, nil, "RZ-RT-033"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newShop(t)
			x := s.begin(get("query", tt.document))
			x.Enter(nil, phase.OnRequestBody, nil)
			f := s.federated(tt.policies...)
			recheck := func(l *allocs.Ledger) (any, error) {
				l.Refusal = filter.ErrBudget
				return f.Recheck(t.Context(), &ledgered{Exchange: x.Exchange(), l: l})
			}
			l := &allocs.Ledger{}
			v, err := recheck(l)
			if got := codeIn(err); got != tt.code || (err == nil) != (tt.code == "") {
				t.Fatalf("Recheck fails with %v, want %q", err, tt.code)
			}
			for after := range l.Calls {
				no := &allocs.Ledger{After: after}
				if after == 0 {
					no.Limit = 1
				}
				if v, err := recheck(no); v != nil || !errors.Is(err, filter.ErrBudget) || no.Reserved != 0 {
					t.Errorf("with %d grants of memory it is %v, %v and holds %d bytes, want the error of the budget and nothing held", after, v, err, no.Reserved)
				}
			}
			if err != nil {
				if v != nil || l.Reserved != 0 {
					t.Errorf("a request that does not go is %v and holds %d bytes", v, l.Reserved)
				}
				return
			}
			r, ok := v.(*request)
			if !ok || !r.saved || r.graph.valid == nil || l.Reserved <= int64(len(tt.document)) {
				t.Fatalf("the request is %+v and holds %d bytes, want what the operation is on the supergraph", v, l.Reserved)
			}
			r.free()
			if l.Reserved != 0 || r.graph.of != nil || r.graph.valid != nil {
				t.Errorf("%d bytes stay taken, and the request still has its operation: %t", l.Reserved, r.graph.of != nil)
			}
		})
	}
}

// long returns an operation of n fields, each of which the result has once.
func long(n int) string {
	return `{ product(upc: "1") { ` + strings.Repeat("name ", n) + `reviews { body } } }`
}

// TestPlannedRequestGoes checks that nothing of what was read of a request is there once
// its operation has a plan, and that the memory of it has gone back: a subgraph can take
// long to answer.
func TestPlannedRequestGoes(t *testing.T) {
	document := long(1500)
	for _, tt := range []struct {
		name string
		r    *http.Request
		// changed is the body that a Policy writes, "" for none.
		changed string
	}{
		{"as a POST", post(`{"query":` + quoted(document) + `}`), ""},
		{"as a GET", get("query", document), ""},
		{"changed by a Policy", post(`{"query":` + quoted(document) + `}`), `{"query":` + quoted(long(1000)) + `}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newShop(t)
			f := s.federated()
			x := s.begin(tt.r)
			x.Enter(nil, phase.OnRequestBody, nil)
			v, refused := f.Decode(t.Context(), x.Exchange())
			if refused != nil {
				t.Fatalf("Decode refuses the request with %d %s: %s", refused.Status, refused.Code, refused.Body)
			}
			x.SetProtocol(v)
			if tt.changed != "" {
				if err := x.Exchange().Message().SetBody(t.Context(), []byte(tt.changed)); err != nil {
					t.Fatal(err)
				}
			}
			r, ok := v.(*request)
			if !ok {
				t.Fatalf("Decode = %T", v)
			}
			read, before := weak.Make(r.admission.Operation()), s.budget.Used()
			call, err := f.settle(t.Context(), x.Outbound(), r)
			if err != nil {
				t.Fatal(err)
			}
			runtime.GC()
			if read.Value() != nil || r.graph.of != nil || r.graph.valid != nil {
				t.Errorf("the operation of the client is there: %t, the one that was planned: %t", read.Value() != nil, r.graph.of != nil || r.graph.valid != nil)
			}
			if after := s.budget.Used(); before < 160<<10 || after > before/2 {
				t.Errorf("%d bytes were taken before the operation had a plan, and %d are now", before, after)
			}
			runtime.KeepAlive(call)
			runtime.KeepAlive(x)
		})
	}
}

// TestWithoutMemory covers a Node whose memory ends at any point of the way from a
// request to its result: the request fails with 503 RZ-RT-004, and it gives back all that
// it had, as one does that has its result.
func TestWithoutMemory(t *testing.T) {
	served, refused := 0, 0
	for room := int64(body.Increment); served < 2; room += body.Increment {
		t.Run(strconv.FormatInt(room, 10), func(t *testing.T) {
			s := newShop(t)
			f := s.federated()
			var others body.Account
			others.Bind(s.budget, body.Gate, 0)
			if err := others.Reserve(s.budget.Total() - s.budget.StreamShare() - room); err != nil {
				t.Fatal(err)
			}
			held := s.budget.Used()
			// The clean-up of the request runs before this one.
			t.Cleanup(func() {
				if n := s.budget.Used(); n != held || s.units.InUse() != 0 {
					t.Errorf("%d bytes and %d units stay taken", n-held, s.units.InUse())
				}
			})
			x := s.begin(post(`{"query":` + quoted(long(1500)) + `}`))
			x.Enter(nil, phase.OnRequestBody, nil)
			v, no := f.Decode(t.Context(), x.Exchange())
			if no != nil {
				refused++
				if no.Status != http.StatusServiceUnavailable || no.Code != "RZ-RT-004" {
					t.Errorf("Decode refuses the request with %d %s, want 503 RZ-RT-004", no.Status, no.Code)
				}
				return
			}
			x.SetProtocol(v)
			u, err := f.Forward(t.Context(), x.Outbound())
			if err != nil {
				refused++
				if code, _ := errcode.CodeOf(err); code != "RZ-RT-004" || u != nil {
					t.Errorf("Forward = %v, %v, want RZ-RT-004", u, err)
				}
				return
			}
			served++
			if got := s.text(u, err); got != shopResult {
				t.Errorf("the result is %s, want %s", got, shopResult)
			}
		})
		if t.Failed() {
			return
		}
	}
	if refused < 4 {
		t.Errorf("%d requests had no memory, want some that had it for a part of the way", refused)
	}
}

// codeIn returns the code of the *gql.Error in err, "" for none.
func codeIn(err error) string {
	var e *gql.Error
	if !errors.As(err, &e) {
		return ""
	}
	return e.Code
}

// TestSupergraphNeedsUpstreams covers a subgraph that graphql.subgraphs gives no
// Upstream, which validation refuses first.
func TestSupergraphNeedsUpstreams(t *testing.T) {
	_, err := NewSupergraph(SupergraphConfig{
		Route: "graph", Graph: shopGraph(t), Engine: NewEngine(t.Context(), EngineConfig{}),
		Upstream: func(subgraph string) (string, composition.Leg, bool) { return "", &way{}, subgraph == "products" },
	})
	if err == nil || !strings.Contains(err.Error(), `Route "graph" has no Upstream for the subgraph "reviews"`) {
		t.Errorf("NewSupergraph fails with %v, want an error that names the subgraph", err)
	}
}

// TestRoutesSharePlans covers two Routes that pin one supergraph: an operation that
// clients send to both is planned once, and the plan goes with the last of the two.
func TestRoutesSharePlans(t *testing.T) {
	s := newShop(t)
	first, second := s.on, s.route("other")
	for _, s.on = range []*Supergraph{first, second} {
		f := s.federated()
		o := s.arrives(f)
		if got := s.text(f.Forward(t.Context(), o)); got != shopResult {
			t.Errorf("the result is %s, want %s", got, shopResult)
		}
	}
	if n := s.engine.plans.Len(); n != 1 {
		t.Errorf("the Node has %d plans, want 1", n)
	}
	for i, tt := range []struct {
		on    *Supergraph
		plans int
	}{{first, 1}, {first, 1}, {second, 0}} {
		if err := tt.on.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if n := s.engine.plans.Len(); n != tt.plans {
			t.Errorf("the Node has %d plans after Close %d, want %d", n, i+1, tt.plans)
		}
	}
}

// TestEngineAtRest covers a Node without a supergraph: its Engine runs nothing, or the
// bubble would never end.
func TestEngineAtRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		if e := NewEngine(context.WithoutCancel(t.Context()), EngineConfig{}); e.clk == nil || e.log == nil {
			t.Error("an Engine without a clock or a log")
		}
	})
}

// TestExpired covers the codes of an operation whose time is over, and what the access
// record says of its legs.
func TestExpired(t *testing.T) {
	of := &run{fetches: make([]fetch, 3)}
	err := of.failed(expired(of.last() != nil))
	if code, _ := errcode.CodeOf(err); code != "RZ-RT-007" || errors.As(err, new(*upstream.LegError)) {
		t.Errorf("before a leg it ends with %v, want RZ-RT-007 of no leg", err)
	}
	of.fetches[0] = fetch{ran: true, upstream: "a", endpoint: "a:1", attempts: 1}
	of.fetches[1] = fetch{ran: true, upstream: "b", endpoint: "b:1", attempts: 3}
	err = of.failed(expired(of.last() != nil))
	le := (*upstream.LegError)(nil)
	if code, _ := errcode.CodeOf(err); code != "RZ-UP-003" || !errors.As(err, &le) || le.Upstream != "b" || le.Endpoint != "b:1" || le.Attempts != 3 {
		t.Errorf("after two legs it ends with %+v, want RZ-UP-003 of the last", err)
	}
}

// carried is a panic that brings the stack that it had, as that of the planner.
type carried struct{}

// Fault returns the value and the stack.
func (carried) Fault() (value any, stack []byte) { return "a bug", []byte("where it was") }

// TestRethrow covers a panic in the work of the planner: the request handler gets it as
// a snapshot.Fault with the stack that it had, wherever it was raised.
func TestRethrow(t *testing.T) {
	raised := func(v any) (got any) {
		defer func() { got = recover() }()
		defer rethrow()
		if v != nil {
			panic(v)
		}
		return nil
	}
	if got := raised(nil); got != nil {
		t.Errorf("without a panic there is %v", got)
	}
	if got, ok := raised(carried{}).(snapshot.Fault); !ok || got.Value != "a bug" || string(got.Stack) != "where it was" {
		t.Errorf("a panic of another goroutine becomes %+v, want its value and its stack", got)
	}
	if got, ok := raised("here").(snapshot.Fault); !ok || got.Value != "here" || !bytes.Contains(got.Stack, []byte("federated_test.go")) {
		t.Errorf("a panic of this goroutine becomes %+v, want its value and its stack", got)
	}
}

// TestVaryOn covers the Vary field of a result whose media type is chosen by Accept.
func TestVaryOn(t *testing.T) {
	shared := make([]string, 1, 4)
	shared[0] = "Origin"
	for _, tt := range []struct {
		name        string
		lines, want []string
	}{
		{"nothing", nil, []string{"Accept"}},
		{"other fields", shared, []string{"Origin", "Accept"}},
		{"the field in another case", []string{"Origin, accept"}, []string{"Origin, accept"}},
		{"the field in a later line", []string{"Origin", "X-Tenant,Accept"}, []string{"Origin", "X-Tenant,Accept"}},
		{"a field that begins like it", []string{"Accept-Language"}, []string{"Accept-Language", "Accept"}},
		{"any request", []string{"*"}, []string{"*"}},
	} {
		if got := varyOn(tt.lines, "Accept"); !slices.Equal(got, tt.want) {
			t.Errorf("%s: Vary is %q, want %q", tt.name, got, tt.want)
		}
	}
	if got := shared[:2]; got[1] != "" {
		t.Errorf("varyOn wrote %q behind the lines of another", got[1])
	}
}

// TestResultBody covers the body of a result: read in parts, and closed once whoever
// does it, which gives its memory back while others may still read.
func TestResultBody(t *testing.T) {
	s := newShop(t)
	b := s.on.newResult(0)
	held := s.budget.Used()
	if err := b.budget.Take(5); err != nil {
		t.Fatal(err)
	}
	b.text = []byte("12345")
	part := make([]byte, 3)
	if n, err := b.Read(part); n != 3 || err != nil || string(part) != "123" {
		t.Errorf("the first read has %q, %v", part[:n], err)
	}
	if rest, err := io.ReadAll(b); string(rest) != "45" || err != nil {
		t.Errorf("the rest is %q, %v", rest, err)
	}
	if s.budget.Used() == held {
		t.Error("the result takes nothing of the budget")
	}
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			if err := b.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
	}
	all.Wait()
	if got := s.budget.Used(); got != held {
		t.Errorf("%d bytes stay taken", got-held)
	}
	if n, err := b.Read(part); n != 0 || !errors.Is(err, errClosed) {
		t.Errorf("a read after Close has %d bytes, %v, want %v", n, err, errClosed)
	}
}
