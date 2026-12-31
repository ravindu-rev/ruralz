// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// toolFilter is a Filter whose internal requests are for targets.
type toolFilter struct {
	plainFilter
	targets []string
}

func (f toolFilter) Targets() []string { return f.targets }

// toolFactory builds a toolFilter for the Routes of an ai.mcp Policy's tools
// and those it adds, and keeps what it was built with.
type toolFactory struct {
	add  []string
	envs *[]filter.BuildEnv
}

func (f toolFactory) Build(_ context.Context, env filter.BuildEnv) (filter.Filter, error) {
	*f.envs = append(*f.envs, env)
	out := toolFilter{targets: slices.Clone(f.add)}
	if c, ok := env.Config.(*v1alpha1.AIMCPConfig); ok {
		for i := range c.Tools {
			out.targets = append(out.targets, c.Tools[i].Route)
		}
	}
	return out, nil
}

// plainFactory builds a Filter that does nothing.
type plainFactory struct{}

func (plainFactory) Build(context.Context, filter.BuildEnv) (filter.Filter, error) {
	return plainFilter{}, nil
}

// TestInternalRequests covers what a Route learns of the internal requests its
// Filters make (docs/architecture/03-data-plane.md "Internal requests"): the
// Routes they are for that an http Upstream or a composition answers, each
// with Authorization and the config.header of every auth.api-key Policy of its
// effective chain, so one at Gateway scope only where no Policy of the Route
// takes its place, and none of another Route; and the union of those fields. A Route whose Filters make none has
// nothing, and the Filter is told the Revision it is built for.
func TestInternalRequests(t *testing.T) {
	tc, err := sharedToolchain()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: hub.Checks{}, ConfigSchemas: checks.ConfigSchemas(), Engines: hub.Engines{}, CEL: tc.cel, Workers: 1,
		Schemas: tc.pipe.Schemas(), Registry: registry.NewFor(m3()),
	})
	if err != nil {
		t.Fatal(err)
	}
	var envs []filter.BuildEnv
	h := newHarness(t, func(d *Deps) {
		d.Pipeline = p
		d.Filters = filter.NewRegistry(map[v1alpha1.PolicyType]filter.Factory{
			v1alpha1.PolicyTypeAIMCP: toolFactory{add: []string{"moved", "mcp", "none"}, envs: &envs}, v1alpha1.PolicyTypeAuthAPIKey: plainFactory{},
		})
	})
	tool := func(path string) string {
		return "  match:\n    hosts: [api.example]\n    path:\n      template: " + path + "\n"
	}
	to := "  upstreams:\n    - name: orders\n"
	res := runPinning(t, p, nil,
		gateway(attach("shared-key")),
		upstreamDoc("orders", "127.0.0.1:9001", ""),
		doc("Route", "mcp", "  match:\n    hosts: [mcp.example]\n    path:\n      exact: /mcp\n"+attach("tools", "mcp-key")),
		doc("Route", "orders", tool("/orders/{id}")+to+attach("route-key", "partner-key", "same-key")),
		doc("Route", "stock", tool("/stock/{id}")+"  composition:\n    mode: sequential\n    steps:\n      - {name: s1, upstream: orders, path: /stock}\n"),
		doc("Route", "moved", tool("/moved/{id}")+"  redirect: {host: new.example}\n"),
		doc("Route", "other", tool("/other/{id}")+to+attach("other-key")),
		policyDoc("shared-key", "auth.api-key", `{}`, ""),
		policyDoc("mcp-key", "auth.api-key", `{"header":"x-mcp-key"}`, ""),
		policyDoc("route-key", "auth.api-key", `{"header":"x-shop-key"}`, ""),
		policyDoc("partner-key", "auth.api-key", `{"header":"x-partner-key"}`, "  slot: partner\n"),
		policyDoc("same-key", "auth.api-key", `{"header":"X-Shop-Key"}`, "  slot: same\n"),
		policyDoc("other-key", "auth.api-key", `{"header":"x-other-key"}`, ""),
		policyDoc("tools", "ai.mcp", `{"serverName":"shop","tools":[`+
			`{"name":"get_order","route":"orders","method":"GET","description":"An order.","inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}},`+
			`{"name":"get_stock","route":"stock","method":"GET","description":"The stock.","inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}}]}`, ""),
	)
	c := h.mustCompile(res, nil)
	want := map[string][]string{
		"orders": {"Authorization", "X-Partner-Key", "X-Shop-Key"},
		"stock":  {"Authorization", "X-Api-Key"},
	}
	for _, rt := range c.Snapshot.Routes {
		if rt.Name != "mcp" {
			if rt.Internal != nil {
				t.Errorf("Route %s makes internal requests %+v, want none", rt.Name, rt.Internal)
			}
			continue
		}
		if rt.Internal == nil {
			t.Fatal("Route mcp makes no internal requests")
		}
		got := maps.Clone(rt.Internal.Targets)
		for _, fields := range got {
			slices.Sort(fields)
		}
		if !maps.EqualFunc(got, want, slices.Equal) {
			t.Errorf("Targets = %v, want %v", got, want)
		}
		if keep := []string{"Authorization", "X-Api-Key", "X-Partner-Key", "X-Shop-Key"}; !slices.Equal(rt.Internal.Keep, keep) {
			t.Errorf("Keep = %v, want %v", rt.Internal.Keep, keep)
		}
		if rt.Forward != nil || rt.Protocol != v1alpha1.UpstreamProtocolHTTP || !rt.Body.RequestGate {
			t.Errorf("Route mcp = forwarder %v, protocol %s, body needs %+v; want none, http and the whole request body", rt.Forward, rt.Protocol, rt.Body)
		}
	}
	if len(envs) != 1 || envs[0].Revision != res.Validated.Revision.Digest.Short() || envs[0].Scope != phase.ScopeRoute {
		t.Errorf("BuildEnvs = %d with Revision %q, want one with %q", len(envs), envs[0].Revision, res.Validated.Revision.Digest.Short())
	}
}

// TestServesInternal covers which Routes an internal request may be for: those
// whose response comes from a Forwarder over HTTP, to http Upstreams, to grpc ones by a
// Transcoder, or to graphql ones with an operation of the Bundle.
func TestServesInternal(t *testing.T) {
	fwd := &snapshot.Route{Protocol: v1alpha1.UpstreamProtocolHTTP, Forward: nopForwarder{}}
	for _, tc := range []struct {
		name string
		edit func(*snapshot.Route)
		want bool
	}{
		{"http Upstreams", func(*snapshot.Route) {}, true},
		{"nothing to forward to", func(r *snapshot.Route) { r.Forward = nil }, false},
		{"an ai Upstream", func(r *snapshot.Route) { r.Protocol = v1alpha1.UpstreamProtocolAI }, false},
		{"a grpc Upstream", func(r *snapshot.Route) { r.Protocol = v1alpha1.UpstreamProtocolGRPC }, false},
		{"a grpc Upstream whose calls it makes of requests", func(r *snapshot.Route) {
			r.Protocol, r.Transcoder = v1alpha1.UpstreamProtocolGRPC, nopTranscoder{}
		}, true},
		{"calls that become requests", func(r *snapshot.Route) { r.Calls = nopServer{} }, false},
		{"a fixed GraphQL operation", func(r *snapshot.Route) { r.Protocol = v1alpha1.UpstreamProtocolGraphQL }, true},
		{"the GraphQL operations of clients", func(r *snapshot.Route) {
			r.Protocol, r.Decoder, r.Upgrade = v1alpha1.UpstreamProtocolGraphQL, nopDecoder{}, nopServer{}
		}, false},
		{"a composition that asks models", func(r *snapshot.Route) { r.Decoder = nopDecoder{} }, true},
		{"a websocket Upstream", func(r *snapshot.Route) { r.Protocol, r.Upgrade = v1alpha1.UpstreamProtocolWebSocket, nopServer{} }, false},
	} {
		rt := *fwd
		tc.edit(&rt)
		if got := servesInternal(&rt); got != tc.want {
			t.Errorf("servesInternal of a Route with %s = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// nopForwarder is a Forwarder nothing is sent to.
type nopForwarder struct{}

func (nopForwarder) Forward(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	return nil, nil
}

// nopTranscoder is a Transcoder that makes no call.
type nopTranscoder struct{ snapshot.Transcoder }

// nopServer is a Server that nothing comes to.
type nopServer struct{ snapshot.Server }

// nopDecoder is a Decoder that reads nothing.
type nopDecoder struct{ snapshot.Decoder }
