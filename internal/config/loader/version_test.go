// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"bytes"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/api/schema"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// timeoutPatch is an overlay document in ruralz/v1alpha1 that patches Upstream
// orders.
const timeoutPatch = "apiVersion: " + v1alpha1.APIVersion + "\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  timeout: 9s\n"

// TestMixedVersions loads a Bundle whose resources are in two versions: an
// overlay document patches a resource of its own version, and is RZ-CFG-030
// on one of the other, whichever is newer.
func TestMixedVersions(t *testing.T) {
	l := newLoader(t, Options{Converters: versions.All()})
	for _, tt := range []struct {
		name          string
		base, overlay func(string) string
		want          []string
	}{
		{"the overlay is newer", alpha, beta, []string{
			`overlays/prod/scale.yaml:1:13 error RZ-CFG-030 Upstream/orders apiVersion: overlay apiVersion "ruralz/v1beta1" differs from the base resource's "ruralz/v1alpha1"`,
		}},
		{"the base is newer", beta, alpha, []string{
			`overlays/prod/scale.yaml:1:13 error RZ-CFG-030 Upstream/orders apiVersion: overlay apiVersion "ruralz/v1alpha1" differs from the base resource's "ruralz/v1beta1"`,
		}},
		{"both are ruralz/v1beta1", beta, beta, nil},
		{"both are ruralz/v1alpha1", alpha, alpha, nil},
	} {
		r := loadEnv(t, l, mapFS(map[string]string{
			RootFile: gateway, "routes.yaml": beta(route("a")), "upstreams.yaml": tt.base(upstream("orders")),
			"overlays/prod/scale.yaml": tt.overlay(timeoutPatch),
		}), beta(environment("prod", " {}")), "prod")
		var got []string
		for _, d := range r.Diagnostics {
			d.Hint, d.Related = "", nil
			got = append(got, texts(diag.List{d})...)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: diagnostics %q, want %q", tt.name, got, tt.want)
		}
		if tt.want != nil {
			continue
		}
		up := find(t, r.Resources, "Upstream/orders")
		if got := at(t, up.Root, "spec.timeout").Text; got != "9s" || up.APIVersion != at(t, up.Root, "apiVersion").Text {
			t.Errorf("%s: timeout %s of a resource in %s", tt.name, got, up.APIVersion)
		}
	}
}

// TestAt reads a source at schema levels that leave ruralz/v1beta1 out, as
// Ruralz Control does until every replica that could take the lead knows the
// version: a document in it is RZ-CFG-007 wherever a source holds one, which
// says why, and the Loader itself still reads it.
func TestAt(t *testing.T) {
	l := newLoader(t, Options{Converters: versions.All()})
	old := l.At(map[string]int{convert.HubAPIVersion: 0})
	const why = `apiVersion "ruralz/v1beta1" is not served at the schema levels in force (served apiVersions: ruralz/v1alpha1)`
	m := mapFS(map[string]string{
		RootFile: alpha(gateway), "upstreams.yaml": docs(alpha(upstream("orders")), beta(upstream("newer"))),
		"overlays/prod/scale.yaml": docs(timeoutPatch, beta(upstream("newest"))),
	})
	wantTexts(t, "a Bundle", loadEnv(t, old, m, alpha(environment("prod", " {}")), "prod").Diagnostics,
		"overlays/prod/scale.yaml:8:13 error RZ-CFG-007 Upstream/newest apiVersion: "+why,
		"upstreams.yaml:10:13 error RZ-CFG-007 Upstream/newer apiVersion: "+why,
	)
	control := mapFS(map[string]string{"control/a.yaml": docs(alpha(environment("prod", " {}")), beta(cluster("eu", "prod")), beta(environment("qa", " {}")))})
	wantTexts(t, "definitions", readDefs(t, old, control).Diagnostics(),
		"control/a.yaml:7:13 error RZ-CFG-007 Cluster/eu apiVersion: "+why,
		"control/a.yaml:14:13 error RZ-CFG-007 Environment/qa apiVersion: "+why,
	)
	wantTexts(t, "an environments file", readEnvs(t, old, beta(environment("prod", " {}"))).Diagnostics(),
		"control/envs.yaml:1:13 error RZ-CFG-007 Environment/prod apiVersion: "+why)

	for name, l := range map[string]*Loader{
		"the Loader itself": l, "no levels": l.At(nil),
		"levels of both": l.At(map[string]int{convert.HubAPIVersion: 0, v1beta1.APIVersion: 0}),
	} {
		wantClean(t, name+", a Bundle", loadEnv(t, l, m, beta(environment("prod", " {}")), "prod").Diagnostics)
		wantClean(t, name+", definitions", readDefs(t, l, control).Diagnostics())
	}
}

// directoryVersion is an apiVersion that calls the overlay of an Environment
// its directory.
const directoryVersion = "ruralz/v1beta9"

// directoryConverter converts directoryVersion, and refuses the directory
// "none".
type directoryConverter struct{}

func (directoryConverter) APIVersion() string { return directoryVersion }

func (directoryConverter) ToHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	spec, _ := doc.Get("spec")
	for i := range spec.Members {
		m := &spec.Members[i]
		if m.Key != "directory" {
			continue
		}
		if m.Value.Text == "none" {
			return doc, diag.List{
				{Code: CodeEnvelope, Severity: diag.SeverityError, Path: diag.Path{diag.Field("spec"), diag.Field("directory")}, Message: "none is no directory"},
				{Code: CodeEnvelope, Severity: diag.SeverityError, Message: "the Environment has no directory"},
			}
		}
		m.Key = "overlay"
	}
	return doc, nil
}

func (directoryConverter) FromHub(_ string, doc *tree.Node, _ bool) (*tree.Node, diag.List) {
	return doc, nil
}

// directoryLoader returns a Loader that serves directoryVersion beside
// ruralz/v1alpha1.
func directoryLoader(t *testing.T) *Loader {
	t.Helper()
	src := bytes.ReplaceAll(schema.RenderedV1beta1(), []byte(`"`+v1beta1.APIVersion+`"`), []byte(`"`+directoryVersion+`"`))
	if bytes.Count(src, []byte(`"overlay": {`)) != 1 {
		t.Fatal("overlay is not a field of the Environment alone")
	}
	src = bytes.Replace(src, []byte(`"overlay": {`), []byte(`"directory": {`), 1)
	var (
		indexes []*schemaidx.Index
		views   []*schemaview.View
	)
	for v, src := range map[string][]byte{convert.HubAPIVersion: schema.RenderedV1alpha1(), directoryVersion: src} {
		idx, err := schemaidx.Load(v, src)
		if err != nil {
			t.Fatal(err)
		}
		view, err := schemaview.Compile(src, idx)
		if err != nil {
			t.Fatal(err)
		}
		indexes, views = append(indexes, idx), append(views, view)
	}
	set, err := schemaidx.NewSet(indexes...)
	if err != nil {
		t.Fatal(err)
	}
	vs, err := schemaview.NewSet(views...)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := convert.NewRegistry(convert.Lifecycle{}, convert.V1alpha1(), directoryConverter{})
	if err != nil {
		t.Fatal(err)
	}
	return newLoader(t, Options{Schemas: set, Views: vs, Converters: conv})
}

// TestDefinitionsOfAnotherVersion reads an Environment whose version names a
// field otherwise in the hub form, for a render and for Ruralz Control: the
// overlay it selects, where it is written and the spec that is applied. A
// finding of the converter is at the field it names, or at the apiVersion,
// and fails the Environment.
func TestDefinitionsOfAnotherVersion(t *testing.T) {
	l := directoryLoader(t)
	doc := func(name, directory string) string {
		return "apiVersion: " + directoryVersion + "\nkind: Environment\nmetadata:\n  name: " + name + "\nspec:\n  directory: " + directory + "\n"
	}
	src := docs(alpha(environment("staging", " {}")), doc("prod", "production"))
	where := diag.Location{File: "control/envs.yaml", Line: 12, Column: 14}

	e := readEnvs(t, l, src)
	wantClean(t, "an environments file", e.Diagnostics())
	if env, _ := e.Select("prod"); env == nil || env.Overlay != "production" || !env.OverlayExplicit || env.OverlayLocation != where {
		t.Errorf("Environment = %+v, want the overlay production at %v", env, where)
	}
	d := readDefs(t, l, fstest.MapFS{"control/envs.yaml": {Data: []byte(src)}})
	wantClean(t, "definitions", d.Diagnostics())
	if got := d.All(); len(got) != 2 || string(got[0].Spec) != `{"overlay":"production"}` || got[0].Overlay == nil || *got[0].Overlay != where {
		t.Errorf("definitions = %+v, want the overlay production at %v", got, where)
	}

	src = docs(doc("prod", "none"), alpha(environment("staging", " {}")))
	want := []string{
		"control/envs.yaml:1:13 error RZ-CFG-005 Environment/prod: the Environment has no directory",
		"control/envs.yaml:6:14 error RZ-CFG-005 Environment/prod spec.directory: none is no directory",
	}
	e = readEnvs(t, l, src)
	wantTexts(t, "an environments file", e.Diagnostics(), want...)
	d = readDefs(t, l, fstest.MapFS{"control/envs.yaml": {Data: []byte(src)}})
	wantTexts(t, "definitions", d.Diagnostics(), want...)
	if got := d.All(); !slices.Equal(e.Names(), []string{"staging"}) || len(got) != 1 || got[0].Name != "staging" {
		t.Errorf("a refused Environment is kept: %q, %+v", e.Names(), got)
	}
}

// TestDeprecatedDefinitions warns once per Environment and Cluster in a
// deprecated apiVersion, and reads each as any other.
func TestDeprecatedDefinitions(t *testing.T) {
	l := newLoader(t, Options{Converters: versions.Deprecating()})
	src := docs(alpha(environment("staging", " {}")), beta(environment("prod", " {}")), alpha(cluster("eu", "prod")))
	const warning = " apiVersion: apiVersion ruralz/v1alpha1 is deprecated and is removed in 9.9.0 (use ruralz/v1beta1)"
	e := readEnvs(t, l, src)
	wantTexts(t, "an environments file", e.Diagnostics(), "control/envs.yaml:1:13 warning RZ-CFG-025 Environment/staging"+warning)
	d := readDefs(t, l, fstest.MapFS{"control/envs.yaml": {Data: []byte(src)}})
	wantTexts(t, "definitions", d.Diagnostics(),
		"control/envs.yaml:1:13 warning RZ-CFG-025 Environment/staging"+warning,
		"control/envs.yaml:13:13 warning RZ-CFG-025 Cluster/eu"+warning,
	)
	if len(e.Names()) != 2 || len(d.All()) != 3 {
		t.Errorf("%q and %+v are read, want every one", e.Names(), d.All())
	}

	// At levels that leave out the successor, nothing could be written in the
	// place of the deprecated one.
	old, src := l.At(map[string]int{convert.HubAPIVersion: 0}), alpha(docs(environment("staging", " {}"), cluster("eu", "staging")))
	wantClean(t, "an environments file at levels without the successor", readEnvs(t, old, src).Diagnostics())
	wantClean(t, "definitions at levels without the successor", readDefs(t, old, fstest.MapFS{"control/envs.yaml": {Data: []byte(src)}}).Diagnostics())
}
