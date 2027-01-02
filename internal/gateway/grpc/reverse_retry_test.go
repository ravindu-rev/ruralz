// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
)

// TestReverseRetries: retryOn has the call as its request, which is a POST unless it came
// as a Connect GET, and the response of the API with its own HTTP status. By default a POST
// goes out again by the level of its method, which these have not (TestRepeatedCalls).
// Every attempt carries the same request
// (docs/architecture/09-traffic-management-and-resilience.md "Retries").
func TestReverseRetries(t *testing.T) {
	var got notes
	address := api(t, func(w http.ResponseWriter, r *http.Request) {
		got.request(t, r)
		var status int
		if _, err := fmt.Sscan(r.Header.Get("Want"), &status); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
	})
	const pen = `{"name":"pen","count":"7"}`
	for _, tc := range []struct {
		name, retryOn string
		// path is that of a call that the client posts, or "" for a Connect GET.
		path     string
		status   int
		attempts int
	}{
		{"a POST by default", "", storeSet, 503, 1},
		{"a GET by default", "", "", 503, 2},
		{"a GET after another status by default", "", "", 502, 1},
		{"the status of the API", `response != null && response.status == 418`, storeSet, 418, 2},
		{"the status that it becomes", `response != null && response.status == 500`, storeSet, 418, 1},
		{"the method of the call", `response != null && request.method == "POST"`, storeSet, 503, 2},
		{"the method of its request", `response != null && request.method == "PUT"`, storeSet, 503, 1},
		{"the path of the call", `response != null && request.path == "` + storeSet + `"`, storeSet, 503, 2},
		{"a success", `response != null && response.status == 204`, storeSet, 204, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retries := "  retries: {attempts: 1}\n"
			if tc.retryOn != "" {
				retries = "  retries: {attempts: 1, retryOn: '" + tc.retryOn + "'}\n"
			}
			b := calls(t, "")
			b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+retries, address)
			n := newNode(t, b)
			code := transcode.CodeFromHTTP(tc.status)
			want := http.Header{"Want": {fmt.Sprint(tc.status)}}
			request := []string{"PUT /v1/items/pen", mediaJSON, `{"count":"7"}`}
			if tc.path == "" {
				a := n.plain(1).get(t, getPath(storeGet, "json", pen), want)
				if c, _, _ := a.ended(t, connectRPC, true); c != connect.Code(code) {
					t.Errorf("the call ended with %+v, want %v", a, code)
				}
				request = []string{"GET /v1/items/pen?count=7", "", ""}
			} else {
				r := n.plain(2).client(connectRPC).json().call(within(t), tc.path, unaryKind, want, pen)
				if r.code != connect.Code(code) {
					t.Errorf("the call ended with %v, want %v", r, code)
				}
			}
			if r := n.lastRecord(); r.Attempts != tc.attempts || r.Endpoint != address || r.Status != int(code) {
				t.Errorf("the access record has %d attempts, the last at %s, and the status %d, want %d at %s and %d", r.Attempts, r.Endpoint, r.Status, tc.attempts, address, code)
			}
			if g := got.take(); !slices.Equal(g, slices.Repeat(request, tc.attempts)) {
				t.Errorf("the API got %q, want %q %d times", g, request, tc.attempts)
			}
		})
	}
	t.Run("no connection", func(t *testing.T) {
		b := calls(t, "")
		b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+"  retries: {attempts: 1}\n", closedAddr)
		n := newNode(t, b)
		r := n.plain(2).client(nativeGRPC).call(within(t), storeSet, unaryKind, nil, item("pen", 7))
		if r.code != connect.CodeUnavailable || r.message != titled("RZ-UP-007") {
			t.Errorf("the call ended with %v, want UNAVAILABLE %q", r, titled("RZ-UP-007"))
		}
		if rec := n.lastRecord(); rec.Attempts != 2 {
			t.Errorf("the access record has %d attempts, want 2", rec.Attempts)
		}
	})
}

// TestReverseFailures: failureWhen has the HTTP status of the API, so the breaker opens
// after a 502, a 503 or a 504 by default, and after any other that the Upstream names,
// whichever status the call ends with
// (docs/architecture/09-traffic-management-and-resilience.md "Circuit breakers").
func TestReverseFailures(t *testing.T) {
	for _, tc := range []struct {
		failureWhen string
		status      int
		opens       bool
	}{
		{"", 502, true},
		{"", 503, true},
		// The call ends with UNAVAILABLE after a 502, and with DEADLINE_EXCEEDED after a
		// 408 as after a 504.
		{"", 408, false},
		{"", 404, false},
		{"response != null && response.status == 418", 418, true},
		{"response != null && response.status == 418", 503, false},
	} {
		t.Run(fmt.Sprintf("%d by %q", tc.status, tc.failureWhen), func(t *testing.T) {
			var asked atomic.Int64
			address := api(t, func(w http.ResponseWriter, _ *http.Request) {
				asked.Add(1)
				w.WriteHeader(tc.status)
			})
			breaker := "  retries: {attempts: 0}\n"
			if tc.failureWhen != "" {
				breaker += "  circuitBreaker: {failureWhen: '" + tc.failureWhen + "'}\n"
			}
			b := calls(t, "")
			b.docs[0] = apiDoc("api", described(storeOf(t, storeProto))+breaker, address)
			n := newNode(t, b)
			c := n.plain(2).client(nativeGRPC)
			code := transcode.CodeFromHTTP(tc.status)
			// The breaker decides by the 20 last requests at the least.
			for i := range 20 {
				if r := c.call(within(t), storeGet, unaryKind, nil, item("pen", 0)); r.code != connect.Code(code) || r.message != answered(tc.status) {
					t.Fatalf("call %d ended with %v, want %v", i, r, code)
				}
			}
			before := asked.Load()
			r := c.call(within(t), storeGet, unaryKind, nil, item("pen", 0))
			if opened := asked.Load() == before; opened != tc.opens {
				t.Fatalf("the call after that ended with %v and %d requests of the API, want an open breaker: %t", r, asked.Load()-before, tc.opens)
			}
			if tc.opens && (r.code != connect.CodeUnavailable || !strings.HasPrefix(r.message, titled("RZ-UP-005"))) {
				t.Errorf("the call ended with %v, want UNAVAILABLE %q", r, titled("RZ-UP-005"))
			}
		})
	}
}
