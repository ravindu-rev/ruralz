// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// goIn runs the go command in dir with extra environment and returns its
// trimmed output.
func goIn(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", args...) //nolint:gosec // The test's own go commands.
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// TestReleaseFromRepository runs the release tooling on this repository
// in the order of make release-dry-run without Docker: release-flag
// binaries of four artifacts, one of each binary and of each executable
// format, and of the chart's helper, which only an image holds, depgate's
// notices, the chart, package, an SBOM per archive as Syft writes one,
// notes, checksums and the audit, which finds nothing. It proves depgate and
// releasekit agree on the notices and that the real deploy/systemd/ files
// ship, each with its own binary. A stand-in renders the chart, whose
// rendering by Helm the integration tests cover.
func TestReleaseFromRepository(t *testing.T) {
	if testing.Short() {
		t.Skip("builds release binaries")
	}
	if os.Getenv("GOEXPERIMENT") != "" {
		t.Skip("GOEXPERIMENT is set, as a Go 1.26 build needs; release binaries never set one")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root, err := filepath.Abs(repoRoot())
	if err != nil {
		t.Fatal(err)
	}
	commit, err := resolveCommit(t.Context(), runGit, root, "HEAD")
	if err != nil {
		t.Skipf("not a Git checkout: %v", err)
	}
	const version = "0.0.0-dev"
	base := t.TempDir()
	dist, notices, out := filepath.Join(base, "dist"), filepath.Join(base, "dist", "notices"), filepath.Join(base, "release")
	arts := []artifact{
		{"ruralzd", "linux", "amd64", supportProduction},
		{"ruralz-control", "linux", "arm64", supportProduction},
		{"ruralz-control", "darwin", "arm64", supportDevelopment},
		{"ruralz", "windows", "amd64", supportProduction},
	}
	imageOnly := []artifact{{"ruralz-control-kube", "linux", "amd64", supportProduction}}
	ldflags := "-s -w -X " + modulePath + "/internal/buildinfo.version=" + version +
		" -X " + modulePath + "/internal/buildinfo.commit=" + commit +
		" -X " + modulePath + "/internal/buildinfo.flavor=default"
	for _, a := range slices.Concat(arts, imageOnly) {
		goIn(t, root, []string{"CGO_ENABLED=0", "GOOS=" + a.OS, "GOARCH=" + a.Arch},
			"build", "-trimpath", "-ldflags", ldflags, "-o", filepath.Join(dist, a.distDir(), a.executable()), "./cmd/"+a.Binary)
	}
	goIn(t, root, nil, "run", "./internal/tool/depgate", "-C", root, "-notices", notices)
	toolchain := goIn(t, root, nil, "env", "GOVERSION")

	// A development dry run without Docker records no image.
	chart := filepath.Join(dist, "chart")
	if _, err := runChart(t.Context(), chartOptions{root: root, version: version, commit: commit, out: chart}, runGit); err != nil {
		t.Fatal(err)
	}
	m, err := runPackage(t.Context(), packageOptions{root: root, dist: dist, notices: notices, chart: chart, out: out, version: version, commit: commit},
		packageDeps{git: runGit, facts: readBuildFacts, toolchain: toolchain, artifacts: arts, imageOnly: imageOnly})
	if err != nil {
		t.Fatal(err)
	}
	for i, info := range m.Archives {
		facts, err := readBuildFacts(readBack(t, filepath.Join(dist, arts[i].distDir(), arts[i].executable())))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(out, info.SBOM), sbomFor(facts.Info.Deps))
	}
	if err := runNotes(t.Context(), notesOptions{root: root, version: version, from: rootRef, to: commit, manifest: filepath.Join(out, manifestName), out: filepath.Join(out, notesName)}, runGit); err != nil {
		t.Fatal(err)
	}
	if findings, err := runChecksums(out); err != nil || len(findings) > 0 {
		t.Fatalf("checksums: %q %v", findings, err)
	}
	rendered := "image: ghcr.io/ravindu-rev/ruralz-control:" + version + "\nsidecar: {image: ghcr.io/ravindu-rev/ruralzd:" + version + "}\n"
	findings, err := runVerify(t.Context(), verifyOptions{root: root, manifest: filepath.Join(out, manifestName), dist: dist, notices: notices},
		verifyDeps{facts: readBuildFacts, git: runGit, helm: helmPrinting(rendered), toolchain: toolchain, artifacts: arts, imageOnly: imageOnly})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Error(f)
	}
	for i, want := range []string{
		"deploy/systemd/99-ruralzd.conf 0644 deploy/systemd/ruralzd-handover 0755 deploy/systemd/ruralzd.env 0644 deploy/systemd/ruralzd.service 0644 deploy/systemd/ruralzd.sysusers 0644",
		"deploy/systemd/ruralz-control.env 0644 deploy/systemd/ruralz-control.service 0644 deploy/systemd/ruralz-control.sysusers 0644",
		"",
		"",
	} {
		var systemd []string
		for _, e := range m.Archives[i].Entries {
			if strings.HasPrefix(e.Path, "deploy/systemd/") && e.Type == entryFile {
				systemd = append(systemd, e.Path+" "+e.Mode)
			}
		}
		if strings.Join(systemd, " ") != want {
			t.Errorf("%s ships %q, want %q", m.Archives[i].Name, systemd, want)
		}
	}
}
