// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// checkedToolchain is the pipeline with the offline checks of every Policy
// type, as every binary builds it, and its CEL compiler.
var checkedToolchain = sync.OnceValues(func() (*toolchain, error) {
	c, err := cel.New()
	if err != nil {
		return nil, err
	}
	p, err := pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: c, Workers: 1})
	if err != nil {
		return nil, err
	}
	return &toolchain{pipe: p, cel: c}, nil
})

// zeroReader is an io.Reader of zero bytes: a fixed throttle key.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// newBuiltinHarness returns a harness that compiles with the real Filters
// and the real policy engines, which take their policy artifacts from arts,
// over the pipeline with every offline check.
func newBuiltinHarness(t *testing.T, arts hub.PolicyArtifacts) *harness {
	t.Helper()
	tc, err := checkedToolchain()
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(d *Deps) {
		table, err := builtintest.New(builtin.Options{Clock: d.Clock, Entropy: zeroReader{}, Rand: fixedSource{}})
		if err != nil {
			t.Fatal(err)
		}
		d.Filters, d.Pipeline, d.CEL, d.Engines, d.PolicyArtifacts = table, tc.pipe, tc.cel, checks.Engines(), arts
	})
	h.tc = tc
	return h
}

// TestStrictJSONOfBuiltinFilters covers what the real Filters say of the
// request body: an authz.opa or authz.cedar Policy that reads it, whose
// inline policy does or whose bundle declares it, at Gateway and at Route
// scope, and a transform.request that edits it as JSON, on the client leg and
// on an Upstream leg, hold the JSON bodies of their Routes to strict JSON;
// one that reads the head of the request, a transform of the body's bytes,
// and a validation.json-schema, which refuses such a body itself, do not.
func TestStrictJSONOfBuiltinFilters(t *testing.T) {
	regoBody, regoHead := pinnedRef("rego-body", "a"), pinnedRef("rego-head", "b")
	cedarBody, cedarHead := pinnedRef("cedar-body", "c"), pinnedRef("cedar-head", "d")
	layers := map[string]string{
		regoBody: "package a\nallow if input.request.body.ok", regoHead: "package a\nallow if input.request.method == \"GET\"",
		cedarBody: "permit(principal, action, resource) when { context.request.body.ok };", cedarHead: "permit(principal, action, resource);",
	}
	types := map[string]string{cedarBody: hub.MediaTypeCedar, cedarHead: hub.MediaTypeCedar}
	const gr, gru = "Gateway Route", "Gateway Route Upstream" // the scopes a type allows
	gated, strict := snapshot.BodyNeeds{RequestGate: true}, snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}
	for _, tc := range []struct {
		name, typ, config, scopes string
		want                      snapshot.BodyNeeds
	}{
		{"opa module that reads the body", "authz.opa", `{"query":"data.a.allow","module":"package a\nallow if input.request.body.ok"}`, gr, strict},
		{"opa module that reads all of the input", "authz.opa", `{"query":"data.a.allow","module":"package a\nallow if count(input.request) > 0"}`, gr, strict},
		{"opa module that reads the head", "authz.opa", `{"query":"data.a.allow","module":"package a\nallow if input.request.method == \"GET\""}`, gr, snapshot.BodyNeeds{}},
		{"opa bundle that declares the body", "authz.opa", `{"query":"data.a.allow","bundle":"` + regoBody + `","readsBody":true}`, gr, strict},
		{"opa bundle that does not", "authz.opa", `{"query":"data.a.allow","bundle":"` + regoHead + `"}`, gr, snapshot.BodyNeeds{}},
		{"cedar policy that reads the body", "authz.cedar", `{"policies":"permit(principal, action, resource) when { context.request.body.ok };"}`, gr, strict},
		{"cedar policy that tests for the body", "authz.cedar", `{"policies":"permit(principal, action, resource) unless { context.request has body };"}`, gr, strict},
		{"cedar policy that reads the head", "authz.cedar", `{"policies":"permit(principal, action, resource);"}`, gr, snapshot.BodyNeeds{}},
		{"cedar bundle that declares the body", "authz.cedar", `{"bundle":"` + cedarBody + `","readsBody":true}`, gr, strict},
		{"cedar bundle that does not", "authz.cedar", `{"bundle":"` + cedarHead + `"}`, gr, snapshot.BodyNeeds{}},
		{"transform that removes a member", "transform.request", `{"remove":[{"target":"body","name":"role"}]}`, gru, strict},
		{"transform that sets a member", "transform.request", `{"set":[{"target":"body","name":"role","valueExpression":"\"user\""}]}`, gru, strict},
		{"transform that writes its own body", "transform.request", `{"body":"\"x\"","contentType":"text/plain"}`, gru, gated},
		{"transform of the bytes", "transform.request", `{"replace":[{"pattern":"a","replacement":"b"}]}`, gru, gated},
		{"transform of the head", "transform.request", `{"remove":[{"target":"header","name":"x-a"}]}`, gru, snapshot.BodyNeeds{}},
		{"schema", "validation.json-schema", `{"schema":{"type":"object"}}`, "Route", gated},
	} {
		for scope, at := range map[string]struct{ gw, route, up string }{
			"Gateway": {gw: attach("p")}, "Route": {route: attach("p")}, "Upstream": {up: attach("p")},
		} {
			if !strings.Contains(tc.scopes, scope) {
				continue
			}
			t.Run(tc.name+"/"+scope, func(t *testing.T) {
				h := newBuiltinHarness(t, &artifactsFake{layers: layers, types: types})
				s := h.mustCompile(h.validate(gateway(at.gw), upstreamDoc("orders", "127.0.0.1:9001", at.up),
					routeDoc("r", "/", "orders", at.route), policyDoc("p", tc.typ, tc.config, "")), nil).Snapshot
				if got := routeOf(t, s, "r").Body; got != tc.want {
					t.Errorf("Body = %+v, want %+v", got, tc.want)
				}
			})
		}
	}
}

// TestBuiltinTables covers the compiler over the real Filter tables
// (internal/filter/builtin), as ruralzd injects them, and the offline
// checks: a Revision attaching the served Policy types that need no fetch
// builds every attachment with the BuildEnv the compiler gives, its limit
// Filters consumptive, and a Route without a cache Policy that overlaps a
// cache Route gets that Route's Response Cache Filter, an Invalidator, as
// its invalidation entry; Discard closes every Filter.
func TestBuiltinTables(t *testing.T) {
	h := newBuiltinHarness(t, nil)
	c := h.mustCompile(h.validate(
		gateway(attach("cors")),
		upstreamDoc("orders", "127.0.0.1:9001", attach("up-hdr")),
		routeDoc("shop", "/shop", "orders", attach("key", "ip", "geo", "rl", "quota", "cache", "hdr", "resp")),
		routeDoc("writer", "/shop/", "orders", attach("hdr")),
		routeDoc("checkout", "/checkout", "orders", attach("rule", "schema", "body")),
		policyDoc("cors", "cors", corsConfig, ""),
		policyDoc("key", "auth.api-key", `{}`, ""),
		policyDoc("ip", "authz.ip", `{"allow":["10.0.0.0/8"]}`, ""),
		policyDoc("geo", "authz.geoip", `{"deny":["KP"]}`, ""),
		policyDoc("rl", "ratelimit", `{"key":"source.ip","limits":[{"requests":100,"window":"1s"}]}`, ""),
		policyDoc("quota", "quota", `{"consumerQuota":"daily"}`, ""),
		policyDoc("cache", "cache", cacheConfig, ""),
		policyDoc("hdr", "headers", headersConfig, ""),
		policyDoc("resp", "transform.response", `{"set":[{"target":"header","name":"x-r","valueExpression":"\"1\""}]}`, ""),
		policyDoc("rule", "authz.cel", `{"rule":"request.body.amount < 100"}`, ""),
		policyDoc("schema", "validation.json-schema", `{"schema":{"type":"object"}}`, ""),
		policyDoc("body", "transform.request", `{"body":"request.body"}`, ""),
		policyDoc("up-hdr", "headers", headersConfig, ""),
		"apiVersion: ruralz/v1alpha1\nkind: Consumer\nmetadata:\n  name: acme\nspec:\n  credentials:\n    apiKeys:\n"+
			"      - name: k1\n        hash: \"sha256:abababababababababababababababababababababababababababababababab\"\n"+
			"  quotas:\n    - name: daily\n      unit: requests\n      limit: 1000\n      window: 24h\n",
	), nil)
	routes := map[string]*snapshot.Route{}
	for _, rt := range c.Snapshot.Routes {
		routes[rt.Name] = rt
	}
	var cacheFilter filter.Filter
	for _, p := range routes["shop"].Chain.Policies {
		if p.Filter == nil {
			t.Errorf("shop: %s has no Filter", p.Name)
		}
		switch p.Name {
		case "rl", "quota":
			if p.Consumptive == nil {
				t.Errorf("shop: %s is not consumptive", p.Name)
			}
		case "cache":
			cacheFilter = p.Filter
		}
	}
	entry := entries(routes["writer"])
	if len(entry) != 1 || entry[0].Filter != cacheFilter {
		t.Fatalf("writer invalidation entries = %v, want shop's cache Filter", names(entry))
	}
	if _, ok := entry[0].Filter.(filter.Invalidator); !ok {
		t.Errorf("the Response Cache Filter %T is no Invalidator", entry[0].Filter)
	}
	if body, want := routes["checkout"].Body, (snapshot.BodyNeeds{RequestGate: true, StrictJSON: true}); body != want {
		t.Errorf("checkout Body = %+v, want %+v", body, want)
	}
	if body := routes["shop"].Body; body.RequestGate || !body.ResponseTee {
		t.Errorf("shop Body = %+v, want the response teed, the request not gated", body)
	}
	c.Discard()
}
