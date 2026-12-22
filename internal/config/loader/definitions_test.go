// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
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
		{"an apiVersion not served", []string{strings.Replace(cluster("eu", "prod"), "v1alpha1", "v9", 1), environment("prod", " {}")}, []string{
			`control/a.yaml:1:13 error RZ-CFG-007 Cluster/eu apiVersion: apiVersion "ruralz/v9" is not served by this release (served apiVersions: ruralz/v1alpha1)`,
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
		files = append(files, d.Location.File)
	}
	if want := []string{"control/large.yaml", "control/link.yaml", "control/vendored"}; !slices.Equal(files, want) {
		t.Errorf("refused %q, want %q", files, want)
	}
}

// TestDefinitionsLimits covers the bounds of a control/ directory: source
// text, files and resources, each RZ-CFG-001.
func TestDefinitionsLimits(t *testing.T) {
	two := mapFS(map[string]string{"control/a.yaml": environment("a", " {}"), "control/b.yaml": environment("b", " {}")})
	for _, tt := range []struct {
		name   string
		limits Limits
		want   string
	}{
		{"bytes", Limits{MaxSourceBytes: 100}, "control/b.yaml:1:26 error RZ-CFG-001: the source text passes the limit of 100 bytes"},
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

// tooLarge is a file system that calls one file too large to read.
type tooLarge struct {
	files fstest.MapFS
	name  string
}

// tooLargeFile is an open file of tooLarge.
type tooLargeFile struct{ fs.File }

// Open opens name.
func (f tooLarge) Open(name string) (fs.File, error) {
	file, err := f.files.Open(name)
	if err != nil || name != f.name {
		return file, err
	}
	return tooLargeFile{file}, nil
}

// Read refuses to read.
func (tooLargeFile) Read([]byte) (int, error) { return 0, ErrTooLarge }

// TestTooLargeFile reports a file its file system does not load for its
// size as the limit of the source text, at the file, for a Bundle and for
// control/.
func TestTooLargeFile(t *testing.T) {
	files := minimal()
	files["routes.yaml"] = "x"
	files["control/a.yaml"] = "x"
	l := newLoader(t, Options{})
	r := load(t, l, tooLarge{mapFS(files), "routes.yaml"})
	wantTexts(t, "Bundle", r.Diagnostics, "routes.yaml error RZ-CFG-001: the source text passes the limit of 67108864 bytes")
	d, err := l.ReadDefinitions(t.Context(), Source{FS: tooLarge{mapFS(files), "control/a.yaml"}, Path: "control"})
	if err != nil {
		t.Fatal(err)
	}
	wantTexts(t, "control", d.Diagnostics(), "control/a.yaml error RZ-CFG-001: the source text passes the limit of 67108864 bytes")
}
