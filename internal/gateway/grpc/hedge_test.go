// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// hedgeAfter is the hedgeDelay of the Upstreams of these tests, and hedged the field of
// an Upstream that sets it.
const (
	hedgeAfter = 80 * time.Millisecond
	hedged     = "  retries: {attempts: 1, hedgeDelay: 80ms}\n"
)

// levelProto declares a service whose methods have HTTP methods that say something else
// than their idempotency levels.
const levelProto = `
	syntax = "proto3";
	package shop.v1;
	import "google/api/annotations.proto";
	message Item { string name = 1; int64 count = 2; }
	service Store {
		rpc Get(Item) returns (Item) {
			option idempotency_level = NO_SIDE_EFFECTS;
			option (google.api.http) = {post: "/v1/get" body: "*"};
		}
		rpc Set(Item) returns (Item) {
			option idempotency_level = IDEMPOTENT;
			option (google.api.http) = {patch: "/v1/items/{name}" body: "*"};
		}
		rpc Take(Item) returns (Item) { option (google.api.http) = {get: "/v1/take/{name}"}; }
		rpc Drop(Item) returns (Item) { option (google.api.http) = {delete: "/v1/items/{name}"}; }
		rpc Watch(Item) returns (stream Item) {
			option idempotency_level = NO_SIDE_EFFECTS;
			option (google.api.http) = {get: "/v1/items/{name}/events"};
		}
	}
`

const storeTake = "/shop.v1.Store/Take"

// TestHedgedCalls: a call that the first Endpoint is slow to answer goes to a second one
// when the descriptor of its method lets it run twice. The HTTP method of the request
// that became the call, or that the call becomes, says nothing about that
// (docs/architecture/09-traffic-management-and-resilience.md "Hedging").
func TestHedgedCalls(t *testing.T) {
	// call makes the call at path, and send sends the request.
	call := func(p speaks, path string, kind connect.StreamType) func(t *testing.T, n *node) string {
		return func(t *testing.T, n *node) string {
			r := n.plain(2).client(p).call(within(t), path, kind, nil, item("pen", 0))
			if r.err != nil {
				return r.err.Error()
			}
			return strings.Join(r.msgs, ",")
		}
	}
	send := func(method, target, body string) func(t *testing.T, n *node) string {
		return func(t *testing.T, n *node) string {
			h := http.Header{}
			if body != "" {
				h.Set("Content-Type", mediaJSON)
			}
			return n.plain(1).send(t, method, target, strings.NewReader(body), h).body
		}
	}
	set := storeOf(t, levelProto)
	pen, reply, text := item("pen", 0), item("pen", 7), `{"name":"pen","count":"7"}`
	for _, tc := range []struct {
		name string
		// api says that the Upstream is an http one.
		api  bool
		do   func(t *testing.T, n *node) string
		want string
		// sent is what each attempt sends, and attempts how many there are.
		sent     string
		attempts int
	}{
		{"a call without side effects, in gRPC", false, call(nativeGRPC, storeGet, unaryKind), reply, storeGet + " " + pen, 2},
		{"a call without side effects, in Connect", false, call(connectRPC, storeGet, unaryKind), reply, storeGet + " " + pen, 2},
		{"an idempotent call, in gRPC-Web", false, call(webGRPC, storeSet, unaryKind), reply, storeSet + " " + pen, 2},
		{"a call without a level", false, call(nativeGRPC, storeDrop, unaryKind), reply, storeDrop + " " + pen, 1},
		{"a stream without side effects", false, call(nativeGRPC, storeWatch, connect.StreamTypeServer), reply, storeWatch + " " + pen, 1},
		{"a POST that is a call without side effects", false, send(http.MethodPost, "/v1/get", `{"name":"pen"}`), text, storeGet + " " + pen, 2},
		{"a PATCH that is an idempotent call", false, send(http.MethodPatch, "/v1/items/pen", "{}"), text, storeSet + " " + pen, 2},
		{"a GET that is a call without a level", false, send(http.MethodGet, "/v1/take/pen", ""), text, storeTake + " " + pen, 1},
		{"a DELETE that is a call without a level", false, send(http.MethodDelete, "/v1/items/pen", ""), text, storeDrop + " " + pen, 1},
		{"a call without side effects that is a POST", true, call(nativeGRPC, storeGet, unaryKind), reply, `POST /v1/get {"name":"pen"}`, 2},
		{"an idempotent call that is a PATCH", true, call(connectRPC, storeSet, unaryKind), reply, "PATCH /v1/items/pen {}", 2},
		{"a call without a level that is a GET", true, call(nativeGRPC, storeTake, unaryKind), reply, "GET /v1/take/pen ", 1},
		{"a call without a level that is a DELETE", true, call(webGRPC, storeDrop, unaryKind), reply, "DELETE /v1/items/pen ", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A server holds what it gets until release. came has each attempt.
			came, release := make(chan string, 4), make(chan struct{})
			released := func(ctx context.Context, sent string) bool {
				came <- sent
				select {
				case <-release:
					return true
				case <-ctx.Done():
					return false
				}
			}
			var addresses []string
			for range 2 {
				if tc.api {
					addresses = append(addresses, api(t, func(w http.ResponseWriter, r *http.Request) {
						b, _ := io.ReadAll(r.Body)
						if released(r.Context(), r.Method+" "+r.RequestURI+" "+string(b)) {
							w.Header().Set("Content-Type", mediaJSON)
							_, _ = io.WriteString(w, text)
						}
					}))
					continue
				}
				addresses = append(addresses, serve(t, func(c *mockgrpc.Call) error {
					m, err := c.Recv()
					if err != nil {
						return err
					}
					if !released(c.Context(), c.Procedure+" "+string(m)) {
						return c.Context().Err()
					}
					return c.Send([]byte(reply))
				}).Addr())
			}
			b := bundle{files: map[string][]byte{shopFile: set}, docs: []string{restRoute("calls", "{grpc: {service: shop.v1.Store}}", "shop", "")}}
			if more := described(set) + hedged; tc.api {
				b = b.with(apiDoc("shop", more, addresses...))
			} else {
				b = b.with(upstreamDoc("shop", more, addresses...), restRoute("rest", "{path: {prefix: /v1}}", "shop", ""))
			}
			n := newNode(t, b)
			done := make(chan string, 1)
			go func() { done <- tc.do(t, n) }()
			next := func(what string) {
				t.Helper()
				select {
				case got := <-came:
					if got != tc.sent {
						t.Errorf("%s sent %q, want %q", what, got, tc.sent)
					}
				case <-time.After(patience):
					t.Fatalf("waited %v for %s", patience, what)
				}
			}
			next("the first attempt")
			n.clk.Advance(hedgeAfter)
			if tc.attempts == 2 {
				next("the hedge")
			}
			close(release)
			if got := <-done; got != tc.want {
				t.Errorf("the client got %q, want %q", got, tc.want)
			}
			if r := n.lastRecord(); r.Attempts != tc.attempts {
				t.Errorf("the access record has %d attempts, want %d", r.Attempts, tc.attempts)
			}
			if len(came) != 0 {
				t.Errorf("an Endpoint got %q too", <-came)
			}
		})
	}
}
