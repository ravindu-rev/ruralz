// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package apiserver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// EnvKubernetes selects the API servers that a suite runs against beside that
// of internal/testkit/kubeapi: "apiserver" the official one of every pinned
// release of Kubernetes, none where it is unset.
const EnvKubernetes = "RURALZ_TEST_KUBERNETES"

// official is the one value of EnvKubernetes.
const official = "apiserver"

// Release is a pinned release of Kubernetes with its programs.
type Release struct {
	// Version is its version, such as "1.30.0".
	Version string

	dir string
}

// Selected returns the releases that EnvKubernetes selects, the oldest first.
// Any other value than "apiserver", and a release without its programs, fail
// tb: a run that asks for them does not do without.
func Selected(tb testing.TB) []Release {
	tb.Helper()
	out, err := selected(os.Getenv(EnvKubernetes), os.Getenv("PATH"), Pinned)
	if err != nil {
		tb.Fatal(err)
	}
	return out
}

// selected returns the releases of pinned that value, one of EnvKubernetes,
// selects, with the programs that the directories of path hold.
func selected(value, path string, pinned func() ([]string, error)) ([]Release, error) {
	switch value {
	case "":
		return nil, nil
	case official:
	default:
		return nil, fmt.Errorf("apiserver: %s=%q, want %s", EnvKubernetes, value, official)
	}
	versions, err := pinned()
	if err != nil {
		return nil, err
	}
	var out []Release
	for _, v := range versions {
		r, err := find(v, path)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// find returns the release of version whose programs are in a directory of path,
// as the installed tools are.
func find(version, path string) (Release, error) {
	name := "kubernetes-" + version
	for _, dir := range filepath.SplitList(path) {
		dir = filepath.Join(dir, name)
		if _, err := os.Stat(filepath.Join(dir, "kube-apiserver")); err == nil { //nolint:gosec // G703: a directory of PATH.
			return Release{Version: version, dir: dir}, nil
		}
	}
	return Release{}, fmt.Errorf("apiserver: no directory of PATH holds %s (make kubernetes installs it into bin/)", name)
}

// Pinned returns the versions of Kubernetes that scripts/install-tools.sh pins,
// the oldest first.
func Pinned() ([]string, error) {
	root, err := binaries.RepoRoot(".")
	if err != nil {
		return nil, fmt.Errorf("apiserver: %w", err)
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts", "install-tools.sh")) //nolint:gosec // G304: the repository's own script.
	if err != nil {
		return nil, fmt.Errorf("apiserver: %w", err)
	}
	m := regexp.MustCompile(`(?m)^KUBERNETES_VERSIONS="(.+)"$`).FindSubmatch(script)
	if m == nil {
		return nil, errors.New("apiserver: scripts/install-tools.sh sets no KUBERNETES_VERSIONS")
	}
	return strings.Fields(string(m[1])), nil
}
