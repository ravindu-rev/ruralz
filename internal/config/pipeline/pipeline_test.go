// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/precedence"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestNewRefusesIncompleteWiring covers New's ErrOptions: the CEL compiler
// and the Policy checks are injected by every binary and required, a nil
// check is refused, and no worker count, yield time or limit is negative.
func TestNewRefusesIncompleteWiring(t *testing.T) {
	b, err := shared()
	if err != nil {
		t.Fatal(err)
	}
	full := func() Options {
		return Options{Schemas: b.schemas, Views: b.views, CEL: b.cel, Checks: hub.Checks{}, ConfigSchemas: acceptSchemas{}, Engines: hub.Engines{}}
	}
	tests := []struct {
		name string
		edit func(*Options)
	}{
		{"no CEL compiler", func(o *Options) { o.CEL = nil }},
		{"no checks", func(o *Options) { o.Checks = nil }},
		{"a nil check", func(o *Options) { o.Checks = hub.Checks{v1alpha1.PolicyTypeHeaders: nil} }},
		{"negative workers", func(o *Options) { o.Workers = -1 }},
		{"negative yield time", func(o *Options) { o.YieldAfter = -time.Microsecond }},
		{"negative limit", func(o *Options) { o.Limits.MaxFiles = -1 }},
		{"negative diagnostics cap", func(o *Options) { o.Limits.MaxDiagnostics = -1 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := full()
			tc.edit(&o)
			if p, err := New(o); !errors.Is(err, ErrOptions) {
				t.Errorf("New() = %v, %v; want ErrOptions", p, err)
			}
		})
	}
	if _, err := New(full()); err != nil {
		t.Errorf("New(complete options) = %v", err)
	}
}

// TestNewDefaults covers the defaults New fills in: half the processors
// as workers, as a Node's activation runs, the loader's limits with the
// 10,000-diagnostic cap, the embedded schemas and the Policy type registry
// when the options leave them nil, and the shared components the CLI
// reads.
func TestNewDefaults(t *testing.T) {
	b, err := shared()
	if err != nil {
		t.Fatal(err)
	}
	p, err := New(Options{CEL: b.cel, Checks: hub.Checks{}, ConfigSchemas: acceptSchemas{}, Engines: hub.Engines{}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if want := max(1, runtime.GOMAXPROCS(0)/2); p.Workers() != want {
		t.Errorf("Workers() = %d, want %d", p.Workers(), want)
	}
	if l := p.Limits(); l.MaxDiagnostics != loader.DefaultMaxDiagnostics || l.MaxSourceBytes != loader.DefaultMaxSourceBytes ||
		l.MaxResources != loader.DefaultMaxResources {
		t.Errorf("Limits() = %+v, want the loader's defaults", l)
	}
	if p.Schemas() == nil || p.HubIndex() == nil || p.Registry() == nil || p.Resolver() == nil || p.Decoder() == nil {
		t.Error("an accessor returned nil")
	}
	if _, ok := p.Registry().Lookup(v1alpha1.PolicyTypeRateLimit); !ok {
		t.Error("the default registry does not know ratelimit")
	}
	if p.HubIndex().APIVersion() != v1alpha1.APIVersion {
		t.Errorf("HubIndex().APIVersion() = %q", p.HubIndex().APIVersion())
	}
	if p.yieldAfter != loader.DefaultYieldAfter {
		t.Errorf("yieldAfter = %v, want %v", p.yieldAfter, loader.DefaultYieldAfter)
	}
	q := newPipeline(t, Options{Workers: 3, Limits: loader.Limits{MaxDiagnostics: 7}})
	if q.Workers() != 3 || q.Limits().MaxDiagnostics != 7 {
		t.Errorf("Workers %d, MaxDiagnostics %d; want the options' 3 and 7", q.Workers(), q.Limits().MaxDiagnostics)
	}
}

// TestChecksRunAtStageH covers the injected Policy checks: the facade
// hands Options.Checks to stage H, which runs the check of a Policy's type
// on it and reports its findings in the run.
func TestChecksRunAtStageH(t *testing.T) {
	check := func(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
		p := diag.Path{diag.Field("spec"), diag.Field("config")}
		add(diag.Diagnostic{Code: "RZ-CFG-037", Severity: diag.SeverityError, Location: loc(p), Path: p, Message: "checked " + r.Name})
	}
	p := newPipeline(t, Options{Checks: hub.Checks{v1alpha1.PolicyTypeHeaders: check}})
	res := run(t, p, bundle(map[string]string{
		"ruralz.yaml": gatewayDoc,
		"p.yaml":      policyDoc("h", "headers", "  config:\n    response:\n      set: [{name: x-a, value: b}]\n"),
	}), Request{})
	wantTexts(t, "run", res.Diagnostics, "p.yaml:8:5 error RZ-CFG-037 Policy/h spec.config: checked h")
	if res.Validated != nil {
		t.Error("a run with a check's error has a Revision")
	}
}

// methodsOf is a precedence.MethodOracle that knows one descriptor file,
// which proves unary every method of the service named.
type methodsOf struct{ file, unary string }

// Unary answers for the known file.
func (m methodsOf) Unary(_ *hub.Bundle, d *v1alpha1.PinnedContent, service, _ string) (unary, known bool) {
	return service == m.unary, d.File == m.file
}

// TestStageIOptions covers what a run hands stage I: the CEL compiler, which
// decides whether a transform.request reads the body of a stream, and
// Options.GRPCMethods, without which a call to a grpc Upstream that pins
// descriptors is no finding, since what they prove is not known.
func TestStageIOptions(t *testing.T) {
	const cart = `apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: cart}
spec:
  protocol: grpc
  endpoints: [{address: "cart.internal:9090"}]
`
	pin := "  grpc: {descriptors: " + filePin("cart.binpb", apiPB) + "}\n"
	call := func(service, policies string) string {
		return "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: cart}\nspec:\n  match: {grpc: {service: " + service + "}}\n  upstreams: [{name: cart}]\n  policies: [" + policies + "]\n"
	}
	transform := func(name, value string) string {
		return policyDoc(name, "transform.request", "  config:\n    set:\n      - {target: header, name: x-a, valueExpression: '"+value+"'}\n")
	}
	p := docs(transform("head", "request.method"), transform("body", "string(request.body.id)"),
		policyDoc("schema", "validation.json-schema", "  config:\n    schema: {type: object}\n"))

	tests := []struct {
		name, upstream, route string
		methods               precedence.MethodOracle
		want                  int
	}{
		{"no descriptors", cart, call("shop.Cart", "{name: schema}"), nil, 1},
		{"value reads the body", cart, call("shop.Cart", "{name: body}"), nil, 1},
		{"value reads a header", cart, call("shop.Cart", "{name: head}"), nil, 0},
		{"descriptors nobody read", cart + pin, call("shop.Cart", "{name: schema}"), nil, 0},
		{"unary by the descriptors", cart + pin, call("shop.Cart", "{name: schema}, {name: body}"), methodsOf{"cart.binpb", "shop.Cart"}, 0},
		{"a stream by the descriptors", cart + pin, call("shop.Feed", "{name: schema}, {name: body}"), methodsOf{"cart.binpb", "shop.Cart"}, 2},
		{"unknown to the oracle", cart + pin, call("shop.Feed", "{name: schema}"), methodsOf{"other.binpb", "shop.Cart"}, 0},
		{"value reads the body, at the Upstream", cart + "  policies: [{name: body}]\n", call("shop.Cart", ""), nil, 1},
		{"value reads a header, at the Upstream", cart + "  policies: [{name: head}]\n", call("shop.Cart", ""), nil, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, newPipeline(t, Options{GRPCMethods: tc.methods}), bundle(map[string]string{
				"ruralz.yaml": gatewayDoc, "u.yaml": tc.upstream, "p.yaml": p, "r.yaml": tc.route, "cart.binpb": apiPB,
			}), Request{})
			got := withCode(res.Diagnostics, precedence.CodeProtocol)
			if len(got) != tc.want || len(res.Diagnostics) != tc.want {
				t.Errorf("diagnostics %q, want %d of %s", texts(res.Diagnostics), tc.want, precedence.CodeProtocol)
			}
		})
	}
}
