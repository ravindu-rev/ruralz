// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/api/schema"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// alpha returns docs in ruralz/v1alpha1.
func alpha(docs string) string { return versions.In(v1alpha1.APIVersion, docs) }

// beta returns docs in ruralz/v1beta1.
func beta(docs string) string { return versions.In(v1beta1.APIVersion, docs) }

// newPipelineOf returns a Pipeline of a build that serves s.
func newPipelineOf(t testing.TB, s milestone.Serving) *Pipeline {
	t.Helper()
	return newPipeline(t, Options{Serving: &s})
}

// bothVersions returns a Pipeline that serves ruralz/v1alpha1 and
// ruralz/v1beta1 and deprecates neither.
func bothVersions(t testing.TB) *Pipeline {
	t.Helper()
	return newPipeline(t, Options{Converters: versions.All()})
}

// TestRunInEitherVersion renders one content written in ruralz/v1alpha1, in
// ruralz/v1beta1 and in both, for an Environment whose overlay and
// environments file are written the same way: one Revision, which needs the
// schema level its fields have in the hub form, and which a Node that does
// not know ruralz/v1beta1 runs.
func TestRunInEitherVersion(t *testing.T) {
	p, older := bothVersions(t), newPipelineOf(t, milestone.Serving{Release: 2})
	files := map[string]string{
		"ruralz.yaml":             docs(gatewayDoc, upstreamDoc("orders")),
		"routes.yaml":             routeDoc("a", "orders", mirrored+"  timeout: ${TIMEOUT}\n"),
		"overlays/prod/orig.yaml": "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  timeout: 9s\n",
	}
	run := func(t *testing.T, p *Pipeline, newer func(path string) bool) *Result {
		t.Helper()
		in := func(path, src string) string {
			if newer(path) {
				return beta(src)
			}
			return alpha(src)
		}
		written := map[string]string{}
		for path, src := range files {
			written[path] = in(path, src)
		}
		control := fstest.MapFS{"envs.yaml": {Data: []byte(in("envs.yaml", environmentDoc("prod", "\n  variables:\n    TIMEOUT: 4s")))}}
		return run(t, p, bundle(written), Request{Environments: loader.Source{FS: control, Path: "envs.yaml"}, Environment: "prod"})
	}
	want := run(t, older, func(string) bool { return false })
	wantClean(t, "ruralz/v1alpha1 in a release without ruralz/v1beta1", want.Diagnostics)
	if bytes.Contains(want.Validated.Revision.Content, []byte("apiVersion")) {
		t.Error("the canonical content names an apiVersion")
	}
	for _, tt := range []struct {
		name  string
		newer func(path string) bool
	}{
		{"ruralz/v1alpha1", func(string) bool { return false }},
		{"ruralz/v1beta1", func(string) bool { return true }},
		{"routes in ruralz/v1beta1", func(path string) bool { return path == "routes.yaml" }},
		{"all but the routes in ruralz/v1beta1", func(path string) bool { return path != "routes.yaml" }},
		{"the environments file in ruralz/v1beta1", func(path string) bool { return path == "envs.yaml" }},
	} {
		got := run(t, p, tt.newer)
		wantClean(t, tt.name, got.Diagnostics)
		if got.Validated == nil {
			t.Fatalf("%s: no Revision", tt.name)
		}
		if !bytes.Equal(got.Validated.Revision.Content, want.Validated.Revision.Content) || got.Validated.Revision.Digest != want.Validated.Revision.Digest {
			t.Errorf("%s: another Revision:\n%s\nwant\n%s", tt.name, got.Validated.Revision.Content, want.Validated.Revision.Content)
		}
		if got.Validated.Level != 1 {
			t.Errorf("%s: the Revision needs level %d, want 1, the level of mirrors in the hub form", tt.name, got.Validated.Level)
		}
		again, err := older.FromCanonical(t.Context(), CanonicalRequest{Content: got.Validated.Revision.Content, Digest: got.Validated.Revision.Digest})
		if err != nil || again.Validated == nil || again.Validated.Revision.Digest != want.Validated.Revision.Digest {
			t.Errorf("%s: a release without ruralz/v1beta1 does not run the Revision: %+v, %v", tt.name, again, err)
		}
	}
}

// TestServing takes the apiVersions, the levels and the schemas of a Pipeline
// from what its build serves: a release before milestone M3 exits leaves
// ruralz/v1beta1 out of all of them and answers it with RZ-CFG-007, naming what
// it serves, and one after it finds nothing in a Bundle of the version.
func TestServing(t *testing.T) {
	mixed := docs(alpha(gatewayDoc), beta(upstreamDoc("orders")), alpha(routeDoc("a", "orders", "")))
	alone := []string{v1alpha1.APIVersion}
	both := []string{v1alpha1.APIVersion, v1beta1.APIVersion}
	b, err := shared()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		serving *milestone.Serving
		served  []string
		src     string
		want    []string
	}{
		{"a release of milestone M2", &milestone.Serving{Release: 2}, alone, mixed, []string{
			`ruralz.yaml:11:13 error RZ-CFG-007 Upstream/orders apiVersion: apiVersion "ruralz/v1beta1" is not served by this release (served apiVersions: ruralz/v1alpha1)`,
		}},
		{"a release of milestone M3", &milestone.Serving{Release: 3}, both, beta(mixed), nil},
		{"the build itself", nil, convert.Default().Served(), versions.In(convert.Default().Newest(), mixed), nil},
	} {
		o := testOptions(b)
		o.Serving, o.Schemas, o.Views = tt.serving, nil, nil
		p, err := New(o)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got := slices.Sorted(maps.Keys(p.Levels())); !slices.Equal(got, tt.served) || !slices.Equal(p.Schemas().Served(), tt.served) {
			t.Errorf("%s: levels of %q and schemas of %q, want %q", tt.name, got, p.Schemas().Served(), tt.served)
		}
		wantTexts(t, tt.name, run(t, p, bundle(map[string]string{"ruralz.yaml": tt.src}), Request{}).Diagnostics, tt.want...)
	}
}

// TestLevelsOfAnotherVersion renders at the levels of a Control Store
// version: an apiVersion they leave out is RZ-CFG-007 alone, although a Route
// names the Upstream it hides, and a field that is level 1 in
// ruralz/v1alpha1, the form of every Revision, is RZ-CFG-024 below it where
// it is written, although it is level 0 in ruralz/v1beta1.
func TestLevelsOfAnotherVersion(t *testing.T) {
	p := bothVersions(t)
	if own := p.Levels(); own[v1alpha1.APIVersion]-own[v1beta1.APIVersion] != 3 {
		t.Fatalf("Levels = %v, want ruralz/v1alpha1 3 above ruralz/v1beta1, which began with every field of its level 3", own)
	}
	const why = `apiVersion "ruralz/v1beta1" is not served at the schema levels in force (served apiVersions: ruralz/v1alpha1)`
	files := bundle(map[string]string{
		"ruralz.yaml": docs(alpha(gatewayDoc), beta(upstreamDoc("orders"))),
		"routes.yaml": docs(alpha(routeDoc("a", "orders", mirrored)), beta(routeDoc("b", "orders", mirrored))),
	})
	for _, tt := range []struct {
		name   string
		levels map[string]int
		want   []string
	}{
		{"without ruralz/v1beta1", map[string]int{v1alpha1.APIVersion: 1}, []string{
			"routes.yaml:13:13 error RZ-CFG-007 Route/b apiVersion: " + why,
			"ruralz.yaml:11:13 error RZ-CFG-007 Upstream/orders apiVersion: " + why,
		}},
		{"below the hub's level of a field", map[string]int{v1alpha1.APIVersion: 0, v1beta1.APIVersion: 0}, []string{
			"routes.yaml:10:3 error RZ-CFG-024 Route/a spec.mirrors: field is at schema level 1, and this Bundle is rendered at level 0",
			"routes.yaml:22:3 error RZ-CFG-024 Route/b spec.mirrors: field is at schema level 1 of ruralz/v1alpha1, the form of every Revision, and this Bundle is rendered at level 0 of it",
		}},
		{"at the hub's level of the field", map[string]int{v1alpha1.APIVersion: 1, v1beta1.APIVersion: 0}, nil},
		{"no levels", nil, nil},
	} {
		res := run(t, p, files, Request{Levels: tt.levels})
		wantTexts(t, tt.name, res.Diagnostics, tt.want...)
		if tt.want == nil && (res.Validated == nil || res.Validated.Level != 1) {
			t.Errorf("%s: %+v, want a Revision that needs level 1", tt.name, res.Validated)
		}
	}
}

// TestReadDefinitionsAtLevels reads the Environments and Clusters of a source
// at the levels of a run, as the Bundle beside them.
func TestReadDefinitionsAtLevels(t *testing.T) {
	p := bothVersions(t)
	src := loader.Source{FS: fstest.MapFS{"envs.yaml": {Data: []byte(docs(alpha(environmentDoc("staging", " {}")), beta(environmentDoc("prod", " {}"))))}}, Path: "."}
	for _, tt := range []struct {
		name   string
		levels map[string]int
		want   []string
		names  int
	}{
		{"without ruralz/v1beta1", map[string]int{v1alpha1.APIVersion: 1}, []string{
			`envs.yaml:7:13 error RZ-CFG-007 Environment/prod apiVersion: apiVersion "ruralz/v1beta1" is not served at the schema levels in force (served apiVersions: ruralz/v1alpha1)`,
		}, 1},
		{"with it", map[string]int{v1alpha1.APIVersion: 1, v1beta1.APIVersion: 0}, nil, 2},
		{"no levels", nil, nil, 2},
	} {
		d, err := p.ReadDefinitions(t.Context(), src, tt.levels)
		if err != nil {
			t.Fatal(err)
		}
		wantTexts(t, tt.name, d.Diagnostics(), tt.want...)
		if len(d.All()) != tt.names {
			t.Errorf("%s: %d definitions, want %d", tt.name, len(d.All()), tt.names)
		}
	}
}

// TestDeprecatedVersion warns with RZ-CFG-025 once per resource written in a
// deprecated apiVersion, whether a base file declares it, an overlay patches
// it or an overlay adds it, and never for a Revision, which names no
// apiVersion. The Revision is the one of the same content without a
// deprecated apiVersion.
func TestDeprecatedVersion(t *testing.T) {
	p := newPipeline(t, Options{Converters: versions.Deprecating()})
	files := map[string]string{
		"ruralz.yaml":              docs(beta(gatewayDoc), alpha(upstreamDoc("orders")), beta(upstreamDoc("stock"))),
		"routes.yaml":              docs(alpha(routeDoc("a", "orders", "")), beta(routeDoc("b", "stock", ""))),
		"overlays/prod/patch.yaml": alpha("apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  timeout: 9s\n"),
		"overlays/prod/added.yaml": docs(alpha(routeDoc("c", "orders", "")), beta(routeDoc("d", "stock", ""))),
	}
	req := Request{Environments: loader.Source{FS: fstest.MapFS{"envs.yaml": {Data: []byte(beta(environmentDoc("prod", " {}")))}}, Path: "envs.yaml"}, Environment: "prod"}
	got := run(t, p, bundle(files), req)
	const warning = " apiVersion: apiVersion ruralz/v1alpha1 is deprecated and is removed in 9.9.0 (use ruralz/v1beta1)"
	wantTexts(t, "a Bundle of both versions", got.Diagnostics,
		"overlays/prod/added.yaml:1:13 warning RZ-CFG-025 Route/c"+warning,
		"routes.yaml:1:13 warning RZ-CFG-025 Route/a"+warning,
		"ruralz.yaml:11:13 warning RZ-CFG-025 Upstream/orders"+warning,
	)
	req.Levels = p.Levels()
	wantTexts(t, "a Bundle of both versions at the levels of both", run(t, p, bundle(files), req).Diagnostics, texts(got.Diagnostics)...)
	for path, src := range files {
		files[path] = beta(src)
	}
	want := run(t, p, bundle(files), req)
	wantClean(t, "a Bundle in ruralz/v1beta1", want.Diagnostics)
	if got.Validated == nil || want.Validated == nil || got.Validated.Revision.Digest != want.Validated.Revision.Digest {
		t.Fatalf("Revisions %+v and %+v, want the same", got.Validated, want.Validated)
	}

	// At the levels of a release that does not serve the successor, which is
	// what Ruralz Control renders at until every replica knows it, nothing is
	// deprecated: a Bundle, its overlay and its Environment.
	for path, src := range files {
		files[path] = alpha(src)
	}
	req.Levels = map[string]int{v1alpha1.APIVersion: p.Levels()[v1alpha1.APIVersion]}
	req.Environments.FS = fstest.MapFS{"envs.yaml": {Data: []byte(alpha(environmentDoc("prod", " {}")))}}
	old := run(t, p, bundle(files), req)
	wantClean(t, "a Bundle in ruralz/v1alpha1 at levels without ruralz/v1beta1", old.Diagnostics)
	if old.Validated == nil || old.Validated.Revision.Digest != want.Validated.Revision.Digest {
		t.Fatalf("Revision %+v at older levels, want %+v", old.Validated, want.Validated)
	}
	again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: got.Validated.Revision.Content, Digest: got.Validated.Revision.Digest})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "the Revision", again.Diagnostics)
}

// olderPipeline returns the Pipeline of a release that serves ruralz/v1alpha1
// at level and no other apiVersion: its schema has no newer field but
// Gateway.spec.limits.maxChunkBytes, whose default stage H of this build
// reads and which it holds as a field of its own level.
func olderPipeline(t *testing.T, level int64) *Pipeline {
	t.Helper()
	var doc any
	dec := json.NewDecoder(bytes.NewReader(schema.RenderedV1alpha1()))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	dropNewer(doc, level)
	src, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	idx, err := schemaidx.Load(v1alpha1.APIVersion, src)
	if err != nil {
		t.Fatal(err)
	}
	if int64(idx.Level()) != level {
		t.Fatalf("the older schema is at level %d, want %d", idx.Level(), level)
	}
	view, err := schemaview.Compile(src, idx)
	if err != nil {
		t.Fatal(err)
	}
	set, err := schemaidx.NewSet(idx)
	if err != nil {
		t.Fatal(err)
	}
	views, err := schemaview.NewSet(view)
	if err != nil {
		t.Fatal(err)
	}
	return newPipeline(t, Options{Serving: &milestone.Serving{Release: 2}, Schemas: set, Views: views})
}

// dropNewer removes every property, every enum value and every variable of an
// expression above level from the schema v, and keeps maxChunkBytes without its
// level.
func dropNewer(v any, level int64) {
	switch v := v.(type) {
	case map[string]any:
		if levels, ok := v["x-ruralz-since-variables"].(map[string]any); ok {
			cel, _ := v["x-ruralz-cel"].(map[string]any)
			maps.DeleteFunc(levels, func(name string, since any) bool {
				l, _ := since.(json.Number)
				n, err := l.Int64()
				newer := err == nil && n > level
				if names, _ := cel["variables"].([]any); newer {
					cel["variables"] = slices.DeleteFunc(names, func(e any) bool { return e == name })
				}
				return newer
			})
			if len(levels) == 0 {
				delete(v, "x-ruralz-since-variables")
			}
		}
		if levels, ok := v["x-ruralz-since-values"].(map[string]any); ok {
			maps.DeleteFunc(levels, func(value string, since any) bool {
				l, _ := since.(json.Number)
				n, err := l.Int64()
				newer := err == nil && n > level
				if values, _ := v["enum"].([]any); newer {
					v["enum"] = slices.DeleteFunc(values, func(e any) bool { return e == value })
				}
				return newer
			})
			if len(levels) == 0 {
				delete(v, "x-ruralz-since-values")
			}
		}
		if props, ok := v["properties"].(map[string]any); ok {
			maps.DeleteFunc(props, func(name string, p any) bool {
				field, _ := p.(map[string]any)
				if name == "maxChunkBytes" {
					delete(field, "x-ruralz-since")
				}
				since, _ := field["x-ruralz-since"].(json.Number)
				n, err := since.Int64()
				return err == nil && n > level
			})
		}
		for _, c := range v {
			dropNewer(c, level)
		}
	case []any:
		for _, c := range v {
			dropNewer(c, level)
		}
	}
}

// TestOlderNodeRefusesNewerField hands a Node of schema level 1 a Revision
// that needs level 2, as a Control Stream would if the check before a Rollout
// were passed by: the Node refuses it with RZ-CFG-024, its NACK, whichever
// apiVersion the field was written in, and runs what needs level 1.
func TestOlderNodeRefusesNewerField(t *testing.T) {
	p, node := bothVersions(t), olderPipeline(t, 1)
	for _, written := range []func(string) string{alpha, beta} {
		for _, tt := range []struct {
			limits string
			level  int
			want   []string
		}{
			{"  limits:\n    maxOutputTokens: 100\n", 1, nil},
			{"  limits:\n    maxOutputTokens: 100\n    maxAttempts: 2\n", 2, []string{
				"error RZ-CFG-024 AIModel/chat spec.limits.maxAttempts: field is unknown to ruralz/v1alpha1 at schema level 1; the content comes from a newer release",
			}},
		} {
			files := bundle(map[string]string{
				"ruralz.yaml": written(docs(gatewayDoc, upstreamDoc("orders"), routeDoc("a", "orders", mirrored))),
				"ai.yaml":     written(aiFiles(tt.limits)),
			})
			res := run(t, p, files, Request{})
			wantClean(t, "the Bundle", res.Diagnostics)
			if res.Validated.Level != tt.level {
				t.Errorf("the Revision needs level %d, want %d", res.Validated.Level, tt.level)
			}
			got, err := node.FromCanonical(t.Context(), CanonicalRequest{Content: res.Validated.Revision.Content, Digest: res.Validated.Revision.Digest})
			if err != nil {
				t.Fatal(err)
			}
			var found []string
			for _, d := range got.Diagnostics {
				d.Location = diag.Location{}
				found = append(found, strings.TrimPrefix(string(d.AppendText(nil)), "- "))
			}
			if !slices.Equal(found, tt.want) || (got.Validated == nil) != (tt.want != nil) {
				t.Errorf("a Node of level 1 finds %q in a Revision of level %d, want %q", found, tt.level, tt.want)
			}
		}
	}
}
