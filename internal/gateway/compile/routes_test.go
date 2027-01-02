// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/forward"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// names returns the Policy names of ps.
func names(ps []*snapshot.Policy) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Name
	}
	return out
}

// entryNames returns the Policy names of es.
func entryNames(es []hub.Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Policy
	}
	return out
}

// TestRouteCaptures covers the captures that a Route has for a request which comes to
// it without a match, as one that the Response Cache saved: those of its path
// template, and none on a Route without one.
func TestRouteCaptures(t *testing.T) {
	h := newHarness(t)
	s := h.mustCompile(h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("plain", "/plain", "orders", ""),
		doc("Route", "items", "  match:\n    path:\n      template: \"/items/{id}\"\n  upstreams:\n    - name: orders\n"),
	), nil).Snapshot
	if rt := routeOf(t, s, "plain"); rt.Captures != nil {
		t.Error("a Route without a template has captures")
	}
	of := routeOf(t, s, "items").Captures
	if of == nil {
		t.Fatal("a Route with a template has no captures")
	}
	if got, ok := of("/items/a%2Fb"); !ok || !slices.Equal(got, []expr.Param{{Name: "id", Value: "a/b", Raw: "a%2Fb"}}) {
		t.Errorf("the captures of /items/a%%2Fb are %v, %t", got, ok)
	}
	if got, ok := of("/plain"); ok {
		t.Errorf("/plain has the captures %v", got)
	}
}

// TestChains covers each Route's compiled chain: its client Policies once
// each in request order (class, scope, position), Index their position,
// the auth Policies counted; per-Phase arrays in the effective chain's
// order, holding those same Policies; one LegChain per Upstream that every
// Route reaching it shares, its Policies indexed within the leg; and each
// Policy's settings from its effective chain entry with its attachment's
// Filter, consumptive view, when and metric handles.
func TestChains(t *testing.T) {
	h := newHarness(t)
	res := h.validate(
		gateway(attach("gw-key", "gw-hdr")),
		upstreamDoc("orders", "127.0.0.1:9001", attach("up-hdr", "up-tr")),
		upstreamDoc("audit", "127.0.0.1:9002", attach("audit-hdr")),
		routeDoc("a", "/a", "orders", attach("rl", "hdr")),
		doc("Route", "b", "  match:\n    path:\n      prefix: /b\n  upstreams:\n    - name: orders\n    - name: audit\n"+attach("hdr")),
		policyDoc("gw-key", "auth.api-key", `{}`, ""),
		policyDoc("gw-hdr", "headers", headersConfig, ""),
		policyDoc("rl", "ratelimit", rateLimitConfig, ""),
		policyDoc("hdr", "headers", `{"request":{"set":[{"name":"x-a","value":"1"}]},"response":{"set":[{"name":"x-b","value":"2"}]}}`, ""),
		policyDoc("up-hdr", "headers", headersConfig, ""),
		policyDoc("up-tr", "transform.request", `{"set":[{"target":"header","name":"x-t","valueExpression":"\"1\""}]}`, ""),
		policyDoc("audit-hdr", "headers", headersConfig, ""),
	)
	s := h.mustCompile(res, nil).Snapshot
	wantPolicies := map[string][]string{"a": {"gw-key", "rl", "gw-hdr", "hdr"}, "b": {"gw-key", "gw-hdr", "hdr"}}
	for _, rt := range s.Routes {
		ch := res.Validated.Chains[rt.Name]
		if got := names(rt.Chain.Policies); !slices.Equal(got, wantPolicies[rt.Name]) {
			t.Errorf("Route %s Policies = %v, want %v", rt.Name, got, wantPolicies[rt.Name])
		}
		if rt.Chain.AuthPolicies != 1 {
			t.Errorf("Route %s AuthPolicies = %d, want 1", rt.Name, rt.Chain.AuthPolicies)
		}
		for i, p := range rt.Chain.Policies {
			if p.Index != i {
				t.Errorf("Route %s: %s Index %d, want %d", rt.Name, p.Name, p.Index, i)
			}
		}
		for ph := range phase.Count {
			got := rt.Chain.Client[ph]
			if want := entryNames(ch.Client[ph]); !slices.Equal(names(got), want) {
				t.Errorf("Route %s %v = %v, want the effective chain's %v", rt.Name, ph, names(got), want)
			}
			for _, p := range got {
				if rt.Chain.Policies[p.Index] != p {
					t.Errorf("Route %s %v: %s is not its Policies entry", rt.Name, ph, p.Name)
				}
			}
		}
		for _, leg := range ch.Legs {
			lc := rt.Chain.Legs[leg.Upstream]
			if lc == nil || lc != s.LegChains[leg.Upstream] || lc.Upstream != leg.Upstream {
				t.Errorf("Route %s leg %s = %p, want the snapshot's shared %p", rt.Name, leg.Upstream, lc, s.LegChains[leg.Upstream])
				continue
			}
			for ph := range phase.Count {
				if want := entryNames(leg.Phases[ph]); !slices.Equal(names(lc.Phases[ph]), want) {
					t.Errorf("leg %s %v = %v, want %v", leg.Upstream, ph, names(lc.Phases[ph]), want)
				}
			}
		}
		for _, e := range distinctEntries(ch) {
			var p *snapshot.Policy
			for _, q := range rt.Chain.Policies {
				if q.Name == e.Policy && q.Scope == e.Scope {
					p = q
				}
			}
			if p == nil {
				t.Errorf("Route %s lost %s", rt.Name, e.Policy)
				continue
			}
			if p.Type != e.Type || p.Class != e.Class || p.Position != e.Position || p.FailureMode != e.FailureMode ||
				p.FirstPhase != e.FirstPhase() || p.Phases != e.Phases || p.SpanName != "ruralz.filter."+e.Policy {
				t.Errorf("Route %s %s = %+v, want the entry %+v", rt.Name, e.Policy, *p, e)
			}
			if fakeOf(p.Filter) == nil || p.Metrics == nil || p.Metrics != s.Metrics.Policy(e.Policy) {
				t.Errorf("Route %s %s: Filter %v, Metrics %p; want the built Filter and the plan's handles", rt.Name, e.Policy, p.Filter, p.Metrics)
			}
			if lf, ok := p.Filter.(*limitFilter); (p.Consumptive != nil) != ok || (ok && p.Consumptive != lf) {
				t.Errorf("Route %s %s: Consumptive %v, want the Filter when consumptive", rt.Name, e.Policy, p.Consumptive)
			}
		}
	}
	orders := s.LegChains["orders"]
	var legPolicies []*snapshot.Policy
	for ph := range phase.Count {
		for _, p := range orders.Phases[ph] {
			if !slices.Contains(legPolicies, p) {
				legPolicies = append(legPolicies, p)
			}
		}
	}
	if got := names(legPolicies); !slices.Equal(got, []string{"up-hdr", "up-tr"}) || legPolicies[0].Index != 0 || legPolicies[1].Index != 1 {
		t.Errorf("orders leg Policies = %v, want up-hdr and up-tr indexed 0 and 1 within the leg", got)
	}
	if len(s.LegChains) != 2 {
		t.Errorf("LegChains = %v, want orders and audit", s.LegChains)
	}
}

// distinctEntries returns the client entries of ch, each Policy and scope
// once.
func distinctEntries(ch *hub.Chain) []hub.Entry {
	var out []hub.Entry
	for ph := range phase.Count {
		for _, e := range ch.Client[ph] {
			if !slices.ContainsFunc(out, func(x hub.Entry) bool { return x.Policy == e.Policy && x.Scope == e.Scope }) {
				out = append(out, e)
			}
		}
	}
	return out
}

// TestRouteSettings covers each compiled Route: Routes in name order with
// Index their position, the CEL route view prepared once, the bound
// listeners (spec.listeners, else every listener) in name order, the
// protocol, the timeout (spec.timeout, else and for 0 the 15 s default),
// the largest stateStoreTimeout of its State Store Policies, its metric
// handles, and its forwarder: the plain-upstreams forwarder, or the
// composition.
func TestRouteSettings(t *testing.T) {
	h := newHarness(t)
	s := h.mustCompile(h.validate(
		doc("Gateway", "edge", "  listeners:\n    - name: public\n      protocol: http\n      port: 8080\n    - name: internal\n      protocol: http\n      port: 8081\n"+
			"  stateStore:\n    timeout: 40ms\n"),
		upstreamDoc("orders", "127.0.0.1:9001", ""),
		upstreamDoc("audit", "127.0.0.1:9002", ""),
		doc("Route", "z", "  match:\n    path:\n      prefix: /z\n  listeners: [public, internal]\n  timeout: 5s\n  upstreams:\n    - name: orders\n"+attach("rl", "cache")),
		doc("Route", "m", "  match:\n    path:\n      prefix: /m\n  listeners: [internal]\n  timeout: 0s\n  upstreams:\n    - name: orders\n"+attach("hdr")),
		"apiVersion: ruralz/v1beta1\nkind: Route\nmetadata:\n  name: c\n  labels:\n    team: shop\nspec:\n  match:\n    path:\n      prefix: /c\n"+
			"  composition:\n    mode: sequential\n    steps:\n      - name: s1\n        upstream: audit\n        path: /x\n",
		policyDoc("rl", "ratelimit", rateLimitConfig, "  stateStoreTimeout: 80ms\n"),
		policyDoc("cache", "cache", cacheConfig, ""),
		policyDoc("hdr", "headers", headersConfig, ""),
	), nil).Snapshot
	if got := names2(s.Routes); !slices.Equal(got, []string{"c", "m", "z"}) {
		t.Fatalf("Routes = %v, want name order", got)
	}
	for i, rt := range s.Routes {
		if int(rt.Index) != i || rt.View == nil || rt.View.Name != rt.Name || rt.View.Prepared == nil || rt.Metrics != s.Metrics.Route(rt.Name) ||
			rt.Protocol != v1alpha1.UpstreamProtocolHTTP {
			t.Errorf("Route %s: Index %d, View %+v, Metrics %p, Protocol %s", rt.Name, rt.Index, rt.View, rt.Metrics, rt.Protocol)
		}
	}
	c, m, z := s.Routes[0], s.Routes[1], s.Routes[2]
	if c.View.Labels["team"] != "shop" || !slices.Contains(h.cel.routes, c.View) {
		t.Errorf("Route c view = %+v, want its labels, prepared by the CEL compiler", c.View)
	}
	for _, tc := range []struct {
		rt        *snapshot.Route
		listeners []string
		timeout   time.Duration
		storeMax  time.Duration
	}{
		{c, []string{"internal", "public"}, 15 * time.Second, 0},
		{m, []string{"internal"}, 15 * time.Second, 0},
		{z, []string{"internal", "public"}, 5 * time.Second, 80 * time.Millisecond},
	} {
		if !slices.Equal(tc.rt.Listeners, tc.listeners) || tc.rt.Timeout != tc.timeout || tc.rt.StreamTimeout != tc.timeout || tc.rt.StateStoreMax != tc.storeMax {
			t.Errorf("Route %s: listeners %v, timeout %v, of a stream %v, StateStoreMax %v; want %v, %v for both, %v",
				tc.rt.Name, tc.rt.Listeners, tc.rt.Timeout, tc.rt.StreamTimeout, tc.rt.StateStoreMax, tc.listeners, tc.timeout, tc.storeMax)
		}
		if tc.rt.Decoder != nil || tc.rt.Upgrade != nil || tc.rt.Calls != nil {
			t.Errorf("Route %s of an http Upstream has a Decoder or a Server", tc.rt.Name)
		}
	}
	if _, ok := c.Forward.(*composition.Composition); !ok {
		t.Errorf("Route c Forward = %T, want the composition", c.Forward)
	}
	if _, ok := z.Forward.(*forward.Forwarder); !ok {
		t.Errorf("Route z Forward = %T, want the plain-upstreams forwarder", z.Forward)
	}
}

// TestPluginTimeout: the snapshot holds the largest limits.timeout of the
// Plugins whose Policies some Route runs, on its client leg or on an
// Upstream leg, the default for a Plugin that sets none; a Plugin no Route
// runs does not count, and a Revision without Plugins has 0.
func TestPluginTimeout(t *testing.T) {
	for _, tc := range []struct {
		name         string
		route, up    string // Policies attached at the Route and at its Upstream
		slow, faster string // spec.limits of the Plugins
		want         time.Duration
	}{
		{name: "no Plugin runs", slow: "  limits: {timeout: 3s}\n", want: 0},
		{name: "one without limits", route: "slow", want: pluginhost.DefaultTimeout},
		{name: "one whose limits set no timeout", route: "slow", slow: "  limits: {memoryBytes: 1Mi}\n", want: pluginhost.DefaultTimeout},
		{name: "the larger on the client leg", route: "slow", up: "faster", slow: "  limits: {timeout: 3s}\n", faster: "  limits: {timeout: 2s}\n", want: 3 * time.Second},
		{name: "the larger on the Upstream leg", route: "slow", up: "faster", slow: "  limits: {timeout: 1s}\n", faster: "  limits: {timeout: 2s}\n", want: 2 * time.Second},
		{name: "the larger one unused", up: "faster", slow: "  limits: {timeout: 3s}\n", faster: "  limits: {timeout: 2s}\n", want: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			at := func(policy string) string {
				if policy == "" {
					return ""
				}
				return attach(policy)
			}
			s := h.mustCompile(h.validate(
				gateway(""), upstreamDoc("orders", "127.0.0.1:9001", at(tc.up)), routeDoc("a", "/a", "orders", at(tc.route)),
				pluginDoc("slow-plugin", "onRequestHeaders", tc.slow), pluginPolicyDoc("slow", "slow-plugin"),
				pluginDoc("faster-plugin", "onUpstreamRequest", tc.faster), pluginPolicyDoc("faster", "faster-plugin"),
			), nil).Snapshot
			if s.PluginTimeout != tc.want {
				t.Errorf("PluginTimeout = %v, want %v", s.PluginTimeout, tc.want)
			}
		})
	}
}

// names2 returns the Route names of rs.
func names2(rs []*snapshot.Route) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Name
	}
	return out
}

// TestBodyNeeds covers each Route's body decisions: the request body is
// gated for a client Policy that gates it (an onRequestBody Policy, a
// transform.request whose config needs the body), for an Upstream-scope
// transform.request that needs it, and for a composition that does; it has to
// be strict JSON where a CEL field of such a Policy reads it, or where its
// Filter says that it does, whatever its type, on the client leg or on an
// Upstream leg; the client response is gated for a client-scope
// transform.response whose config or when reads the body, never for an
// Upstream-scope one; it is teed for a cache Policy. The legs ask for a response
// the Node can read for a transform.response of either scope that reads a body.
func TestBodyNeeds(t *testing.T) {
	const (
		bodyRule   = `{"rule":"request.body.amount < 100"}`
		headerRule = `{"rule":"request.method == \"GET\""}`
		schema     = `{"schema":{"type":"object"}}`
		bodyTR     = `{"body":"request.body"}`
		removeTR   = `{"remove":[{"target":"body","name":"secret"}]}`
		valueTR    = `{"set":[{"target":"header","name":"x-t","valueExpression":"request.body.id"}]}`
		headerTR   = `{"set":[{"target":"header","name":"x-t","valueExpression":"\"1\""}]}`
		bodyResp   = `{"remove":[{"target":"body","name":"secret"}]}`
		valueResp  = `{"set":[{"target":"header","name":"x-r","valueExpression":"response.body.id"}]}`
		headerResp = `{"set":[{"target":"header","name":"x-r","valueExpression":"\"1\""}]}`
	)
	for _, tc := range []struct {
		name             string
		typ, config      string
		when             string
		upstream         bool
		readsJSON        bool // what the Policy's Filter says of itself
		want             snapshot.BodyNeeds
		compositionGates bool
	}{
		{name: "response when reads the body", typ: "transform.response", config: headerResp, when: "response.body.ok == true", want: snapshot.BodyNeeds{ResponseGate: true, Readable: true, ResponseJSON: true}},
		{name: "response when reads the status", typ: "transform.response", config: headerResp, when: "response.status == 200"},
		{name: "headers", typ: "headers", config: headersConfig},
		{name: "body rule", typ: "authz.cel", config: bodyRule, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "header rule", typ: "authz.cel", config: headerRule},
		{name: "schema", typ: "validation.json-schema", config: schema, want: snapshot.BodyNeeds{RequestGate: true}},
		{name: "schema with a when on the body", typ: "validation.json-schema", config: schema, when: `request.body.kind == "x"`, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "schema with a when on the header", typ: "validation.json-schema", config: schema, when: `request.method == "POST"`, want: snapshot.BodyNeeds{RequestGate: true}},
		{name: "schema whose Filter reads the body", typ: "validation.json-schema", config: schema, readsJSON: true, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "client body transform", typ: "transform.request", config: bodyTR, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "client body operation", typ: "transform.request", config: removeTR, want: snapshot.BodyNeeds{RequestGate: true}},
		{name: "client Filter that reads the body", typ: "transform.request", config: removeTR, readsJSON: true, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "client header from the body", typ: "transform.request", config: valueTR, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "client header transform", typ: "transform.request", config: headerTR},
		{name: "upstream body transform", typ: "transform.request", config: bodyTR, upstream: true, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "upstream header from the body", typ: "transform.request", config: valueTR, upstream: true, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "upstream header transform", typ: "transform.request", config: headerTR, upstream: true},
		{name: "upstream body operation", typ: "transform.request", config: removeTR, upstream: true, want: snapshot.BodyNeeds{RequestGate: true}},
		{name: "upstream Filter that reads the body", typ: "transform.request", config: removeTR, upstream: true, readsJSON: true, want: snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}},
		{name: "client body response", typ: "transform.response", config: bodyResp, want: snapshot.BodyNeeds{ResponseGate: true, Readable: true}},
		{name: "client header from the response", typ: "transform.response", config: valueResp, want: snapshot.BodyNeeds{ResponseGate: true, Readable: true, ResponseJSON: true}},
		{name: "client header response", typ: "transform.response", config: headerResp},
		{name: "upstream body response", typ: "transform.response", config: bodyResp, upstream: true, want: snapshot.BodyNeeds{Readable: true}},
		{name: "upstream when reads the body", typ: "transform.response", config: headerResp, when: "response.body.ok == true", upstream: true, want: snapshot.BodyNeeds{Readable: true, ResponseJSON: true}},
		{name: "upstream header from the response", typ: "transform.response", config: valueResp, upstream: true, want: snapshot.BodyNeeds{Readable: true, ResponseJSON: true}},
		{name: "upstream header response", typ: "transform.response", config: headerResp, upstream: true},
		{name: "cache", typ: "cache", config: cacheConfig, want: snapshot.BodyNeeds{ResponseTee: true}},
		{name: "composition", typ: "headers", config: headersConfig, compositionGates: true, want: snapshot.BodyNeeds{RequestGate: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.behave(v1alpha1.PolicyType(tc.typ), "p", behavior{readsJSON: tc.readsJSON})
			upPolicies, routePolicies := "", attach("p")
			if tc.upstream {
				upPolicies, routePolicies = attach("p"), ""
			}
			route := routeDoc("r", "/", "orders", routePolicies)
			if tc.compositionGates {
				route = doc("Route", "r", "  match:\n    path:\n      prefix: /\n    methods: [POST]\n  composition:\n    mode: aggregate\n    steps:\n"+
					"      - name: s1\n        upstream: orders\n        path: /one\n      - name: s2\n        upstream: audit\n        path: /two\n"+routePolicies)
			}
			when := ""
			if tc.when != "" {
				when = "  when: '" + tc.when + "'\n"
			}
			s := h.mustCompile(h.validate(
				gateway(""), upstreamDoc("orders", "127.0.0.1:9001", upPolicies), upstreamDoc("audit", "127.0.0.1:9002", ""),
				route, policyDoc("p", tc.typ, tc.config, when),
			), nil).Snapshot
			if got := s.Routes[0].Body; got != tc.want {
				t.Errorf("Body = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// compositionDoc returns the Route name matching path prefix prefix, a
// composition of mode over the Upstreams orders and audit whose first step
// has the spec lines first.
func compositionDoc(name, prefix, mode, first string) string {
	return doc("Route", name, "  match:\n    path:\n      prefix: "+prefix+"\n    methods: [POST]\n  composition:\n    mode: "+mode+"\n    steps:\n"+
		"      - name: s1\n        upstream: orders\n        method: GET\n"+first+
		"      - name: s2\n        upstream: audit\n        method: GET\n        path: /two\n")
}

// TestStrictJSON covers the CEL fields of a Route itself: a composition step
// whose when or pathExpression reads request.body makes the Route hold a JSON
// body to strict JSON, one that reads the request's head does not; no field of
// another Route counts.
func TestStrictJSON(t *testing.T) {
	h := newHarness(t)
	s := h.mustCompile(h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), upstreamDoc("audit", "127.0.0.1:9002", ""),
		compositionDoc("when", "/when", "conditional", "        path: /one\n        when: request.body.kind == \"a\"\n"),
		compositionDoc("path", "/path", "sequential", "        pathExpression: \"'/' + request.body.id\"\n"),
		compositionDoc("head", "/head", "conditional", "        path: /one\n        when: request.path == \"/head/a\"\n"),
		routeDoc("plain", "/plain", "orders", ""),
	), nil).Snapshot
	for name, want := range map[string]snapshot.BodyNeeds{
		"when": {RequestGate: true, StrictJSON: true}, "path": {RequestGate: true, StrictJSON: true}, "head": {}, "plain": {},
	} {
		if got := routeOf(t, s, name).Body; got != want {
			t.Errorf("%s: Body = %+v, want %+v", name, got, want)
		}
	}
	res := h.validate(gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("r", "/", "orders", attach("p")),
		policyDoc("p", "authz.cel", `{"rule":"request.body.amount < 100"}`, ""))
	r, _ := res.Validated.Bundle.Get(hub.ID{Kind: v1alpha1.KindRoute, Name: "r"})
	ch := res.Validated.Chains["r"]
	b := &build{byKey: map[attachKey]*attachment{}}
	for _, e := range distinct(&ch.Client) {
		b.byKey[attachKey{policy: e.Policy, scope: e.Scope, phases: e.Phases}] = &attachment{readsRequest: true}
	}
	if !b.readsRequest(r, ch) {
		t.Error("a Policy that reads the body is not among the readers of its Route")
	}
}

// TestChunkSubscribers covers BodyNeeds.Chunks and Readable: a Plugin in onChunk
// sets both on the Routes that run it, on their client leg or on the leg of an
// Upstream they forward to, a composition step's included; one in
// onUpstreamResponseBody, which gets the body whole, sets Readable alone, and one
// in another Phase neither.
func TestChunkSubscribers(t *testing.T) {
	events := snapshot.BodyNeeds{Chunks: true, Readable: true}
	for _, tc := range []struct {
		name               string
		phase              string
		gw, route, up      string
		needs              snapshot.BodyNeeds // of a Route the Plugin runs on
		direct, other, all bool
	}{
		{name: "gateway", phase: "onChunk", gw: attach("p"), needs: events, direct: true, other: true, all: true},
		{name: "route", phase: "onChunk", route: attach("p"), needs: events, direct: true},
		{name: "upstream", phase: "onChunk", up: attach("p"), needs: events, direct: true, all: true},
		{name: "whole bodies of an Upstream", phase: "onUpstreamResponseBody", up: attach("p"), needs: snapshot.BodyNeeds{Readable: true}, direct: true, all: true},
		{name: "the client response, whose body no Plugin reads", phase: "onResponse", route: attach("p"), needs: events},
		{name: "another Phase", phase: "onRequestHeaders", route: attach("p"), needs: events},
		{name: "nothing", phase: "onChunk", needs: events},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			s := h.mustCompile(h.validate(
				gateway(tc.gw), upstreamDoc("orders", "127.0.0.1:9001", tc.up), upstreamDoc("audit", "127.0.0.1:9002", ""),
				routeDoc("direct", "/direct", "orders", tc.route), routeDoc("other", "/other", "audit", ""),
				compositionDoc("all", "/all", "conditional", "        path: /one\n        when: request.path == \"/all/a\"\n"),
				pluginDoc("guard", tc.phase, ""), pluginPolicyDoc("p", "guard"),
			), nil).Snapshot
			for name, runs := range map[string]bool{"direct": tc.direct, "other": tc.other, "all": tc.all} {
				var want snapshot.BodyNeeds
				if runs {
					want = tc.needs
				}
				if got := routeOf(t, s, name).Body; got != want {
					t.Errorf("%s: Body = %+v, want %+v", name, got, want)
				}
			}
		})
	}
}

// TestUpstreamRefusals covers the Upstreams step 10 refuses: a hashKey,
// retryOn or failureWhen the snapshot's Builder refuses is a finding at
// its field, and an Upstream the Upstream layer refuses (upstream.Manager.Check),
// such as a client certificate that does not pair with its key, is one at
// its spec; every refusal is reported and the Upstream set stays
// uncompiled, so no runtime opens.
func TestUpstreamRefusals(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	other, err := pki.NewCA(pki.CAOptions{NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.env.set("RURALZ_SECRET_CERT", string(ca.CertPEM))
	h.env.set("RURALZ_SECRET_KEY", string(other.KeyPEM))
	const hashKey, retryOn, failureWhen = `request.headers["x-user"]`, `response.status == 502`, `response.status == 500`
	h.cel.refuse(hashKey, "RZ-CFG-015")
	h.cel.refuse(retryOn, "RZ-CFG-014")
	h.cel.refuse(failureWhen, "RZ-CFG-015")
	got := h.rejects(h.validate(
		gateway(""),
		upstreamDoc("hashed", "127.0.0.1:9001", "  loadBalancing:\n    algorithm: ring-hash\n    hashKey: '"+hashKey+"'\n"),
		upstreamDoc("retried", "127.0.0.1:9002", "  retries:\n    retryOn: '"+retryOn+"'\n  circuitBreaker:\n    failureWhen: '"+failureWhen+"'\n"),
		upstreamDoc("paired", "127.0.0.1:9003", "  tls:\n    clientCertificate: {secretRef: {provider: env, name: RURALZ_SECRET_CERT}}\n"+
			"    clientKey: {secretRef: {provider: env, name: RURALZ_SECRET_KEY}}\n"),
		upstreamDoc("fine", "127.0.0.1:9004", ""),
		routeDoc("a", "/a", "hashed", ""), routeDoc("b", "/b", "retried", ""), routeDoc("c", "/c", "paired", ""), routeDoc("d", "/d", "fine", ""),
	))
	want := []string{
		"error RZ-CFG-015 Upstream/hashed spec.loadBalancing.hashKey: " + refusedMessage,
		"error RZ-CFG-014 Upstream/retried spec.retries.retryOn: " + refusedMessage,
		"error RZ-CFG-015 Upstream/retried spec.circuitBreaker.failureWhen: " + refusedMessage,
		"error RZ-CFG-026 Upstream/paired spec:",
	}
	if len(got) != len(want) {
		t.Fatalf("findings\n%s\nwant %d", strings.Join(got, "\n"), len(want))
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("finding %d = %q, want %q", i, got[i], want[i])
		}
	}
	if got := h.runtimes(); len(got) != 0 {
		t.Errorf("Upstream runtimes = %v, want none", got)
	}
}

// TestUpstreamPrograms covers the programs an Upstream runtime gets: its
// hashKey, retryOn and failureWhen compiled once at their places by the
// snapshot's Builder, a ring-hash Upstream compiling only with its
// hashKey; an Upstream no Route reaches compiles none.
func TestUpstreamPrograms(t *testing.T) {
	h := newHarness(t)
	h.mustCompile(h.validate(
		gateway(""),
		upstreamDoc("orders", "127.0.0.1:9001", "  loadBalancing:\n    algorithm: ring-hash\n    hashKey: request.path\n"+
			"  retries:\n    retryOn: 'response.status == 502'\n  circuitBreaker:\n    failureWhen: 'response.status == 500'\n"),
		upstreamDoc("idle", "127.0.0.1:9002", "  retries:\n    retryOn: 'response.status == 504'\n"),
		routeDoc("a", "/a", "orders", ""),
	), nil)
	for _, tc := range []struct {
		src   string
		place expr.PlaceID
	}{
		{"request.path", expr.PlaceHashKey},
		{"response.status == 502", expr.PlaceRetryOn},
		{"response.status == 500", expr.PlaceFailureWhen},
	} {
		if got := h.cel.sitesOf(tc.src); len(got) != 1 || !reflect.DeepEqual(got[0], expr.Site{Place: tc.place}) {
			t.Errorf("%q compiled at %+v, want once at %s", tc.src, got, tc.place)
		}
	}
	if got := h.cel.sitesOf("response.status == 504"); len(got) != 0 {
		t.Errorf("the unreached Upstream's retryOn compiled at %+v", got)
	}
	if got := h.runtimes(); !slices.Equal(got, []string{"orders"}) {
		t.Errorf("runtimes = %v, want orders", got)
	}
}

// TestForwarderRefusals covers the forwarders step 10 refuses, which
// validation refuses first: a plain-upstreams forwarder is a finding at
// the Route's spec.upstreams, a composition at its spec.composition.
func TestForwarderRefusals(t *testing.T) {
	h := newHarness(t)
	res := h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), upstreamDoc("audit", "127.0.0.1:9002", ""),
		routeDoc("a", "/a", "orders", ""),
		doc("Route", "c", "  match:\n    path:\n      prefix: /c\n  composition:\n    mode: sequential\n    steps:\n"+
			"      - name: s1\n        upstream: orders\n        path: /one\n      - name: s2\n        upstream: audit\n        path: /two\n"),
	)
	// Edit the typed views the compiler reads, past validation.
	a, _ := res.Validated.Bundle.Route("a")
	a.Spec.Upstreams = append(a.Spec.Upstreams, a.Spec.Upstreams[0])
	one := int32(1)
	gatewayOf(t, res.Validated).Spec.Limits = &v1alpha1.Limits{MaxCompositionSteps: &one}
	got := h.rejects(res)
	want := []string{
		`error RZ-CFG-005 Route/a spec.upstreams: Route "a": upstreams names Upstream "orders" twice`,
		`error RZ-CFG-031 Route/c spec.composition: composition: route "c": composition has 2 steps, more than limits.maxCompositionSteps (1)`,
	}
	if len(got) != len(want) {
		t.Fatalf("findings\n%s\nwant %d", strings.Join(got, "\n"), len(want))
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("finding %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// gatewayOf returns the typed Gateway of v.
func gatewayOf(t *testing.T, v *hub.Validated) *v1alpha1.Gateway {
	t.Helper()
	for _, r := range v.Bundle.Resources() {
		if gw, ok := hub.Object[v1alpha1.Gateway](r); ok && gw != nil {
			return gw
		}
	}
	t.Fatal("no Gateway")
	return nil
}

// TestRouters covers the Routers: one per listener, over the Routes bound
// to it, matching with their compiled match.when; a match.when the
// Builder refuses is a finding at the Route's spec.match.when, and a
// Router the Router package refuses, such as two Routes with identical
// match criteria, which validation refuses first, one at the listener.
func TestRouters(t *testing.T) {
	h := newHarness(t)
	docs := []string{
		doc("Gateway", "edge", "  listeners:\n    - name: public\n      protocol: http\n      port: 8080\n    - name: internal\n      protocol: http\n      port: 8081\n"),
		upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("open", "/shop", "orders", ""),
		doc("Route", "posts", "  match:\n    path:\n      prefix: /shop\n    when: request.method == \"POST\"\n  upstreams:\n    - name: orders\n"),
		doc("Route", "admin", "  match:\n    path:\n      prefix: /admin\n  listeners: [internal]\n  upstreams:\n    - name: orders\n"),
	}
	s := h.mustCompile(h.validate(docs...), nil).Snapshot
	if len(s.Routers) != 2 {
		t.Fatalf("Routers = %v, want one per listener", s.Routers)
	}
	for _, tc := range []struct{ listener, method, path, want string }{
		{"public", http.MethodGet, "/shop/cart", "open"},
		{"public", http.MethodPost, "/shop/cart", "posts"},
		{"public", http.MethodGet, "/admin", ""},
		{"internal", http.MethodGet, "/admin/x", "admin"},
		{"internal", http.MethodPost, "/shop", "posts"},
	} {
		if got := match(t, s, tc.listener, tc.method, tc.path); got != tc.want {
			t.Errorf("%s %s %s matched %q, want %q", tc.listener, tc.method, tc.path, got, tc.want)
		}
	}

	h = newHarness(t)
	h.cel.refuse(`request.method == "POST"`, "RZ-CFG-015")
	if got := h.rejects(h.validate(docs...)); len(got) != 1 || !strings.Contains(got[0], "error RZ-CFG-015 Route/posts spec.match.when: "+refusedMessage) {
		t.Errorf("findings = %q, want the refused match.when", got)
	}

	h = newHarness(t)
	res := h.validate(docs...)
	posts, _ := res.Validated.Bundle.Route("posts")
	open, _ := res.Validated.Bundle.Route("open")
	posts.Spec.Match = open.Spec.Match
	got := h.rejects(res)
	if len(got) != 2 || !strings.Contains(got[0], `error RZ-CFG-023 Gateway/edge spec.listeners[name=public]: router: routes "open" and "posts" have identical match criteria`) ||
		!strings.Contains(got[1], `error RZ-CFG-023 Gateway/edge spec.listeners[name=internal]:`) {
		t.Errorf("findings\n%s\nwant one per listener", strings.Join(got, "\n"))
	}
}

// match returns the name of the Route the Router of listener l matches for
// a request with method and path, "" for none.
func match(t *testing.T, s *snapshot.Snapshot, l, method, path string) string {
	t.Helper()
	r := s.Routers[l]
	if r == nil {
		t.Fatalf("no Router for listener %s", l)
	}
	req := &expr.Request{Method: method, Scheme: "http", Host: "shop.example", Path: path, Header: http.Header{}}
	q := &snapshot.MatchRequest{Host: "shop.example", Path: path, Method: method, Header: http.Header{}, Vars: &expr.Vars{Request: req, Now: t0}}
	res := r.Match(q, nil)
	if res.Err != nil {
		t.Fatalf("Match: %v", res.Err)
	}
	if res.Route < 0 {
		return ""
	}
	return s.Routes[res.Route].Name
}

// TestNoRoutes covers a Revision without Routes: it compiles to a
// snapshot with no Route, an empty Router per listener, an empty Upstream
// set and no Filter.
func TestNoRoutes(t *testing.T) {
	h := newHarness(t)
	c := h.mustCompile(h.validate(gateway(""), upstreamDoc("idle", "127.0.0.1:9000", ""), policyDoc("hdr", "headers", headersConfig, "")), nil)
	s := c.Snapshot
	if len(s.Routes) != 0 || len(s.Routers) != 1 || s.Routers["http"] == nil || len(s.LegChains) != 0 || len(h.builds()) != 0 || c.UpstreamConnections != 0 {
		t.Errorf("snapshot: %d Routes, Routers %v, LegChains %v, %d builds, %d connections", len(s.Routes), s.Routers, s.LegChains, len(h.builds()), c.UpstreamConnections)
	}
	if got := match(t, s, "http", http.MethodGet, "/"); got != "" {
		t.Errorf("the empty Router matched %q", got)
	}
	if got := h.runtimes(); len(got) != 0 {
		t.Errorf("Upstream runtimes = %v, want none", got)
	}
}

// TestUpstreamConnections covers the connection total: the summed
// circuitBreaker.maxConnections of the Upstreams some Route reaches, 1,024
// for one that sets none.
func TestUpstreamConnections(t *testing.T) {
	h := newHarness(t)
	c := h.mustCompile(h.validate(
		gateway(""),
		upstreamDoc("orders", "127.0.0.1:9001", "  circuitBreaker:\n    maxConnections: 10\n"),
		upstreamDoc("audit", "127.0.0.1:9002", ""),
		upstreamDoc("idle", "127.0.0.1:9003", "  circuitBreaker:\n    maxConnections: 99\n"),
		routeDoc("a", "/a", "orders", ""), routeDoc("b", "/b", "audit", ""),
	), nil)
	if c.UpstreamConnections != 10+1024 {
		t.Errorf("UpstreamConnections = %d, want 1034", c.UpstreamConnections)
	}
}
