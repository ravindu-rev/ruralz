// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// testEnv is an environment of fixed variables whose HTTP client is
// client.
func testEnv(vars map[string]string, client *http.Client) environ {
	return environ{getenv: func(k string) string { return vars[k] }, client: client}
}

// TestRunUsage: a missing or unknown command, a missing required flag, an
// unknown flag or an extra argument is a usage error (exit 2).
func TestRunUsage(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{nil, "usage: releasekit next|tested|image|chart|push-chart|scorecard|package|sbom|notes|checksums|verify|latest|tag-image|pdk-next|pack-nuget|pdk-package|publish-crate|publish-npm|publish-nuget|compiler-copy [flags]"},
		{[]string{"publish"}, `unknown command "publish"`},
		{[]string{"next", "extra"}, "unexpected arguments"},
		{[]string{"next", "-bogus"}, "flag provided but not defined: -bogus"},
		{[]string{"tested", "-bogus"}, "flag provided but not defined: -bogus"},
		{[]string{"image"}, "releasekit image: -dir is required"},
		{[]string{"chart"}, "releasekit chart: -version is required"},
		{[]string{"chart", "-version", "0.1.0", "-commit", fixtureCommit}, "releasekit chart: -out is required"},
		{[]string{"push-chart"}, "releasekit push-chart: -chart is required"},
		{[]string{"push-chart", "-chart", "absent"}, "releasekit push-chart: chart layout absent: open "},
		{[]string{"scorecard"}, "releasekit scorecard: -result is required"},
		{[]string{"scorecard", "-result", "testdata"}, "releasekit scorecard: read testdata: "},
		{[]string{"sbom", "-manifest", "m"}, "releasekit sbom: -scans is required"},
		{[]string{"package", "-dist", "d"}, "releasekit package: -notices is required"},
		{[]string{"package", "-dist", "d", "-notices", "n"}, "releasekit package: -chart is required"},
		{[]string{"package", "-dist", "d", "-notices", "n", "-chart", "c", "-out", "o", "-version", "0.1.0"}, "-commit is required"},
		{[]string{"package", "-bench", "b"}, "flag provided but not defined: -bench"},
		{[]string{"checksums"}, "releasekit checksums: -dir is required"},
		{[]string{"notes", "-version", "0.1.0", "-from", "root", "-to", "HEAD"}, "releasekit notes: -out is required"},
		{[]string{"notes", "-skipped", "s"}, "flag provided but not defined: -skipped"},
		{[]string{"verify"}, "releasekit verify: -manifest is required"},
		{[]string{"verify", "-manifest", "m"}, "releasekit verify: -dist is required"},
		{[]string{"verify", "-manifest", "m", "-dist", "d"}, "releasekit verify: -notices is required"},
		{[]string{"verify", "-manifest", "m", "-dist", "d", "-notices", "n"}, "releasekit verify: -helm is required"},
		{[]string{"verify", "-manifest", "m", "extra"}, "unexpected arguments"},
		{[]string{"verify", "-bogus"}, "flag provided but not defined: -bogus"},
		{[]string{"latest"}, "releasekit latest: -version is required"},
		{[]string{"latest", "-version", "0.1.0-rc.1"}, `version "0.1.0-rc.1" is not a release X.Y.Z`},
		{[]string{"latest", "-version", "0.1.0", "-repo", "not a repo"}, `repository "not a repo" is not owner/name`},
		{[]string{"tag-image", "-check"}, "releasekit tag-image: -manifest is required"},
		{[]string{"tag-image", "-check", "-manifest", "absent.json"}, "releasekit tag-image: open absent.json"},
	}
	for _, c := range cases {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), c.args, &stdout, &stderr, testEnv(map[string]string{"GH_TOKEN": "t"}, nil)); code != 2 || !strings.Contains(stderr.String(), c.want) {
			t.Errorf("run(%q) = %d, %q; want 2 and %q", c.args, code, stderr.String(), c.want)
		}
	}
}

// TestRunExitCodes: findings exit 1, input errors 2, success 0, through
// the real build information reader and git.
func TestRunExitCodes(t *testing.T) {
	env := testEnv(nil, nil)
	fx := newFixture(t, "0.1.0")
	fx.release(t)
	manifestPath := filepath.Join(fx.out, manifestName)
	cases := []struct {
		name string
		args []string
		code int
		want string
	}{
		{
			"verify without a manifest",
			[]string{"verify", "-C", fx.root, "-manifest", filepath.Join(fx.out, "absent.json"), "-dist", fx.dist, "-notices", fx.notices, "-helm", "helm"},
			2, "releasekit verify: open ",
		},
		{"checksums", []string{"checksums", "-dir", fx.out}, 0, ""},
		{"checksums without a manifest", []string{"checksums", "-dir", t.TempDir()}, 2, "releasekit checksums:"},
		{"notes with a bad version", []string{"notes", "-version", "v1", "-from", "root", "-to", "HEAD", "-out", filepath.Join(t.TempDir(), "n.md")}, 2, "leading v"},
	}
	for _, c := range cases {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), c.args, &stdout, &stderr, env)
		if code != c.code || !strings.Contains(stderr.String(), c.want) {
			t.Errorf("%s: exit %d, stderr %q; want %d and %q", c.name, code, stderr.String(), c.code, c.want)
		}
	}

	// image prints one layout's index digest; sbom writes the image SBOMs.
	img, err := readImage(fx.layout("ruralzd"))
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"image", "-dir", fx.layout("ruralzd")}, &stdout, &stderr, env); code != 0 || strings.TrimSpace(stdout.String()) != img.Digest {
		t.Errorf("image: exit %d, stdout %q, stderr %q; want 0 and %s", code, stdout.String(), stderr.String(), img.Digest)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"image", "-dir", t.TempDir()}, &stdout, &stderr, env); code != 1 || !strings.Contains(stderr.String(), "image layout") {
		t.Errorf("image of an empty directory: exit %d, stderr %q; want 1", code, stderr.String())
	}
	m, err := readManifest(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	scans := fx.writeScans(t, m)
	if code := run(t.Context(), []string{"sbom", "-manifest", manifestPath, "-scans", scans}, &stdout, &stderr, env); code != 0 ||
		!strings.Contains(stdout.String(), "wrote the image SBOMs ruralzd_0.1.0_image.cdx.json and ruralz-control_0.1.0_image.cdx.json") {
		t.Errorf("sbom: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"sbom", "-manifest", manifestPath, "-scans", t.TempDir()}, &stdout, &stderr, env); code != 1 || !strings.Contains(stderr.String(), "no scan of the linux/amd64 image") {
		t.Errorf("sbom without scans: exit %d, stderr %q; want 1", code, stderr.String())
	}

	// chart and package through git: the fixture root as a repository, whose
	// commit time dates the archives; the fake binaries are findings.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	pf := newFixture(t, "0.1.0")
	gitIn(t, pf.root, "init", "--quiet", "--initial-branch=main")
	gitIn(t, pf.root, "add", ".")
	gitIn(t, pf.root, "commit", "--quiet", "-m", "feat: fixture")
	commit := gitIn(t, pf.root, "rev-parse", "HEAD")
	chart := filepath.Join(t.TempDir(), "chart")
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"chart", "-C", pf.root, "-version", "0.1.0", "-commit", commit, "-out", chart}, &stdout, &stderr, env); code != 0 {
		t.Fatalf("chart: exit %d, stderr %q", code, stderr.String())
	}
	if c, err := readChart(chart); err != nil || strings.TrimSpace(stdout.String()) != c.digest {
		t.Errorf("chart printed %q, want its digest, %v", stdout.String(), err)
	}
	stdout.Reset()
	stderr.Reset()
	writeFile(t, filepath.Join(pf.root, "deploy", "helm", "late.txt"), "not committed\n")
	if code := run(t.Context(), []string{"chart", "-C", pf.root, "-version", "0.1.0", "-commit", commit, "-out", filepath.Join(t.TempDir(), "chart")}, &stdout, &stderr, env); code != 1 ||
		!strings.Contains(stderr.String(), "does not hold: deploy/helm/late.txt") {
		t.Errorf("chart of a changed checkout: exit %d, stderr %q; want 1", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code := run(t.Context(), []string{
		"package", "-C", pf.root, "-dist", pf.dist, "-notices", pf.notices, "-chart", chart, "-out", pf.out, "-version", "0.1.0", "-commit", commit,
		"-image", pf.image, "-scorecard", pf.scorecard,
	}, &stdout, &stderr, env)
	if code != 1 || !strings.Contains(stderr.String(), "ruralzd_linux_amd64: not a Go binary") {
		t.Errorf("package: exit %d, stderr %q; want 1 and the findings", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"package", "-C", pf.root, "-dist", pf.dist, "-notices", pf.notices, "-chart", chart, "-out", filepath.Join(t.TempDir(), "out"), "-version", "0.1.0", "-commit", commit}, &stdout, &stderr, env)
	if code != 1 || !strings.Contains(stderr.String(), "the release 0.1.0 has no images") {
		t.Errorf("package of a release without images: exit %d, stderr %q; want 1", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	notes := filepath.Join(t.TempDir(), "NOTES.md")
	if code := run(t.Context(), []string{"notes", "-C", pf.root, "-version", "0.1.0", "-from", "root", "-to", "HEAD", "-out", notes}, &stdout, &stderr, env); code != 0 || !strings.Contains(stdout.String(), "wrote the release notes") {
		t.Errorf("notes: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
}
