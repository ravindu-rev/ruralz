// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// TestTranscodedRetries: retryOn has the method of the client's request, so by default a
// call without a level goes out again after UNAVAILABLE when that is one to repeat
// (TestRepeatedCalls has those with a level), and the HTTP status that the gRPC status
// becomes, with that beside it. Every attempt carries the message
// (docs/architecture/09-traffic-management-and-resilience.md "Retries").
func TestTranscodedRetries(t *testing.T) {
	var got notes
	s := serve(t, mockgrpc.Unary(func(c *mockgrpc.Call, m []byte) ([]byte, error) {
		got.add(c.Procedure + " " + string(m))
		var code uint32
		if _, err := fmt.Sscan(c.Metadata["want"][0], &code); err != nil {
			return nil, err
		}
		return nil, mockgrpc.Status(code, "no")
	}))
	const conflict, aborted = `response != null && response.status == 409`, `response != null && "grpc-status" in response.headers && response.headers["grpc-status"] == "10"`
	for _, tc := range []struct {
		retryOn        string
		method, target string
		code           transcode.Code
		attempts       int
	}{
		{"", http.MethodGet, "/v1/items/pen", transcode.Unavailable, 2},
		{"", http.MethodHead, "/v1/items/pen", transcode.Unavailable, 2},
		{"", http.MethodPut, "/v1/items/pen", transcode.Unavailable, 2},
		{"", http.MethodDelete, "/v1/items/pen", transcode.Unavailable, 2},
		{"", http.MethodPost, "/v1/items", transcode.Unavailable, 1},
		{"", http.MethodPatch, "/v1/items/pen/parts", transcode.Unavailable, 1},
		{"", http.MethodGet, "/v1/items/pen", transcode.DeadlineExceeded, 1},
		{"", http.MethodGet, "/v1/items/pen", transcode.Internal, 1},
		{conflict, http.MethodPost, "/v1/items", transcode.Aborted, 2},
		{conflict, http.MethodPost, "/v1/items", transcode.AlreadyExists, 2},
		{conflict, http.MethodPost, "/v1/items", transcode.NotFound, 1},
		{aborted, http.MethodPost, "/v1/items", transcode.Aborted, 2},
		{aborted, http.MethodPost, "/v1/items", transcode.AlreadyExists, 1},
	} {
		t.Run(fmt.Sprintf("%s %v by %q", tc.method, tc.code, tc.retryOn), func(t *testing.T) {
			retries := "  retries: {attempts: 1}\n"
			if tc.retryOn != "" {
				retries = "  retries: {attempts: 1, retryOn: '" + tc.retryOn + "'}\n"
			}
			b := rest(t, "", s.Addr())
			b.docs[0] = upstreamDoc("shop", described(storeOf(t, storeProto))+retries, s.Addr())
			n := newNode(t, b)
			h := http.Header{"Want": {fmt.Sprint(uint32(tc.code))}}
			body := ""
			if tc.method == http.MethodPost {
				h.Set("Content-Type", mediaJSON)
				body = `{"name":"pen"}`
			}
			a := n.plain(1).send(t, tc.method, tc.target, strings.NewReader(body), h)
			want := fmt.Sprintf(`{"code":%d,"message":"no"}`, tc.code)
			if tc.method == http.MethodHead {
				want = ""
			}
			if a.status != tc.code.HTTPStatus() || a.body != want {
				t.Errorf("the answer is %+v, want %d with %s", a, tc.code.HTTPStatus(), want)
			}
			if r := n.lastRecord(); r.Attempts != tc.attempts || r.Endpoint != s.Addr() {
				t.Errorf("the access record has %d attempts, the last at %s, want %d at %s", r.Attempts, r.Endpoint, tc.attempts, s.Addr())
			}
			g := got.take()
			if len(g) != tc.attempts || len(slices.Compact(slices.Clone(g))) != 1 || !strings.HasSuffix(g[0], item("pen", 0)) {
				t.Errorf("the Upstream got %q, want one call %d times", g, tc.attempts)
			}
		})
	}
}

// TestTranscodedFailures: failureWhen has the HTTP status that the gRPC status of a call
// becomes, so the breaker opens after UNAVAILABLE by default, and after any other status
// that the Upstream names (docs/architecture/09-traffic-management-and-resilience.md
// "Circuit breakers").
func TestTranscodedFailures(t *testing.T) {
	for _, tc := range []struct {
		failureWhen string
		code        transcode.Code
		opens       bool
	}{
		{"", transcode.Unavailable, true},
		{"", transcode.DeadlineExceeded, true},
		{"", transcode.NotFound, false},
		{"response != null && response.status == 404", transcode.NotFound, true},
		{"response != null && response.status == 404", transcode.Unavailable, false},
	} {
		t.Run(fmt.Sprintf("%v by %q", tc.code, tc.failureWhen), func(t *testing.T) {
			s := serve(t, mockgrpc.Unary(func(*mockgrpc.Call, []byte) ([]byte, error) { return nil, mockgrpc.Status(uint32(tc.code), "no") }))
			breaker := "  retries: {attempts: 0}\n"
			if tc.failureWhen != "" {
				breaker += "  circuitBreaker: {failureWhen: '" + tc.failureWhen + "'}\n"
			}
			b := rest(t, "", s.Addr())
			b.docs[0] = upstreamDoc("shop", described(storeOf(t, storeProto))+breaker, s.Addr())
			n := newNode(t, b)
			w := n.plain(1)
			// The breaker decides by the 20 last calls at the least.
			for i := range 20 {
				if a := w.get(t, "/v1/items/pen", nil); a.status != tc.code.HTTPStatus() {
					t.Fatalf("answer %d is %+v, want %d", i, a, tc.code.HTTPStatus())
				}
			}
			calls := s.Calls()
			a := w.get(t, "/v1/items/pen", nil)
			if opened := a.status == http.StatusServiceUnavailable && s.Calls() == calls; opened != tc.opens {
				t.Fatalf("the answer after that is %+v with %d calls of the Upstream, want an open breaker: %t", a, s.Calls()-calls, tc.opens)
			}
			if tc.opens {
				if d := a.problem(t); d.Code != "RZ-UP-005" {
					t.Errorf("the answer of an open breaker is %s", d.Code)
				}
			}
		})
	}
}
