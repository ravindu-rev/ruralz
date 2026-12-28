// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc_test

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"connectrpc.com/connect"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
)

// methods are a unary call and a stream of the service, which every protocol has.
func methods() []struct {
	name, path string
	kind       connect.StreamType
} {
	return []struct {
		name, path string
		kind       connect.StreamType
	}{{"unary", cartPut, unaryKind}, {"stream", cartWatch, connect.StreamTypeServer}}
}

// TestMetadataPolicies: the header Policies of the Route and of the Upstream read
// and change the metadata of a call as header fields, on its way to the Upstream
// and back (docs/architecture/07-multi-protocol.md "Metadata and status").
func TestMetadataPolicies(t *testing.T) {
	got := make(chan map[string][]string, 1)
	s := serve(t, func(c *mockgrpc.Call) error {
		got <- c.Metadata
		if err := c.SetHeader(map[string][]string{"shop": {"north"}, "seal-bin": {"\x00\xff"}}); err != nil {
			return err
		}
		return mockgrpc.Echo(c)
	})
	b := bundle{docs: []string{
		upstreamDoc("shop", attached("leg"), s.Addr()),
		routeDoc("cart", "", "shop", attached("rule", "mark")),
		policyDoc("rule", "authz.cel", `{rule: 'request.headers["x-secret"] == "open"'}`, ""),
		policyDoc("mark", "headers", `{request: {set: [{name: x-tenant, value: acme}], add: [{name: x-path, valueExpression: request.path}], remove: [x-secret]}, `+
			`response: {set: [{name: x-shop, valueExpression: 'response.headers["shop"]'}], remove: [shop]}}`, ""),
		policyDoc("leg", "headers", `{request: {add: [{name: x-tenant, value: ruralz}]}, response: {set: [{name: x-leg, value: "1"}]}}`, ""),
	}}
	n := newNode(t, b)
	for _, p := range every() {
		for _, m := range methods() {
			t.Run(string(p)+" "+m.name, func(t *testing.T) {
				r := n.plain(2).client(p).call(within(t), m.path, m.kind, http.Header{"X-Secret": {"open"}, "Ticket-Bin": {"AP8"}}, item("pen", 2))
				if r.err != nil || len(r.msgs) != 1 {
					t.Fatalf("the call ended with %v, want one message", r)
				}
				md := <-got
				for name, want := range map[string][]string{
					"x-tenant": {"acme", "ruralz"}, "x-path": {m.path}, "x-secret": nil, "ticket-bin": {"\x00\xff"},
					"connect-protocol-version": nil, "x-grpc-web": nil, "accept-encoding": nil, "x-user-agent": nil,
				} {
					if !slices.Equal(md[name], want) {
						t.Errorf("the Upstream got %s: %q, want %q", name, md[name], want)
					}
				}
				for name, want := range map[string][]string{"X-Shop": {"north"}, "Shop": nil, "X-Leg": {"1"}, "Seal-Bin": {"AP8"}} {
					if !slices.Equal(r.header[name], want) {
						t.Errorf("the client got %s: %q, want %q", name, r.header[name], want)
					}
				}
			})
		}
	}
}

// TestFieldsThatAreNoMetadata: what a Policy writes to a header section and gRPC
// cannot carry, by its name or its value, goes to neither side, nor do the fields
// in which a protocol says something of the call itself.
func TestFieldsThatAreNoMetadata(t *testing.T) {
	odd := http.Header{
		"X-Umlaut": {"\u00fc", "plain"}, "X-Bell": {"a\x07"}, "X~tilde": {"1"}, "Seal-Bin": {"AP8", "no base64!", "AP8="},
		"Grpc-Timeout": {"1n"}, "Grpc-Encoding": {"zstd"}, "Content-Type": {"text/html"}, "Connect-Timeout-Ms": {"1"}, "Te": {"gzip"},
	}
	got := make(chan map[string][]string, 1)
	s := serve(t, func(c *mockgrpc.Call) error {
		got <- c.Metadata
		return mockgrpc.Echo(c)
	})
	b := cart(t, attached("hook"), s.Addr()).hooked("hook", "", func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		h := x.Message().Header()
		for name, values := range odd {
			h[name] = slices.Clone(values)
		}
		return filter.Next()
	}, phase.OnRequestHeaders, phase.OnResponse)
	n := newNode(t, b)
	for _, p := range every() {
		for _, m := range methods() {
			t.Run(string(p)+" "+m.name, func(t *testing.T) {
				r := n.plain(2).client(p).call(within(t), m.path, m.kind, nil, item("pen", 2))
				if r.err != nil || len(r.msgs) != 1 {
					t.Fatalf("the call ended with %v, want one message", r)
				}
				md := <-got
				for name, want := range map[string][]string{
					"x-umlaut": {"plain"}, "x-bell": nil, "x~tilde": nil, "seal-bin": {"\x00\xff", "\x00\xff"},
					"grpc-encoding": nil, "connect-timeout-ms": nil, "content-type": {"application/grpc+proto"},
				} {
					if !slices.Equal(md[name], want) {
						t.Errorf("the Upstream got %s: %q, want %q", name, md[name], want)
					}
				}
				for name, want := range map[string][]string{
					"X-Umlaut": {"plain"}, "X-Bell": nil, "X~tilde": nil, "Seal-Bin": {"AP8", "AP8"}, "Grpc-Timeout": nil, "Connect-Timeout-Ms": nil, "Te": nil,
				} {
					if !slices.Equal(r.header[name], want) {
						t.Errorf("the client got %s: %q, want %q", name, r.header[name], want)
					}
				}
			})
		}
	}
}
