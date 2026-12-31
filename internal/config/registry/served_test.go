// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// hubIndex returns the schema index of the served apiVersion, the hub's.
func hubIndex(t *testing.T) *schemaidx.Index {
	t.Helper()
	set, err := schemaidx.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := set.Index(v1alpha1.APIVersion)
	if !ok {
		t.Fatal("no index of the served apiVersion")
	}
	return idx
}

// checkDoc parses one YAML resource from file and runs the serve check of
// r on it, returning the findings in text form.
func checkDoc(t *testing.T, r *Registry, file, src string) []string {
	t.Helper()
	files := &tree.FileTable{}
	id := files.Add(tree.File{Path: file, Role: tree.RoleBase})
	docs, ds, err := profile.Parse(t.Context(), []byte(src), id, file, profile.FormatYAML, profile.Options{})
	if err != nil || len(ds) > 0 || len(docs) != 1 {
		t.Fatalf("parse %s: %v %v (%d documents)", file, err, ds, len(docs))
	}
	root := docs[0].Root
	kind, _ := root.Get("kind")
	meta, _ := root.Get("metadata")
	name, _ := meta.Get("name")
	got, err := r.CheckFeatures(hubIndex(t), v1alpha1.Kind(kind.Text), name.Text, root, files.Location)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(got))
	for i, d := range got {
		if d.Code != CodeUnserved || d.Severity != diag.SeverityError {
			t.Errorf("%s: finding %+v is not an RZ-CFG-040 error", file, d)
		}
		out[i] = string(d.AppendText(nil))
	}
	return out
}

// TestCheckFeatures checks the serve check of the release against the
// RZ-CFG-040 row of docs/architecture/02-configuration-model.md "Error
// codes": each
// unserved kind, field and enum value a resource holds is one finding at
// its source location, served values and absent fields none.
func TestCheckFeatures(t *testing.T) {
	reg := New()
	cases := []struct {
		name, src string
		want      []string
	}{
		{"served http3 listener", `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
    - name: https
      protocol: https
      port: 8443
      http3: true
      http3AdvertisedPort: 443
`, nil},
		{"served HTTP version", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec:
  protocol: http
  httpVersion: h2c
  endpoints: [{address: up.internal:80}]
`, nil},
		{"served gateway", `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: http, protocol: http, port: 8080, proxyProtocol: true}
`, nil},
		{"topic match", `apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: r}
spec:
  match:
    topic: orders
  upstreams: [{name: up}]
`, []string{`gw.yaml:6:12 error RZ-CFG-040 Route/r spec.match.topic: field "topic" is not served by this release (Planned (M4: Event ingress))`}},
		{"served grpc match", `apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: r}
spec:
  match: {grpc: {service: shop.Cart}}
  upstreams: [{name: up}]
`, nil},
		{"served graphql match and operation", `apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: r}
spec:
  match: {graphql: {operationType: query}}
  graphql: {operation: {document: "{a}"}}
  upstreams: [{name: up}]
`, nil},
		{"served route", `apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: r}
spec:
  match: {path: {prefix: /}, methods: [GET]}
  upstreams: [{name: up}]
`, nil},
		{"served grpc upstream", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec:
  protocol: grpc
  endpoints: [{address: up.internal:80}]
  grpc: {descriptors: {file: api.pb}}
  healthCheck: {active: {service: shop.Cart}}
`, nil},
		{"served graphql upstream", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec:
  protocol: graphql
  endpoints: [{address: up.internal:80}]
  graphql: {subscriptions: sse}
`, nil},
		{"messaging", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec:
  protocol: kafka
  discovery: {type: kubernetes, service: orders, port: broker}
  messaging: {topic: orders}
`, []string{
			`gw.yaml:5:13 error RZ-CFG-040 Upstream/up spec.protocol: protocol "kafka" is not served by this release (Planned (M4: Event publishing))`,
			`gw.yaml:7:14 error RZ-CFG-040 Upstream/up spec.messaging: field "messaging" is not served by this release (Planned (M4: Event publishing))`,
		}},
		{"served kubernetes discovery", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec:
  protocol: http
  discovery: {type: kubernetes, service: orders, namespace: shop, port: http}
`, nil},
		{"served upstream", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec:
  protocol: http
  discovery: {type: dns, service: orders.internal, port: 80}
`, nil},
		{"a served Plugin kind", `apiVersion: ruralz/v1beta1
kind: Plugin
metadata: {name: p}
spec: {image: "registry.example/p@sha256:0000000000000000000000000000000000000000000000000000000000000000"}
`, nil},
		{"a served AIProvider kind", `apiVersion: ruralz/v1beta1
kind: AIProvider
metadata: {name: p}
spec: {}
`, nil},
		{"a served AIModel kind", `apiVersion: ruralz/v1beta1
kind: AIModel
metadata: {name: m}
spec: {}
`, nil},
		{"a served ai Upstream", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec: {protocol: ai}
`, nil},
		{"served websocket upstream", `apiVersion: ruralz/v1beta1
kind: Upstream
metadata: {name: up}
spec:
  protocol: websocket
  endpoints: [{address: up.internal:80}]
  websocket: {mode: multiplex}
`, nil},
	}
	for _, c := range cases {
		got := checkDoc(t, reg, "gw.yaml", c.src)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: findings\n%s\nwant\n%s", c.name, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
	}
	// Policy types are CheckServed's, also those that a build of M2 does not serve.
	const guard = `apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: guard}
spec:
  type: ai.guardrail
  config: {}
`
	if got := checkDoc(t, NewFor(milestone.Serving{Release: 2}), "gw.yaml", guard); len(got) > 0 {
		t.Errorf("a Policy of a type that the build does not serve: findings\n%s\nwant none", strings.Join(got, "\n"))
	}
}

// TestCheckFeaturesDefault checks the default rule: a feature present with
// its schema default, as stage G materializes it, is served, and any other
// value is not.
func TestCheckFeaturesDefault(t *testing.T) {
	reg, m2 := New(), milestone.Item{Milestone: 2}
	reg.features = newFeatures([]Feature{{Kind: v1alpha1.KindGateway, Path: "spec.admin.port", Planned: m2}}, milestone.Serving{Release: 1})
	doc := func(port string) string {
		return "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata: {name: edge}\nspec:\n  listeners: [{name: http, protocol: http, port: 8080}]\n  admin: {port: " + port + "}\n"
	}
	if got := checkDoc(t, reg, "gw.yaml", doc("9901")); len(got) != 0 {
		t.Errorf("admin.port at its default 9901: findings %v, want none", got)
	}
	want := []string{`gw.yaml:6:17 error RZ-CFG-040 Gateway/edge spec.admin.port: field "port" is not served by this release (Planned (M2))`}
	if got := checkDoc(t, reg, "gw.yaml", doc("9902")); !slices.Equal(got, want) {
		t.Errorf("admin.port 9902: findings %v, want %v", got, want)
	}
	// A field without a default has none to equal: an explicit false is a value.
	reg.features = newFeatures([]Feature{{Kind: v1alpha1.KindGateway, Path: "spec.listeners[].http3", Planned: m2}}, milestone.Serving{Release: 1})
	off := "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata: {name: edge}\nspec:\n  listeners: [{name: http, protocol: http, port: 8080, http3: false}]\n"
	want = []string{`gw.yaml:5:63 error RZ-CFG-040 Gateway/edge spec.listeners[name=http].http3: field "http3" is not served by this release (Planned (M2))`}
	if got := checkDoc(t, reg, "gw.yaml", off); !slices.Equal(got, want) {
		t.Errorf("http3: false, without a default: findings %v, want %v", got, want)
	}
	// An enum value equal to its field's default is served too.
	reg.features = newFeatures([]Feature{{Kind: v1alpha1.KindGateway, Path: "spec.stateStore.driver", Value: "memory", Planned: m2}}, milestone.Serving{Release: 1})
	src := "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata: {name: edge}\nspec:\n  listeners: [{name: http, protocol: http, port: 8080}]\n  stateStore: {driver: memory}\n"
	if got := checkDoc(t, reg, "gw.yaml", src); len(got) != 0 {
		t.Errorf("driver at its default memory: findings %v, want none", got)
	}
}

// TestCheckFeaturesPaths checks how rows meet the tree: a Policy config
// row applies to Policies of its type only, a typed-map row to each map
// value, and a field inside a reported field is not reported again.
func TestCheckFeaturesPaths(t *testing.T) {
	reg, m2 := New(), milestone.Item{Milestone: 2}
	reg.features = newFeatures([]Feature{
		{Kind: v1alpha1.KindPolicy, PolicyType: v1alpha1.PolicyTypeCache, Path: "spec.config.key", Planned: m2},
		{Kind: v1alpha1.KindRoute, Path: "metadata.labels{}", Planned: m2},
		{Kind: v1alpha1.KindUpstream, Path: "spec.healthCheck", Planned: m2},
		{Kind: v1alpha1.KindUpstream, Path: "spec.healthCheck.active", Planned: milestone.Item{Milestone: 3}},
	}, milestone.Serving{Release: 1})
	cache := "apiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: c}\nspec:\n  type: cache\n  config: {key: route.name}\n"
	want := []string{`p.yaml:6:17 error RZ-CFG-040 Policy/c spec.config.key: field "key" is not served by this release (Planned (M2))`}
	if got := checkDoc(t, reg, "p.yaml", cache); !slices.Equal(got, want) {
		t.Errorf("cache config.key: findings %v, want %v", got, want)
	}
	quota := "apiVersion: ruralz/v1beta1\nkind: Policy\nmetadata: {name: q}\nspec:\n  type: quota\n  config: {key: route.name, consumerQuota: monthly}\n"
	if got := checkDoc(t, reg, "p.yaml", quota); len(got) != 0 {
		t.Errorf("quota config.key: findings %v, want none (the row is cache's)", got)
	}
	route := "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata:\n  name: r\n  labels: {team: shop, tier: gold}\nspec:\n  match: {path: {prefix: /}}\n  upstreams: [{name: up}]\n"
	want = []string{
		`r.yaml:5:18 error RZ-CFG-040 Route/r metadata.labels.team: field "labels" is not served by this release (Planned (M2))`,
		`r.yaml:5:30 error RZ-CFG-040 Route/r metadata.labels.tier: field "labels" is not served by this release (Planned (M2))`,
	}
	if got := checkDoc(t, reg, "r.yaml", route); !slices.Equal(got, want) {
		t.Errorf("labels: findings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	up := "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: up}\nspec:\n  protocol: http\n  endpoints: [{address: up.internal:80}]\n  healthCheck:\n    active: {path: /healthz}\n"
	want = []string{`u.yaml:8:5 error RZ-CFG-040 Upstream/up spec.healthCheck: field "healthCheck" is not served by this release (Planned (M2))`}
	if got := checkDoc(t, reg, "u.yaml", up); !slices.Equal(got, want) {
		t.Errorf("nested rows: findings %v, want %v", got, want)
	}
}

// TestFeatures checks the generated table this release reads: the release
// serves no row, and New indexes each.
func TestFeatures(t *testing.T) {
	rows := Features()
	if len(rows) == 0 {
		t.Fatal("the served-feature table is empty")
	}
	reg := NewFor(milestone.Released())
	for _, r := range rows {
		if milestone.Released().Serves(r.Planned) {
			t.Errorf("row %+v: the release serves it", r)
		}
		if r.Path == "" {
			if _, ok := reg.features.kinds[r.Kind]; !ok {
				t.Errorf("row %+v not indexed", r)
			}
			continue
		}
		if !slices.Contains(reg.features.byPath[r.Kind][r.Path], r) {
			t.Errorf("row %+v not indexed", r)
		}
	}
}

// TestDocumentedFeatures: the RZ-CFG-040 row of
// docs/architecture/02-configuration-model.md "Error codes" names each Policy type
// and field that the release does not serve, for an enum with unserved values the
// values it serves, and nothing else.
func TestDocumentedFeatures(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "02-configuration-model.md"))
	if err != nil {
		t.Fatal(err)
	}
	list := ""
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, "| RZ-CFG-040 |") {
			_, list, _ = strings.Cut(line, "Not yet served: ")
		}
	}
	// Each part of the list is about one kind, and names what it means in code format.
	about := map[string]v1alpha1.Kind{
		"Policy type": v1alpha1.KindPolicy, "Upstream": v1alpha1.KindUpstream, "Plugin": v1alpha1.KindPlugin,
		"listener": v1alpha1.KindGateway, "Route": v1alpha1.KindRoute,
	}
	quoted := regexp.MustCompile("`([^`]+)`")
	got := map[v1alpha1.Kind][]string{}
	for part := range strings.SplitSeq(list, "; ") {
		for word, kind := range about {
			if strings.Contains(part, word) {
				for _, m := range quoted.FindAllStringSubmatch(part, -1) {
					got[kind] = append(got[kind], m[1])
				}
			}
		}
	}

	want := map[v1alpha1.Kind][]string{}
	reg := NewFor(milestone.Released())
	for _, typ := range reg.Types() {
		if !reg.Served(typ) {
			want[v1alpha1.KindPolicy] = append(want[v1alpha1.KindPolicy], string(typ))
		}
	}
	// The row has the values that are served, for they are fewer.
	type field struct {
		kind v1alpha1.Kind
		path string
	}
	served := map[field][]string{}
	for _, f := range hubIndex(t).Fields() {
		served[field{v1alpha1.Kind(f.Kind), f.Path}] = f.Node.Enum()
	}
	unserved := map[field]bool{}
	name := func(path string) string { return strings.TrimPrefix(strings.TrimPrefix(path, "spec."), "listeners[].") }
	for _, f := range Features() {
		at := field{f.Kind, f.Path}
		if f.Value == "" {
			want[f.Kind] = append(want[f.Kind], name(f.Path))
			continue
		}
		unserved[at] = true
		served[at] = slices.DeleteFunc(served[at], func(v string) bool { return v == f.Value })
	}
	for at := range unserved {
		want[at.kind] = append(append(want[at.kind], name(at.path)), served[at]...)
	}
	for _, kind := range about {
		slices.Sort(got[kind])
		slices.Sort(want[kind])
		if !slices.Equal(got[kind], want[kind]) {
			t.Errorf("of %s the row names %q, want %q", kind, got[kind], want[kind])
		}
	}
}

// TestCheckFeaturesByTrack: a build refuses the features of the tracks it
// does not serve and no others, and those of a later milestone whatever track
// has exited.
func TestCheckFeaturesByTrack(t *testing.T) {
	const gateway = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata: {name: edge}
spec:
  listeners:
    - {name: https, protocol: https, port: 8443, http3: true}
`
	const route = `apiVersion: ruralz/v1beta1
kind: Route
metadata: {name: r}
spec:
  match: {topic: orders}
  upstreams: [{name: up}]
`
	const (
		noHTTP3 = `gw.yaml:6:57 error RZ-CFG-040 Gateway/edge spec.listeners[name=https].http3: field "http3" is not served by this release (Planned (M3: HTTP/3))`
		noTopic = `gw.yaml:5:18 error RZ-CFG-040 Route/r spec.match.topic: field "topic" is not served by this release (Planned (M4))`
	)
	rows := []Feature{
		{Kind: v1alpha1.KindGateway, Path: "spec.listeners[].http3", Planned: milestone.Item{Milestone: 3, Track: milestone.HTTP3}},
		{Kind: v1alpha1.KindRoute, Path: "spec.match.topic", Planned: milestone.Item{Milestone: 4}},
	}
	before := []milestone.Track{milestone.AI, milestone.GRPCGraphQL, milestone.WebSocketSSE}
	tests := []struct {
		name    string
		serving milestone.Serving
		gateway []string
	}{
		{"no track exited", milestone.Serving{Release: 2}, []string{noHTTP3}},
		{"HTTP/3 not exited", milestone.Serving{Release: 2, Exited: before}, []string{noHTTP3}},
		{"HTTP/3 exited", milestone.Serving{Release: 2, Exited: append(slices.Clone(before), milestone.HTTP3)}, nil},
		{"M3 exited", milestone.Serving{Release: 3}, nil},
	}
	for _, tc := range tests {
		reg := NewFor(tc.serving)
		reg.features = newFeatures(rows, tc.serving)
		if got := checkDoc(t, reg, "gw.yaml", gateway); !slices.Equal(got, tc.gateway) {
			t.Errorf("%s: Gateway findings %v, want %v", tc.name, got, tc.gateway)
		}
		if got := checkDoc(t, reg, "gw.yaml", route); !slices.Equal(got, []string{noTopic}) {
			t.Errorf("%s: Route findings %v, want %s", tc.name, got, noTopic)
		}
	}
}
