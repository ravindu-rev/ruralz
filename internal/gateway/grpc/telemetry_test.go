// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// rpcOf returns what a span says of a call: its system, method and status.
func rpcOf(s *handlertest.Span) [3]string {
	return [3]string{s.Attr("rpc.system.name"), s.Attr("rpc.method"), s.Attr("rpc.response.status_code")}
}

// TestTelemetry: what the Node records of a call. Its protocol is grpc whatever its
// client speaks. The status of gRPC stands on its spans and in the access record,
// where one whose client left before any answer is a canceled call, and the HTTP
// status that stands for it in the metrics and on the server span. A call whose
// messages stream is a session, which counts by the status it was answered with, and
// has its messages counted (docs/architecture/10-observability.md "Naming and label
// rules", "Span model" and "Access logs").
func TestTelemetry(t *testing.T) {
	s := serve(t, func(c *mockgrpc.Call) error {
		want := strings.Join(c.Metadata["want"], "")
		for n := 0; ; n++ {
			m, err := c.Recv()
			switch {
			case errors.Is(err, io.EOF):
				return nil
			case err != nil:
				return err
			case want == "nothing":
				return mockgrpc.Status(uint32(transcode.NotFound), "no such item")
			case want == "silence":
				<-c.Context().Done()
				return c.Context().Err()
			case want == "failure" && n > 0:
				return mockgrpc.Status(uint32(transcode.Unavailable), "the shop closes")
			}
			if err := c.Send(m); err != nil {
				return err
			}
		}
	})
	b := cart(t, attached("rule"), s.Addr()).with(policyDoc("rule", "authz.cel", `{rule: '!("deny" in request.headers)'}`, ""))
	pen := item("pen", 2)
	for _, tc := range []struct {
		name, path string
		kind       connect.StreamType
		md         http.Header
		// status is that of gRPC, http the HTTP status that counts, and code the RZ
		// code.
		status         transcode.Code
		http           int
		code, origin   string
		attempts       int
		in, out        int64
		route, session string
	}{
		{name: "a unary call", path: cartPut, kind: unaryKind, http: 200, origin: "upstream", attempts: 1, route: "cart"},
		{name: "a stream", path: cartChat, kind: connect.StreamTypeBidi, http: 200, origin: "upstream", attempts: 1, in: 2, out: 2, route: "cart", session: "grpc"},
		{
			name: "a refusal of the Upstream", path: cartPut, kind: unaryKind, md: http.Header{"Want": {"nothing"}}, status: transcode.NotFound,
			http: 404, origin: "upstream", attempts: 1, route: "cart",
		},
		{
			name: "a refusal of the Node", path: cartPut, kind: unaryKind, md: http.Header{"Deny": {"me"}}, status: transcode.PermissionDenied,
			http: 403, code: "RZ-AUTH-010", origin: "node", route: "cart",
		},
		{
			name: "a stream that fails behind a message", path: cartChat, kind: connect.StreamTypeBidi, md: http.Header{"Want": {"failure"}},
			status: transcode.Unavailable, http: 200, origin: "upstream", attempts: 1, in: 2, out: 1, route: "cart", session: "grpc",
		},
		{
			name: "no Route", path: "/shop.v1.Closed/Put", kind: unaryKind, status: transcode.Unimplemented, http: 404, code: "RZ-RT-001",
			origin: "node", route: "_unmatched",
		},
		{
			name: "a client that leaves", path: cartPut, kind: unaryKind, md: http.Header{"Want": {"silence"}}, status: transcode.Canceled,
			attempts: 1, route: "cart",
		},
	} {
		for _, p := range every() {
			t.Run(fmt.Sprintf("%s in %s", tc.name, p), func(t *testing.T) {
				n := newNode(t, b)
				ctx, leave := context.WithCancel(within(t))
				defer leave()
				msgs := []string{pen}
				if tc.kind == connect.StreamTypeBidi {
					msgs = append(msgs, pen)
				}
				if tc.http == 0 {
					calls := s.Calls()
					go func() {
						for s.Calls() == calls && ctx.Err() == nil {
							time.Sleep(time.Millisecond)
						}
						leave()
					}()
				}
				r := n.plain(2).client(p).call(ctx, tc.path, tc.kind, tc.md, msgs...)
				if r.code != connect.Code(tc.status) {
					t.Fatalf("the call ended with %v, want %v", r, tc.status)
				}

				rec := n.lastRecord()
				endpoint, upstream := "", ""
				if tc.attempts > 0 {
					upstream = "shop"
					if tc.http != 0 {
						// The record names the Endpoint that answered.
						endpoint = s.Addr()
					}
				}
				if rec.Protocol != "grpc" || rec.Status != int(tc.status) || rec.Code != tc.code || rec.Method != http.MethodPost || rec.Path != tc.path ||
					rec.Upstream != upstream || rec.Endpoint != endpoint || rec.Attempts != tc.attempts {
					t.Errorf("the access record is %+v", rec)
				}
				if rec.Messages != (tc.session != "") || rec.MessagesIn != tc.in || rec.MessagesOut != tc.out {
					t.Errorf("the access record counts messages %t, %d in and %d out, want %d and %d", rec.Messages, rec.MessagesIn, rec.MessagesOut, tc.in, tc.out)
				}

				want := [3]string{"grpc", tc.path[1:], tc.status.String()}
				server := n.tracer.Spans("server")
				if len(server) != 1 {
					t.Fatalf("the call has %d server spans, want 1", len(server))
				}
				if got := rpcOf(server[0]); got != want {
					t.Errorf("the server span has %q, want %q", got, want)
				}
				if ended, status, code := server[0].Done(); !ended || status != tc.http || code != tc.code {
					t.Errorf("the server span ended %t with %d %q, want %d %q", ended, status, code, tc.http, tc.code)
				}
				if tc.http == 0 {
					// The attempt was given up, and has no status.
					want[2] = ""
				}
				legs := n.tracer.Spans("upstream")
				if len(legs) != tc.attempts {
					t.Fatalf("the call has %d spans of attempts, want %d", len(legs), tc.attempts)
				}
				for _, leg := range legs {
					if got := rpcOf(leg); got != want || leg.Name != "ruralz.upstream.shop" {
						t.Errorf("the span %s has %q, want %q", leg.Name, got, want)
					}
				}

				m := n.metrics()
				counted, class := 0.0, ""
				if tc.http != 0 {
					counted, class = 1, fmt.Sprintf("%dxx", tc.http/100)
				}
				for _, f := range []struct {
					name   string
					labels []string
				}{
					{"ruralz_http_requests_total", []string{"route", tc.route, "status_class", class}},
					{"ruralz_http_listener_requests_total", []string{"listener", "plain", "protocol", "grpc", "status_class", class, "origin", tc.origin}},
				} {
					if got := m.Sum(f.name, promtext.L(f.labels...)); got != counted {
						t.Errorf("%s with %q is %v, want %v", f.name, f.labels, got, counted)
					}
					if all := m.Sum(f.name, promtext.L()); all != counted {
						t.Errorf("%s counts %v requests, want %v", f.name, all, counted)
					}
				}
				sessions, requests := 0.0, 1.0
				if tc.session != "" {
					sessions, requests = 1, 0
				}
				if got := m.Sum("ruralz_http_session_duration_seconds_count", promtext.L("listener", "plain", "protocol", "grpc")); got != sessions {
					t.Errorf("%v sessions are measured, want %v", got, sessions)
				}
				if got := m.Sum("ruralz_http_request_duration_seconds_count", promtext.L("route", tc.route)); got != requests {
					t.Errorf("%v requests are measured, want %v", got, requests)
				}
			})
		}
	}
}

// TestTranscodedTelemetry: a transcoded request is a request of its version of HTTP in the
// access record, in the metrics and on the server span, with the client's path and the
// HTTP status. Its attempts are calls, whose spans have the method and the gRPC status
// (docs/architecture/10-observability.md "Naming and label rules" and "Span model").
func TestTranscodedTelemetry(t *testing.T) {
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		switch {
		case c.Procedure == storeRead:
			return []byte(httpBody("text/event-stream", "data: a\n\n")), nil
		case string(m) == item("none", 0):
			return nil, mockgrpc.Status(uint32(transcode.NotFound), "no such item")
		default:
			return m, nil
		}
	}))
	b := rest(t, "", s.Addr())
	for _, tc := range []struct {
		name, target string
		status       int
		code, origin string
		// method and rpc are what the span of the one attempt has, "" for no attempt.
		method, rpc string
		events      bool
	}{
		{name: "a reply", target: "/v1/items/pen", status: 200, origin: "upstream", method: storeGet, rpc: "OK"},
		{name: "a status", target: "/v1/items/none", status: 404, origin: "upstream", method: storeGet, rpc: "NOT_FOUND"},
		{name: "a refusal of the Node", target: "/v1/items/pen?color=red", status: 400, code: "RZ-RT-029", origin: "node"},
		{name: "no rule", target: "/v1/orders", status: 404, code: "RZ-RT-001", origin: "node"},
		{name: "a file of events", target: "/v1/files/a", status: 200, origin: "upstream", method: storeRead, rpc: "OK", events: true},
	} {
		for major, protocol := range map[int]string{1: "http1", 2: "http2", 3: "http3"} {
			t.Run(tc.name+" over "+protocol, func(t *testing.T) {
				n := newNode(t, b)
				w, listener := n.plain(major), "plain"
				if major == 3 {
					w, listener = n.secure(major), "secure"
				}
				if a := w.get(t, tc.target, nil); a.status != tc.status {
					t.Fatalf("the answer is %+v, want %d", a, tc.status)
				}
				if tc.events {
					protocol = "sse"
				}
				path, _, _ := strings.Cut(tc.target, "?")
				rec := n.lastRecord()
				want := emit.AccessRecord{Protocol: protocol, Method: http.MethodGet, Path: path, Status: tc.status, Code: tc.code, Route: "rest"}
				attempts := 0
				if tc.method != "" {
					attempts, want.Upstream, want.Endpoint, want.Attempts = 1, "shop", s.Addr(), 1
				}
				got := emit.AccessRecord{
					Protocol: rec.Protocol, Method: rec.Method, Path: rec.Path, Status: rec.Status, Code: rec.Code, Route: rec.Route,
					Upstream: rec.Upstream, Endpoint: rec.Endpoint, Attempts: rec.Attempts, Messages: rec.Messages,
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("the access record is %+v, want %+v", got, want)
				}
				server := n.tracer.Spans("server")
				if len(server) != 1 || rpcOf(server[0]) != [3]string{} {
					t.Fatalf("the request has %d server spans, the first of %q, want one that is of no call", len(server), rpcOf(server[0]))
				}
				if ended, status, code := server[0].Done(); !ended || status != tc.status || code != tc.code {
					t.Errorf("the server span ended %t with %d %q, want %d %q", ended, status, code, tc.status, tc.code)
				}
				legs := n.tracer.Spans("upstream")
				if len(legs) != attempts {
					t.Fatalf("the request has %d spans of attempts, want %d", len(legs), attempts)
				}
				for _, leg := range legs {
					if got, want := rpcOf(leg), [3]string{"grpc", tc.method[1:], tc.rpc}; got != want {
						t.Errorf("the span %s has %q, want %q", leg.Name, got, want)
					}
				}
				m, class := n.metrics(), fmt.Sprintf("%dxx", tc.status/100)
				for _, f := range []struct {
					name   string
					labels []string
					want   float64
				}{
					{"ruralz_http_requests_total", []string{"route", "rest", "status_class", class}, 1},
					{"ruralz_http_listener_requests_total", []string{"listener", listener, "protocol", protocol, "status_class", class, "origin", tc.origin}, 1},
					{"ruralz_upstream_attempts_total", []string{"upstream", "shop", "status_class", class}, float64(attempts)},
				} {
					if got := m.Sum(f.name, promtext.L(f.labels...)); got != f.want {
						t.Errorf("%s with %q is %v, want %v", f.name, f.labels, got, f.want)
					}
					if all := m.Sum(f.name, promtext.L()); all != f.want {
						t.Errorf("%s counts %v, want %v", f.name, all, f.want)
					}
				}
			})
		}
	}
}

// TestReverseTelemetry: a call to an API is a call in the access record, in the metrics and
// on the server span, with the gRPC status that it ends with. Its attempts are requests,
// whose spans and metrics have the HTTP status of the API
// (docs/architecture/10-observability.md "Naming and label rules" and "Span model").
func TestReverseTelemetry(t *testing.T) {
	address := api(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", mediaJSON)
		switch r.URL.Path {
		case "/v1/items/none":
			w.WriteHeader(http.StatusNotFound)
		case "/v1/items/tea":
			w.WriteHeader(http.StatusTeapot)
		case "/v1/items/half":
			_, _ = io.WriteString(w, `{"name":`)
		default:
			_, _ = io.WriteString(w, `{"name":"pen"}`)
		}
	})
	b := calls(t, "", address)
	for _, tc := range []struct {
		name, path, item string
		// status is that of gRPC, http the HTTP status that counts, and api that of the
		// one attempt, 0 for no attempt.
		status       transcode.Code
		http, api    int
		code, origin string
	}{
		{name: "a reply", path: storeGet, item: "pen", http: 200, api: 200, origin: "upstream"},
		{name: "a status", path: storeGet, item: "none", status: transcode.NotFound, http: 404, api: 404, origin: "upstream"},
		{name: "a status that gRPC lacks", path: storeGet, item: "tea", status: transcode.Unknown, http: 500, api: 418, origin: "upstream"},
		{name: "a response that is no reply", path: storeGet, item: "half", status: transcode.Unavailable, http: 502, api: 200, code: "RZ-UP-004", origin: "dependency"},
		{name: "a method without a request", path: storeCount, item: "pen", status: transcode.Unimplemented, http: 404, code: "RZ-RT-001", origin: "node"},
	} {
		for _, p := range every() {
			t.Run(tc.name+" in "+string(p), func(t *testing.T) {
				n := newNode(t, b)
				if r := n.plain(2).client(p).call(within(t), tc.path, unaryKind, nil, item(tc.item, 0)); r.code != connect.Code(tc.status) {
					t.Fatalf("the call ended with %v, want %v", r, tc.status)
				}
				rec := n.lastRecord()
				want := emit.AccessRecord{Protocol: "grpc", Method: http.MethodPost, Path: tc.path, Status: int(tc.status), Code: tc.code, Route: "calls"}
				attempts := 0
				if tc.api != 0 {
					attempts, want.Upstream, want.Endpoint, want.Attempts = 1, "api", address, 1
				}
				got := emit.AccessRecord{
					Protocol: rec.Protocol, Method: rec.Method, Path: rec.Path, Status: rec.Status, Code: rec.Code, Route: rec.Route,
					Upstream: rec.Upstream, Endpoint: rec.Endpoint, Attempts: rec.Attempts, Messages: rec.Messages,
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("the access record is %+v, want %+v", got, want)
				}
				server := n.tracer.Spans("server")
				if len(server) != 1 || rpcOf(server[0]) != [3]string{"grpc", tc.path[1:], tc.status.String()} {
					t.Fatalf("the call has %d server spans, the first of %q", len(server), rpcOf(server[0]))
				}
				if ended, status, code := server[0].Done(); !ended || status != tc.http || code != tc.code {
					t.Errorf("the server span ended %t with %d %q, want %d %q", ended, status, code, tc.http, tc.code)
				}
				legs := n.tracer.Spans("upstream")
				if len(legs) != attempts {
					t.Fatalf("the call has %d spans of attempts, want %d", len(legs), attempts)
				}
				for _, leg := range legs {
					if ended, status, code := leg.Done(); !ended || status != tc.api || code != "" || rpcOf(leg) != [3]string{} {
						t.Errorf("the span %s ended %t with %d %q and has %q, want %d and nothing of a call", leg.Name, ended, status, code, rpcOf(leg), tc.api)
					}
				}
				m, class := n.metrics(), func(status int) string { return fmt.Sprintf("%dxx", status/100) }
				for _, f := range []struct {
					name   string
					labels []string
					want   float64
				}{
					{"ruralz_http_requests_total", []string{"route", "calls", "status_class", class(tc.http)}, 1},
					{"ruralz_http_listener_requests_total", []string{"listener", "plain", "protocol", "grpc", "status_class", class(tc.http), "origin", tc.origin}, 1},
					{"ruralz_upstream_attempts_total", []string{"upstream", "api", "status_class", class(tc.api)}, float64(attempts)},
				} {
					if got := m.Sum(f.name, promtext.L(f.labels...)); got != f.want {
						t.Errorf("%s with %q is %v, want %v", f.name, f.labels, got, f.want)
					}
					if all := m.Sum(f.name, promtext.L()); all != f.want {
						t.Errorf("%s counts %v, want %v", f.name, all, f.want)
					}
				}
			})
		}
	}
}

// TestTraceContext: every attempt carries the trace of the client on, under the span
// of the Node and not that of the client, in the metadata traceparent
// (docs/architecture/10-observability.md "Propagation").
func TestTraceContext(t *testing.T) {
	const trace = "0af7651916cd43dd8448eb211c80319c"
	var got notes
	s := serve(t, func(c *mockgrpc.Call) error {
		got.add(c.Metadata["traceparent"]...)
		return mockgrpc.Status(uint32(transcode.Unavailable), "full")
	})
	b := cart(t, "", s.Addr())
	b.docs[0] = upstreamDoc("shop", described(shopSet(t))+"  retries: {attempts: 1, retryOn: 'response != null'}\n", s.Addr())
	n := newNode(t, b)
	for _, p := range every() {
		n.plain(2).client(p).call(within(t), cartPut, unaryKind, http.Header{"Traceparent": {"00-" + trace + "-b7ad6b7169203331-01"}}, item("pen", 1))
		servers := n.tracer.Spans("server")
		want := fmt.Sprintf("00-%s-%x-01", trace, servers[len(servers)-1].ID)
		if parents := got.take(); !slices.Equal(parents, []string{want, want}) {
			t.Errorf("the attempts of a call in %s carry %q, want %q twice", p, parents, want)
		}
	}
}
