// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestProviderCredentialChecks: the injected check of auth.upstream-sigv4
// runs on a bedrock AIProvider with credentials.sigv4 and that of
// auth.upstream-oauth2 on every other dialect with credentials.oauth2, its
// loc mapping a path under spec.credentials to the source; credentials the
// dialect does not take reach neither, nor does an API key.
func TestProviderCredentialChecks(t *testing.T) {
	files := readDirs(t, baseDir)
	files["extra.yaml"] = `apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: bedrock}
spec:
  dialect: bedrock
  credentials:
    sigv4: {region: eu-central-1, source: instance-metadata}
---
apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: vertex}
spec:
  dialect: gemini
  credentials:
    oauth2:
      grantType: metadata-server
---
apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: keyed}
spec:
  dialect: openai
  credentials:
    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_KEYED}}
---
apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: signed-openai}
spec:
  dialect: openai
  credentials:
    sigv4: {region: eu-central-1, source: instance-metadata}
---
apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: bearer-bedrock}
spec:
  dialect: bedrock
  baseUrl: https://bedrock-runtime.eu-central-1.amazonaws.com
  credentials:
    oauth2:
      grantType: metadata-server
`
	var mu sync.Mutex
	ran := map[string][]string{}
	fake := func(name string, at ...diag.PathElem) hub.PolicyCheck {
		return func(r *hub.Resource, loc func(diag.Path) diag.Location, add func(diag.Diagnostic)) {
			if r.Kind != v1alpha1.KindAIProvider {
				return
			}
			mu.Lock()
			ran[name] = append(ran[name], r.Name)
			mu.Unlock()
			p := append(diag.Path{diag.Field("spec"), diag.Field("credentials")}, at...)
			add(diag.Diagnostic{Code: CodeSchema, Severity: diag.SeverityError, Location: loc(p), Path: p, Message: "finding of " + name})
		}
	}
	v := newValidator(t, func(o *Options) {
		o.Checks = hub.Checks{
			v1alpha1.PolicyTypeAuthUpstreamSigV4:  fake("sigv4", diag.Field("sigv4"), diag.Field("region")),
			v1alpha1.PolicyTypeAuthUpstreamOAuth2: fake("oauth2", diag.Field("oauth2"), diag.Field("grantType")),
		}
	})
	b, table := loadFiles(t, files)
	_, ds := stageH(t, v, b, table, 3)
	if got := ran["sigv4"]; !slices.Equal(got, []string{"bedrock"}) {
		t.Errorf("the sigv4 check ran on AIProviders %v, want bedrock alone", got)
	}
	if got := ran["oauth2"]; !slices.Equal(got, []string{"vertex"}) {
		t.Errorf("the oauth2 check ran on AIProviders %v, want vertex alone", got)
	}
	text := diagText(t, ds)
	for _, want := range []string{
		"extra.yaml:7:21 error RZ-CFG-005 AIProvider/bedrock spec.credentials.sigv4.region: finding of sigv4\n",
		"extra.yaml:16:18 error RZ-CFG-005 AIProvider/vertex spec.credentials.oauth2.grantType: finding of oauth2\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("findings:\n%s\nwant among them:\n%s", text, want)
		}
	}
	if len(ds) != 4 {
		t.Errorf("%d findings, want one per check and one per refused pair:\n%s", len(ds), text)
	}
}

// TestProviderWithoutChecks: a binary that passes no check of the shared
// credential types still validates an AIProvider's other rules.
func TestProviderWithoutChecks(t *testing.T) {
	p := &v1alpha1.AIProvider{Spec: v1alpha1.AIProviderSpec{
		Dialect: v1alpha1.AIDialectBedrock, BaseURL: "http://bedrock.test",
		Credentials: &v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{Region: "eu-central-1"}},
	}}
	b := hub.NewBundle([]*hub.Resource{typedResource(v1alpha1.KindAIProvider, "bedrock", p, 1)})
	_, ds := stageH(t, newValidator(t, nil), b, nil, 1)
	if len(ds) != 1 || ds[0].Code != CodeProviderURL {
		t.Errorf("findings:\n%s want the baseUrl alone", diagText(t, ds))
	}
}

// TestRegionsWithoutTree: allowedRegions of a resource without a positioned
// tree is read from its typed view.
func TestRegionsWithoutTree(t *testing.T) {
	m := &v1alpha1.AIModel{Spec: v1alpha1.AIModelSpec{
		AllowedRegions: []v1alpha1.RegionName{"eu"},
		Candidates:     []v1alpha1.AIModelCandidate{{Name: "primary", Provider: "openai", Model: "m"}},
	}}
	p := &v1alpha1.AIProvider{Spec: v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, Region: "us"}}
	b := hub.NewBundle([]*hub.Resource{
		typedResource(v1alpha1.KindAIProvider, "openai", p, 1),
		typedResource(v1alpha1.KindAIModel, "chat", m, 2),
	})
	_, ds := stageH(t, newValidator(t, nil), b, nil, 1)
	if len(ds) != 1 || ds[0].Code != CodeRegion || ds[0].Path.String() != "spec.candidates[name=primary].provider" {
		t.Errorf("findings:\n%s want one RZ-CFG-059 at the candidate's provider", diagText(t, ds))
	}
}

// TestRegionListBounded: a message lists at most 8 Regions, each clipped,
// so a long allowedRegions never makes a long message.
func TestRegionListBounded(t *testing.T) {
	var names []string
	for i := range 40 {
		names = append(names, fmt.Sprintf("region-%02d", i))
	}
	tests := []struct {
		name  string
		names []string
		want  string
	}{
		{"none", nil, "none"},
		{"one", names[:1], "region-00"},
		{"eight", names[:8], strings.Join(names[:8], ", ")},
		{"more", names, strings.Join(names[:8], ", ") + " and others"},
		{"a long name", []string{strings.Repeat("r", 100)}, strings.Repeat("r", maxQuoted) + "..."},
	}
	for _, tt := range tests {
		if got := regionList(tt.names); got != tt.want {
			t.Errorf("%s: regionList = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestAIRulesScale: the residency and tool rules read each Route and Policy
// a bounded number of times, so their work grows with the Bundle and not
// with its square.
func TestAIRulesScale(t *testing.T) {
	sets := services(t)
	units := func(n int) int {
		files := readDirs(t, baseDir)
		var b strings.Builder
		b.WriteString(`apiVersion: ruralz/v1alpha1
kind: AIProvider
metadata: {name: openai}
spec:
  dialect: openai
  region: eu
  credentials: {apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_OPENAI}}}
`)
		for i := range n {
			fmt.Fprintf(&b, `---
apiVersion: ruralz/v1alpha1
kind: AIModel
metadata: {name: model-%05[1]d}
spec:
  strategy: fallback
  allowedRegions: [eu]
  candidates: [{name: primary, provider: openai, model: m}]
---
apiVersion: ruralz/v1alpha1
kind: Upstream
metadata: {name: llm-%05[1]d}
spec:
  protocol: ai
  ai: {surface: openai, models: [{name: model-%05[1]d}]}
---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: cache-%05[1]d}
spec:
  type: ai.semantic-cache
  config: {embedding: {provider: openai, model: e, dimensions: 256}}
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: ai-%05[1]d}
spec:
  match: {hosts: ["ai-%05[1]d.example"], path: {prefix: /v1}}
  policies: [{name: cache-%05[1]d}]
  upstreams: [{name: llm-%05[1]d}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: order-%05[1]d}
spec:
  match: {hosts: ["orders-%05[1]d.shop.example"], methods: [PUT], path: {template: "/orders/{orderId}"}}
  policies: [{name: order-body}]
  upstreams: [{name: orders}]
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: cart-%05[1]d}
spec:
  match: {hosts: ["carts-%05[1]d.shop.example"], methods: [GET], path: {template: "/v1/carts/{id}"}}
  upstreams: [{name: carts}]
`, i)
		}
		b.WriteString("---\napiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: tools}\nspec:\n  type: ai.mcp\n  config:\n    serverName: shop\n    tools:\n")
		for i := range n {
			fmt.Fprintf(&b, "      - {name: tool-%05[1]d, description: Reads an order, route: order-%05[1]d, inputSchemaFrom: openapi}\n", i)
			fmt.Fprintf(&b, "      - {name: cart-%05[1]d, description: Reads a cart, route: cart-%05[1]d, inputSchemaFrom: openapi}\n", i)
		}
		b.WriteString(`---
apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: order-body}
spec: {type: validation.json-schema, config: {schema: {type: object, properties: {note: {type: string}}}}}
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: mcp}
spec:
  match: {hosts: ["mcp.shop.example"], methods: [POST], path: {exact: /mcp}}
  policies: [{name: tools}]
`)
		files["scale.yaml"] = b.String()
		files["carts.yaml"] = strings.TrimPrefix(pinning("carts", "grpc", "carts"), "---\n")
		bundle, table := loadFiles(t, files)
		v := newValidator(t, nil)
		w := &work{}
		ix := v.index(t.Context(), bundle.WithPinned(pinnedSets(bundle, sets)), table, w)
		keep := newKeeper(10)
		l := locator{files: table}
		for i, r := range ix.resources {
			u := &unit{v: v, ix: ix, l: l, w: w, r: r, idx: i, f: l.newFinder(r, w), out: sink{k: keep, unit: uint64(i)}}
			u.validate(t.Context())
		}
		if ds := keep.list(); len(ds) > 0 {
			t.Fatalf("the scale Bundle of %d has findings:\n%s", n, diagText(t, ds))
		}
		return w.total
	}
	small, large := units(40), units(160)
	if large > 6*small {
		t.Errorf("4 times the Bundle took %d work units instead of %d: more than linear", large, small)
	}
}
