// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"strings"
	"testing"
)

// TestArtifacts: ruralzd and ruralz-control for linux (production) and
// darwin (development only), ruralz for linux, darwin and windows/amd64.
func TestArtifacts(t *testing.T) {
	var got []string
	for _, a := range artifacts() {
		got = append(got, a.target()+" "+a.Support)
	}
	want := []string{
		"ruralzd_linux_amd64 production", "ruralzd_linux_arm64 production",
		"ruralzd_darwin_arm64 development", "ruralzd_darwin_amd64 development",
		"ruralz-control_linux_amd64 production", "ruralz-control_linux_arm64 production",
		"ruralz-control_darwin_arm64 development", "ruralz-control_darwin_amd64 development",
		"ruralz_linux_amd64 production", "ruralz_linux_arm64 production",
		"ruralz_darwin_arm64 production", "ruralz_darwin_amd64 production",
		"ruralz_windows_amd64 production",
	}
	if !slices.Equal(got, want) {
		t.Errorf("artifacts() = %v\nwant %v", got, want)
	}
}

// TestImageArtifacts: the chart's helper ruralz-control-kube is released for
// linux/amd64 and linux/arm64 alone; an image holds each such binary and no
// archive carries one.
func TestImageArtifacts(t *testing.T) {
	var got []string
	for _, a := range imageArtifacts() {
		got = append(got, a.target()+" "+a.Support)
		if !slices.ContainsFunc(imageSpecs(), func(s imageSpec) bool { return slices.Contains(s.Binaries, a.Binary) }) {
			t.Errorf("no image holds %s", a.Binary)
		}
		if slices.ContainsFunc(artifacts(), func(b artifact) bool { return b.Binary == a.Binary }) {
			t.Errorf("an archive carries %s, which only an image holds", a.Binary)
		}
	}
	want := []string{"ruralz-control-kube_linux_amd64 production", "ruralz-control-kube_linux_arm64 production"}
	if !slices.Equal(got, want) {
		t.Errorf("imageArtifacts() = %v\nwant %v", got, want)
	}
}

func TestArtifactNames(t *testing.T) {
	cases := []struct {
		a                         artifact
		archive, exe, dist, notes string
		systemd                   bool
	}{
		{artifact{"ruralzd", "linux", "amd64", supportProduction}, "ruralzd_0.1.0_linux_amd64.tar.gz", "ruralzd", "linux_amd64", "ruralzd_linux_amd64", true},
		{artifact{"ruralzd", "darwin", "arm64", supportDevelopment}, "ruralzd_0.1.0_darwin_arm64.tar.gz", "ruralzd", "darwin_arm64", "ruralzd_darwin_arm64", false},
		{artifact{"ruralz-control", "linux", "amd64", supportProduction}, "ruralz-control_0.1.0_linux_amd64.tar.gz", "ruralz-control", "linux_amd64", "ruralz-control_linux_amd64", true},
		{artifact{"ruralz-control", "darwin", "arm64", supportDevelopment}, "ruralz-control_0.1.0_darwin_arm64.tar.gz", "ruralz-control", "darwin_arm64", "ruralz-control_darwin_arm64", false},
		{artifact{"ruralz", "linux", "arm64", supportProduction}, "ruralz_0.1.0_linux_arm64.tar.gz", "ruralz", "linux_arm64", "ruralz_linux_arm64", false},
		{artifact{"ruralz", "windows", "amd64", supportProduction}, "ruralz_0.1.0_windows_amd64.zip", "ruralz.exe", "windows_amd64", "ruralz_windows_amd64", false},
	}
	for _, c := range cases {
		if got := c.a.archiveName("0.1.0"); got != c.archive {
			t.Errorf("archiveName = %q, want %q", got, c.archive)
		}
		if c.a.executable() != c.exe || c.a.distDir() != c.dist || c.a.target() != c.notes || c.a.withSystemd() != c.systemd {
			t.Errorf("%+v: executable %q dist %q target %q systemd %v", c.a, c.a.executable(), c.a.distDir(), c.a.target(), c.a.withSystemd())
		}
	}
}

func TestCheckVersion(t *testing.T) {
	good := []string{"0.1.0", "1.2.3", "0.1.0-rc.1", "0.0.0-dev", "0.1.0-3-gabcdef1", "0.1.0-3-gabcdef1-dirty", "10.20.30"}
	bad := []string{"", "v0.1.0", "0.1", "01.2.3", "0.1.0+build.1", "0.1.0-", "0.1.0-rc..1", "0.1.0 ", "0.1.0-01"}
	for _, v := range good {
		if err := checkVersion(v); err != nil {
			t.Errorf("checkVersion(%q) = %v, want nil", v, err)
		}
	}
	for _, v := range bad {
		if err := checkVersion(v); err == nil {
			t.Errorf("checkVersion(%q) = nil, want an error", v)
		}
	}
}

// TestVersionKind: X.Y.Z is a release; any other version, a pre-release
// included, is a development build.
func TestVersionKind(t *testing.T) {
	cases := map[string]string{
		"0.1.0": kindRelease, "1.0.0": kindRelease, "10.20.30": kindRelease,
		"0.1.0-rc.1": kindDev, "0.1.0-rc.0": kindDev, "0.0.0-dev": kindDev, "0.1.0-3-gabcdef1-dirty": kindDev,
	}
	for v, want := range cases {
		if got := versionKind(v); got != want {
			t.Errorf("versionKind(%q) = %q, want %q", v, got, want)
		}
	}
}

// TestImageTags: X.Y.Z and X.Y for a release, nothing for a development
// build, a pre-release included, never latest.
func TestImageTags(t *testing.T) {
	cases := map[string][]string{
		"0.1.0":                  {"0.1.0", "0.1"},
		"1.12.3":                 {"1.12.3", "1.12"},
		"0.1.0-rc.2":             {},
		"0.0.0-dev":              {},
		"0.1.0-3-gabcdef1-dirty": {},
	}
	for v, want := range cases {
		got := imageTags(v)
		if !slices.Equal(got, want) || got == nil {
			t.Errorf("imageTags(%q) = %#v, want %#v", v, got, want)
		}
		if slices.Contains(got, "latest") {
			t.Errorf("imageTags(%q) has latest", v)
		}
	}
}

// TestImages: the ruralzd and ruralz-control images for linux/amd64 and
// linux/arm64, each built from its final stage of
// deploy/container/Dockerfile and holding released binaries, the
// ruralz-control image the ruralz CLI and the chart's helper beside its
// entrypoint.
func TestImages(t *testing.T) {
	got := images("0.1.0")
	want := []struct {
		name     string
		binaries []string
	}{{"ruralzd", []string{"ruralzd"}}, {"ruralz-control", []string{"ruralz-control", "ruralz", "ruralz-control-kube"}}}
	if len(got) != len(want) {
		t.Fatalf("images = %+v", got)
	}
	for i, w := range want {
		img := got[i]
		if img.Repository != "ghcr.io/ravindu-rev/"+w.name || img.Binary != w.binaries[0] || !slices.Equal(img.Binaries, w.binaries) ||
			img.Dockerfile != "deploy/container/Dockerfile" || img.Target != w.name || img.SBOM != w.name+"_0.1.0_image.cdx.json" ||
			!slices.Equal(img.Platforms, []string{"linux/amd64", "linux/arm64"}) || !slices.Equal(img.Tags, []string{"0.1.0", "0.1"}) || img.recorded() {
			t.Errorf("image plan = %+v", img)
		}
	}
	for _, spec := range imageSpecs() {
		if !slices.IsSorted(spec.Ports) {
			t.Errorf("the ports %v of %s are not sorted, as the audit compares them", spec.Ports, spec.Name)
		}
		for _, binary := range spec.Binaries {
			for _, p := range imagePlatforms() {
				osName, arch, _ := strings.Cut(p, "/")
				if !slices.Contains(slices.Concat(artifacts(), imageArtifacts()), artifact{binary, osName, arch, supportProduction}) {
					t.Errorf("the image %s holds %s for %s, which the release does not build", spec.Name, binary, p)
				}
			}
		}
	}
}

// TestFileAssets: the OpenAPI description of /api/v1/ and the
// CustomResourceDefinitions ship, each under a name of its own, from a file
// of the repository, in name order; no asset takes the name of another file
// of the release directory.
func TestFileAssets(t *testing.T) {
	var got []string
	names := map[string]bool{manifestName: true, checksumsName: true, signatureName: true, notesName: true}
	for _, f := range fileAssets() {
		got = append(got, f.Name+" "+f.Source)
		if names[f.Name] || !baseName(f.Name) || f.Title == "" {
			t.Errorf("file asset %+v", f)
		}
		names[f.Name] = true
		if readRepo(t, f.Source) == "" {
			t.Errorf("%s is empty", f.Source)
		}
	}
	if want := []string{
		"ruralz-control-v1.openapi.yaml api/openapi/ruralz-control-v1.yaml",
		"ruralz-crds.yaml deploy/crds/ruralz-crds.yaml",
	}; !slices.Equal(got, want) || !slices.IsSorted(got) {
		t.Errorf("fileAssets() = %v, want %v", got, want)
	}
	// One CustomResourceDefinition per kind, as the release document says.
	crds := readRepo(t, "deploy/crds/ruralz-crds.yaml")
	if n := strings.Count(crds, "\nkind: CustomResourceDefinition\n"); n != 10 || n != strings.Count(crds, "\n---\n") {
		t.Errorf("ruralz-crds.yaml holds %d CustomResourceDefinitions in %d documents, want one per kind, 10", n, strings.Count(crds, "\n---\n"))
	}
}

func TestCheckCommit(t *testing.T) {
	for _, c := range []string{fixtureCommit, strings.Repeat("ab", 32)} {
		if err := checkCommit(c); err != nil {
			t.Errorf("checkCommit(%q) = %v", c, err)
		}
	}
	for _, c := range []string{"", "unknown", "0123456", strings.ToUpper(fixtureCommit), fixtureCommit + "0"} {
		if err := checkCommit(c); err == nil {
			t.Errorf("checkCommit(%q) = nil", c)
		}
	}
}
