// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// tillProto declares another version of the service of the tests: Put takes a stream,
// Get may have side effects, Chat is unary, and the rest are gone.
const tillProto = `
	syntax = "proto3";
	package shop.v1;
	message Item { string name = 1; int64 count = 2; }
	service Cart {
		rpc Get(Item) returns (Item);
		rpc Put(stream Item) returns (Item);
		rpc Chat(Item) returns (Item);
	}
`

// pinnedAs is described for a set in another file.
func pinnedAs(file string, set []byte) string {
	return "  grpc: {descriptors: {file: " + file + ", digest: \"" + revision.Sum(set).String() + "\"}}\n"
}

// TestDescriptorsOfSeveralUpstreams: a call goes to any Upstream of its Route, so the
// Node knows of a method only what the descriptors of every one of them say. One that
// an Upstream does not declare, or declares with other types of streams, is served as
// a stream, takes no GET, and for want of a declaration no JSON
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").
func TestDescriptorsOfSeveralUpstreams(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	shop, till := shopSet(t), descriptortest.Compile(t, descriptortest.Source{Name: "till.proto", Text: tillProto})
	files := map[string][]byte{shopFile: shop, "till.pb": till}
	route := doc("Route", "cart", "  match: {grpc: {service: shop.v1.Cart}}\n  upstreams: [{name: one, weight: 1}, {name: two, weight: 1}]\n")
	one := upstreamDoc("one", described(shop), s.Addr())
	same := newNode(t, bundle{docs: []string{one, upstreamDoc("two", described(shop), s.Addr()), route}, files: files})
	other := newNode(t, bundle{docs: []string{one, upstreamDoc("two", pinnedAs("till.pb", till), s.Addr()), route}, files: files})
	none := newNode(t, bundle{docs: []string{one, upstreamDoc("two", "", s.Addr()), route}, files: files})
	pen, text := item("pen", 2), `{"name":"pen","count":"2"}`
	for _, tc := range []struct {
		name, path string
		n          *node
		// streams tells that the call counts as a stream, json that it is served in
		// JSON and get that it is as a GET.
		streams, json, get bool
	}{
		{"unary in both", cartGet, same, false, true, true},
		{"unary in both, with side effects", cartPut, same, false, true, false},
		{"unary in both, without side effects in one", cartGet, other, false, true, false},
		{"unary in one", cartPut, other, true, true, false},
		{"unary in the other", cartChat, other, true, true, false},
		{"in one alone", cartUpload, other, true, false, false},
		{"in neither", cartNew, same, true, false, false},
		{"one without descriptors", cartGet, none, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each call goes to one of the Upstreams.
			for range 8 {
				w := tc.n.plain(2)
				if r := w.client(nativeGRPC).call(within(t), tc.path, unaryKind, nil, pen); r.err != nil || !slices.Equal(r.msgs, []string{pen}) {
					t.Fatalf("the call ended with %v", r)
				}
				if last := tc.n.lastRecord(); last.Messages != tc.streams {
					t.Fatalf("the call counts as a stream: %v, want %v", last.Messages, tc.streams)
				}
				r := w.client(nativeGRPC).json().call(within(t), tc.path, unaryKind, nil, text)
				if ok := r.err == nil && slices.Equal(r.msgs, []string{text}); ok != tc.json || !ok && r.code != connect.CodeUnimplemented {
					t.Fatalf("the call in JSON ended with %v, want it served: %v", r, tc.json)
				}
				a := w.send(t, http.MethodGet, getPath(tc.path, "proto", pen), nil, http.Header{})
				if ok := a.status == http.StatusOK && a.body == pen; ok != tc.get || !ok && a.status != http.StatusNotImplemented {
					t.Fatalf("the GET ended with %d %q, want it served: %v", a.status, a.body, tc.get)
				}
			}
		})
	}
}

// deskProto declares a service whose methods are all unary.
const deskProto = `
	syntax = "proto3";
	package shop.v1;
	message Item { string name = 1; int64 count = 2; }
	service Desk { rpc Pay(Item) returns (Item) { option idempotency_level = NO_SIDE_EFFECTS; } }
`

// TestMethodsThatDescriptorsLack: a Route with a Policy or an expression that takes
// the messages whole serves no method that its descriptors lack, one that the Upstream
// got since they were made for example: nothing could be read of its messages. The
// client learns so in its protocol, and the Upstream gets nothing. Any other Route
// serves the method, whose calls are streams then
// (docs/architecture/07-multi-protocol.md "Method types, retries and balancing").
func TestMethodsThatDescriptorsLack(t *testing.T) {
	s := serve(t, mockgrpc.Echo)
	set := descriptortest.Compile(t, descriptortest.Source{Name: "desk.proto", Text: deskProto})
	next := func(context.Context, phase.Phase, filter.Exchange) filter.Result { return filter.Next() }
	const signing = `{region: us-east-1, service: lambda, payload: %s, credentials: static, accessKeyId: AKIDEXAMPLE, secretAccessKey: {secretRef: {provider: env, name: ` + envSigning + `}}}`
	signed := func(payload string) string {
		return policyDoc("p", "auth.upstream-sigv4", strings.Replace(signing, "%s", payload, 1), "")
	}
	for _, tc := range []struct {
		name string
		// policy is attached to the Route, or to the Upstream when upstream is set. A
		// plugin Policy runs in the Phases instead.
		policy   string
		phases   []phase.Phase
		upstream bool
		served   bool
	}{
		{name: "no Policy", served: true},
		{name: "headers", policy: policyDoc("p", "headers", "{request: {set: [{name: x-a, value: b}]}}", ""), served: true},
		{name: "a Plugin on the request headers", phases: []phase.Phase{phase.OnRequestHeaders}, served: true},
		{name: "a Plugin on the response headers", phases: []phase.Phase{phase.OnResponse}, served: true},
		{name: "a Plugin on chunks", phases: []phase.Phase{phase.OnChunk}, served: true},
		{name: "a Plugin on the request body", phases: []phase.Phase{phase.OnRequestBody}},
		{name: "a Plugin on the response body of the Upstream", phases: []phase.Phase{phase.OnUpstreamResponseBody}, upstream: true},
		{name: "a rule on headers", policy: policyDoc("p", "authz.cel", `{rule: '"shop" in request.headers || true'}`, ""), served: true},
		{name: "a rule on the body", policy: policyDoc("p", "authz.cel", `{rule: 'request.body.name == "pen"'}`, "")},
		{name: "validation", policy: policyDoc("p", "validation.json-schema", `{schema: {type: object}}`, "")},
		{name: "transform.request of a header", policy: policyDoc("p", "transform.request", `{set: [{target: header, name: x-a, valueExpression: '"b"'}]}`, ""), served: true},
		{name: "transform.request of the body", policy: policyDoc("p", "transform.request", `{remove: [{target: body, name: name}]}`, "")},
		{name: "transform.request of the body on the Upstream", policy: policyDoc("p", "transform.request", `{remove: [{target: body, name: name}]}`, ""), upstream: true},
		{name: "transform.response of the body", policy: policyDoc("p", "transform.response", `{remove: [{target: body, name: name}]}`, "")},
		{name: "cache", policy: policyDoc("p", "cache", "{ttl: 1m}", "")},
		{name: "a signature of the message", policy: signed("signed"), upstream: true},
		{name: "a signature without the message", policy: signed("unsigned"), upstream: true, served: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var route, upstream string
			switch at := attached("p"); {
			case tc.policy == "" && tc.phases == nil:
			case tc.upstream:
				upstream = at
			default:
				route = at
			}
			b := bundle{
				docs: []string{
					upstreamDoc("shop", described(set)+upstream, s.Addr()),
					doc("Route", "desk", "  match: {grpc: {service: shop.v1.Desk}}\n  upstreams: [{name: shop}]\n"+route),
				},
				files: map[string][]byte{shopFile: set},
			}
			if tc.policy != "" {
				b = b.with(tc.policy)
			}
			if tc.phases != nil {
				b = b.hooked("p", "", next, tc.phases...)
			}
			n := newNode(t, b)
			pen := item("pen", 2)
			for _, p := range every() {
				for _, kind := range []connect.StreamType{unaryKind, connect.StreamTypeBidi} {
					r := n.plain(2).client(p).call(within(t), "/shop.v1.Desk/Pay", kind, nil, pen)
					if r.err != nil || len(r.msgs) != 1 {
						t.Errorf("a call of the declared method in %s ended with %v", p, r)
					}
					before := s.Calls()
					r = n.plain(2).client(p).call(within(t), "/shop.v1.Desk/Refund", kind, nil, pen)
					if tc.served {
						if r.err != nil || !slices.Equal(r.msgs, []string{pen}) {
							t.Errorf("a call of the other method in %s ended with %v", p, r)
						}
						continue
					}
					want := titled("RZ-RT-001") + ": the descriptors do not have the method"
					if r.code != connect.CodeUnimplemented || r.message != want || s.Calls() != before {
						t.Errorf("a call of the other method in %s ended with %v after %d calls of the Upstream, want UNIMPLEMENTED %q and none", p, r, s.Calls()-before, want)
					}
				}
			}
		})
	}
}
