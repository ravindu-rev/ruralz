// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of the legs that open a subscription at a graphql Upstream
// (docs/architecture/07-multi-protocol.md "Subscriptions"): a socket of its own,
// or a request like any other, as graphql.subscriptions says.

// opening is the request that opens a subscription.
const opening = `{"query":"subscription{reviews{id}}"}`

// graphQLUpstream returns a graphql Upstream named reviews without retries,
// whose subscriptions are how, or the default for "".
func graphQLUpstream(how v1alpha1.GraphQLSubscriptions, addrs ...string) *v1alpha1.Upstream {
	u := newUpstream("reviews", addrs...)
	u.Spec.Protocol = v1alpha1.UpstreamProtocolGraphQL
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
	if how != "" {
		u.Spec.GraphQL = &v1alpha1.UpstreamGraphQL{Subscriptions: &how}
	}
	return u
}

// subscribing returns the Outbound of the POST that opens a subscription, which
// the Node has worded.
func subscribing(t *testing.T, h snapshot.LegHooks) *snapshot.Outbound {
	t.Helper()
	x := exchange(http.MethodPost, "/graphql")
	x.Hdr["Content-Type"] = []string{"application/json"}
	x.Hdr["Content-Length"] = []string{"37"}
	x.Hdr["Accept"] = []string{"text/event-stream"}
	x.Hdr["X-Tenant"] = []string{"acme"}
	o := outbound(x, h)
	o.Body, o.Own, o.Readable = gatedBody(t, opening), true, true
	return o
}

// subscription is the Target of a leg that opens a subscription.
func subscription() Target { return Target{Subscription: true} }

// TestSubscriptionSocket checks the leg of a subscription at an Upstream whose
// graphql.subscriptions is websocket, which it is by default: whatever the
// httpVersion of its requests, each attempt opens a connection over HTTP/1.1
// that speaks graphql-transport-ws, by a GET without anything that speaks of the
// POST it stands for, and the leg returns the connection, whose attempt lasts
// until it is closed.
func TestSubscriptionSocket(t *testing.T) {
	for name, how := range map[string]v1alpha1.GraphQLSubscriptions{"by default": "", "by its name": v1alpha1.GraphQLSubscriptionsWebSocket} {
		t.Run(name, func(t *testing.T) {
			eachVersion(t, nil, func(t *testing.T, v version) {
				h := switching(func(h http.Header) { h[handshake.FieldProtocol] = []string{handshake.GraphQL} }, echo)
				srv := newServer(t, h)
				u, secrets := graphQLUpstream(how, srv.addr), secretStore(nil)
				if v.tls {
					srv = newTLSServer(t, h)
					u, secrets = graphQLUpstream(how, srv.addr), caStore(srv.Server)
					u.Spec.TLS = &v1alpha1.UpstreamTLS{CACertificate: secretValue(caRef())}
				}
				u.Spec.HTTPVersion = ptr(v.value)
				f, met := newFixture(t), newMetrics()
				up := f.upstream(f.compile(secrets, Config{Upstream: u, Metrics: met.m}), "reviews")
				hk := &hooks{}
				r, err := up.Leg(t.Context(), subscribing(t, hk), subscription())
				c := switchedOf(t, r, err)
				roundTrip(t, c)
				got := srv.last()
				if got.Method != http.MethodGet || got.ProtoMajor != 1 || (got.TLS != nil) != v.tls || got.URL.Path != "/graphql" || got.ContentLength != 0 {
					t.Errorf("the attempt sent %s %s over %s with %d bytes, want a GET over HTTP/1.1 without content", got.Method, got.URL, got.Proto, got.ContentLength)
				}
				for field, want := range map[string][]string{
					handshake.FieldConnection: {"Upgrade"},
					handshake.FieldUpgrade:    {"websocket"},
					handshake.FieldProtocol:   {"graphql-transport-ws"},
					handshake.FieldExtensions: nil,
					"Content-Type":            nil,
					"Accept":                  nil,
					"Accept-Encoding":         nil,
					"X-Tenant":                {"acme"},
					"Traceparent":             {injected},
					"X-Forwarded-For":         {"203.0.113.7"},
				} {
					if have := got.Header[field]; !slices.Equal(have, want) {
						t.Errorf("%s = %q, want %q", field, have, want)
					}
				}
				if want := []string{`begin reviews ""`, "bodiless 1 " + srv.addr, "request 1 " + srv.addr, "headers 1 101", "end"}; !slices.Equal(hk.list(), want) {
					t.Errorf("leg Phases = %q, want %q", hk.list(), want)
				}
				if b := hk.legs[0].Body; b == nil || len(b) != 0 || hk.legs[0].Request.GetBody != nil {
					t.Errorf("a Policy sees the body %q of the handshake, want an empty one", b)
				}
				if n := up.rt.res.Bulkhead().InFlight(); n != 1 {
					t.Errorf("%d slots while the connection is open, want 1", n)
				}
				_ = c.Close()
				if n, active := up.rt.res.Bulkhead().InFlight(), met.pool[emit.PoolActive].get(); n != 0 || active != 0 {
					t.Errorf("%d slots and %d connections after its end, want none", n, active)
				}
			})
		})
	}
}

// TestSubscriptionStream checks the leg of a subscription at an Upstream whose
// graphql.subscriptions is sse: a POST with the request and its media types, over
// the httpVersion and on the pool of every other request, whose answer passes no
// onUpstreamResponseBody.
func TestSubscriptionStream(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		var body atomic.Value
		e := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			body.Store(string(b))
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: complete\ndata:\n\n")
		}, endpointOptions{})
		u := e.upstream()
		u.Metadata.Name, u.Spec.Protocol = "reviews", v1alpha1.UpstreamProtocolGraphQL
		u.Spec.GraphQL = &v1alpha1.UpstreamGraphQL{Subscriptions: ptr(v1alpha1.GraphQLSubscriptionsSSE)}
		f := newFixture(t)
		up := f.upstream(f.compile(e.secrets(), Config{Upstream: u}), "reviews")
		if up.sockets != nil || up.socketTLS != nil || len(up.rt.tls) != 1 {
			t.Errorf("the Upstream has %d sets of pools and the handshake %v, want the pools of its requests alone", len(up.rt.tls), up.sockets)
		}
		hk := &hooks{}
		r, err := up.Leg(t.Context(), subscribing(t, hk), subscription())
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		if got := readAll(t, r); got != "event: complete\ndata:\n\n" || r.Status != http.StatusOK {
			t.Errorf("Leg = %d %q, want the stream", r.Status, got)
		}
		got := e.last()
		if b, _ := body.Load().(string); got.Method != http.MethodPost || got.Proto != v.proto || b != opening {
			t.Errorf("the attempt sent %s over %s with %q, want the request over %s", got.Method, got.Proto, b, v.proto)
		}
		if h := got.Header; h.Get("Accept") != "text/event-stream" || h.Get("Content-Type") != "application/json" || h.Get("Accept-Encoding") != "identity" || h[handshake.FieldUpgrade] != nil {
			t.Errorf("the attempt sent the header %v", h)
		}
		if want := []string{`begin reviews ""`, "bodiless 1 " + e.addr, "request 1 " + e.addr, "headers 1 200", "end"}; !slices.Equal(hk.list(), want) {
			t.Errorf("leg Phases = %q, want %q", hk.list(), want)
		}
		if b := hk.legs[0].Body; string(b) != opening {
			t.Errorf("a Policy sees the body %q, want the request", b)
		}
	})
}

// TestSubscriptionSocketSpeaksGraphQL checks that a connection which an Endpoint
// opens without choosing the subprotocol, or with another one, is none: its
// attempt fails as a connection error, and the connection is closed.
func TestSubscriptionSocketSpeaksGraphQL(t *testing.T) {
	for name, chosen := range map[string][]string{"none": nil, "an empty one": {""}, "the legacy one": {"graphql-ws"}} {
		t.Run(name, func(t *testing.T) {
			closed := make(chan struct{})
			srv := newServer(t, switching(func(h http.Header) { h[handshake.FieldProtocol] = chosen }, func(c io.ReadWriteCloser) {
				defer close(closed)
				_, _ = io.Copy(io.Discard, c)
			}))
			f := newFixture(t)
			up := f.upstream(f.compile(nil, Config{Upstream: graphQLUpstream("", srv.addr)}), "reviews")
			_, err := up.Leg(t.Context(), subscribing(t, nil), subscription())
			wantLegError(t, err, "RZ-UP-004", resilience.KindReset)
			signaled(t, "the end of the connection", closed)
			if n := up.rt.res.Bulkhead().InFlight(); n != 0 {
				t.Errorf("%d slots after the attempt, want none", n)
			}
		})
	}
}

// TestSubscriptionAnswered checks that a service which answers the handshake with a
// success and opens no connection has not answered the operation, which was never
// sent: the attempt fails as one that found no connection.
func TestSubscriptionAnswered(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusNoContent, http.StatusPartialContent} {
		srv := newServer(t, status(code, ""))
		f := newFixture(t)
		up := f.upstream(f.compile(nil, Config{Upstream: graphQLUpstream("", srv.addr)}), "reviews")
		_, err := up.Leg(t.Context(), subscribing(t, nil), subscription())
		wantLegError(t, err, "RZ-UP-004", resilience.KindReset)
		if n := up.rt.res.Bulkhead().InFlight(); n != 0 {
			t.Errorf("%d: %d slots after the attempt, want none", code, n)
		}
	}
}

// TestSubscriptionRefused checks that a service which answers the handshake with
// something else than a 101 has its answer returned, without the body Phase.
func TestSubscriptionRefused(t *testing.T) {
	srv := newServer(t, status(http.StatusBadRequest, "no subscriptions here"))
	f := newFixture(t)
	up := f.upstream(f.compile(nil, Config{Upstream: graphQLUpstream("", srv.addr)}), "reviews")
	hk := &hooks{}
	r, err := up.Leg(t.Context(), subscribing(t, hk), subscription())
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if got := readAll(t, r); r.Status != http.StatusBadRequest || got != "no subscriptions here" {
		t.Errorf("Leg = %d %q, want the answer of the service", r.Status, got)
	}
	if slices.Contains(hk.list(), "body 400") {
		t.Errorf("leg Phases = %q, want none for the body", hk.list())
	}
}

// TestSubscriptionBodiless checks what a Policy that reads the body of an answer means
// for a leg: one that opens a subscription asks it once, before it sends anything, and
// ends with its refusal, for which the Upstream answers in no way. Any other leg has
// such a Policy read its answer.
func TestSubscriptionBodiless(t *testing.T) {
	refusal := &filter.Response{Status: http.StatusBadGateway, Code: "RZ-RT-012"}
	for name, tt := range map[string]struct {
		how    v1alpha1.GraphQLSubscriptions
		target Target
		refuse bool
		// phases are those that run, with the address of the Endpoint for %s.
		phases []string
	}{
		"refused at a websocket Upstream": {
			how: v1alpha1.GraphQLSubscriptionsWebSocket, target: subscription(), refuse: true,
			phases: []string{`begin reviews ""`, "bodiless 1 %s", "end"},
		},
		"refused at an sse Upstream": {
			how: v1alpha1.GraphQLSubscriptionsSSE, target: subscription(), refuse: true,
			phases: []string{`begin reviews ""`, "bodiless 1 %s", "end"},
		},
		"goes on": {
			how: v1alpha1.GraphQLSubscriptionsSSE, target: subscription(),
			phases: []string{`begin reviews ""`, "bodiless 1 %s", "request 1 %s", "headers 1 200", "end"},
		},
		"a query": {
			how: v1alpha1.GraphQLSubscriptionsSSE, refuse: true,
			phases: []string{`begin reviews ""`, "request 1 %s", "headers 1 200", "body 200", "end"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newServer(t, status(http.StatusOK, `{"data":{}}`))
			f, met := newFixture(t), newMetrics()
			u := graphQLUpstream(tt.how, srv.addr)
			u.Spec.Retries = nil
			up := f.upstream(f.compile(nil, Config{Upstream: u, Metrics: met.m}), "reviews")
			hk := &hooks{}
			if tt.refuse {
				hk.onBodiless = func(*filter.Leg) *filter.Response { return refusal }
			}
			r, err := up.Leg(t.Context(), subscribing(t, hk), tt.target)
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			refused := r.Generated == refusal && r.Status == http.StatusBadGateway
			if want := tt.refuse && tt.target.Subscription; refused != want || srv.hits.Load() == 0 != want {
				t.Errorf("Leg = %+v with %d requests, want a refusal without any: %t", r, srv.hits.Load(), want)
			}
			if !refused {
				readAll(t, r)
			}
			phases := make([]string, len(tt.phases))
			for i, p := range tt.phases {
				phases[i] = strings.ReplaceAll(p, "%s", srv.addr)
			}
			if !slices.Equal(hk.list(), phases) {
				t.Errorf("leg Phases = %q, want %q", hk.list(), phases)
			}
			if n := up.rt.res.Bulkhead().InFlight(); n != 0 || refused && len(met.attempts.list()) != 0 {
				t.Errorf("%d slots and the attempts %v are left, want none", n, met.attempts.list())
			}
		})
	}
}

// TestSubscriptionSocketRetry checks that the handshake of a subscription is
// retried as the GET that it is, and that a Policy which signs sees it.
func TestSubscriptionSocketRetry(t *testing.T) {
	bad, good := inOrder(t, status(http.StatusServiceUnavailable, "busy"),
		switching(func(h http.Header) { h[handshake.FieldProtocol] = []string{handshake.GraphQL} }, echo))
	f := newFixture(t)
	u := graphQLUpstream("", bad.addr, good.addr)
	u.Spec.Retries = nil
	up := f.upstream(f.compile(nil, Config{Upstream: u}), "reviews")
	var signed []string
	hk := &hooks{onSign: func(leg *filter.Leg) *filter.Response {
		signed = append(signed, leg.Request.Method+" "+leg.Request.Header.Get(handshake.FieldProtocol)+" "+string(leg.Body))
		return nil
	}}
	r, err := up.Leg(t.Context(), subscribing(t, hk), subscription())
	roundTrip(t, switchedOf(t, r, err))
	if r.Attempts != 2 || r.Endpoint != good.addr {
		t.Errorf("the leg ended at %s after %d attempts, want the second", r.Endpoint, r.Attempts)
	}
	if want := []string{"GET graphql-transport-ws ", "GET graphql-transport-ws "}; !slices.Equal(signed, want) {
		t.Errorf("a signer saw %q, want %q", signed, want)
	}
	if n := strings.Count(strings.Join(hk.list(), "\n"), "bodiless"); n != 1 {
		t.Errorf("the Policies that read a body were asked %d times, want once for the leg", n)
	}
}

// TestSubscriptionPools checks that the connections of subscriptions come from
// pools beside those of the requests, which a Hot Reload keeps as it keeps those,
// and that a Revision whose subscriptions are event streams has none.
func TestSubscriptionPools(t *testing.T) {
	srv := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			switching(func(h http.Header) { h[handshake.FieldProtocol] = []string{handshake.GraphQL} }, echo)(w, r)
			return
		}
		_, _ = io.WriteString(w, r.Proto) //nolint:gosec // G705: the answer of a test's server.
	})
	f := newFixture(t)
	config := func(how v1alpha1.GraphQLSubscriptions) Config {
		u := graphQLUpstream(how, srv.addr)
		u.Spec.TLS = &v1alpha1.UpstreamTLS{CACertificate: secretValue(caRef())}
		return Config{Upstream: u}
	}
	first := f.compile(caStore(srv.Server), config(""))
	up := f.upstream(first, "reviews")
	r, err := up.Leg(t.Context(), subscribing(t, nil), subscription())
	c := switchedOf(t, r, err)
	r, err = up.Leg(t.Context(), subscribing(t, nil), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if got := readAll(t, r); got != "HTTP/2.0" {
		t.Errorf("a request beside the subscription went over %s, want HTTP/2.0", got)
	}

	second := f.compile(caStore(srv.Server), config(v1alpha1.GraphQLSubscriptionsWebSocket))
	kept := f.upstream(second, "reviews")
	if kept.rt != up.rt || kept.tls != up.tls || kept.socketTLS != up.socketTLS || kept.socketTLS.refs != 2 {
		t.Error("a Hot Reload that changes nothing has other pools")
	}
	_ = first.Close()
	third := f.compile(caStore(srv.Server), config(v1alpha1.GraphQLSubscriptionsSSE))
	_ = second.Close()
	if last := f.upstream(third, "reviews"); last.socketTLS != nil || len(last.rt.tls) != 1 {
		t.Errorf("%d sets of pools once the subscriptions are event streams, want those of the requests alone", len(last.rt.tls))
	}
	// The open connection outlives its pool.
	roundTrip(t, c)
}

// TestSubscriptionTLSFails checks that a certificate which does not load is
// refused for an Upstream with sockets as for any other, with nothing left
// behind.
func TestSubscriptionTLSFails(t *testing.T) {
	f := newFixture(t)
	u := graphQLUpstream("", "127.0.0.1:1")
	u.Spec.TLS = &v1alpha1.UpstreamTLS{CACertificate: secretValue(caRef())}
	_, err := f.m.Compile(t.Context(), Input{Upstreams: []Config{{Upstream: u}}, Secrets: secretStore{caRef(): []byte("no certificate")}})
	if err == nil || errors.Is(err, errNoExchange) || len(f.m.runtimes) != 0 {
		t.Errorf("Compile = %v with %d runtimes left, want an error and none", err, len(f.m.runtimes))
	}
}
