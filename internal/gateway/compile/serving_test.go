// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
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
// a WebSocket session and every ai request
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines").
func TestTimeoutsOf(t *testing.T) {
	d := func(v time.Duration) *v1alpha1.Duration { x := v1alpha1.Duration(v); return &x }
	const short, long = 15 * time.Second, time.Hour
	for _, tc := range []struct {
		protocol v1alpha1.UpstreamProtocol
		set      *v1alpha1.Duration
		timeout  time.Duration
		stream   time.Duration
	}{
		{v1alpha1.UpstreamProtocolHTTP, nil, short, short},
		{v1alpha1.UpstreamProtocolGRPC, nil, short, long},
		{v1alpha1.UpstreamProtocolGraphQL, nil, short, long},
		{v1alpha1.UpstreamProtocolWebSocket, nil, long, long},
		{v1alpha1.UpstreamProtocolAI, nil, long, long},
		{v1alpha1.UpstreamProtocolGRPC, d(0), short, long},
		{v1alpha1.UpstreamProtocolHTTP, d(3 * time.Second), 3 * time.Second, 3 * time.Second},
		{v1alpha1.UpstreamProtocolGRPC, d(3 * time.Second), 3 * time.Second, 3 * time.Second},
		{v1alpha1.UpstreamProtocolWebSocket, d(2 * time.Hour), 2 * time.Hour, 2 * time.Hour},
	} {
		timeout, stream := timeoutsOf(&v1alpha1.Route{Spec: v1alpha1.RouteSpec{Timeout: tc.set}}, tc.protocol)
		if timeout != tc.timeout || stream != tc.stream {
			t.Errorf("timeoutsOf(%s, %v) = %v, %v; want %v, %v", tc.protocol, tc.set, timeout, stream, tc.timeout, tc.stream)
		}
	}
}

// TestServingOfNothing covers the Routes that forward nothing: one without
// upstreams or a composition, which an ai.mcp Policy answers, and one of a
// protocol the release has no case for.
func TestServingOfNothing(t *testing.T) {
	b := &build{}
	for _, p := range []v1alpha1.UpstreamProtocol{v1alpha1.UpstreamProtocolHTTP, v1alpha1.UpstreamProtocolKafka} {
		if sv, r := b.servingOf(&v1alpha1.Route{}, nil, p); sv != (serving{}) || r != nil {
			t.Errorf("servingOf an empty %s Route = %+v, %v, want nothing", p, sv, r)
		}
	}
}

// TestServingGatesRequest covers what a Route serves with that needs the
// whole request body: a composition that says so, and any Decoder.
func TestServingGatesRequest(t *testing.T) {
	dec := handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) { return nil, nil })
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
