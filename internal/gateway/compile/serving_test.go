// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestProtocolOf covers the protocol of a Route: that of its upstreams,
// graphql with a supergraph, and http for a composition, whatever its steps
// call, a redirect and a Route without an answer of its own.
func TestProtocolOf(t *testing.T) {
	var ups []*hub.Resource
	for _, p := range []v1alpha1.UpstreamProtocol{v1alpha1.UpstreamProtocolHTTP, v1alpha1.UpstreamProtocolGRPC, v1alpha1.UpstreamProtocolWebSocket, v1alpha1.UpstreamProtocolAI} {
		name := string(p) + "-up"
		ups = append(ups, &hub.Resource{
			ID:     hub.ID{Kind: v1alpha1.KindUpstream, Name: name},
			Object: &v1alpha1.Upstream{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.UpstreamSpec{Protocol: p}},
		})
	}
	b := &build{b: hub.NewBundle(ups)}
	to := func(name string) v1alpha1.RouteSpec {
		return v1alpha1.RouteSpec{Upstreams: []v1alpha1.RouteUpstream{{Name: name}}}
	}
	for _, tc := range []struct {
		name string
		spec v1alpha1.RouteSpec
		want v1alpha1.UpstreamProtocol
	}{
		{"http upstreams", to("http-up"), v1alpha1.UpstreamProtocolHTTP},
		{"grpc upstreams", to("grpc-up"), v1alpha1.UpstreamProtocolGRPC},
		{"websocket upstreams", to("websocket-up"), v1alpha1.UpstreamProtocolWebSocket},
		{"ai upstreams", to("ai-up"), v1alpha1.UpstreamProtocolAI},
		{"supergraph", v1alpha1.RouteSpec{GraphQL: &v1alpha1.RouteGraphQL{Supergraph: &v1alpha1.PinnedContent{}}}, v1alpha1.UpstreamProtocolGraphQL},
		{"composition with an ai step first", v1alpha1.RouteSpec{Composition: &v1alpha1.Composition{Steps: []v1alpha1.CompositionStep{{Name: "s1", Upstream: "ai-up"}}}}, v1alpha1.UpstreamProtocolHTTP},
		{"redirect", v1alpha1.RouteSpec{Redirect: &v1alpha1.RouteRedirect{}}, v1alpha1.UpstreamProtocolHTTP},
		{"no upstreams", v1alpha1.RouteSpec{}, v1alpha1.UpstreamProtocolHTTP},
	} {
		if got := b.protocolOf(&v1alpha1.Route{Spec: tc.spec}); got != tc.want {
			t.Errorf("%s: protocolOf = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestTimeoutsOf covers the effective timeouts of a Route: spec.timeout for
// every request, else, and for 0, the defaults its protocol computes, 15 s
// for one exchange and 1 h for a streamed gRPC call, a GraphQL subscription,
// a WebSocket session and every request of a Route that calls models, a
// composition with an ai step included
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines").
func TestTimeoutsOf(t *testing.T) {
	d := func(v time.Duration) *v1alpha1.Duration { x := v1alpha1.Duration(v); return &x }
	const short, long = 15 * time.Second, time.Hour
	for _, tc := range []struct {
		protocol v1alpha1.UpstreamProtocol
		models   bool
		set      *v1alpha1.Duration
		timeout  time.Duration
		stream   time.Duration
	}{
		{v1alpha1.UpstreamProtocolHTTP, false, nil, short, short},
		{v1alpha1.UpstreamProtocolGRPC, false, nil, short, long},
		{v1alpha1.UpstreamProtocolGraphQL, false, nil, short, long},
		{v1alpha1.UpstreamProtocolWebSocket, false, nil, long, long},
		{v1alpha1.UpstreamProtocolAI, true, nil, long, long},
		{v1alpha1.UpstreamProtocolKafka, false, nil, short, short},
		{v1alpha1.UpstreamProtocolHTTP, true, nil, long, long},
		{v1alpha1.UpstreamProtocolHTTP, true, d(0), long, long},
		{v1alpha1.UpstreamProtocolGRPC, false, d(0), short, long},
		{v1alpha1.UpstreamProtocolHTTP, false, d(3 * time.Second), 3 * time.Second, 3 * time.Second},
		{v1alpha1.UpstreamProtocolHTTP, true, d(3 * time.Second), 3 * time.Second, 3 * time.Second},
		{v1alpha1.UpstreamProtocolGRPC, false, d(3 * time.Second), 3 * time.Second, 3 * time.Second},
		{v1alpha1.UpstreamProtocolWebSocket, false, d(2 * time.Hour), 2 * time.Hour, 2 * time.Hour},
	} {
		timeout, stream := timeoutsOf(&v1alpha1.Route{Spec: v1alpha1.RouteSpec{Timeout: tc.set}}, tc.protocol, tc.models)
		if timeout != tc.timeout || stream != tc.stream {
			t.Errorf("timeoutsOf(%s, %v, models %t) = %v, %v; want %v, %v", tc.protocol, tc.set, tc.models, timeout, stream, tc.timeout, tc.stream)
		}
	}
}

// TestServingOfNothing covers the Routes that forward nothing: one without
// upstreams, a composition or a supergraph, which an ai.mcp Policy answers, and
// one of a protocol the release has no case for.
func TestServingOfNothing(t *testing.T) {
	b := &build{}
	for _, p := range []v1alpha1.UpstreamProtocol{
		v1alpha1.UpstreamProtocolHTTP, v1alpha1.UpstreamProtocolWebSocket, v1alpha1.UpstreamProtocolGraphQL, "other",
	} {
		if sv, r := b.servingOf(t.Context(), &v1alpha1.Route{}, nil, p); sv != (serving{}) || r != nil {
			t.Errorf("servingOf an empty %s Route = %+v, %v, want nothing", p, sv, r)
		}
	}
}

// servingHarness is a harness of a build of M3, with the
// hooks that read pinned content.
func servingHarness(t *testing.T) *harness {
	t.Helper()
	tc, err := sharedToolchain()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: hub.Checks{}, ConfigSchemas: checks.ConfigSchemas(), Engines: hub.Engines{}, CEL: tc.cel, Workers: 1,
		Schemas: tc.pipe.Schemas(), Registry: registry.NewFor(m3()), Pinned: checks.Pinned(),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(d *Deps) { d.Pipeline = p })
	h.tc = &toolchain{pipe: p, cel: tc.cel}
	return h
}

// webSocketDoc returns the websocket Upstream name with the spec lines extra.
func webSocketDoc(name, extra string) string {
	return doc("Upstream", name, "  protocol: websocket\n  endpoints:\n    - address: \"127.0.0.1:9200\"\n"+extra)
}

// upgradeCall is the opening handshake of a client, on a Node whose share of
// long-lived operations is full.
type upgradeCall struct {
	snapshot.Call
	r *http.Request
	// window is the bound of its writes to the client the Server asked for.
	window time.Duration
	failed error
}

// Request implements snapshot.Call.
func (c *upgradeCall) Request(context.Context) *http.Request { return c.r }

// Phase implements snapshot.Call.
func (*upgradeCall) Phase(context.Context, phase.Phase) *filter.Response { return nil }

// LongLived implements snapshot.Call.
func (c *upgradeCall) LongLived(l snapshot.LongLived) error {
	c.window = l.WriteTimeout
	return errors.New("a full share")
}

// Fail implements snapshot.Call.
func (c *upgradeCall) Fail(_ context.Context, err error) (snapshot.Reply, bool) {
	c.failed = err
	return snapshot.Reply{}, false
}

// TestServingWebSocket covers a Route to websocket Upstreams: a Server for its
// upgrades and nothing for any other request, an hour for its sessions, and the
// settings of each Upstream, with the schema's defaults, of which the longest
// writeTimeout bounds the writes to a client that has no Upstream yet.
func TestServingWebSocket(t *testing.T) {
	h := servingHarness(t)
	s := h.mustCompile(h.validate(
		gateway(""),
		webSocketDoc("brief", "  websocket: {mode: direct, writeTimeout: 10s, compression: true}\n"),
		webSocketDoc("plain", ""),
		routeDoc("chat", "/chat", "brief", ""),
		routeDoc("news", "/news", "brief", "    - name: plain\n"),
	), nil).Snapshot
	for _, tt := range []struct {
		route string
		// longest is the longest writeTimeout of the Route's Upstreams.
		longest time.Duration
	}{{"chat", 10 * time.Second}, {"news", 30 * time.Second}} {
		rt := routeOf(t, s, tt.route)
		if rt.Protocol != v1alpha1.UpstreamProtocolWebSocket || rt.Upgrade == nil || rt.Forward != nil || rt.Calls != nil || rt.Decoder != nil || rt.StreamTimeout != time.Hour {
			t.Fatalf("Route %s = %+v, want a Server of WebSocket sessions of an hour and nothing else", tt.route, rt)
		}
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/"+tt.route, nil)
		r.Header = http.Header{
			"Connection": {"Upgrade"}, "Upgrade": {"websocket"},
			"Sec-Websocket-Key": {"dGhlIHNhbXBsZSBub25jZQ=="}, "Sec-Websocket-Version": {"13"},
		}
		c := &upgradeCall{r: r}
		rt.Upgrade.Serve(t.Context(), c)
		if want := tt.longest + websocket.CloseTimeout + time.Second; c.failed == nil || c.window != want {
			t.Errorf("Route %s: a write to the client may take %v, want %v", tt.route, c.window, want)
		}
	}
}

// TestServingMultiplexed covers the Routes with a websocket Upstream in multiplex
// mode: the connections that their sessions share outlive the sessions, so they are
// among the resources of the snapshot, which ends them after its Filters and before the
// Upstream set whose Endpoints they are on. A Route in direct mode leaves nothing.
func TestServingMultiplexed(t *testing.T) {
	h := servingHarness(t)
	s := h.mustCompile(h.validate(
		gateway(""),
		webSocketDoc("alone", ""),
		webSocketDoc("shared", "  websocket: {mode: multiplex, claims: [sub]}\n"),
		routeDoc("a", "/a", "alone", ""),
		routeDoc("b", "/b", "shared", ""),
		routeDoc("c", "/c", "alone", "    - name: shared\n"),
	), nil).Snapshot
	if len(s.Resources) != 2 {
		t.Fatalf("Resources = %v, want the Upstream set and the shared connections", s.Resources)
	}
	got, ok := s.Resources[1].(sharers)
	if !ok || len(got) != 2 {
		t.Fatalf("Resources[1] = %T of %d, want the Servers of two Routes", s.Resources[1], len(got))
	}
	for i, name := range []string{"b", "c"} {
		if srv := routeOf(t, s, name).Upgrade; srv != snapshot.Server(got[i]) || !got[i].Shares() {
			t.Errorf("the Server %d is not that of the Route %s", i, name)
		}
	}
	if srv, _ := routeOf(t, s, "a").Upgrade.(*websocket.Server); srv.Shares() {
		t.Error("a Route in direct mode shares connections")
	}
	if err := got.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// TestServingWebSocketRefusals covers the refusal of a Route to websocket Upstreams
// that the forwarder refuses, at the Route.
func TestServingWebSocketRefusals(t *testing.T) {
	h := servingHarness(t)
	res := h.validate(gateway(""), webSocketDoc("chat", ""), routeDoc("a", "/a", "chat", ""))
	// Edit the typed view the compiler reads, past validation.
	a, _ := res.Validated.Bundle.Route("a")
	a.Spec.Upstreams = append(a.Spec.Upstreams, a.Spec.Upstreams[0])
	if got := h.rejects(res); len(got) != 1 || !strings.Contains(got[0], `error RZ-CFG-005 Route/a spec.upstreams: Route "a": upstreams names Upstream "chat" twice`) {
		t.Errorf("findings %q, want RZ-CFG-005 at the Route", got)
	}
}

// TestServingGatesRequest covers what a Route serves with that needs the
// whole request body: a composition that says so, any Decoder and any
// Transcoder.
func TestServingGatesRequest(t *testing.T) {
	dec := handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) { return nil, nil })
	by := handlertest.TranscoderFunc(func(context.Context, *snapshot.Outbound) error { return nil })
	srv := handlertest.ServerFunc(func(context.Context, snapshot.Call) {})
	for _, tc := range []struct {
		name string
		sv   serving
		want bool
	}{
		{"nothing", serving{}, false},
		{"servers", serving{upgrade: srv, calls: srv}, false},
		{"composition", serving{gate: true}, true},
		{"decoder", serving{decoder: dec}, true},
		{"transcoder", serving{transcoder: by}, true},
	} {
		if got := tc.sv.gatesRequest(); got != tc.want {
			t.Errorf("%s: gatesRequest = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// TestUsesStateStore covers the Policy types whose State Store calls count
// toward a Route's StateStoreMax.
func TestUsesStateStore(t *testing.T) {
	b := &build{}
	for typ, want := range map[v1alpha1.PolicyType]bool{
		v1alpha1.PolicyTypeRateLimit: true, v1alpha1.PolicyTypeQuota: true, v1alpha1.PolicyTypeCache: true,
		v1alpha1.PolicyTypeAITokenBudget: true, v1alpha1.PolicyTypeAISemanticCache: true,
		v1alpha1.PolicyTypeAIGuardrail: false, v1alpha1.PolicyTypeHeaders: false, v1alpha1.PolicyTypeAuthJWT: false,
	} {
		if got := b.usesStateStore(&snapshot.Policy{Type: typ}); got != want {
			t.Errorf("usesStateStore(%s) = %t, want %t", typ, got, want)
		}
	}
}

// TestPluginUsesStateStore: a plugin Policy calls the State Store when its Plugin
// holds a state.* Capability, unless the Plugin is of the proxy-wasm ABI, whose shared
// data is on the Node; so does none whose Plugin is missing.
func TestPluginUsesStateStore(t *testing.T) {
	const name = "counter"
	for _, tc := range []struct {
		name string
		abi  v1alpha1.PluginABI
		caps []v1alpha1.Capability
		want bool
	}{
		{"state.read", v1alpha1.PluginABIV1, []v1alpha1.Capability{v1alpha1.CapabilityStateRead}, true},
		{"state.write", v1alpha1.PluginABIV1, []v1alpha1.Capability{v1alpha1.CapabilityStateWrite}, true},
		{"no state.*", v1alpha1.PluginABIV1, []v1alpha1.Capability{v1alpha1.CapabilityLogWrite}, false},
		{"proxy-wasm", v1alpha1.PluginABIProxyWasm, []v1alpha1.Capability{v1alpha1.CapabilityStateRead, v1alpha1.CapabilityStateWrite}, false},
		{"no Plugin", "", nil, false},
	} {
		rs := []*hub.Resource{{
			ID:     hub.ID{Kind: v1alpha1.KindPolicy, Name: name},
			Object: &v1alpha1.Policy{Spec: v1alpha1.PolicySpec{Type: v1alpha1.PolicyTypePlugin, Plugin: name}},
		}}
		if tc.abi != "" {
			rs = append(rs, &hub.Resource{
				ID:     hub.ID{Kind: v1alpha1.KindPlugin, Name: name},
				Object: &v1alpha1.Plugin{Spec: v1alpha1.PluginSpec{ABI: tc.abi, Capabilities: tc.caps}},
			})
		}
		b := &build{b: hub.NewBundle(rs)}
		if got := b.usesStateStore(&snapshot.Policy{Name: name, Type: v1alpha1.PolicyTypePlugin}); got != tc.want {
			t.Errorf("%s: usesStateStore = %t, want %t", tc.name, got, tc.want)
		}
	}
}
