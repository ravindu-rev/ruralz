// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// grpcToolchain is m3Toolchain with what reads descriptors as a Node does.
var grpcToolchain = sync.OnceValues(func() (*toolchain, error) {
	tc, err := m3Toolchain()
	if err != nil {
		return nil, err
	}
	serving := m3()
	p, err := pipeline.New(pipeline.Options{
		Checks: hub.Checks{}, ConfigSchemas: checks.ConfigSchemas(), Engines: hub.Engines{}, CEL: tc.cel, Serving: &serving, Workers: 1,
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

// TestMirrorsOfCalls: a Route whose requests are calls, become calls or are made of
// calls has the mirrors that it names, and the Upstream of a mirror needs no
// descriptors.
func TestMirrorsOfCalls(t *testing.T) {
	h := newGRPCHarness(t)
	set := cartSet(t)
	const mirrors = "  mirrors:\n    - {upstream: copy, percent: 30, maxInFlight: 5}\n"
	for _, tc := range []struct{ name, protocol, mirror, route string }{
		{"calls", "grpc", grpcUpstream("copy"), grpcRoute("r", mirrors, "{name: cart}")},
		{"requests that become calls", "grpc", grpcUpstream("copy"), routeDoc("r", "/v1", "cart", mirrors)},
		{"calls that become requests", "http", upstreamDoc("copy", "127.0.0.1:9000", ""), grpcRoute("r", mirrors, "{name: cart}")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"cart.pb": set},
				gateway(""), tc.mirror, describedUpstream("cart", tc.protocol, set), tc.route), nil)
			if got, want := mirrorsOfRoute(routeOf(t, c.Snapshot, "r")), []string{"copy 30 5"}; !slices.Equal(got, want) {
				t.Errorf("mirrors = %q, want %q", got, want)
			}
			if _, ok := c.Upstreams.Upstream("copy"); !ok {
				t.Error("the Upstream of the mirror is not compiled")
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

// TestInternalRequestsThatTranscode: a Filter may make requests for a Route that makes
// gRPC calls of them, and is told by which rules. It learns the same rules of a Route each
// time it asks, no rules where a Policy writes the path before they read it, and nothing of
// a Route that makes no calls of its requests, or that is not there.
func TestInternalRequestsThatTranscode(t *testing.T) {
	set := cartSet(t)
	var envs []filter.BuildEnv
	h := newHarnessOf(t, grpcToolchain, func(d *Deps) {
		d.Descriptors = checks.Descriptors
		d.Filters = filter.NewRegistry(map[v1alpha1.PolicyType]filter.Factory{
			v1alpha1.PolicyTypeAIMCP: toolFactory{envs: &envs}, v1alpha1.PolicyTypeTransformRequest: plainFactory{},
		})
	})
	const schema = `"description":"One.","inputSchema":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`
	path := func(template string) string {
		return "  match:\n    hosts: [api.example]\n    path:\n      template: " + template + "\n"
	}
	c := h.mustCompile(runPinning(t, h.tc.pipe, map[string]string{"cart.pb": set},
		gateway(""), describedUpstream("cart", "grpc", set), upstreamDoc("web", "127.0.0.1:9000", ""),
		doc("Route", "mcp", "  match:\n    hosts: [mcp.example]\n    path: {exact: /mcp}\n"+attach("tools")),
		doc("Route", "items", path("/v1/items/{name}")+"  upstreams: [{name: cart}]\n"),
		doc("Route", "written", path("/old/{name}")+"  upstreams: [{name: cart}]\n"+attach("write-path")),
		doc("Route", "pages", path("/pages/{name}")+"  upstreams: [{name: web}]\n"),
		policyDoc("write-path", "transform.request", `{"set":[{"target":"path","valueExpression":"'/v1/items/all'"}]}`, ""),
		policyDoc("tools", "ai.mcp", `{"serverName":"shop","tools":[`+
			`{"name":"item","route":"items","method":"GET",`+schema+`},`+
			`{"name":"old","route":"written","method":"GET",`+schema+`},`+
			`{"name":"page","route":"pages","method":"GET",`+schema+`}]}`, ""),
	), nil)
	want := map[string][]string{"items": {"Authorization"}, "written": {"Authorization"}, "pages": {"Authorization"}}
	if in := routeOf(t, c.Snapshot, "mcp").Internal; in == nil || !maps.EqualFunc(in.Targets, want, slices.Equal) {
		t.Errorf("the internal requests of the Route are %+v, want those for %v", in, want)
	}
	if len(envs) != 1 {
		t.Fatalf("%d Filters were built, want 1", len(envs))
	}
	rules, ok := envs[0].Transcoding(t.Context(), "items")
	if !ok || rules == nil {
		t.Fatalf("Transcoding of the Route items = %v, %t, want its rules", rules, ok)
	}
	if b, err := rules.Find("GET", "/v1/items/pen"); err != nil || b.Method().FullName() != "shop.v1.Cart.Get" {
		t.Errorf("the rules find %v, %v for GET /v1/items/pen, want that of shop.v1.Cart.Get", b, err)
	}
	if again, _ := envs[0].Transcoding(t.Context(), "items"); again != rules {
		t.Error("the Filter gets other rules of the Route the second time")
	}
	for name, transcodes := range map[string]bool{"written": true, "pages": false, "mcp": false, "nobody": false} {
		if rules, ok := envs[0].Transcoding(t.Context(), name); rules != nil || ok != transcodes {
			t.Errorf("Transcoding of the Route %s = %v, %t, want no rules and %t", name, rules, ok, transcodes)
		}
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

// TestRepeatableCalls: the descriptors that a grpc Upstream pins say which calls it may
// get twice, and nobody says it for an Upstream without any, nor for an http one, which
// gets requests.
func TestRepeatableCalls(t *testing.T) {
	set := string(descriptortest.Compile(t, descriptortest.Source{Name: "cart.proto", Text: `
		syntax = "proto3";
		package shop.v1;
		import "google/api/annotations.proto";
		message Item { string name = 1; }
		service Cart {
			rpc Get(Item) returns (Item) { option idempotency_level = NO_SIDE_EFFECTS; option (google.api.http) = {get: "/v1/items/{name}"}; }
			rpc Put(Item) returns (Item) { option idempotency_level = IDEMPOTENT; }
			rpc Add(Item) returns (Item);
			rpc Watch(Item) returns (stream Item) { option idempotency_level = NO_SIDE_EFFECTS; }
		}
	`}))
	h := newGRPCHarness(t)
	res := runPinning(t, h.tc.pipe, map[string]string{"cart.pb": set},
		gateway(""), describedUpstream("cart", "grpc", set), describedUpstream("items", "http", set), grpcUpstream("bare"),
		grpcRoute("calls", "", "{name: cart}"),
	)
	b := &build{c: h.comp, b: res.Validated.Bundle}
	of := func(name string) func(string) bool {
		t.Helper()
		u, ok := res.Validated.Bundle.Upstream(name)
		if !ok {
			t.Fatalf("no Upstream %s", name)
		}
		return b.repeatable(u, name)
	}
	says := of("cart")
	if says == nil {
		t.Fatal("nobody says which calls the Upstream may get twice")
	}
	for path, want := range map[string]bool{
		"/shop.v1.Cart/Get": true, "/shop.v1.Cart/Put": true, "/shop.v1.Cart/Add": false, "/shop.v1.Cart/Watch": false,
		"/shop.v1.Cart/Drop": false, "/shop.v1.Other/Get": false, "/v1/items/pen": false, "": false,
	} {
		if got := says(path); got != want {
			t.Errorf("the call of %q may come twice: %t, want %t", path, got, want)
		}
	}
	for _, name := range []string{"bare", "items"} {
		if of(name) != nil {
			t.Errorf("somebody says which calls Upstream %s may get twice", name)
		}
	}
}
