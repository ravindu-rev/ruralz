// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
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
		rpc Add(Item) returns (Item) { option (google.api.http) = {post: "/v1/items" body: "*"}; }
		rpc Take(Item) returns (Item) { option (google.api.http) = {get: "/v1/take/{name}"}; }
		rpc Drop(Item) returns (Item) { option (google.api.http) = {delete: "/v1/items/{name}"}; }
		rpc Watch(Item) returns (stream Item) {
			option idempotency_level = NO_SIDE_EFFECTS;
			option (google.api.http) = {get: "/v1/items/{name}/events"};
		}
	}
`

const storeTake = "/shop.v1.Store/Take"

// The messages of these calls in JSON: what the client says, and what the Upstream
// answers.
const (
	penAsked   = `{"name":"pen"}`
	penReplied = `{"name":"pen","count":"7"}`
)

// leveled is a request and what an Upstream with the descriptors of levelProto gets for it: a
// call as a gRPC client makes it, one that is made of an HTTP request, or the request
// that a JSON API gets for a call.
type leveled struct {
	name string
	// api says that the Upstream is an http one.
	api bool
	// do makes the request and returns what the client gets.
	do func(t *testing.T, n *node) string
	// want is what that is once the Upstream has answered.
	want string
	// sent is what each attempt sends.
	sent string
	// hedged says that the Upstream may have the request twice at a time, and repeated
	// that it gets it again by default after more than an error of kind connect.
	hedged, repeated bool
}

// leveledCalls returns the requests of the tests.
func leveledCalls() []leveled {
	pen, reply := item("pen", 0), item("pen", 7)
	// call makes the call at path, get does so with a Connect GET, and send sends the
	// request.
	call := func(p speaks, path string, kind connect.StreamType) func(t *testing.T, n *node) string {
		return func(t *testing.T, n *node) string {
			r := n.plain(2).client(p).call(within(t), path, kind, nil, pen)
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
	get := func(path string) func(t *testing.T, n *node) string {
		return send(http.MethodGet, getPath(path, "json", penAsked), "")
	}
	return []leveled{
		{"a call without side effects, in gRPC", false, call(nativeGRPC, storeGet, unaryKind), reply, storeGet + " " + pen, true, true},
		{"a call without side effects, in Connect", false, call(connectRPC, storeGet, unaryKind), reply, storeGet + " " + pen, true, true},
		{"a call without side effects, in a Connect GET", false, get(storeGet), penReplied, storeGet + " " + pen, true, true},
		{"an idempotent call, in gRPC-Web", false, call(webGRPC, storeSet, unaryKind), reply, storeSet + " " + pen, true, true},
		{"an idempotent call, in gRPC-Web in text", false, call(webText, storeSet, unaryKind), reply, storeSet + " " + pen, true, true},
		{"a call without a level", false, call(nativeGRPC, storeDrop, unaryKind), reply, storeDrop + " " + pen, false, false},
		{"a stream without side effects", false, call(nativeGRPC, storeWatch, connect.StreamTypeServer), reply, storeWatch + " " + pen, false, false},
		{"a POST that is a call without side effects", false, send(http.MethodPost, "/v1/get", penAsked), penReplied, storeGet + " " + pen, true, true},
		{"a PATCH that is an idempotent call", false, send(http.MethodPatch, "/v1/items/pen", "{}"), penReplied, storeSet + " " + pen, true, true},
		{"a POST that is a call without a level", false, send(http.MethodPost, "/v1/items", penAsked), penReplied, storeAdd + " " + pen, false, false},
		{"a GET that is a call without a level", false, send(http.MethodGet, "/v1/take/pen", ""), penReplied, storeTake + " " + pen, false, true},
		{"a DELETE that is a call without a level", false, send(http.MethodDelete, "/v1/items/pen", ""), penReplied, storeDrop + " " + pen, false, true},
		{"a call without side effects that is a POST", true, call(nativeGRPC, storeGet, unaryKind), reply, "POST /v1/get " + penAsked, true, true},
		{"a call without side effects that is a POST, in a Connect GET", true, get(storeGet), penReplied, "POST /v1/get " + penAsked, true, true},
		{"an idempotent call that is a PATCH", true, call(connectRPC, storeSet, unaryKind), reply, "PATCH /v1/items/pen {}", true, true},
		{"a call without a level that is a POST", true, call(nativeGRPC, storeAdd, unaryKind), reply, "POST /v1/items " + penAsked, false, false},
		{"a call without a level that is a GET", true, call(nativeGRPC, storeTake, unaryKind), reply, "GET /v1/take/pen ", false, false},
		{"a call without a level that is a DELETE", true, call(webGRPC, storeDrop, unaryKind), reply, "DELETE /v1/items/pen ", false, false},
	}
}

// node starts a Node for the request of l, whose Upstream has more fields and the
// addresses given.
func (l leveled) node(t *testing.T, more string, addresses ...string) *node {
	t.Helper()
	set := storeOf(t, levelProto)
	b := bundle{files: map[string][]byte{shopFile: set}, docs: []string{restRoute("calls", "{grpc: {service: shop.v1.Store}}", "shop", "")}}
	if more = described(set) + more; l.api {
		return newNode(t, b.with(apiDoc("shop", more, addresses...)))
	}
	return newNode(t, b.with(upstreamDoc("shop", more, addresses...), restRoute("rest", "{path: {prefix: /v1}}", "shop", "")))
}
