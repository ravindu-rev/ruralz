// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// schemaCopies are the schema assets of a release that serves s, each with
// its source: both views of every apiVersion it serves.
func schemaCopies(s milestone.Serving) []string {
	var out []string
	for _, v := range convert.DefaultFor(s).Served() {
		for _, view := range []string{"authoring", "rendered"} {
			out = append(out, strings.ReplaceAll(v, "/", "-")+"-"+view+".schema.json api/schema/"+v+"/"+view+".schema.json")
		}
	}
	return out
}

// TestSchemaSources: a release publishes the schema files of the apiVersions
// it serves and of no other: those of ruralz/v1beta1 from the release that
// serves milestone M3 on, whose tree has to hold them.
func TestSchemaSources(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	for _, c := range []struct {
		serving milestone.Serving
		want    []string
	}{
		{milestone.Serving{Release: 2}, []string{
			"ruralz-v1alpha1-authoring.schema.json api/schema/ruralz/v1alpha1/authoring.schema.json",
			"ruralz-v1alpha1-rendered.schema.json api/schema/ruralz/v1alpha1/rendered.schema.json",
		}},
		{milestone.Serving{Release: 3}, []string{
			"ruralz-v1alpha1-authoring.schema.json api/schema/ruralz/v1alpha1/authoring.schema.json",
			"ruralz-v1alpha1-rendered.schema.json api/schema/ruralz/v1alpha1/rendered.schema.json",
			"ruralz-v1beta1-authoring.schema.json api/schema/ruralz/v1beta1/authoring.schema.json",
			"ruralz-v1beta1-rendered.schema.json api/schema/ruralz/v1beta1/rendered.schema.json",
		}},
	} {
		assets, err := schemaSources(fx.root, c.serving)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, a := range assets {
			got = append(got, a.Name+" "+a.Source)
		}
		if !slices.Equal(got, c.want) || !slices.Equal(got, schemaCopies(c.serving)) {
			t.Errorf("a release of M%d publishes %v, want %v", c.serving.Release, got, c.want)
		}
	}
	dir := filepath.Join(fx.root, "api", "schema", "ruralz", "v1beta1")
	for _, name := range []string{"authoring", "rendered"} {
		if err := os.Remove(filepath.Join(dir, name+".schema.json")); err != nil {
			t.Fatal(err)
		}
	}
	const want = "no JSON Schema of ruralz/v1beta1 under api/schema/ruralz/v1beta1"
	if _, err := schemaSources(fx.root, milestone.Serving{Release: 3}); err == nil || err.Error() != want {
		t.Errorf("a served apiVersion without schema files: %v, want %q", err, want)
	}
	if _, err := schemaSources(fx.root, milestone.Serving{Release: 2}); err != nil {
		t.Errorf("a planned apiVersion without schema files: %v", err)
	}
}

// TestPackageArchives: one archive per artifact, named
// <binary>_<version>_<os>_<arch> (.zip on Windows), holding the binary,
// LICENSE, NOTICE, README.md and THIRD_PARTY_LICENSES; linux ruralzd and
// ruralz-control archives add their own files of deploy/systemd/, the
// helper executable.
func TestPackageArchives(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	m, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Archives) != len(artifacts()) {
		t.Fatalf("%d archives, want %d", len(m.Archives), len(artifacts()))
	}
	for i, a := range artifacts() {
		info := m.Archives[i]
		if info.Name != a.archiveName("0.1.0") || info.SBOM != info.Name+sbomSuffix || info.Support != a.Support {
			t.Errorf("archive %d = %+v", i, info)
		}
		data, err := os.ReadFile(filepath.Join(fx.out, info.Name))
		if err != nil {
			t.Fatal(err)
		}
		var got []stored
		if a.OS == "windows" {
			got, err = readZip(data)
		} else {
			got, _, err = readTarGz(data)
		}
		if err != nil {
			t.Fatal(err)
		}
		modes := map[string]string{}
		for _, s := range got {
			modes[s.Path] = entryOf(s.member).Mode
			if !s.ModTime.Equal(fixtureTime()) {
				t.Errorf("%s: %s dated %v", info.Name, s.Path, s.ModTime)
			}
		}
		want := map[string]string{a.executable(): "0755", "LICENSE": "0644", "NOTICE": "0644", "README.md": "0644", "THIRD_PARTY_LICENSES": "0644"}
		switch a.Binary + " " + a.OS {
		case "ruralzd linux":
			want["deploy/"], want["deploy/systemd/"] = "0755", "0755"
			want["deploy/systemd/ruralzd.service"], want["deploy/systemd/ruralzd-handover"] = "0644", "0755"
			want["deploy/systemd/ruralzd.env"], want["deploy/systemd/99-ruralzd.conf"] = "0644", "0644"
			want["deploy/systemd/ruralzd.sysusers"] = "0644"
		case "ruralz-control linux":
			want["deploy/"], want["deploy/systemd/"] = "0755", "0755"
			want["deploy/systemd/ruralz-control.service"], want["deploy/systemd/ruralz-control.env"] = "0644", "0644"
			want["deploy/systemd/ruralz-control.sysusers"] = "0644"
		}
		if len(modes) != len(want) {
			t.Errorf("%s: members %v, want %v", info.Name, modes, want)
		}
		for p, mode := range want {
			if modes[p] != mode {
				t.Errorf("%s: %s mode %q, want %q", info.Name, p, modes[p], mode)
			}
		}
	}
	if last := m.Archives[len(m.Archives)-1].Name; last != "ruralz_0.1.0_windows_amd64.zip" {
		t.Errorf("windows archive %s", last)
	}
}

// TestPackageDeterministic: packaging the same inputs twice gives
// byte-identical archives and manifests.
func TestPackageDeterministic(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	if _, err := runPackage(t.Context(), fx.options(), fx.pkgDeps()); err != nil {
		t.Fatal(err)
	}
	first := fx.out
	fx.out = filepath.Join(t.TempDir(), "again")
	if _, err := runPackage(t.Context(), fx.options(), fx.pkgDeps()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(first)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		a, _ := os.ReadFile(filepath.Join(first, e.Name())) //nolint:gosec // A file of the test's release directory.
		b, err := os.ReadFile(filepath.Join(fx.out, e.Name()))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs between two runs (%v)", e.Name(), err)
		}
	}
}

// TestPackageManifest: the manifest records the version, commit, commit
// time, toolchain, every member, the schema files, the other file assets,
// the image plan, the chart and the OpenSSF Scorecard result, and nothing
// else.
func TestPackageManifest(t *testing.T) {
	fx := newFixture(t, "0.2.1")
	if _, err := runPackage(t.Context(), fx.options(), fx.pkgDeps()); err != nil {
		t.Fatal(err)
	}
	m, err := readManifest(filepath.Join(fx.out, manifestName))
	if err != nil {
		t.Fatal(err)
	}
	if m.Format != manifestFormat || m.Version != "0.2.1" || m.Commit != fixtureCommit ||
		m.CommitTime != "2026-10-01T12:30:45Z" || m.Toolchain != "go1.27.3" ||
		m.Checksums != checksumsName || m.Signature != signatureName || m.Notes != notesName {
		t.Errorf("manifest header = %+v", m)
	}
	if len(m.Images) != 2 || !slices.Equal(m.Images[0].Tags, []string{"0.2.1", "0.2"}) || !slices.Equal(m.Images[1].Tags, []string{"0.2.1", "0.2"}) {
		t.Errorf("image plan = %+v", m.Images)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(readBack(t, filepath.Join(fx.out, manifestName)), &top); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range top {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"archives", "chart", "checksums", "commit", "commitTime", "files", "format", "images", "notes", "schemas", "scorecard", "signature", "toolchain", "version"}; !slices.Equal(keys, want) {
		t.Errorf("manifest members %v, want %v", keys, want)
	}
	entries, err := os.ReadDir(fx.out)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(m.Archives) + len(m.Schemas) + len(m.Files) + 3; len(entries) != want {
		t.Errorf("package wrote %d files, want the %d archives, schema files and other file assets, the chart, the OpenSSF Scorecard result and the manifest",
			len(entries), want-3)
	}
	copies := func(assets []assetInfo) []string {
		var out []string
		for _, s := range assets {
			out = append(out, s.Name+" "+s.Source)
			data, err := os.ReadFile(filepath.Join(fx.out, s.Name))
			src, _ := os.ReadFile(filepath.Join(fx.root, filepath.FromSlash(s.Source)))
			if err != nil || !bytes.Equal(data, src) || sha256Hex(data) != s.SHA256 || s.Size != int64(len(data)) {
				t.Errorf("asset %s is not a byte copy of %s", s.Name, s.Source)
			}
		}
		return out
	}
	if got, want := copies(m.Schemas), schemaCopies(milestone.Released()); !slices.Equal(got, want) {
		t.Errorf("schemas = %v, want %v", got, want)
	}
	if got, want := copies(m.Files), []string{
		"ruralz-control-v1.openapi.yaml api/openapi/ruralz-control-v1.yaml", "ruralz-crds.yaml deploy/crds/ruralz-crds.yaml",
	}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	e := m.Archives[0].Entries
	if e[0].Path != "LICENSE" || e[0].Type != entryFile || e[0].SHA256 == "" || e[0].Size == 0 {
		t.Errorf("first entry = %+v", e[0])
	}
}

// TestPackageRefusesBadBuilds: a binary that breaks the release build
// rules is a finding naming its artifact, one that only an image holds
// included, and no manifest is written.
func TestPackageRefusesBadBuilds(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	fx.tweak["ruralz_darwin_arm64"] = func(f *buildFacts) { f.Stripped = false }
	fx.tweak["ruralzd_linux_arm64"] = func(f *buildFacts) { withSetting(f, "CGO_ENABLED", "1") }
	fx.tweak["ruralz-control-kube_linux_amd64"] = func(f *buildFacts) { withSetting(f, "-tags", "late") }
	_, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
	var fe *findingsError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want findings", err)
	}
	if !hasFinding(fe.findings, "ruralz_darwin_arm64: symbol table or DWARF present") || !hasFinding(fe.findings, "ruralzd_linux_arm64: build setting CGO_ENABLED") ||
		!hasFinding(fe.findings, `ruralz-control-kube_linux_amd64: build setting -tags="late", want none`) || len(fe.findings) != 3 {
		t.Errorf("findings = %q", fe.findings)
	}
	if _, err := os.Stat(filepath.Join(fx.out, manifestName)); !os.IsNotExist(err) {
		t.Error("a manifest was written despite findings")
	}
	// A file that is no Go binary is a finding too.
	fx2 := newFixture(t, "0.1.0")
	writeFile(t, filepath.Join(fx2.dist, "linux_amd64", "ruralz"), "#!/bin/sh\n")
	_, err = runPackage(t.Context(), fx2.options(), fx2.pkgDeps())
	if !errors.As(err, &fe) || !hasFinding(fe.findings, "ruralz_linux_amd64: not a Go binary") {
		t.Errorf("non-Go binary: %v", err)
	}
}

// TestPackageAuditsNotices: notices that do not cover the binary (another
// toolchain, a missing module, a foreign NOTICE) are findings.
func TestPackageAuditsNotices(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	writeFile(t, filepath.Join(fx.notices, "ruralzd_linux_amd64", thirdPartyMember), thirdPartyText("go1.27.3", nil))
	writeFile(t, filepath.Join(fx.notices, "ruralz_windows_amd64", noticeMember), "Something else\n")
	writeFile(t, filepath.Join(fx.notices, "ruralz-control-kube_linux_arm64", thirdPartyMember), thirdPartyText("go1.27.3", nil))
	_, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
	var fe *findingsError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want findings", err)
	}
	if !hasFinding(fe.findings, "ruralzd_linux_amd64: THIRD_PARTY_LICENSES has no section for example.com/Upper/mod") ||
		!hasFinding(fe.findings, "ruralz-control-kube_linux_arm64: THIRD_PARTY_LICENSES has no section for example.com/Upper/mod") ||
		!hasFinding(fe.findings, "ruralz_windows_amd64: NOTICE does not start with the repository NOTICE") {
		t.Errorf("findings = %q", fe.findings)
	}
}

// TestPackageInputErrors: bad flags and missing inputs are errors, not
// findings.
func TestPackageInputErrors(t *testing.T) {
	cases := []struct {
		name   string
		change func(*testing.T, *fixture, *packageOptions)
		want   string
	}{
		{"version", func(_ *testing.T, _ *fixture, o *packageOptions) { o.version = "v0.1.0" }, "without its leading v"},
		{"commit", func(_ *testing.T, _ *fixture, o *packageOptions) { o.commit = "HEAD" }, "not a full lower-case Git commit"},
		{"binary", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.Remove(filepath.Join(fx.dist, "darwin_amd64", "ruralzd"))
		}, "ruralzd_darwin_amd64"},
		{"notices", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.RemoveAll(filepath.Join(fx.notices, "ruralz_linux_arm64"))
		}, "run depgate -notices first"},
		{"binary that only an image holds", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.Remove(filepath.Join(fx.dist, "linux_arm64", "ruralz-control-kube"))
		}, "ruralz-control-kube_linux_arm64: open "},
		{"notices of a binary that only an image holds", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.RemoveAll(filepath.Join(fx.notices, "ruralz-control-kube_linux_amd64"))
		}, "ruralz-control-kube_linux_amd64: open "},
		{"chart layout", func(t *testing.T, _ *fixture, o *packageOptions) { o.chart = t.TempDir() }, "run releasekit chart first"},
		{"out not empty", func(t *testing.T, fx *fixture, _ *packageOptions) {
			writeFile(t, filepath.Join(fx.out, "stale.tar.gz"), "x")
		}, "is not empty"},
		{"toolchain", func(t *testing.T, fx *fixture, _ *packageOptions) {
			writeFile(t, filepath.Join(fx.root, "go.mod"), "module m\n\ngo 1.26.0\n")
		}, "no toolchain line"},
		{"systemd", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.RemoveAll(filepath.Join(fx.root, "deploy", "systemd"))
		}, "systemd"},
		{"sysusers missing", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.Remove(filepath.Join(fx.root, "deploy", "systemd", "ruralzd.sysusers"))
		}, "ruralzd.sysusers"},
		{"ruralz-control unit missing", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.Remove(filepath.Join(fx.root, "deploy", "systemd", "ruralz-control.service"))
		}, "ruralz-control.service"},
		{"stray systemd file", func(t *testing.T, fx *fixture, _ *packageOptions) {
			writeFile(t, filepath.Join(fx.root, "deploy", "systemd", "extra.conf"), "x\n")
		}, "deploy/systemd/extra.conf is not one of the shipped files"},
		{"schemas", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.RemoveAll(filepath.Join(fx.root, "api", "schema"))
		}, "schema"},
		{"OpenAPI description", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.Remove(filepath.Join(fx.root, "api", "openapi", "ruralz-control-v1.yaml"))
		}, "ruralz-control-v1.yaml"},
		{"CRD file", func(_ *testing.T, fx *fixture, _ *packageOptions) {
			_ = os.RemoveAll(filepath.Join(fx.root, "deploy", "crds"))
		}, "ruralz-crds.yaml"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, "0.1.0")
			o := fx.options()
			c.change(t, fx, &o)
			_, err := runPackage(t.Context(), o, fx.pkgDeps())
			var fe *findingsError
			if err == nil || errors.As(err, &fe) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want an error containing %q", err, c.want)
			}
		})
	}
}

// TestPackageImages: the manifest records each image layout's index digest
// and each platform's manifest digest in plan order; a release without its
// images is refused, a development build, a pre-release included, may lack
// them, and a missing layout or one that is not the plan's image is a
// finding.
func TestPackageImages(t *testing.T) {
	fx := newFixture(t, "0.1.0")
	m, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Images) != 2 || m.Images[0].Digest == m.Images[1].Digest {
		t.Fatalf("image plan = %+v, want two images", m.Images)
	}
	for i, spec := range imageSpecs() {
		img, err := readImage(fx.layout(spec.Name))
		if err != nil {
			t.Fatal(err)
		}
		want := images("0.1.0")[i].withDigests(img.Digest, img.Manifests)
		if got := m.Images[i]; !slices.Equal(got.Tags, want.Tags) || got.Digest != want.Digest || !slices.Equal(got.Binaries, spec.Binaries) ||
			!slices.Equal(got.Manifests, want.Manifests) || got.SBOM != spec.Name+"_0.1.0_image.cdx.json" {
			t.Errorf("image plan = %+v, want %+v", got, want)
		}
	}

	nf := newFixture(t, "0.1.0")
	nf.image = ""
	_, err = runPackage(t.Context(), nf.options(), nf.pkgDeps())
	var noImage *findingsError
	if !errors.As(err, &noImage) || !hasFinding(noImage.findings, "the release 0.1.0 has no images: build them with Docker") {
		t.Errorf("0.1.0 without images: %v, want a finding", err)
	}
	for _, version := range []string{"0.0.0-dev", "0.1.0-rc.1"} {
		dev := newFixture(t, version)
		dev.image = ""
		dm, err := runPackage(t.Context(), dev.options(), dev.pkgDeps())
		if err != nil || len(dm.Images) != 2 || dm.imagesRecorded() || len(dm.Images[0].Manifests) != 0 || len(dm.Images[1].Tags) != 0 {
			t.Errorf("the development build %s without images: %+v, %v", version, dm, err)
		}
	}

	// Every layout is read, so one run names each problem.
	bad := newFixture(t, "0.1.0")
	one := bad.layout("ruralzd")
	if err := os.RemoveAll(one); err != nil {
		t.Fatal(err)
	}
	writeImageLayout(t, one, []*platformFixture{bad.platformFixture(t, imageSpecNamed(t, "ruralzd"), "linux/arm64")})
	if err := os.RemoveAll(bad.layout("ruralz-control")); err != nil {
		t.Fatal(err)
	}
	_, err = runPackage(t.Context(), bad.options(), bad.pkgDeps())
	var fe *findingsError
	if !errors.As(err, &fe) || !hasFinding(fe.findings, "holds the platforms [linux/arm64]") || !hasFinding(fe.findings, "ruralz-control: open ") {
		t.Errorf("a one-platform image and a missing one: %v, want both findings", err)
	}
	writeFile(t, filepath.Join(one, "index.json"), "not JSON")
	if _, err := runPackage(t.Context(), bad.options(), bad.pkgDeps()); !errors.As(err, &fe) || !hasFinding(fe.findings, "index.json") {
		t.Errorf("an unreadable layout: %v, want a finding", err)
	}
}
