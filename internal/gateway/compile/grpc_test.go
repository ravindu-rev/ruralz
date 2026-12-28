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

// cartSet returns the FileDescriptorSet of a service whose method Get has an HTTP
// rule.
func cartSet(t *testing.T) string {
	t.Helper()
	return string(descriptortest.Compile(t, descriptortest.Source{Name: "cart.proto", Text: `
		syntax = "proto3";
		package shop.v1;
		import "google/api/annotations.proto";
		message Item { string name = 1; }
		service Cart {
			rpc Get(Item) returns (Item) { option (google.api.http) = {get: "/v1/items/{name}"}; }
			rpc Watch(Item) returns (stream Item) { option (google.api.http) = {get: "/v1/items/{name}/events"}; }
		}
	`}))
}

// describedUpstream returns the Upstream name of a protocol that pins the
// descriptors in cart.pb, of which set is the content.
func describedUpstream(name, protocol, set string) string {
	return doc("Upstream", name, "  protocol: "+protocol+"\n  endpoints:\n    - address: \"127.0.0.1:9100\"\n"+
		"  grpc:\n    descriptors: {file: cart.pb, digest: \""+pinnedDigest(set)+"\"}\n")
}

// grpcRoute returns the Route name for the calls of shop.v1.Cart to the Upstreams
// ups, with the spec lines extra.
func grpcRoute(name, extra string, ups ...string) string {
	return doc("Route", name, "  match:\n    grpc: {service: shop.v1.Cart}\n  upstreams: ["+strings.Join(ups, ", ")+"]\n"+extra)
}

// TestGRPCUnserved: the mirrors of a Route whose requests are calls, or become calls or
// come from them, and a mirror for which a request would have to become a call, are
// refused with RZ-CFG-040 at the field that asks for them.
func TestGRPCUnserved(t *testing.T) {
	h := newGRPCHarness(t)
	set := cartSet(t)
	ups := []string{
		gateway(""), upstreamDoc("web", "127.0.0.1:9000", ""), grpcUpstream("copy"),
		describedUpstream("cart", "grpc", set), describedUpstream("items", "http", set),
	}
	const mirrorsNoCalls = "RZ-CFG-040 Route/r spec.mirrors: this release mirrors no gRPC calls"
	for _, tc := range []struct{ name, route, want string }{
		{
			"a grpc mirror of requests", routeDoc("r", "/", "web", "  mirrors:\n    - upstream: copy\n"),
			"RZ-CFG-040 Route/r spec.mirrors[upstream=copy]: Upstream copy has protocol grpc, and this release mirrors to http Upstreams only",
		},
		{"a mirror of calls", grpcRoute("r", "  mirrors:\n    - upstream: copy\n", "{name: cart}"), mirrorsNoCalls},
		{"an http mirror of calls", grpcRoute("r", "  mirrors:\n    - upstream: web\n", "{name: cart}"), mirrorsNoCalls},
		{"a mirror of requests that become calls", routeDoc("r", "/v1", "cart", "  mirrors:\n    - upstream: copy\n"), mirrorsNoCalls},
		{"an http mirror of requests that become calls", routeDoc("r", "/v1", "cart", "  mirrors:\n    - upstream: web\n"), mirrorsNoCalls},
		{"a mirror of calls that become requests", grpcRoute("r", "  mirrors:\n    - upstream: web\n", "{name: items}"), mirrorsNoCalls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := h.rejects(runPinning(t, h.tc.pipe, map[string]string{"cart.pb": set}, append(slices.Clone(ups), tc.route)...))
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

// TestTranscodedServing: a Forwarder and a Transcoder serve a Route with HTTP criteria
// to grpc Upstreams, which needs its request bodies whole for them, and nothing answers
// calls. The Route has the timeout of one exchange for every request.
func TestTranscodedServing(t *testing.T) {
	h := newGRPCHarness(t)
	set := cartSet(t)
	c := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"cart.pb": set},
		gateway(""), describedUpstream("cart", "grpc", set), describedUpstream("copy", "grpc", set),
		routeDoc("items", "/v1/items", "cart", "    - name: copy\n")), nil)
	rt := routeOf(t, c.Snapshot, "items")
	if rt.Transcoder == nil || rt.Forward == nil || rt.Calls != nil || rt.Decoder != nil || rt.Upgrade != nil {
		t.Errorf("the Route serves with transcoder %v, forwarder %v, calls %v, decoder %v and upgrade %v, want a transcoder and a forwarder alone",
			rt.Transcoder, rt.Forward, rt.Calls, rt.Decoder, rt.Upgrade)
	}
	if !rt.Body.RequestGate || rt.Body.ResponseGate || rt.Body.StrictJSON {
		t.Errorf("the Route has the body needs %+v, want the request body whole and nothing else", rt.Body)
	}
	if rt.Protocol != v1alpha1.UpstreamProtocolGRPC || rt.Timeout != 15*time.Second {
		t.Errorf("the Route has protocol %s and the timeout %v, want grpc and 15s", rt.Protocol, rt.Timeout)
	}
}

// TestReverseServing: the Server of its calls answers a match.grpc Route to http
// Upstreams, and nothing else does.
func TestReverseServing(t *testing.T) {
	h := newGRPCHarness(t)
	set := cartSet(t)
	c := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"cart.pb": set},
		gateway(""), describedUpstream("items", "http", set), describedUpstream("copy", "http", set),
		grpcRoute("calls", "", "{name: items, weight: 1}", "{name: copy, weight: 3}")), nil)
	rt := routeOf(t, c.Snapshot, "calls")
	if rt.Calls == nil || rt.Transcoder != nil || rt.Forward != nil || rt.Decoder != nil || rt.Upgrade != nil {
		t.Errorf("the Route serves with calls %v, transcoder %v, forwarder %v, decoder %v and upgrade %v, want the Server of calls alone",
			rt.Calls, rt.Transcoder, rt.Forward, rt.Decoder, rt.Upgrade)
	}
	if rt.Protocol != v1alpha1.UpstreamProtocolHTTP || rt.Timeout != 15*time.Second {
		t.Errorf("the Route has protocol %s and the timeout %v, want http and 15s", rt.Protocol, rt.Timeout)
	}
}

// TestTranscodingRefusals: the compiler refuses what a Route cannot transcode by, as
// validation does: an Upstream without descriptors that the Node can read, at its
// entry, and rules that take no request of the Route, at the list.
func TestTranscodingRefusals(t *testing.T) {
	set := cartSet(t)
	files := map[string]string{"cart.pb": set}
	docs := []string{
		gateway(""), describedUpstream("cart", "grpc", set), describedUpstream("items", "http", set),
		routeDoc("forward", "/v1/items", "cart", ""), grpcRoute("reverse", "", "{name: items}"),
	}
	t.Run("without descriptors", func(t *testing.T) {
		h := newHarnessOf(t, grpcToolchain)
		got := h.rejects(runPinning(t, h.tc.pipe, files, docs...))
		want := []string{
			`RZ-CFG-061 Route/forward spec.upstreams[name=cart]: Upstream "cart" has no descriptors to transcode by`,
			`RZ-CFG-061 Route/reverse spec.upstreams[name=items]: Upstream "items" has no descriptors to transcode by`,
		}
		if len(got) != len(want) {
			t.Fatalf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		for i := range want {
			if !strings.HasSuffix(got[i], want[i]) {
				t.Errorf("finding %s, want %s", got[i], want[i])
			}
		}
	})
	t.Run("without a rule", func(t *testing.T) {
		h := newGRPCHarness(t)
		res := runPinning(t, h.tc.pipe, files, docs...)
		// Edit the typed views the compiler reads, past validation.
		forward, _ := res.Validated.Bundle.Route("forward")
		forward.Spec.Match.Path.Prefix = "/v2"
		reverse, _ := res.Validated.Bundle.Route("reverse")
		reverse.Spec.Match.GRPC.Method = "Watch"
		got := h.rejects(res)
		want := []string{
			`RZ-CFG-061 Route/forward spec.upstreams: no google.api.http rule of the descriptors takes a request that the Route matches`,
			`RZ-CFG-061 Route/reverse spec.upstreams: no method that the Route matches has an HTTP request, such as "shop.v1.Cart.Watch", which streams`,
		}
		if len(got) != len(want) {
			t.Fatalf("findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		for i := range want {
			if !strings.HasSuffix(got[i], want[i]) {
				t.Errorf("finding %s, want %s", got[i], want[i])
			}
		}
	})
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
	if s := b.descriptorsOf("cart"); s == nil || s.Set().Method("shop.v1.Cart", "Get") == nil {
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
