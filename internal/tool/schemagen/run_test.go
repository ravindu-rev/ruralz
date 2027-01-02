// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestRunVersions checks that the run of a version other than the hub's
// writes exactly its two committed views, as `make generate` does, and that
// it takes neither -registry nor -crds: the served-feature table and the
// definitions come from the run whose version has the hub's field set.
func TestRunVersions(t *testing.T) {
	beta := v1beta1Version()
	out := filepath.Join(t.TempDir(), "schema")
	if err := run(sourceDir(beta), out, "", "", milestone.Released()); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != len(outputs()) {
		t.Errorf("the run wrote %d files, want the two views", len(written))
	}
	for _, name := range outputs() {
		got, err := os.ReadFile(filepath.Join(out, name)) //nolint:gosec // Test reads files it wrote.
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join(viewDir(beta), name)) //nolint:gosec // Test reads the committed files.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from the committed file", name)
		}
	}
	for flag, dirs := range map[string][2]string{"-registry": {t.TempDir(), ""}, "-crds": {"", t.TempDir()}} {
		none := filepath.Join(t.TempDir(), "schema")
		err := run(sourceDir(beta), none, dirs[0], dirs[1], milestone.Released())
		if err == nil || !strings.Contains(err.Error(), flag+" is required for pkg/config/v1alpha1, whose field set the hub form has, and for no other version") {
			t.Errorf("%s for %s: err = %v, want it refused", flag, beta.apiVersion, err)
		}
		if _, err := os.Stat(none); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s for %s: the views were written (err %v)", flag, beta.apiVersion, err)
		}
	}
	// A marker the release has reached is refused in every version.
	marked, reached, refusal := markedCopy(t, beta)
	if err := run(marked, out, "", "", reached); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("a release that has reached a marker: err = %v, want %q", err, refusal)
	}
}

// TestRun checks that the command writes exactly the committed files, as
// `make generate` does: both schema views, the CustomResourceDefinitions
// with their list of checks, and the served-feature table.
func TestRun(t *testing.T) {
	out, manifests := filepath.Join(t.TempDir(), "schema"), filepath.Join(t.TempDir(), "deploy", "crds")
	reg := t.TempDir()
	if err := run(pkgDir, out, reg, manifests, milestone.Released()); err != nil {
		t.Fatal(err)
	}
	written := map[string]string{
		filepath.Join(reg, plannedFile):      registryDir,
		filepath.Join(manifests, crdFile):    crdDir,
		filepath.Join(manifests, checksFile): crdDir,
	}
	for _, name := range outputs() {
		written[filepath.Join(out, name)] = schemaDir
	}
	for path, dir := range written {
		name := filepath.Base(path)
		got, err := os.ReadFile(path) //nolint:gosec // Test reads files it wrote.
		if err != nil {
			t.Fatal(err)
		}
		want, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // Test reads the committed files.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from the committed file", name)
		}
	}
}

func TestRunErrors(t *testing.T) {
	reg, m1 := t.TempDir(), milestone.Serving{Release: 1}
	cases := []struct {
		name, src, out, registry, manifests, want string
	}{
		{"no out", pkgDir, "", reg, t.TempDir(), "-out is required"},
		{"no registry", pkgDir, t.TempDir(), "", t.TempDir(), "-registry is required"},
		{"no crds", pkgDir, t.TempDir(), reg, "", "-crds is required"},
		{"no sources", t.TempDir(), t.TempDir(), reg, t.TempDir(), "no Go files"},
	}
	for _, c := range cases {
		err := run(c.src, c.out, c.registry, c.manifests, m1)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if err := run(filepath.Join(t.TempDir(), "absent"), t.TempDir(), reg, t.TempDir(), m1); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing source directory: err = %v, want fs.ErrNotExist", err)
	}
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "x.go"), []byte("package x\nfunc {"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(bad, t.TempDir(), reg, t.TempDir(), m1); err == nil {
		t.Error("a source that does not parse was accepted")
	}
	// A release that has reached a marker's milestone refuses the marker
	// and writes nothing, the schema views and the definitions included.
	out, late, manifests := filepath.Join(t.TempDir(), "schema"), t.TempDir(), filepath.Join(t.TempDir(), "crds")
	marked, reached, refusal := markedCopy(t, v1alpha1Version())
	if err := run(marked, out, late, manifests, reached); err == nil || !strings.Contains(err.Error(), refusal) {
		t.Errorf("a release that has reached a marker: err = %v, want %q", err, refusal)
	}
	for _, p := range []string{out, filepath.Join(late, plannedFile), manifests} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a release that has reached a marker: %s was written (err %v)", p, err)
		}
	}
}

// TestSourceFilesSkipsTests checks that only non-test Go files are read.
func TestSourceFilesSkipsTests(t *testing.T) {
	files, err := sourceFiles(pkgDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || !strings.HasSuffix(f, ".go") {
			t.Errorf("source file %s", f)
		}
	}
}

// TestPolicyDispatchErrors covers the Policy type table checks.
func TestPolicyDispatchErrors(t *testing.T) {
	in := realInput(t)
	all := in.configs
	cases := []struct {
		name      string
		resources []reflect.Type
		configs   []reflect.Type
		want      string
	}{
		{"missing config", in.resources, all[1:], "is not in the config table"},
		{"duplicate config", in.resources, append(append([]reflect.Type{}, all...), all[0]), "has two configs"},
		{"unmarked config", in.resources, append(append([]reflect.Type{}, all...), reflect.TypeFor[v1alpha1.JWTIssuer]()), "lacks +ruralz:policyType"},
		{"no PolicySpec", []reflect.Type{reflect.TypeFor[v1alpha1.Gateway]()}, all, "no PolicySpec"},
		{"not a kind", []reflect.Type{reflect.TypeFor[v1alpha1.GatewaySpec]()}, nil, "is not a Kind constant"},
		{"no resources", nil, nil, "no resource types"},
	}
	for _, c := range cases {
		in := in
		in.resources, in.configs = c.resources, c.configs
		_, err := generate(in, rendered)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

// TestTagErrors covers the json tag rules.
func TestTagErrors(t *testing.T) {
	info, err := parseSources([]string{"fixture_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	for typ, want := range map[reflect.Type]string{
		reflect.TypeFor[MissingTag](): "missing json tag",
		reflect.TypeFor[DashTag]():    "must name the field",
	} {
		_, err := generate(fixtureInput(info, typ), rendered)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", typ.Name(), err, want)
		}
	}
}
