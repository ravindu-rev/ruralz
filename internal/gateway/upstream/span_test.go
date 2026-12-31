// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestLegPhasesUnderAttemptSpan checks that every leg Phase runs under its
// attempt's ruralz.upstream span, so upstream-scoped Policies are children
// of their leg's span (docs/architecture/10-observability.md "Span
// model"): onUpstreamResponseHeaders of an attempt that failed without a
// response, after the attempt's context ended, and onUpstreamResponseBody,
// which runs on the leg context, as much as onUpstreamRequest. The span
// stays open until the Phase ends, even when the body Phase reads the body
// to its end and so ends the rest of the attempt, and ends once.
func TestLegPhasesUnderAttemptSpan(t *testing.T) {
	srv := newServer(t, status(http.StatusOK, "ok"))
	const refused = "127.0.0.1:1"
	f := newFixture(t, refused)
	s := f.compile(nil, Config{Upstream: newUpstream("orders", refused, srv.addr)})
	h := &hooks{onBody: func(leg *filter.Leg) *filter.Response {
		if _, err := io.ReadAll(leg.Response.Body); err != nil {
			t.Errorf("read the body in onUpstreamResponseBody: %v", err)
		}
		return nil
	}}
	r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), h), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	want := []string{"request 1 under 1", "headers 1 under 1", "request 2 under 2", "headers 2 under 2", "body 2 under 2"}
	if got := h.listUnder(); !slices.Equal(got, want) {
		t.Errorf("leg Phases under spans = %q, want %q", got, want)
	}
	// The body Phase read the body to its end, so the second attempt's
	// span ended with the Phase.
	spans := f.tracer.list()
	if len(spans) != 2 || spans[0].attrs.Attempt != 1 || spans[0].errType != "connect" || spans[1].attrs.Attempt != 2 || spans[1].status != http.StatusOK {
		t.Errorf("ended spans = %+v, want attempt 1 with error connect, then attempt 2 with 200", spans)
	}
	readAll(t, r)
	if n := len(f.tracer.list()); n != 2 {
		t.Errorf("%d spans ended once the body closed, want 2", n)
	}
}

// TestLegBodyPhaseKeepsOpenAttemptSpan checks that a body Phase that does
// not read the body leaves the attempt's span open until the body ends.
func TestLegBodyPhaseKeepsOpenAttemptSpan(t *testing.T) {
	srv := newServer(t, status(http.StatusOK, "ok"))
	f := newFixture(t)
	s := f.compile(nil, Config{Upstream: newUpstream("orders", srv.addr)})
	h := &hooks{}
	r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), h), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if got, want := h.listUnder(), []string{"request 1 under 1", "headers 1 under 1", "body 1 under 1"}; !slices.Equal(got, want) {
		t.Errorf("leg Phases under spans = %q, want %q", got, want)
	}
	if n := len(f.tracer.list()); n != 0 {
		t.Errorf("%d spans ended while the body is open, want 0", n)
	}
	if body := readAll(t, r); body != "ok" {
		t.Errorf("body = %q, want ok", body)
	}
	if spans := f.tracer.list(); len(spans) != 1 || spans[0].status != http.StatusOK {
		t.Errorf("ended spans = %+v, want the attempt's with 200", spans)
	}
}

// TestLegParkedResponseBodyPhaseUnderItsSpan checks that the parked
// response a retry could not replace (here the bulkhead fills during the
// Retry-After delay) runs onUpstreamResponseBody under its own attempt's
// span (docs/architecture/10-observability.md "Span model").
func TestLegParkedResponseBodyPhaseUnderItsSpan(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	var n atomic.Int32
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "first")
			return
		}
		blocking(release)(w, r)
	})
	f := newFixture(t)
	u := newUpstream("orders", srv.addr)
	u.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr[int32](1), MaxPendingRequests: ptr[int32](0)}
	s := f.compile(nil, Config{Upstream: u})
	up := f.upstream(s, "orders")
	h := &hooks{}
	ch := goLeg(t.Context(), up, outbound(exchange(http.MethodGet, "/"), h))
	sleeping(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	other := goLeg(ctx, up, outbound(exchange(http.MethodGet, "/"), nil))
	waitFor(t, "the other leg", func() bool { return srv.hits.Load() == 2 })
	f.clk.Advance(time.Second)
	res := await(t, ch)
	if res.err != nil {
		t.Fatalf("Leg: %v", res.err)
	}
	if body := readAll(t, res.r); res.r.Status != http.StatusServiceUnavailable || body != "first" {
		t.Errorf("Leg = %d %q, want the parked 503 first", res.r.Status, body)
	}
	if got, want := h.listUnder(), []string{"request 1 under 1", "headers 1 under 1", "body 1 under 1"}; !slices.Equal(got, want) {
		t.Errorf("leg Phases under spans = %q, want %q", got, want)
	}
	cancel()
	await(t, other)
}

// named is an operation with this name (snapshot.Described).
type named string

// Describe implements snapshot.Described.
func (n named) Describe(s emit.Span) { s.SetAttr("operation", slog.StringValue(string(n))) }

// TestLegSpansOfAnOperation checks that the span of every attempt says which operation of a
// session its leg is for (docs/architecture/10-observability.md "Span model"): of a request and
// of what opens a subscription, over either transport, of an attempt that gets no response and
// of the retry behind it, of a request to a subgraph, and of one that a Policy answers. The
// span of any other leg says nothing.
func TestLegSpansOfAnOperation(t *testing.T) {
	const refused = "127.0.0.1:1"
	fine, busy := status(http.StatusOK, "{}"), status(http.StatusServiceUnavailable, "busy")
	opens := switching(func(h http.Header) { h[handshake.FieldProtocol] = []string{handshake.GraphQL} }, nil)
	// inTurn is busy for the first of every two requests. Two services would answer in the
	// order of their ports.
	var requests atomic.Int32
	inTurn := func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1)%2 == 1 {
			busy(w, r)
			return
		}
		opens(w, r)
	}
	streams := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: complete\ndata:\n\n")
	}
	asking := func(t *testing.T, h snapshot.LegHooks) *snapshot.Outbound {
		t.Helper()
		o := outbound(exchange(http.MethodPost, "/graphql"), h)
		o.Body, o.Own = gatedBody(t, `{"query":"{me}"}`), true
		return o
	}
	for _, tt := range []struct {
		name string
		// services answer the attempts, nil for one that nobody answers for.
		services []http.HandlerFunc
		how      v1alpha1.GraphQLSubscriptions
		outbound func(*testing.T, snapshot.LegHooks) *snapshot.Outbound
		to       Target
		answer   *filter.Response
		// attempts are how they end: with a status, or with an error.
		attempts []string
	}{
		{name: "a request", services: []http.HandlerFunc{fine}, outbound: asking, attempts: []string{"200"}},
		{name: "a request to a subgraph", services: []http.HandlerFunc{fine}, outbound: asking, to: Target{Step: "books"}, attempts: []string{"200"}},
		{name: "a request that is sent again", services: []http.HandlerFunc{nil, fine}, outbound: asking, attempts: []string{"connect", "200"}},
		{
			name: "a request that a Policy answers", services: []http.HandlerFunc{fine}, outbound: asking,
			answer: &filter.Response{Status: http.StatusForbidden}, attempts: []string{"403"},
		},
		{name: "a connection for a subscription", services: []http.HandlerFunc{opens}, outbound: subscribing, to: subscription(), attempts: []string{"101"}},
		{name: "a connection that is opened again", services: []http.HandlerFunc{inTurn}, outbound: subscribing, to: subscription(), attempts: []string{"503", "101"}},
		{
			name: "an event stream", services: []http.HandlerFunc{streams}, how: v1alpha1.GraphQLSubscriptionsSSE,
			outbound: subscribing, to: subscription(), attempts: []string{"200"},
		},
		{
			name: "an event stream that is asked for again", services: []http.HandlerFunc{nil, streams}, how: v1alpha1.GraphQLSubscriptionsSSE,
			outbound: subscribing, to: subscription(), attempts: []string{"connect", "200"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var addrs []string
			for _, h := range tt.services {
				if h == nil {
					addrs = append(addrs, refused)
					continue
				}
				addrs = append(addrs, newServer(t, h).addr)
			}
			u := graphQLUpstream(tt.how, addrs...)
			u.Spec.Retries = nil
			for _, of := range []snapshot.Described{named("Mine"), nil} {
				f := newFixture(t, refused)
				o := tt.outbound(t, &hooks{onRequest: func(*filter.Leg) *filter.Response { return tt.answer }})
				var want []string
				if o.Operation = of; of != nil {
					want = []string{"operation Mine"}
				}
				r, err := f.upstream(f.compile(nil, Config{Upstream: u}), "reviews").Leg(t.Context(), o, tt.to)
				if err != nil {
					t.Fatalf("Leg: %v", err)
				}
				if r.Body != nil {
					_ = r.Body.Close()
				}
				var attempts []string
				for _, s := range f.tracer.list() {
					end := s.errType
					if end == "" {
						end = strconv.Itoa(s.status)
					}
					attempts = append(attempts, end)
					if !slices.Equal(s.says, want) || s.attrs.Step != tt.to.Step {
						t.Errorf("the span of attempt %d for step %q says %q, want %q for step %q", s.attrs.Attempt, s.attrs.Step, s.says, want, tt.to.Step)
					}
				}
				if !slices.Equal(attempts, tt.attempts) {
					t.Errorf("the attempts ended with %q, want %q", attempts, tt.attempts)
				}
			}
		})
	}
}
