// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"io"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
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
