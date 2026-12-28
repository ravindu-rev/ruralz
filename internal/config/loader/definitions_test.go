// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
)

// cluster returns a Cluster document of an Environment.
func cluster(name, environment string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Cluster\nmetadata:\n  name: " + name + "\nspec:\n  environment: " + environment + "\n"
}

// readDefs reads the control/ directory of files.
func readDefs(t testing.TB, l *Loader, m fstest.MapFS) *Definitions {
	t.Helper()
	d, err := l.ReadDefinitions(t.Context(), Source{FS: m, Path: "control"})
	if err != nil {
		t.Fatalf("ReadDefinitions: %v", err)
	}
	return d
}

// TestReadDefinitions reads the Environments and Clusters of every file
// below control/, with their specs.
func TestReadDefinitions(t *testing.T) {
	d := readDefs(t, newLoader(t, Options{}), mapFS(map[string]string{
		"control/environments.yaml":        docs(environment("staging", " {}"), environment("prod", "\n  overlay: production\n  promotion:\n    from: staging\n    requireApproval: true\n  variables:\n    A: \"${B} $${C}\"")),
		"control/clusters.yaml":            cluster("eu", "prod") + "  rollout:\n    strategy: canary\n    canary: {percent: 5, bake: 1m30s}\n",
		"control/overlays/us/cluster.json": `{"apiVersion": "ruralz/v1alpha1", "kind": "Cluster", "metadata": {"name": "us"}, "spec": {"environment": "staging"}}`,
		"control/README.md":                "the Environments and Clusters of the shop",
		"control/.hidden.yaml":             "not: read",
		"control/.ruralzignore":            "draft.yaml\n",
		"control/draft.yaml":               "kind: Upstream",
		"bundle/ruralz.yaml":               "never read",
	}))
	wantClean(t, "definitions", d.Diagnostics())
	var got []string
	for _, def := range d.All() {
		got = append(got, string(def.Kind)+"/"+def.Name+" "+string(def.Spec)+" "+def.Location.File)
	}
	want := []string{
		`Cluster/eu {"environment":"prod","rollout":{"strategy":"canary","canary":{"percent":5,"bake":"1m30s"}}} control/clusters.yaml`,
		`Cluster/us {"environment":"staging"} control/overlays/us/cluster.json`,
		`Environment/prod {"overlay":"production","promotion":{"from":"staging","requireApproval":true},"variables":{"A":"${B} $${C}"}} control/environments.yaml`,
		`Environment/staging {} control/environments.yaml`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("definitions:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if empty := readDefs(t, newLoader(t, Options{}), mapFS(map[string]string{"control/README.md": "none"})); len(empty.All()) != 0 || len(empty.Diagnostics()) != 0 {
		t.Errorf("a directory without definitions: %+v, %q", empty.All(), texts(empty.Diagnostics()))
	}
}

// TestDefinitionsOverlay says where each Environment names its overlay, an
// empty name included, so that a render for it can point there later.
func TestDefinitionsOverlay(t *testing.T) {
	d := readDefs(t, newLoader(t, Options{}), mapFS(map[string]string{
		"control/environments.yaml": docs(environment("staging", " {}"), environment("prod", "\n  overlay: production"), environment("qa", "\n  overlay: \"\"")),
		"control/eu.json": `{"apiVersion": "ruralz/v1alpha1",
			"kind": "Environment", "metadata": {"name": "eu"}, "spec": {"overlay": "eu"}}`,
		"control/clusters.yaml": cluster("eu-1", "eu"),
	}))
	wantClean(t, "definitions", d.Diagnostics())
	got := map[string]string{}
	for _, def := range d.All() {
		at := "nowhere"
		if def.Overlay != nil {
			at = def.Overlay.File + ":" + strconv.Itoa(def.Overlay.Line) + ":" + strconv.Itoa(def.Overlay.Column)
		}
		got[string(def.Kind)+"/"+def.Name] = at
	}
	want := map[string]string{
		"Environment/staging": "nowhere", "Environment/prod": "control/environments.yaml:12:12", "Environment/qa": "control/environments.yaml:19:12",
		"Environment/eu": "control/eu.json:2:75", "Cluster/eu-1": "nowhere",
	}
	if !maps.Equal(got, want) {
		t.Errorf("the overlays are named at %v, want %v", got, want)
	}
}

// TestDefinitionsChecks covers each rule of control/: the ones of an
// --environments file, for Clusters too, and the references between them.
func TestDefinitionsChecks(t *testing.T) {
	promoted := func(name, from string) string { return environment(name, "\n  promotion:\n    from: "+from) }
	for _, tt := range []struct {
		name string
		docs []string
		want []string
	}{
		{"another kind", []string{environment("prod", " {}"), upstream("orders")}, []string{
			`control/a.yaml:8:7 error RZ-CFG-007 Upstream/orders kind: kind "Upstream" does not belong in control/, which holds Environment and Cluster resources`,
		}},
		{"an apiVersion not served", []string{versions.In("ruralz/v9", cluster("eu", "prod")), environment("prod", " {}")}, []string{
			`control/a.yaml:1:13 error RZ-CFG-007 Cluster/eu apiVersion: apiVersion "ruralz/v9" is not served by this release (served apiVersions: ruralz/v1alpha1, ruralz/v1beta1)`,
		}},
		{"a Cluster of the wrong shape", []string{environment("prod", " {}"), cluster("eu", "prod") + "  rollout: fast\n"}, []string{
			`control/a.yaml:13:12 error RZ-CFG-005 Cluster/eu spec.rollout: must be an object, not a string`,
		}},
		{"an unknown field", []string{environment("prod", " {}"), cluster("eu", "prod") + "  regions: eu\n"}, []string{
			`control/a.yaml:13:3 error RZ-CFG-006 Cluster/eu spec.regions: unknown field "regions" (did you mean "region"?)`,
		}},
		{"names declared twice", []string{environment("prod", " {}"), cluster("prod", "prod"), environment("prod", " {}"), cluster("prod", "prod")}, []string{
			"control/a.yaml:17:9 error RZ-CFG-008 Environment/prod metadata.name: Environment/prod is declared twice (first declared in control/a.yaml:4:9)",
			"control/a.yaml:23:9 error RZ-CFG-008 Cluster/prod metadata.name: Cluster/prod is declared twice (first declared in control/a.yaml:10:9)",
		}},
		{"a missing Environment", []string{environment("prod", " {}"), cluster("eu", "prd"), promoted("qa", "nowhere")}, []string{
			`control/a.yaml:12:16 error RZ-CFG-009 Cluster/eu spec.environment: Cluster/eu names Environment "prd", which control/ does not declare (did you mean "prod"?)`,
			`control/a.yaml:20:11 error RZ-CFG-009 Environment/qa spec.promotion.from: Environment/qa names Environment "nowhere", which control/ does not declare`,
		}},
		{"a promotion cycle", []string{promoted("a", "b"), promoted("b", "a")}, []string{
			"control/a.yaml:7:11 error RZ-CFG-022 Environment/a spec.promotion.from: promotion cycle: a -> b -> a (promotion.from chains must end at an Environment without a promotion)",
			"control/a.yaml:15:11 error RZ-CFG-022 Environment/b spec.promotion.from: promotion cycle: b -> a -> b (promotion.from chains must end at an Environment without a promotion)",
		}},
	} {
		d := readDefs(t, newLoader(t, Options{}), mapFS(map[string]string{"control/a.yaml": docs(tt.docs...)}))
		wantTexts(t, tt.name, d.Diagnostics(), tt.want...)
		registered(t, d.Diagnostics())
	}
}

// TestDefinitionsLost reports no missing Environment when a document that
// was lost may declare it.
func TestDefinitionsLost(t *testing.T) {
	d := readDefs(t, newLoader(t, Options{}), mapFS(map[string]string{
		"control/clusters.yaml":     cluster("eu", "prod"),
		"control/environments.yaml": "kind: [",
	}))
	if got := d.Diagnostics(); !got.HasErrors() || slices.Contains(codes(got), CodeMissing) {
		t.Errorf("diagnostics = %q, want the parse error alone", texts(got))
	}
}

// TestDefinitionsEntries refuses what is neither a regular file nor a
// directory, and a Git LFS pointer, below control/ as in a Bundle.
func TestDefinitionsEntries(t *testing.T) {
	m := mapFS(map[string]string{
		"control/environments.yaml": environment("prod", " {}"),
		"control/large.yaml":        "version https://git-lfs.github.com/spec/v1\noid sha256:0\nsize 1\n",
		"control/vendored/.git":     "gitdir: ../../.git/modules/vendored",
	})
	symlink(m, "control/link.yaml", "environments.yaml")
	d := readDefs(t, newLoader(t, Options{}), m)
	got := d.Diagnostics()
	if len(got) != 3 || slices.ContainsFunc(got, func(d diag.Diagnostic) bool { return d.Code != CodeLimit }) {
		t.Fatalf("diagnostics = %q, want three RZ-CFG-001", texts(got))
	}
	var files []string
	for _, d := range got {
		files = append(files, d.File)
	}
	if want := []string{"control/large.yaml", "control/link.yaml", "control/vendored"}; !slices.Equal(files, want) {
		t.Errorf("refused %q, want %q", files, want)
	}
}

// TestDefinitionsLimits covers the bounds of a control/ directory: source
// text, files and resources, each RZ-CFG-001.
func TestDefinitionsLimits(t *testing.T) {
	two := mapFS(map[string]string{"control/a.yaml": environment("a", " {}"), "control/b.yaml": environment("b", " {}")})
	first := int64(len(environment("a", " {}")))
	for _, tt := range []struct {
		name   string
		limits Limits
		want   string
	}{
		{"bytes", Limits{MaxSourceBytes: first + 25}, "control/b.yaml:1:26 error RZ-CFG-001: the source text passes the limit of " + strconv.FormatInt(first+25, 10) + " bytes"},
		{"files", Limits{MaxFiles: 1}, "RZ-CFG-001"},
		{"resources", Limits{MaxResources: 1}, "control/b.yaml:1:1 error RZ-CFG-001: control/ holds more than 1 resources"},
	} {
		d := readDefs(t, newLoader(t, Options{Limits: tt.limits}), two)
		if got := texts(d.Diagnostics()); len(got) != 1 || !strings.Contains(got[0], tt.want) {
			t.Errorf("%s: diagnostics = %q, want %q", tt.name, got, tt.want)
		}
		if len(d.All()) != 0 {
			t.Errorf("%s: %d definitions after the limit stopped the read", tt.name, len(d.All()))
		}
	}
}

// TestDefinitionsSourceErrors covers a control/ that is no directory, and
// a canceled read.
func TestDefinitionsSourceErrors(t *testing.T) {
	l := newLoader(t, Options{})
	for name, src := range map[string]Source{
		"missing": {FS: fstest.MapFS{}, Path: "control"},
		"a file":  {FS: mapFS(map[string]string{"control": "x"}), Path: "control"},
	} {
		if _, err := l.ReadDefinitions(t.Context(), src); !errors.Is(err, ErrSource) {
			t.Errorf("%s: error %v, want ErrSource", name, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.ReadDefinitions(ctx, Source{FS: mapFS(map[string]string{"control/a.yaml": "x"}), Path: "control"}); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: error %v", err)
	}
}
