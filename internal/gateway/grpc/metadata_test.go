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

// TestTransformOfAStream: a transform.request that reads no body runs once on the metadata
// of a call whose messages stream, whoever streams them and whichever protocol the client
// speaks, for the Gateway as for the Route, whether descriptors tell of the method or none
// do (docs/architecture/07-multi-protocol.md "Policies on calls"). The Upstream gets a call
// to the method of the path that is left, with the metadata that are left and every message
// of the client. A Policy that cannot decide ends the call before the Upstream hears of it.
func TestTransformOfAStream(t *testing.T) {
	rewrite := func(name, more string) string {
		return policyDoc(name, "transform.request", `{set: [{target: path, valueExpression: "'/`+name+`' + request.path"}, `+
			`{target: header, name: x-`+name+`, valueExpression: "request.headers['x-tenant'] + request.path"}, `+
			`{target: query, name: `+name+`, valueExpression: "'1'"}], remove: [{target: header, name: x-secret}]}`, more)
	}
	got := make(chan *mockgrpc.Call, 1)
	s := serve(t, func(c *mockgrpc.Call) error {
		select {
		case got <- c:
		default: // Nobody waits for a call that should not have come.
		}
		return mockgrpc.Echo(c)
	})
	acme, secret := []string{"acme"}, []string{"open"}
	for _, tc := range []struct {
		name string
		// gateway and route are what the two attach, of the Policies docs.
		gateway, route string
		docs           []string
		tenant         []string
		// prefix is what the path has before that of the client when the Upstream gets
		// it, and md the metadata there, in which PATH stands for the client's path.
		prefix  string
		md      map[string][]string
		refused bool
	}{
		{
			name: "of the Route", route: attached("r"), docs: []string{rewrite("r", "")}, tenant: acme,
			prefix: "/r", md: map[string][]string{"x-r": {"acmePATH"}, "x-tenant": acme, "x-secret": nil},
		},
		{
			name: "of the Gateway", gateway: attached("g"), docs: []string{rewrite("g", "")}, tenant: acme,
			prefix: "/g", md: map[string][]string{"x-g": {"acmePATH"}, "x-tenant": acme, "x-secret": nil},
		},
		{
			name: "of both", gateway: attached("g"), route: attached("r"), docs: []string{rewrite("g", ""), rewrite("r", "")}, tenant: acme,
			prefix: "/r/g", md: map[string][]string{"x-g": {"acmePATH"}, "x-r": {"acme/gPATH"}, "x-secret": nil},
		},
		{
			name: "that does not apply", route: attached("r"), docs: []string{rewrite("r", "  when: request.method == 'GET'\n")}, tenant: acme,
			md: map[string][]string{"x-r": nil, "x-tenant": acme, "x-secret": secret},
		},
		{name: "that fails", route: attached("r"), docs: []string{rewrite("r", "")}, refused: true},
		{
			name: "that fails open", route: attached("r"), docs: []string{rewrite("r", "  failureMode: open\n")},
			md: map[string][]string{"x-r": nil, "x-tenant": nil, "x-secret": secret},
		},
	} {
		for _, known := range []bool{true, false} {
			name, b := tc.name+"/with descriptors", cart(t, tc.route, s.Addr())
			if !known {
				name, b = tc.name+"/without descriptors", opaque(tc.route, s.Addr())
			}
			t.Run(name, func(t *testing.T) {
				b.gateway = tc.gateway
				n := newNode(t, b.with(tc.docs...))
				for _, m := range []struct {
					name, path string
					w          wire
					kind       connect.StreamType
					msgs       []string
				}{
					{"server stream", cartWatch, n.plain(2), connect.StreamTypeServer, []string{item("pen", 2)}},
					{"client stream", cartUpload, n.plain(2), connect.StreamTypeClient, []string{item("pen", 2)}},
					{"bidirectional", cartChat, n.plain(2), connect.StreamTypeBidi, []string{item("pen", 2), item("ink", 1), ""}},
					{"server stream over HTTP/1.1", cartWatch, n.plain(1), connect.StreamTypeServer, []string{item("pen", 2)}},
					{"method without a description", cartNew, n.plain(2), connect.StreamTypeServer, []string{item("pen", 2)}},
				} {
					for _, p := range every() {
						t.Run(string(p)+" "+m.name, func(t *testing.T) {
							before := s.Calls()
							r := m.w.client(p).call(within(t), m.path, m.kind, http.Header{"X-Tenant": tc.tenant, "X-Secret": secret}, m.msgs...)
							if tc.refused {
								if r.code != connect.CodeUnavailable || r.message != titled("RZ-RT-011") || s.Calls() != before {
									t.Errorf("the call ended with %v after %d calls of the Upstream, want UNAVAILABLE and %s after none", r, s.Calls()-before, titled("RZ-RT-011"))
								}
								return
							}
							if r.err != nil || !slices.Equal(r.msgs, m.msgs) {
								t.Fatalf("the call ended with %v, want %q and OK", r, m.msgs)
							}
							c := <-got
							if want := tc.prefix + m.path; c.Procedure != want {
								t.Errorf("the Upstream got a call to %s, want %s", c.Procedure, want)
							}
							for name, values := range tc.md {
								var want []string
								for _, v := range values {
									want = append(want, strings.ReplaceAll(v, "PATH", m.path))
								}
								if !slices.Equal(c.Metadata[name], want) {
									t.Errorf("the Upstream got %s: %q, want %q", name, c.Metadata[name], want)
								}
							}
							if last := n.lastRecord(); last.Path != m.path {
								t.Errorf("the access record has the path %s, want that of the client, %s", last.Path, m.path)
							}
						})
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
