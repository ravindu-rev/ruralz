// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// engineFake is an authz.opa Engine: an inline module or a fetched layer
// names its usage.
type engineFake struct {
	usage map[string]hub.EngineUsage
}

func (e engineFake) ReadsRequestBody(any) (bool, error) { return false, nil }

func (e engineFake) Inline(_ context.Context, cfg any) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	c := cfg.(*v1alpha1.AuthzOPAConfig)
	if c.Module == "" {
		return nil, nil, nil
	}
	return &hub.CompiledEngine{Usage: e.usage[c.Module], Value: "inline:" + c.Module}, nil, nil
}

func (e engineFake) Artifact(_ context.Context, _ any, layers []hub.PolicyLayer) (*hub.CompiledEngine, []hub.EngineFinding, error) {
	name := string(layers[0].Data)
	if name == "bad" {
		return nil, []hub.EngineFinding{{Code: hub.CodeEngineCompile, Message: "does not compile"}}, nil
	}
	return &hub.CompiledEngine{Usage: e.usage[name], Value: "artifact:" + name}, nil, nil
}

// artifactsFake serves layers by reference, or an error, and records
// what it fetched and what Retain kept.
type artifactsFake struct {
	mu     sync.Mutex
	layers map[string]string
	// types holds the media types of the layers that are not Rego.
	types    map[string]string
	errs     map[string]error
	fetched  []string
	retained [][]string
}

func (a *artifactsFake) Fetch(_ context.Context, ref string) ([]hub.PolicyLayer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fetched = append(a.fetched, ref)
	if err := a.errs[ref]; err != nil {
		return nil, err
	}
	typ, title := hub.MediaTypeRego, "m.rego"
	if t, ok := a.types[ref]; ok {
		typ, title = t, "m"
	}
	return []hub.PolicyLayer{{MediaType: typ, Title: title, Data: []byte(a.layers[ref])}}, nil
}

func (a *artifactsFake) Retain(_ context.Context, refs []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.retained = append(a.retained, slices.Clone(refs))
}

// enginePipeline is a pipeline with the fake authz.opa Engine.
func enginePipeline(t *testing.T, e hub.Engine) *pipeline.Pipeline {
	t.Helper()
	tc, err := sharedToolchain()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: hub.Checks{}, ConfigSchemas: checks.ConfigSchemas(), Engines: hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}, CEL: tc.cel, Workers: 1,
		Schemas: tc.pipe.Schemas(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// pinnedRef is a reference pinned by digest d (one hex digit).
func pinnedRef(name, d string) string {
	return "registry.example/" + name + "@sha256:" + strings.Repeat(d, 64)
}

// engineBundle is a Bundle attaching the authz.opa Policies of configs, by
// name, at Gateway scope.
func engineBundle(t *testing.T, p *pipeline.Pipeline, configs map[string]string) *pipeline.Result {
	t.Helper()
	names := slices.Sorted(func(yield func(string) bool) {
		for n := range configs {
			if !yield(n) {
				return
			}
		}
	})
	gw := `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
  policies:
`
	docs := []string{}
	for _, n := range names {
		gw += "    - name: " + n + "\n"
		docs = append(docs, `apiVersion: ruralz/v1alpha1
kind: Policy
metadata:
  name: `+n+`
spec:
  type: authz.opa
  config:
    query: data.a.allow
    `+configs[n]+"\n")
	}
	docs = append([]string{gw, `apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: orders
spec:
  protocol: http
  endpoints:
    - address: orders.internal:80
`, `apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: orders
spec:
  match:
    path: {prefix: /orders}
  upstreams:
    - name: orders
`}, docs...)
	fs := fstest.MapFS{"ruralz.yaml": {Data: []byte(strings.Join(docs, "---\n"))}}
	res, err := p.Run(t.Context(), pipeline.Request{Source: loader.Source{FS: fs, Path: "."}})
	if err != nil || res.Validated == nil {
		t.Fatalf("pipeline: %v %s", err, text(res.Diagnostics))
	}
	return res
}

// TestPolicyEngines covers the activation's policy artifacts: each bundle
// fetched once and compiled, its engine and the inline ones reaching
// their Filters' BuildEnv, the snapshot's engine use, and Retain on
// Activate.
func TestPolicyEngines(t *testing.T) {
	e := engineFake{usage: map[string]hub.EngineUsage{
		"inline": {Key: "k-i", MemoryBytes: 100}, "fetched": {Key: "k-f", MemoryBytes: 40, Entities: 3},
	}}
	p := enginePipeline(t, e)
	arts := &artifactsFake{layers: map[string]string{pinnedRef("a", "a"): "fetched"}}
	h := newHarness(t, func(d *Deps) {
		d.Pipeline, d.Engines, d.PolicyArtifacts = p, hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}, arts
	})
	res := engineBundle(t, p, map[string]string{
		"b1": "bundle: " + pinnedRef("a", "a"), "b2": "bundle: " + pinnedRef("a", "a"), "in": "module: inline",
	})
	c := h.mustCompile(res, nil)
	if len(arts.fetched) != 1 {
		t.Errorf("fetched %v, want the one reference once", arts.fetched)
	}
	for name, want := range map[string]string{"b1": "artifact:fetched", "b2": "artifact:fetched", "in": "inline:inline"} {
		envs := h.buildsOf(name)
		if len(envs) == 0 || envs[0].Engine == nil || envs[0].Engine.Value != want {
			t.Errorf("%s built with %v, want %s", name, envs, want)
		}
	}
	if c.Snapshot.EngineMemoryBytes != 140 || c.Snapshot.EngineEntities != 3 {
		t.Errorf("engine use %d bytes, %d entities; want 140, 3", c.Snapshot.EngineMemoryBytes, c.Snapshot.EngineEntities)
	}
	c.Activate()
	if len(arts.retained) != 1 || !slices.Equal(arts.retained[0], []string{pinnedRef("a", "a")}) {
		t.Errorf("retained %v, want the active Revision's artifact", arts.retained)
	}
}

// TestArtifactsOfSnapshot: the snapshot names the Plugin images and the policy
// artifacts that some Route runs, on its client leg or on an Upstream leg, each
// once, which a restart needs, and none that no Route runs, although the
// activation retains those too.
func TestArtifactsOfSnapshot(t *testing.T) {
	e := engineFake{}
	p := enginePipeline(t, e)
	gate, idle := pinnedRef("gate", "a"), pinnedRef("idle", "b")
	arts := &artifactsFake{layers: map[string]string{gate: "gate"}}
	h := newHarness(t, func(d *Deps) {
		d.Pipeline, d.Engines, d.PolicyArtifacts = p, hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}, arts
	})
	image := func(plugin string) string {
		return "ghcr.io/acme/" + plugin + ":1.0.0@sha256:" + strings.Repeat("a", 64)
	}
	opa := func(name, bundle string) string {
		return policyDoc(name, "authz.opa", `{"query":"data.a.allow","bundle":"`+bundle+`"}`, "")
	}
	res := runPinning(t, p, nil,
		gateway(attach("gate", "gate-2")), upstreamDoc("orders", "127.0.0.1:9000", attach("leg")),
		routeDoc("orders", "/orders", "orders", attach("words", "words-2")),
		opa("gate", gate), opa("gate-2", gate), opa("idle-gate", idle),
		pluginDoc("client-plugin", "onRequestHeaders", ""), pluginPolicyDoc("words", "client-plugin"), pluginPolicyDoc("words-2", "client-plugin"),
		pluginDoc("a-leg-plugin", "onUpstreamRequest", ""), pluginPolicyDoc("leg", "a-leg-plugin"),
		pluginDoc("idle-plugin", "onRequestHeaders", ""), pluginPolicyDoc("idle", "idle-plugin"),
		pluginDoc("spare-plugin", "onRequestHeaders", ""),
	)
	c := h.mustCompile(res, nil)
	if want := []string{image("a-leg-plugin"), image("client-plugin")}; !slices.Equal(c.Artifacts.Plugins, want) {
		t.Errorf("Plugins %v, want %v", c.Artifacts.Plugins, want)
	}
	if want := []string{gate}; !slices.Equal(c.Artifacts.Policies, want) {
		t.Errorf("Policies %v, want %v", c.Artifacts.Policies, want)
	}
	c.Activate()
	want := []string{gate, image("a-leg-plugin"), image("client-plugin"), image("idle-plugin"), image("spare-plugin")}
	if len(arts.retained) != 1 || !slices.Equal(arts.retained[0], want) {
		t.Errorf("retained %v, want %v", arts.retained, want)
	}
	none := h.validate(gateway(""), upstreamDoc("orders", "127.0.0.1:9000", ""), routeDoc("orders", "/orders", "orders", ""))
	if got := h.mustCompile(none, nil).Artifacts; len(got.Plugins)+len(got.Policies) != 0 {
		t.Errorf("artifacts %+v of a Revision that runs none", got)
	}
}

// TestPolicyEngineFailures covers the refusals: a registry that does not
// answer is RZ-CFG-054 with ErrArtifactsUnavailable, so the activation
// retries; a deterministic failure, or one beside the unanswered fetch,
// is not; no registry access, an artifact that does not compile and the
// ceiling are findings too.
func TestPolicyEngineFailures(t *testing.T) {
	e := engineFake{usage: map[string]hub.EngineUsage{
		"big": {Key: "k-big", MemoryBytes: hub.MaxEngineMemoryBytes}, "more": {Key: "k-more", MemoryBytes: 1},
	}}
	p := enginePipeline(t, e)
	down, unsigned := pinnedRef("down", "d"), pinnedRef("unsigned", "e")
	arts := &artifactsFake{
		layers: map[string]string{pinnedRef("bad", "b"): "bad", pinnedRef("more", "c"): "more"},
		errs: map[string]error{
			down:     errors.New("connection refused"),
			unsigned: errcode.Wrap(hub.CodeEngineArtifact, errcode.Errorf(hub.CodePluginSignature, "no valid signature")),
		},
	}
	h := newHarness(t, func(d *Deps) {
		d.Pipeline, d.Engines, d.PolicyArtifacts = p, hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e}, arts
	})
	for _, tt := range []struct {
		name    string
		configs map[string]string
		code    string
		msg     string
		retry   bool
	}{
		{"unavailable", map[string]string{"p": "bundle: " + down}, hub.CodeEngineArtifact, "is unavailable: connection refused", true},
		{"unsigned", map[string]string{"p": "bundle: " + unsigned}, hub.CodeEngineArtifact, "no valid signature", false},
		{"both", map[string]string{"p": "bundle: " + down, "q": "bundle: " + unsigned}, hub.CodeEngineArtifact, "", false},
		{"does not compile", map[string]string{"p": "bundle: " + pinnedRef("bad", "b")}, hub.CodeEngineCompile, "does not compile", false},
		{"ceiling", map[string]string{"p": "module: big", "q": "bundle: " + pinnedRef("more", "c")}, hub.CodeEngineLimit, "more than the ceiling", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := engineBundle(t, p, tt.configs)
			c, ds, err := h.compile(res, nil)
			if c != nil || len(ds) == 0 {
				t.Fatalf("Compile = %v, %v, %s", c, err, text(ds))
			}
			if errors.Is(err, ErrArtifactsUnavailable) != tt.retry || errors.Is(err, ErrTransient) != tt.retry {
				t.Errorf("err = %v, want retry %v", err, tt.retry)
			}
			if ds[0].Code != tt.code || !strings.Contains(ds[0].Message, tt.msg) {
				t.Errorf("findings %s, want %s naming %q", text(ds), tt.code, tt.msg)
			}
			for _, d := range ds {
				if d.SignatureFailed != strings.Contains(d.Message, "no valid signature") {
					t.Errorf("finding %+v says a signature failed: %v", d, d.SignatureFailed)
				}
			}
		})
	}
	noRegistry := newHarness(t, func(d *Deps) { d.Pipeline, d.Engines = p, hub.Engines{v1alpha1.PolicyTypeAuthzOPA: e} })
	_, ds, err := noRegistry.compile(engineBundle(t, p, map[string]string{"p": "bundle: " + pinnedRef("more", "c")}), nil)
	if err != nil || len(ds) != 1 || !strings.Contains(ds[0].Message, "no registry access") {
		t.Errorf("without registry access: %v, %s", err, text(ds))
	}
}
