// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for the memory of the requests of a pass-through Route: whatever becomes of
// one is reserved before it is there, and goes back once it is gone
// (docs/architecture/07-multi-protocol.md "What a request becomes").

// quiet is a Sender that answers 200 and reads nothing.
type quiet struct{}

// ForwardTo implements Sender.
func (quiet) ForwardTo(context.Context, *snapshot.Outbound, upstream.Target) (*snapshot.UpstreamResponse, error) {
	return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
}

// measured returns a node over a budget of total bytes that records what is reserved.
func measured(tb testing.TB, total int64) (*node, *allocs.Gauge[emit.Stripe]) {
	tb.Helper()
	g := &allocs.Gauge[emit.Stripe]{}
	budget := body.NewBudget(total, g)
	return &node{
		tb: tb, budget: budget, cache: gql.NewCache(gql.CacheBytes), limit: 4 << 20,
		pool: exchange.NewPool(exchange.Deps{Budget: budget, Decoder: celtest.Compiler(tb)}),
	}, g
}

// passing is a request of a pass-through Route.
type passing struct {
	name string
	r    func() *http.Request
	// written writes what a Policy makes of the normalized request b in onRequestBody, nil
	// for one that no Policy writes.
	written func(to *jsonval.Buffer, b []byte)
	// query is the query string that a Policy puts in the place of the client's, empty for
	// one that no Policy writes.
	query string
	// known is a document that the Node has by then.
	known string
	// code is that of a request that is refused.
	code string
}

// passings returns requests that take the most memory for what they are, each by one
// part of them.
func passings() []passing {
	const bytes = 300 << 10
	long := `{a(b:"` + strings.Repeat("x", bytes) + `")}`
	fragments := "{...F0}"
	for i := range 700 {
		fragments += "fragment F" + strconv.Itoa(i) + " on T{a...F" + strconv.Itoa(i+1) + "}"
	}
	fragments += "fragment F700 on T{a}"
	variables := `{"a":1`
	for i := range 20_000 {
		variables += `,"a` + strconv.Itoa(i) + `":1`
	}
	variables += "}"
	of := func(document, more string) func() *http.Request {
		text := `{"query":` + quoted(document) + more + `}`
		return func() *http.Request { return post(text) }
	}
	in := func(pairs ...string) func() *http.Request {
		target := get(pairs...).URL.String()
		return func() *http.Request { return arrival(http.MethodGet, target, "", nil) }
	}
	// Another text of the same request, as a Policy writes it that adds to it.
	added := `{"variables":{"v":"` + strings.Repeat("v", bytes) + `"},`
	anew := func(to *jsonval.Buffer, b []byte) {
		to.Grow(len(added) + len(b))
		to.AppendText(added)
		to.Append(b[1:])
		to.AppendByte(' ')
	}
	return []passing{
		{name: "a common request", r: of("query Q($a: Int) { a(b: $a) { ...F c d } } fragment F on T { e f }", `,"operationName":"Q","variables":{"a": 1}`)},
		{name: "a long document", r: of(long, "")},
		{name: "a long document with a name", r: of("query Long"+long, "")},
		{name: "a long document past a limit", code: gql.CodeRefused, r: of("query Long"+long[:len(long)-1]+strings.Repeat("{a", 12)+strings.Repeat("}", 13), "")},
		{name: "a long document that a Policy writes anew", r: of(long, ""), written: anew},
		{name: "a document that a Policy takes the place of", r: of(long, ""), written: func(to *jsonval.Buffer, _ []byte) { to.AppendText(`{"query":"{a}"}`) }},
		{name: "a document that a Policy breaks", code: gql.CodeRefused, r: of(long, ""), written: func(to *jsonval.Buffer, b []byte) {
			to.Grow(len(b))
			to.Append(b[:len(b)-len(`)}"}`)])
			to.AppendText(`}"}`)
		}},
		{name: "many fragments", r: of(fragments, "")},
		{name: "many variables", r: of("{a}", `,"variables":`+variables)},
		{name: "many extensions", r: of("{a}", `,"extensions":`+variables)},
		{name: "a document that the Node keeps", r: of(long[:gql.MaxRegisteredBytes-4]+`")}`, `,"extensions":`+persisted(long[:gql.MaxRegisteredBytes-4]+`")}`))},
		{name: "a document that the Node has", known: long, r: of("", `,"extensions":`+persisted(long))},
		{name: "a document that the Node has for a query string", known: long, r: in("extensions", persisted(long))},
		{name: "a query string", r: in("query", long)},
		{name: "a query string with variables", r: in("query", `{a}`, "variables", `{"a":"`+strings.Repeat("é", bytes/2)+`"}`)},
		{name: "a query string that a Policy writes anew", r: in("query", long), written: anew},
		{name: "a query string that a Policy writes with a parameter", r: in("query", long), query: "tenant=" + strings.Repeat("%61", bytes/3) + "&" + get("query", long).URL.RawQuery},
		{name: "a query string that a Policy writes beside a body", r: of("{a}", ""), query: "tenant=" + strings.Repeat("%61", bytes/3) + "&key=1"},
		{name: "a part that a Policy changes in the query string", code: gql.CodeRefused, r: in("query", long), query: "query=" + strings.Repeat("%61", bytes/3)},
		{name: "a hash that nobody knows", code: gql.CodeQueryNotFound, r: in("extensions", persisted(long))},
		{name: "a body that ends early", code: gql.CodeNotJSON, r: of(long, `,"variables":{`)},
		{name: "a document that ends early", code: gql.CodeRefused, r: of(long[:len(long)-1], "")},
		{name: "a mutation in a query string", code: gql.CodeRefused, r: in("query", "mutation"+long)},
	}
}

// route returns the pass-through Route of n that serves the request, with a Node that
// has the document of it.
func (p *passing) route(tb testing.TB, n *node) *PassThrough {
	tb.Helper()
	of, err := NewPassThrough(Config{Forward: quiet{}, Store: n.cache})
	if err != nil {
		tb.Fatal(err)
	}
	if p.known != "" {
		if err := n.cache.Register(tb.Context(), gql.Hash(p.known), p.known); err != nil {
			tb.Fatal(err)
		}
	}
	return of
}

// pass serves the request, the body of which x has, and returns the answer to one that
// goes no further. look is called wherever a Filter or a leg could be at work on it.
func (p *passing) pass(tb testing.TB, of *PassThrough, x *exchange.Request, look func()) *filter.Response {
	tb.Helper()
	ctx, m := tb.Context(), x.Exchange().Message()
	x.Enter(nil, phase.OnRequestBody, nil)
	look()
	v, refused := of.Decode(ctx, x.Exchange())
	// What a refusal leaves of the request is there until its response has gone out.
	x.SetProtocol(v)
	if refused != nil {
		return refused
	}
	look()
	if p.query != "" {
		m.SetRawQuery(p.query)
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
			return Refusal(nil, err)
		}
		look()
	}
	u, err := of.Forward(ctx, x.Outbound())
	if code, ok := errcode.CodeOf(err); ok {
		// The handler answers.
		return &filter.Response{Code: code}
	}
	if err != nil {
		tb.Fatalf("Forward: %v", err)
	}
	look()
	return u.Generated
}

// codeOf returns the code of the GraphQL result, or of the problem document, that res
// is, "" for none.
func codeOf(tb testing.TB, res *filter.Response) string {
	tb.Helper()
	switch {
	case res == nil:
		return ""
	case res.Body == nil:
		return res.Code
	default:
	}
	for _, code := range []string{gql.CodeQueryNotFound, gql.CodeNotJSON, gql.CodeRefused} {
		if strings.Contains(string(res.Body), `"code":"`+code+`"`) {
			return code
		}
	}
	tb.Errorf("an answer of another code: %s", res.Body)
	return ""
}

// TestPassThroughReservesFirst covers the way of a request to its Upstream: the heap is
// never above what the budget gave out for it, wherever it is on that way, and all of it
// has gone back in the end.
func TestPassThroughReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, p := range passings() {
		t.Run(p.name, func(t *testing.T) {
			n, g := measured(t, 256<<20)
			of := p.route(t, n)
			serve := func(watch, look func()) {
				x, err := n.read(p.r())
				if err != nil {
					t.Fatal(err)
				}
				watch()
				if got := codeOf(t, p.pass(t, of, x, look)); got != p.code {
					t.Errorf("the request is refused with %q, want %q", got, p.code)
				}
				look()
				n.pool.Put(x)
			}
			// The first time leaves what is made once.
			serve(func() {}, func() {})
			serve(g.Watch, g.Measure)
			if g.Heap.Over > 4<<10 {
				t.Errorf("the heap was %d bytes above what was reserved, with %d reserved at most", g.Heap.Over, g.Peak)
			}
			g.Heap = nil
			if n.budget.Used() != 0 {
				t.Errorf("%d bytes stay reserved", n.budget.Used())
			}
		})
	}
}

// TestPassThroughWithoutMemory covers a Node whose memory ends anywhere on that way: the
// request is refused with 503 RZ-RT-004 and has given back all that it had, as one does
// that goes, that is refused for what it is, or whose client leaves once it was read.
func TestPassThroughWithoutMemory(t *testing.T) {
	for _, p := range passings() {
		t.Run(p.name, func(t *testing.T) {
			spent := 0
			n, _ := measured(t, 256<<20)
			of := p.route(t, n)
			// least is the least room for the body alone.
			for least, room, done := int64(0), int64(1), 0; done < 2; room += 1 + (room-least)/4 {
				n.budget.SetExternal(n.budget.Total() - (room*4+2)/3*body.Increment)
				for _, leaves := range []bool{false, true} {
					x, err := n.read(p.r())
					switch {
					case err != nil && !errors.Is(err, filter.ErrBudget):
						t.Fatal(err)
					case err != nil:
						// The handler answers.
						least = room
					case leaves:
						if v, refused := of.Decode(t.Context(), x.Exchange()); refused == nil {
							x.SetProtocol(v)
						}
					default:
						switch code := codeOf(t, p.pass(t, of, x, func() {})); code {
						case body.CodeBudget:
							spent++
						case p.code:
							done++
						default:
							t.Errorf("with room for %d increments the request is refused with %q, want %q or %q", room, code, body.CodeBudget, p.code)
						}
					}
					n.pool.Put(x)
					if held := n.budget.Used(); held != 0 {
						t.Fatalf("with room for %d increments %d bytes stay reserved, of a client that leaves: %t", room, held, leaves)
					}
				}
			}
			if spent == 0 {
				t.Error("no room was too small for the request")
			}
		})
	}
}
