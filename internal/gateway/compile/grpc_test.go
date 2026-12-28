// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// grpcToolchain is previewToolchain with what reads descriptors as a Node does.
var grpcToolchain = sync.OnceValues(func() (*toolchain, error) {
	tc, err := previewToolchain()
	if err != nil {
		return nil, err
	}
	preview := milestone.Preview()
	p, err := pipeline.New(pipeline.Options{
		Checks: hub.Checks{}, ConfigSchemas: checks.ConfigSchemas(), Engines: hub.Engines{}, CEL: tc.cel, Serving: &preview, Workers: 1,
		Schemas: tc.pipe.Schemas(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(),
	})
	return &toolchain{pipe: p, cel: tc.cel}, err
})

// newGRPCHarness returns a harness of a Node that serves gRPC Routes.
func newGRPCHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessOf(t, grpcToolchain, func(d *Deps) { d.Descriptors = checks.Descriptors })
}

// grpcUpstream returns the grpc Upstream name.
func grpcUpstream(name string) string {
	return doc("Upstream", name, "  protocol: grpc\n  endpoints:\n    - address: \"127.0.0.1:9100\"\n")
}

// grpcRoute returns the Route name for the calls of shop.v1.Cart to the Upstreams
// ups, with the spec lines extra.
func grpcRoute(name, extra string, ups ...string) string {
	return doc("Route", name, "  match:\n    grpc: {service: shop.v1.Cart}\n  upstreams: ["+strings.Join(ups, ", ")+"]\n"+extra)
}

// TestGRPCUnserved: gRPC calls to http Upstreams, HTTP requests to grpc Upstreams and
// mirrors that are either are refused with RZ-CFG-040, each at the field that asks for
// it, since the Node would have to make another kind of request of what it gets.
func TestGRPCUnserved(t *testing.T) {
	h := newGRPCHarness(t)
	ups := []string{gateway(""), upstreamDoc("web", "127.0.0.1:9000", ""), grpcUpstream("cart"), grpcUpstream("copy")}
	for _, tc := range []struct{ name, route, want string }{
		{
			"calls to an http Upstream", grpcRoute("r", "", "{name: web}"),
			"RZ-CFG-040 Route/r spec.match.grpc: gRPC calls go to grpc Upstreams only in this release",
		},
		{
			"requests to a grpc Upstream", routeDoc("r", "/", "cart", ""),
			"RZ-CFG-040 Route/r spec.upstreams: grpc Upstreams take the calls of match.grpc only in this release",
		},
		{
			"a grpc mirror of requests", routeDoc("r", "/", "web", "  mirrors:\n    - upstream: copy\n"),
			"RZ-CFG-040 Route/r spec.mirrors[upstream=copy]: Upstream copy has protocol grpc, and this release mirrors to http Upstreams only",
		},
		{
			"a mirror of calls", grpcRoute("r", "  mirrors:\n    - upstream: copy\n", "{name: cart}"),
			"RZ-CFG-040 Route/r spec.mirrors: this release mirrors no gRPC calls",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := h.rejects(h.validate(append(slices.Clone(ups), tc.route)...))
			if len(got) != 1 || !strings.HasSuffix(got[0], tc.want) {
				t.Errorf("findings\n%s\nwant one that ends in\n%s", strings.Join(got, "\n"), tc.want)
			}
		})
	}
}

// TestGRPCServing: the Server of its calls answers what a match.grpc Route matches,
// and nothing else of the snapshot does. The Route has the deadlines of its protocol.
func TestGRPCServing(t *testing.T) {
	h := newGRPCHarness(t)
	c := h.mustCompile(h.validate(gateway(""), grpcUpstream("cart"), grpcUpstream("copy"),
		grpcRoute("calls", "", "{name: cart, weight: 1}", "{name: copy, weight: 3}")), nil)
	rt := routeOf(t, c.Snapshot, "calls")
	if rt.Calls == nil || rt.Forward != nil || rt.Decoder != nil || rt.Upgrade != nil {
		t.Errorf("the Route serves with calls %v, forwarder %v, decoder %v and upgrade %v, want the Server of calls alone", rt.Calls, rt.Forward, rt.Decoder, rt.Upgrade)
	}
	if rt.Protocol != v1alpha1.UpstreamProtocolGRPC || rt.Timeout != 15*time.Second || rt.StreamTimeout != time.Hour {
		t.Errorf("the Route has protocol %s and the timeouts %v and %v, want grpc, 15s and 1h", rt.Protocol, rt.Timeout, rt.StreamTimeout)
	}
}

// TestDescriptorsOf: the descriptors that an Upstream pins reach the Server of its
// Routes, and an Upstream without any, or none at all, has none.
func TestDescriptorsOf(t *testing.T) {
	set := descriptortest.Compile(t, descriptortest.Source{Name: "shop.proto", Text: `
		syntax = "proto3";
		package shop.v1;
		message Item { string name = 1; }
		service Cart { rpc Get(Item) returns (Item); }
	`})
	h := newGRPCHarness(t)
	res := runPinning(t, h.tc.pipe, map[string]string{"shop.pb": string(set)},
		gateway(""), upstreamDoc("web", "127.0.0.1:9000", ""), grpcUpstream("bare"),
		grpcDoc("cart", `{file: shop.pb, digest: "`+pinnedDigest(string(set))+`"}`),
		grpcRoute("calls", "", "{name: cart}"),
	)
	b := &build{c: h.comp, b: res.Validated.Bundle}
	if s := b.descriptorsOf("cart"); s == nil || s.Method("shop.v1.Cart", "Get") == nil {
		t.Errorf("the descriptors of the Upstream are %v, want those that it pins", s)
	}
	for _, name := range []string{"bare", "web", "nobody"} {
		if s := b.descriptorsOf(name); s != nil {
			t.Errorf("Upstream %s has the descriptors %v, want none", name, s)
		}
	}
	none := newHarnessOf(t, grpcToolchain)
	if s := (&build{c: none.comp, b: res.Validated.Bundle}).descriptorsOf("cart"); s != nil {
		t.Errorf("a compiler without a reader of descriptors has %v", s)
	}
}
