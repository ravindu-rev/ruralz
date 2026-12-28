// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
)

// toolchain returns the options of the pipeline every binary builds,
// without the fetches of the online stage.
var toolchain = sync.OnceValues(func() (pipeline.Options, error) {
	c, err := cel.New()
	if err != nil {
		return pipeline.Options{}, err
	}
	return pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: c, Workers: 2, Now: start,
	}, nil
})

// compilerOf returns the Compiler of the pipeline, which fetches artifacts
// from plugins and policies, nil for none.
func compilerOf(t *testing.T, plugins hub.PluginArtifacts, policies hub.PolicyArtifacts) Compiler {
	t.Helper()
	o, err := toolchain()
	if err != nil {
		t.Fatal(err)
	}
	o.PluginArtifacts, o.PolicyArtifacts = plugins, policies
	if plugins != nil {
		o.Plugins, o.PinnedImages = noFindings{}, imageRegistry{}
	}
	c, err := NewCompiler(o, contents{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// noFindings is a hub.PluginChecker that finds every artifact in order.
type noFindings struct{}

// Check implements hub.PluginChecker.
func (noFindings) Check(context.Context, []hub.PluginCheck) ([]hub.PluginFinding, error) {
	return nil, nil
}

// registryFake answers every fetch of an artifact alike.
type registryFake struct{ err error }

// pluginRegistry is a registryFake of Plugin artifacts.
type pluginRegistry struct{ registryFake }

// Fetch implements hub.PluginArtifacts.
func (r pluginRegistry) Fetch(context.Context, string) ([]byte, error) {
	return []byte("\x00asm"), r.err
}

// policyRegistry is a registryFake of policy artifacts.
type policyRegistry struct{ registryFake }

// Fetch implements hub.PolicyArtifacts.
func (r policyRegistry) Fetch(context.Context, string) ([]hub.PolicyLayer, error) { return nil, r.err }

// imageRegistry is a registryFake of pinned images, whose content is data.
type imageRegistry struct {
	registryFake
	data string
}

// Fetch implements hub.PinnedImages.
func (r imageRegistry) Fetch(_ context.Context, _ string, limit int64) ([]byte, error) {
	if r.err == nil && int64(len(r.data)) > limit {
		return nil, errcode.Errorf(hub.CodePinnedLimit, "the layer holds %d bytes", len(r.data))
	}
	return []byte(r.data), r.err
}

// contents is a content store that holds what it maps from its digest; one
// that lacks an object does not answer.
type contents map[controlstore.Digest]string

// errNoContent is the answer of contents about what it does not hold.
var errNoContent = errors.New("no replica holds the object")

// Content implements Contents.
func (c contents) Content(_ context.Context, d controlstore.Digest) (controlstore.Object, error) {
	data, ok := c[d]
	if !ok {
		return controlstore.Object{}, errNoContent
	}
	return controlstore.Object{Kind: controlstore.KindPinned, Data: []byte(data)}, nil
}

// revisionOf builds the Revision of a one-file Bundle.
func revisionOf(t *testing.T, docs ...string) Content {
	t.Helper()
	return revisionWith(t, nil, docs...)
}

// revisionWith builds the Revision of a one-file Bundle and the files it
// pins, by path.
func revisionWith(t *testing.T, files map[string]string, docs ...string) Content {
	t.Helper()
	o, err := toolchain()
	if err != nil {
		t.Fatal(err)
	}
	o.Pinned = nil // the content is what the test makes it, right or wrong
	p, err := pipeline.New(o)
	if err != nil {
		t.Fatal(err)
	}
	bundle := fstest.MapFS{"ruralz.yaml": {Data: []byte(strings.Join(docs, "---\n"))}}
	for name, data := range files {
		bundle[name] = &fstest.MapFile{Data: []byte(data)}
	}
	res, err := p.Run(t.Context(), pipeline.Request{Source: loader.Source{FS: bundle, Path: "."}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Validated == nil {
		t.Fatalf("the test Bundle is invalid: %v", res.Diagnostics)
	}
	return recorded(res.Validated.Revision.Content)
}

// recorded returns canonical content with its digest.
func recorded(b []byte) Content { return Content{Digest: sha256.Sum256(b), Data: b} }

// Documents of the test Bundles.
const (
	edgeDoc = `apiVersion: ruralz/v1alpha1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
`
	ordersDoc = `apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: orders
spec:
  protocol: http
  endpoints:
    - address: orders.internal:80
`
	keyDoc = `apiVersion: ruralz/v1alpha1
kind: Policy
metadata:
  name: key
spec:
  type: auth.api-key
  config: {}
`
)

// ordersRoute returns a Route of a path prefix with the lines of tail under
// its spec.
func ordersRoute(prefix, tail string) string {
	return `apiVersion: ruralz/v1alpha1
kind: Route
metadata:
  name: orders
spec:
  match:
    path: {prefix: ` + prefix + `}
  upstreams:
    - name: orders
` + tail
}

// rewriteDoc returns a Plugin that is granted capabilities.
func rewriteDoc(capabilities string) string {
	return `apiVersion: ruralz/v1alpha1
kind: Plugin
metadata:
  name: rewrite
spec:
  image: registry.example/plugins/rewrite:1.0.0@sha256:0c37c2971bb6e82aa12a871aed718818afcf45ab42bd093f0cf52f4ad8045435
  abi: ruralz.plugin.v1
  phases: [onRequestHeaders]
  capabilities: [` + capabilities + `]
`
}

// opaDoc is a Policy whose rules are a policy artifact.
const opaDoc = `apiVersion: ruralz/v1alpha1
kind: Policy
metadata:
  name: rules
spec:
  type: authz.opa
  config:
    bundle: registry.example/policies/rules:1.0.0@sha256:0c37c2971bb6e82aa12a871aed718818afcf45ab42bd093f0cf52f4ad8045435
    query: data.ruralz.authz.allow
`

// attached returns the lines that attach a Policy to a Route.
func attached(policy string) string { return "  policies:\n    - name: " + policy + "\n" }

// TestCompilingARevision reproduces what makes a Node refuse a Revision,
// and nothing for one that compiles.
func TestCompilingARevision(t *testing.T) {
	good := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", ""))
	if !bytes.Contains(good.Data, []byte(`"name":"orders"`)) {
		t.Fatalf("the canonical content is %s", good.Data)
	}
	dangling := recorded(bytes.Replace(good.Data, []byte(`"upstreams":[{"name":"orders"`), []byte(`"upstreams":[{"name":"gone"`), 1))
	if dangling.Digest == good.Digest {
		t.Fatalf("the canonical content holds no upstreams to break: %s", good.Data)
	}
	outOfReach := errors.New("dial tcp: connection refused")
	plugin := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", ""), rewriteDoc("request.headers.write"))
	policy := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", attached("rules")), opaDoc)
	tests := []struct {
		name     string
		plugins  hub.PluginArtifacts
		policies hub.PolicyArtifacts
		rev      Content
		want     []string
		fails    error
	}{
		{name: "compiles", rev: good},
		{name: "names an Upstream that is not there", rev: dangling, want: []string{"RZ-CFG-009"}},
		{name: "not canonical", rev: recorded([]byte("{}")), want: []string{"RZ-CFG-027"}},
		{name: "a Plugin, without a registry", rev: plugin},
		{name: "a policy artifact, without a registry", rev: policy},
		{name: "a Plugin that is as named", plugins: pluginRegistry{}, policies: policyRegistry{}, rev: plugin},
		{
			name: "a Plugin of another signer", plugins: pluginRegistry{registryFake{errcode.Errorf(hub.CodePluginSignature, "no signature passes")}},
			policies: policyRegistry{}, rev: plugin, want: []string{hub.CodePluginSignature},
		},
		{
			name: "a policy artifact of another digest", plugins: pluginRegistry{},
			policies: policyRegistry{registryFake{errcode.Errorf(hub.CodeEngineArtifact, "digest mismatch")}}, rev: policy, want: []string{hub.CodeEngineArtifact},
		},
		{name: "a Plugin's registry is down", plugins: pluginRegistry{registryFake{outOfReach}}, policies: policyRegistry{}, rev: plugin, fails: outOfReach},
		{name: "a policy registry is down", plugins: pluginRegistry{}, policies: policyRegistry{registryFake{outOfReach}}, rev: policy, fails: outOfReach},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := compilerOf(t, tt.plugins, tt.policies).Codes(t.Context(), tt.rev.Digest, tt.rev.Data)
			if !errors.Is(err, tt.fails) || !slices.Equal(got, tt.want) {
				t.Errorf("Codes = %v, %v, want %v, %v", got, err, tt.want, tt.fails)
			}
		})
	}
	if _, err := NewCompiler(pipeline.Options{}, contents{}); err == nil {
		t.Error("NewCompiler takes a pipeline without its checks")
	}
}

// cartDoc returns an Upstream whose descriptors pin pins.
func cartDoc(pin string) string {
	return `apiVersion: ruralz/v1alpha1
kind: Upstream
metadata:
  name: cart
spec:
  protocol: grpc
  endpoints:
    - address: cart.internal:9090
  grpc:
    descriptors: ` + pin + "\n"
}

// TestCompilingPinnedContent reproduces what a Node finds in the content a
// Revision pins: a file it reads from the content store, and an image it
// fetches as a Node does. Bytes that are not those of the pin and content
// that breaks a rule of its field are findings, and so is more content than the
// source limit takes; a content store or registry that does not answer says
// nothing about the Revision, whichever code the pipeline has for it. A
// comparison needs none of the content.
func TestCompilingPinnedContent(t *testing.T) {
	const bad = "broken descriptors"
	good := descriptortest.Named("cart")
	outOfReach := errors.New("dial tcp: connection refused")
	pinFile := func(data string) Content {
		return revisionWith(t, map[string]string{"pb/cart.pb": data}, edgeDoc, cartDoc(`{file: pb/cart.pb, digest: "`+controlstore.Sum([]byte(data)).String()+`"}`))
	}
	file, broken := pinFile(good), pinFile(bad)
	image := revisionOf(t, edgeDoc, cartDoc(`{image: "registry.example/apis/cart:1@sha256:0c37c2971bb6e82aa12a871aed718818afcf45ab42bd093f0cf52f4ad8045435"}`))
	stored := func(at, data string) contents { return contents{controlstore.Sum([]byte(at)): data} }
	for _, tt := range []struct {
		name   string
		store  contents
		images hub.PinnedImages
		rev    Content
		want   []string
		fails  error
	}{
		{name: "a file", store: stored(good, good), rev: file},
		{name: "a file of other bytes", store: stored(good, "other bytes"), rev: file, want: []string{hub.CodePinnedDigest}},
		{name: "a file past the size of a Revision", store: stored(good, strings.Repeat("x", 8<<10)), rev: file, want: []string{pipeline.CodeLimit}},
		{name: "a file that breaks a rule", store: stored(bad, bad), rev: broken, want: []string{"RZ-CFG-061"}},
		{name: "a file the store does not return", rev: file, fails: errNoContent},
		{name: "an image, without a registry", rev: image},
		{name: "an image as it is named", images: imageRegistry{data: good}, rev: image},
		{name: "an image that breaks a rule", images: imageRegistry{data: bad}, rev: image, want: []string{"RZ-CFG-061"}},
		{
			name: "an image of another signer", images: imageRegistry{registryFake: registryFake{errcode.Errorf(hub.CodePinnedContent, "no signature passes")}},
			rev: image, want: []string{hub.CodePinnedContent},
		},
		{
			name: "an image of another digest", images: imageRegistry{registryFake: registryFake{errcode.Errorf(hub.CodePinnedDigest, "digest mismatch")}},
			rev: image, want: []string{hub.CodePinnedDigest},
		},
		{name: "an image past the size of a Revision", images: imageRegistry{data: strings.Repeat("x", 8<<10)}, rev: image, want: []string{pipeline.CodeLimit}},
		{name: "an image whose registry is down", images: imageRegistry{registryFake: registryFake{outOfReach}}, rev: image, fails: outOfReach},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o, err := toolchain()
			if err != nil {
				t.Fatal(err)
			}
			o.Limits.MaxSourceBytes = 8 << 10
			if tt.images != nil {
				o.PluginArtifacts, o.PolicyArtifacts, o.PinnedImages, o.Plugins = pluginRegistry{}, policyRegistry{}, tt.images, noFindings{}
			}
			c, err := NewCompiler(o, tt.store)
			if err != nil {
				t.Fatal(err)
			}
			got, err := c.Codes(t.Context(), tt.rev.Digest, tt.rev.Data)
			if !errors.Is(err, tt.fails) || !slices.Equal(got, tt.want) {
				t.Errorf("Codes = %v, %v, want %v, %v", got, err, tt.want, tt.fails)
			}
		})
	}
	got, err := compilerOf(t, nil, nil).Compare(t.Context(), file, broken)
	if want := (Impact{Classes: schemaidx.ImpactRouting | schemaidx.ImpactSecurity}); err != nil || got != want {
		t.Errorf("Compare = %+v, %v, want %+v without a read of the content", got, err, want)
	}
}

// TestComparingRevisions says what replacing one Revision by another
// changes: its impact classes, whether it grants a Capability, everything
// for a first Revision, and that it cannot be told where one of the two does
// not pass this binary's validation.
func TestComparingRevisions(t *testing.T) {
	open := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", ""))
	moved := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/shop", ""))
	guarded := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", attached("key")), keyDoc)
	narrow := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", ""), rewriteDoc("request.headers.write"))
	wide := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", ""), rewriteDoc("request.headers.write, response.send"))
	broken := recorded(bytes.Replace(open.Data, []byte(`"upstreams":[{"name":"orders"`), []byte(`"upstreams":[{"name":"gone"`), 1))
	for name, test := range map[string]struct {
		from, to Content
		want     Impact
	}{
		"nothing":              {from: open, to: open},
		"routing":              {from: open, to: moved, want: Impact{Classes: schemaidx.ImpactRouting}},
		"authentication ends":  {from: guarded, to: open, want: Impact{Classes: schemaidx.ImpactSecurity}},
		"a Capability granted": {from: narrow, to: wide, want: Impact{Classes: schemaidx.ImpactSecurity | schemaidx.ImpactPlugin, CapabilityGrant: true}},
		"a Plugin added":       {from: open, to: narrow, want: Impact{Classes: schemaidx.ImpactSecurity | schemaidx.ImpactPlugin, CapabilityGrant: true}},
		"the first":            {to: open, want: Impact{Classes: schemaidx.ImpactRouting | schemaidx.ImpactSecurity | schemaidx.ImpactTraffic}},
		"a first with Plugins": {to: narrow, want: Impact{Classes: schemaidx.ImpactPlugin | schemaidx.ImpactRouting | schemaidx.ImpactSecurity | schemaidx.ImpactTraffic, CapabilityGrant: true}},
		"a broken first":       {to: broken, want: Impact{Unknown: true}},
		"from a broken one":    {from: broken, to: open, want: Impact{Unknown: true}},
		"to a broken one":      {from: open, to: broken, want: Impact{Unknown: true}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := compilerOf(t, nil, nil).Compare(t.Context(), test.from, test.to)
			if err != nil || got != test.want {
				t.Errorf("Compare = %+v, %v, want %+v", got, err, test.want)
			}
		})
	}
}

// TestRolloutOfABrokenRevision runs the engine over the real pipeline: the
// Nodes of the canary refuse a Revision that does not compile, which the
// leader reproduces, and it goes no further.
func TestRolloutOfABrokenRevision(t *testing.T) {
	good := revisionOf(t, edgeDoc, ordersDoc, ordersRoute("/orders", ""))
	dangling := recorded(bytes.Replace(good.Data, []byte(`"upstreams":[{"name":"orders"`), []byte(`"upstreams":[{"name":"gone"`), 1))
	w, a := servedWorld(t, 40, baked(10, time.Minute))
	c := compilerOf(t, nil, nil)
	w.options = func(o *Options) { o.Compiler = c }
	w.elect()
	b := w.build("prod", commit("b"), string(dangling.Data))
	if b != dangling.Digest {
		t.Fatalf("the Revision is %s, want %s", b, dangling.Digest)
	}
	w.all(b, fault{nack: "RZ-CFG-009", claims: true})
	w.until("rolled back", 5*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
	if r := w.last("eu"); r.Code != "RZ-CFG-009" || r.Dispatched != 1 || w.running("eu", a) != 40 {
		t.Errorf("the Rollout ended with %s at batch %d: %s", r.Code, r.Dispatched, r.Reason)
	}

	// The same claim about a Revision that compiles is the Nodes' own.
	d := w.build("prod", commit("d"), string(good.Data))
	w.of("eu")[0].on[d] = fault{nack: "RZ-CFG-009", claims: true}
	w.until("complete", 20*time.Minute, w.is("eu", d, fleet.RolloutComplete))
	id := w.of("eu")[0].status.NodeID
	if q := w.quarantined(); len(q) != 1 || q[id].Reason != fleet.QuarantineNack || !strings.Contains(q[id].Detail, "does not reproduce") {
		t.Errorf("the quarantines are %+v", q)
	}
}

// TestContentOfAnotherKind compares no plan with a Revision.
func TestContentOfAnotherKind(t *testing.T) {
	w, a := servedWorld(t, 3, nil)
	plan := w.last("eu").Plan
	if _, err := w.e.content(t.Context(), plan); err == nil || !strings.Contains(err.Error(), "is no Revision") {
		t.Errorf("content of a plan = %v", err)
	}
	if _, err := w.e.compare(t.Context(), a, controlstore.Digest{1}); err == nil || !strings.Contains(err.Error(), "read Revision") {
		t.Errorf("compare with content that is gone = %v", err)
	}
}
