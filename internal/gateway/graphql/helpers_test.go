// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// node is what the tests of this package have of a Node: the exchanges over a
// buffer budget, with a limits.maxRequestBodyBytes of limit, the documents that
// clients registered, and its log.
type node struct {
	tb     testing.TB
	budget *body.Budget
	pool   *exchange.Pool
	cache  *gql.Cache
	limit  int64
	log    *bytes.Buffer
}

// newNode returns a node whose requests may hold total bytes.
func newNode(tb testing.TB, total int64) *node {
	tb.Helper()
	budget := body.NewBudget(total, nil)
	return &node{
		tb: tb, budget: budget, cache: gql.NewCache(gql.CacheBytes), limit: 1 << 20, log: &bytes.Buffer{},
		pool: exchange.NewPool(exchange.Deps{Budget: budget, Decoder: celtest.Compiler(tb)}),
	}
}

// logger returns the Logger that writes the log of n, without the time of its lines.
func (n *node) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(n.log, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}))
}

// begin returns the exchange of r at the end of its onRequestHeaders Phase, with
// its body read.
func (n *node) begin(r *http.Request) *exchange.Request {
	n.tb.Helper()
	x, err := n.read(r)
	n.tb.Cleanup(func() { n.pool.Put(x) })
	if err != nil {
		n.tb.Fatalf("PrepareBody: %v", err)
	}
	return x
}

// read is begin for a caller that puts the exchange back, with the error of a body for
// which the budget has no room. The Route has CEL fields that read the body.
func (n *node) read(r *http.Request) (*exchange.Request, error) {
	x := n.pool.Get()
	x.Begin(r, &exchange.Start{
		Time: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Listener: "public", Scheme: "https", Path: r.URL.Path,
		Limits: snapshot.Limits{MaxRequestBodyBytes: n.limit, MaxResponseBodyBytes: 1 << 20, MaxBufferedBytes: n.budget.Total()},
	})
	x.SetRoute(&snapshot.Route{
		Name: "graph", View: &expr.Route{Name: "graph"}, Protocol: v1alpha1.UpstreamProtocolGraphQL,
		Body: snapshot.BodyNeeds{RequestGate: true, DecodedJSON: true},
	}, nil)
	return x, x.PrepareBody(n.tb.Context())
}

// sent is the request that a leg got, and whether the Node has to read the answer and
// may hedge the leg.
type sent struct {
	method, query, body string
	header              http.Header
	readable            bool
	idempotency         snapshot.Idempotency
}

// legs is the Sender behind a PassThrough: it keeps what a leg would send, and answers
// 200.
type legs struct {
	tb  testing.TB
	got *sent
}

// ForwardTo implements Sender.
func (l *legs) ForwardTo(_ context.Context, o *snapshot.Outbound, to upstream.Target) (*snapshot.UpstreamResponse, error) {
	l.tb.Helper()
	if to != (upstream.Target{}) {
		l.tb.Errorf("the request goes to %+v, want the leg of any other", to)
	}
	rc, err := o.Body.Open()
	if err != nil {
		l.tb.Fatalf("Open: %v", err)
	}
	b, err := io.ReadAll(rc)
	if err != nil {
		l.tb.Fatalf("reading the body: %v", err)
	}
	l.got = &sent{
		method: o.X.Method(), query: o.X.Message().RawQuery(), body: string(b), header: o.X.Header().Clone(), readable: o.Readable, idempotency: o.Idempotency,
	}
	return &snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Body: http.NoBody}, nil
}

// passThrough returns the PassThrough of n's Route with policies, and its legs.
func (n *node) passThrough(policies ...*snapshot.Policy) (*PassThrough, *legs) {
	n.tb.Helper()
	l := &legs{tb: n.tb}
	p, err := NewPassThrough(Config{Forward: l, Policies: policies, Store: n.cache})
	if err != nil {
		n.tb.Fatalf("NewPassThrough: %v", err)
	}
	return p, l
}

// run serves r as the request handler does: Decode, the onRequestBody Phase of
// phases, and Forward. It returns what the leg got, or the response in its place.
func (n *node) run(p *PassThrough, l *legs, r *http.Request, phases ...func(x filter.Exchange) error) (*sent, *filter.Response) {
	n.tb.Helper()
	l.got = nil
	x := n.begin(r)
	x.Enter(nil, phase.OnRequestBody, nil)
	v, refused := p.Decode(n.tb.Context(), x.Exchange())
	if _, ok := v.(*request); ok == (refused != nil) {
		n.tb.Fatalf("Decode = %v and %v, want a request or a refusal", v, refused)
	}
	if refused != nil {
		return nil, refused
	}
	x.SetProtocol(v)
	for _, of := range phases {
		if err := of(x.Exchange()); err != nil {
			return nil, Refusal(x.Exchange().Header()["Accept"], err)
		}
	}
	u, err := p.Forward(n.tb.Context(), x.Outbound())
	if err != nil {
		n.tb.Fatalf("Forward: %v", err)
	}
	if u.Generated != nil {
		if l.got != nil {
			n.tb.Errorf("a leg got %+v of a request that is answered in its place", l.got)
		}
		return nil, u.Generated
	}
	return l.got, nil
}

// arrival returns the client request of a method, a path with a query string and
// a body, as net/http hands it over.
func arrival(method, target, payload string, h http.Header) *http.Request {
	u, err := url.ParseRequestURI(target)
	if err != nil {
		panic(err)
	}
	r := &http.Request{Method: method, URL: u, Host: "api.example.com", Header: http.Header{}, Body: http.NoBody}
	for k, vs := range h {
		r.Header[k] = vs
	}
	if payload != "" {
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(payload)), int64(len(payload))
	}
	return r
}

// post returns the POST of a GraphQL request, and get its GET, whose parameters
// are pairs of a name and a value.
func post(payload string) *http.Request {
	return arrival(http.MethodPost, "/graphql", payload, http.Header{"Content-Type": {"application/json"}})
}

func get(pairs ...string) *http.Request {
	v := url.Values{}
	for pair := range slices.Chunk(pairs, 2) {
		v.Add(pair[0], pair[1])
	}
	return arrival(http.MethodGet, "/graphql?"+v.Encode(), "", nil)
}

// persisted returns the JSON of extensions that name document by its hash.
func persisted(document string) string {
	return `{"persistedQuery":{"version":1,"sha256Hash":"` + gql.Hash(document) + `"}}`
}

// quoted returns s as a JSON string.
func quoted(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// ruled is the Filter of a validation.graphql Policy as this package knows it.
type ruled struct{ rules gql.Rules }

// Handle implements filter.Filter.
func (f ruled) Handle(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
	if err := f.check(x); err != nil {
		return filter.Reply(Refusal(x.Header()["Accept"], err))
	}
	return filter.Next()
}

// Rules implements Ruled.
func (f ruled) Rules() gql.Rules { return f.rules }

// check holds the operation of the request to the rules.
func (f ruled) check(x filter.Exchange) error {
	c, ok := x.Protocol().(gql.Checker)
	if !ok {
		return errNotDecoded
	}
	return c.Check(f.rules)
}

// limits returns the Policy of rs.
func limits(rs gql.Rules) *snapshot.Policy {
	return &snapshot.Policy{
		Name: "limits", Type: v1alpha1.PolicyTypeValidationGraphQL, Class: phase.ClassValidation,
		FailureMode: v1alpha1.FailureModeClosed, Filter: ruled{rs},
	}
}

// wantError checks that res is the GraphQL result of one error, and returns its
// message.
func wantError(tb testing.TB, res *filter.Response, status int, code string) string {
	tb.Helper()
	if res == nil {
		tb.Fatalf("the request is forwarded, want %d with %s", status, code)
	}
	var result struct {
		Data   any
		Errors []struct {
			Message    string
			Extensions struct{ Code string }
		}
	}
	if err := json.Unmarshal(res.Body, &result); err != nil || len(result.Errors) != 1 || result.Data != nil {
		tb.Fatalf("the response %d %s holds %q, want a result with one error", res.Status, res.Code, res.Body)
	}
	recorded := code
	if !strings.HasPrefix(code, "RZ-") {
		recorded = ""
	}
	if got := result.Errors[0].Extensions.Code; res.Status != status || got != code || res.Code != recorded {
		tb.Errorf("the response is %d with %s, recorded as %q, want %d with %s, recorded as %q", res.Status, got, res.Code, status, code, recorded)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		tb.Errorf("Cache-Control is %q, want no-store", got)
	}
	return result.Errors[0].Message
}
