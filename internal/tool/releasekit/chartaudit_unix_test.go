// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// standInHelm writes an executable that stands in for Helm, a shell script.
func standInHelm(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "helm")
	writeFile(t, bin, "#!/bin/sh\n"+script)
	if err := os.Chmod(bin, 0o700); err != nil { //nolint:gosec // The stand-in must be executable.
		t.Fatal(err)
	}
	return bin
}

// TestNewHelm: the audit reads Helm's standard output, takes a failure Helm
// reports for a refused chart, with all it printed, and any other failure
// for an error. Helm sees an empty home of its own, which is gone
// afterwards, and nothing of the caller's plugins, repositories, cluster or
// proxies.
func TestNewHelm(t *testing.T) {
	for _, name := range []string{"HELM_PLUGINS", "HELM_REPOSITORY_CONFIG", "KUBECONFIG", "HTTPS_PROXY", "GH_TOKEN"} {
		t.Setenv(name, "/caller")
	}
	helm := newHelm(standInHelm(t, `case "$1" in
print) echo "home $HOME"; echo "kubeconfig $KUBECONFIG"; /usr/bin/env | grep /caller; ls -A "$HOME"; echo warning >&2 ;;
refuse) echo "[ERROR] templates/: bad"; echo "Error: 1 chart(s) failed" >&2; exit 1 ;;
esac
`))
	out, err := helm(t.Context(), "print")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(out), "\n")
	home := strings.TrimPrefix(lines[0], "home ")
	if len(lines) != 3 || home == "" || home == os.Getenv("HOME") || lines[1] != "kubeconfig "+filepath.Join(home, "kubeconfig") {
		t.Errorf("Helm runs with %q, want an empty home of its own and nothing of the caller's", out)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("Helm's home %s stays behind: %v", home, err)
	}

	_, err = helm(t.Context(), "refuse", "chart.tgz")
	var refused *helmRefusal
	if !errors.As(err, &refused) || err.Error() != "helm refuse chart.tgz: [ERROR] templates/: bad Error: 1 chart(s) failed" {
		t.Errorf("a chart that Helm refuses: %v, want a refusal with all that Helm printed", err)
	}
	if _, err := newHelm(filepath.Join(t.TempDir(), "helm"))(t.Context(), "lint"); err == nil || errors.As(err, &refused) {
		t.Errorf("no Helm: %v, want an error that is no refusal", err)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := helm(stopped, "refuse"); err == nil || errors.As(err, &refused) {
		t.Errorf("an interrupted Helm: %v, want an error that is no refusal", err)
	}
}

// TestRunVerifyExitCodes: verify through the real Git and the Helm it is
// given exits 1 with the findings, which the fixture's binaries are, and 2
// when Helm does not run.
func TestRunVerifyExitCodes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	fx := newFixture(t, "0.1.0")
	fx.release(t)
	gitIn(t, fx.root, "init", "--quiet", "--initial-branch=main")
	verify := func(helm string) (int, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{
			"verify", "-C", fx.root, "-manifest", filepath.Join(fx.out, manifestName), "-image", fx.image,
			"-dist", fx.dist, "-notices", fx.notices, "-helm", helm,
		}, &stdout, &stderr, testEnv(nil, nil))
		return code, stderr.String()
	}
	code, got := verify(standInHelm(t, "[ \"$1\" = lint ] && exit 3\necho 'image: example.com/x:1'\n"))
	for _, want := range []string{
		"ruralzd_0.1.0_linux_amd64.tar.gz: ruralzd: not a Go binary", "ruralz-control-kube_linux_amd64: not a Go binary",
		"ruralz-0.1.0.tgz: helm lint --strict ", "ruralz-0.1.0.tgz: the chart's own values deploy the images [example.com/x:1], want [",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("verify lacks the finding %q:\n%s", want, got)
		}
	}
	// A helper that is no Go binary says nothing of the legal files, which
	// the image holds as they are.
	if code != 1 || strings.Contains(got, "/usr/share/doc/") {
		t.Errorf("verify with findings: exit %d, want 1 and no finding about a legal file:\n%s", code, got)
	}
	if code, got := verify(filepath.Join(t.TempDir(), "helm")); code != 2 || !strings.HasPrefix(got, "releasekit verify: ") {
		t.Errorf("verify without Helm: exit %d, stderr %q; want 2", code, got)
	}
}
