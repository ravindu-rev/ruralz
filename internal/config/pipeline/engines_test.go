// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// fakeEngine is an authz.opa Engine keyed by module text: each module
// names its usage, its findings and whether it reads the body.
type fakeEngine struct {
	mu       sync.Mutex
	usage    map[string]hub.EngineUsage
	findings map[string][]hub.EngineFinding
	reads    map[string]bool
	inline   []string
}

func (f *fakeEngine) ReadsRequestBody(cfg any) (bool, error) {
	return f.reads[cfg.(*v1alpha1.AuthzOPAConfig).Module], nil
}

func (f *fakeEngine) Inline(_ context.Context, cfg any) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	c := cfg.(*v1alpha1.AuthzOPAConfig)
	if c.Bundle != "" {
		return nil, nil, nil
	}
	f.mu.Lock()
	f.inline = append(f.inline, c.Module)
	f.mu.Unlock()
	if fs := f.findings[c.Module]; len(fs) > 0 {
		return nil, fs, nil
	}
	return &hub.CompiledEngine{Usage: f.usage[c.Module], Value: c.Module}, nil, nil
}

func (f *fakeEngine) Artifact(_ context.Context, _ any, layers []hub.PolicyLayer) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	name := string(layers[0].Data)
	if fs := f.findings[name]; len(fs) > 0 {
		return nil, fs, nil
	}
	return &hub.CompiledEngine{Usage: f.usage[name], Value: name}, nil, nil
}

// fakeArtifacts serves layers by reference, or an error.
type fakeArtifacts struct {
	mu      sync.Mutex
	layers  map[string][]hub.PolicyLayer
	errs    map[string]error
	fetched []string
}

func (f *fakeArtifacts) Fetch(_ context.Context, ref string) ([]hub.PolicyLayer, error) {
	f.mu.Lock()
	f.fetched = append(f.fetched, ref)
	f.mu.Unlock()
	if err := f.errs[ref]; err != nil {
		return nil, err
	}
	return f.layers[ref], nil
}

// opaPolicy returns an authz.opa Policy document with the YAML of config
// members, indented by four spaces.
func opaPolicy(name, config string) string {
	return policyDoc(name, "authz.opa", "  config:\n    query: data.a.allow\n"+config)
}

// gatewayWith is the test Gateway attaching the named Policies.
func gatewayWith(names ...string) string {
	out := gatewayDoc + "  policies:\n"
	for _, n := range names {
		out += "    - name: " + n + "\n"
	}
	return out
}

// mib is a usage of n MiB under key.
func mib(key string, n int64) hub.EngineUsage {
	return hub.EngineUsage{Key: key, MemoryBytes: n << 20}
}

// TestEnginesStageJ covers stage J's engine half: inline policies of the
// Policies some chain runs compile, findings land at their fields, an
// unattached Policy is not compiled, and the compiled engines reach the
// validated Revision.
func TestEnginesStageJ(t *testing.T) {
	e := &fakeEngine{
		usage: map[string]hub.EngineUsage{"ok": mib("k-ok", 1)},
		findings: map[string][]hub.EngineFinding{"bad": {{
			Code: hub.CodeEngineCompile, Path: diag.Path{diag.Field("module")}, Message: "module:1: rego_parse_error: x",
		}}},
	}
	p := newPipeline(t, Options{Engines: hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}})
	files := map[string]string{
		"ruralz.yaml": gatewayWith("good"),
		"u.yaml":      upstreamDoc("orders"),
		"r.yaml":      routeDoc("orders", "orders", ""),
		"p.yaml":      docs(opaPolicy("good", "    module: ok\n"), opaPolicy("loose", "    module: unattached\n")),
	}
	res := run(t, p, bundle(files), Request{})
	if res.Validated == nil || res.HasErrors() {
		t.Fatalf("Run: %q", texts(res.Diagnostics))
	}
	if ce := res.Validated.Engines["good"]; ce == nil || ce.Value != "ok" {
		t.Errorf("Engines = %v, want good's engine", res.Validated.Engines)
	}
	if slices.Contains(e.inline, "unattached") {
		t.Error("stage J compiled a Policy no chain runs")
	}
	files["ruralz.yaml"] = gatewayWith("good", "broken")
	files["p.yaml"] = docs(opaPolicy("good", "    module: ok\n"), opaPolicy("broken", "    module: bad\n"))
	res = run(t, p, bundle(files), Request{})
	got := withCode(res.Diagnostics, hub.CodeEngineCompile)
	if res.Validated != nil || len(got) != 1 || got[0].Resource.Name != "broken" || got[0].Path.String() != "spec.config.module" || got[0].Line == 0 {
		t.Errorf("findings %q, want one RZ-CFG-053 at broken's module", texts(res.Diagnostics))
	}
}

// TestEngineCeiling checks the Revision-wide ceiling: distinct engines
// over it are one RZ-CFG-046 at the Policy that passes it, in canonical
// order; identical engines count once.
func TestEngineCeiling(t *testing.T) {
	e := &fakeEngine{usage: map[string]hub.EngineUsage{
		"a": mib("k-a", 30), "b": mib("k-b", 30), "c": mib("k-c", 30), "d": mib("k-c", 30),
	}}
	p := newPipeline(t, Options{Engines: hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}})
	base := map[string]string{"u.yaml": upstreamDoc("orders"), "r.yaml": routeDoc("orders", "orders", "")}
	over := bundle(merge(base, map[string]string{
		"ruralz.yaml": gatewayWith("p1", "p2", "p3"),
		"p.yaml":      docs(opaPolicy("p3", "    module: c\n"), opaPolicy("p1", "    module: a\n"), opaPolicy("p2", "    module: b\n")),
	}))
	for range 3 {
		res := run(t, p, over, Request{})
		got := withCode(res.Diagnostics, hub.CodeEngineLimit)
		if len(got) != 1 || got[0].Resource.Name != "p3" || !strings.Contains(got[0].Message, "more than the ceiling") {
			t.Fatalf("findings %q, want one RZ-CFG-046 at p3", texts(res.Diagnostics))
		}
	}
	shared := bundle(merge(base, map[string]string{
		"ruralz.yaml": gatewayWith("p1", "p2", "p3"),
		"p.yaml":      docs(opaPolicy("p1", "    module: a\n"), opaPolicy("p2", "    module: c\n"), opaPolicy("p3", "    module: d\n")),
	}))
	if res := run(t, p, shared, Request{}); len(withCode(res.Diagnostics, hub.CodeEngineLimit)) != 0 {
		t.Errorf("identical engines counted twice: %q", texts(res.Diagnostics))
	}
}

// merge returns the union of maps, later ones winning.
func merge(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// TestEnginePhases checks stage I's use of the engines: an inline Policy
// whose policies read the body runs in onRequestBody, a bundle by its
// readsBody.
func TestEnginePhases(t *testing.T) {
	e := &fakeEngine{usage: map[string]hub.EngineUsage{"reads": mib("k", 1)}, reads: map[string]bool{"reads": true}}
	p := newPipeline(t, Options{Engines: hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}})
	digest := "registry.example/p@sha256:" + strings.Repeat("a", 64)
	res := run(t, p, bundle(map[string]string{
		"ruralz.yaml": gatewayWith("inline", "declared"),
		"u.yaml":      upstreamDoc("orders"),
		"r.yaml":      routeDoc("orders", "orders", ""),
		"p.yaml":      docs(opaPolicy("inline", "    module: reads\n"), opaPolicy("declared", "    bundle: "+digest+"\n    readsBody: true\n")),
	}), Request{})
	if res.Validated == nil {
		t.Fatalf("Run: %q", texts(res.Diagnostics))
	}
	var names []string
	for _, en := range res.Validated.Chains["orders"].Client[phase.OnRequestBody] {
		names = append(names, en.Policy)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"declared", "inline"}) {
		t.Errorf("onRequestBody runs %v, want both engine Policies", names)
	}
}

// TestOnlineEngines covers the online stage's engine half: each bundle is
// fetched once and compiled; a deterministic fetch failure and a registry
// that does not answer are RZ-CFG-054 at the bundle, told apart in the
// message; without PolicyArtifacts every bundle fails.
func TestOnlineEngines(t *testing.T) {
	good := "registry.example/good@sha256:" + strings.Repeat("a", 64)
	bad := "registry.example/bad@sha256:" + strings.Repeat("b", 64)
	down := "registry.example/down@sha256:" + strings.Repeat("c", 64)
	e := &fakeEngine{usage: map[string]hub.EngineUsage{"fetched": mib("k-f", 1), "inline": mib("k-i", 1)}}
	arts := &fakeArtifacts{
		layers: map[string][]hub.PolicyLayer{good: {{MediaType: hub.MediaTypeRego, Title: "m.rego", Data: []byte("fetched")}}},
		errs: map[string]error{
			bad:  errcode.Wrap(hub.CodeEngineArtifact, errors.New("no valid signature")),
			down: errors.New("connection refused"),
		},
	}
	files := map[string]string{
		"ruralz.yaml": gatewayWith("g1", "g2", "b", "d", "i"),
		"u.yaml":      upstreamDoc("orders"),
		"r.yaml":      routeDoc("orders", "orders", ""),
		"p.yaml": docs(
			opaPolicy("g1", "    bundle: "+good+"\n"), opaPolicy("g2", "    bundle: "+good+"\n"),
			opaPolicy("b", "    bundle: "+bad+"\n"), opaPolicy("d", "    bundle: "+down+"\n"),
			opaPolicy("i", "    module: inline\n"),
		),
	}
	p := newPipeline(t, Options{Engines: hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}, PolicyArtifacts: arts})
	res := run(t, p, bundle(files), Request{Online: true})
	got := withCode(res.Diagnostics, hub.CodeEngineArtifact)
	if len(got) != 2 {
		t.Fatalf("findings %q, want two RZ-CFG-054", texts(res.Diagnostics))
	}
	byName := map[string]string{}
	for _, d := range got {
		if d.Path.String() != "spec.config.bundle" {
			t.Errorf("finding at %s, want spec.config.bundle", d.Path)
		}
		byName[d.Resource.Name] = d.Message
	}
	if !strings.Contains(byName["b"], "no valid signature") || strings.Contains(byName["b"], "unavailable") {
		t.Errorf("b: %q, want the deterministic failure", byName["b"])
	}
	if !strings.Contains(byName["d"], "is unavailable: connection refused") {
		t.Errorf("d: %q, want the registry that did not answer", byName["d"])
	}
	if n := strings.Count(strings.Join(arts.fetched, " "), good); n != 1 {
		t.Errorf("good fetched %d times, want once", n)
	}
	if ce := res.Validated.Engines["g1"]; ce == nil || ce.Value != "fetched" {
		t.Errorf("Engines[g1] = %v, want the fetched engine", ce)
	}
	noRegistry := newPipeline(t, Options{Engines: hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}})
	res = run(t, noRegistry, bundle(files), Request{Online: true})
	if got := withCode(res.Diagnostics, hub.CodeEngineArtifact); len(got) != 4 || !strings.Contains(got[0].Message, "no registry access") {
		t.Errorf("findings %q, want every bundle refused for lack of registry access", texts(res.Diagnostics))
	}
	if res := run(t, p, bundle(files), Request{}); len(withCode(res.Diagnostics, hub.CodeEngineArtifact)) != 0 {
		t.Error("an offline run fetched policy artifacts")
	}
}
