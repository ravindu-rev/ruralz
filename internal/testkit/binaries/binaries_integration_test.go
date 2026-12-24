// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package binaries

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestBuildRepository builds the real cmd/ruralzd and cmd/ruralz with the
// release flags and checks that `ruralz version` reports the build
// metadata Build sets.
func TestBuildRepository(t *testing.T) {
	t.Setenv(EnvBinDir, "")
	root, err := RepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	set, err := Build(ctx, root, t.TempDir(), BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(set.Ruralzd); err != nil {
		t.Fatal(err)
	}
	if got := version(ctx, t, set.Ruralz); got["version"] != DefaultVersion || got["commit"] != DefaultCommit {
		t.Fatalf("ruralz version = %v, want version %s and commit %s", got, DefaultVersion, DefaultCommit)
	}
}

// version returns the values ruralz version prints, by key.
func version(ctx context.Context, t *testing.T, bin string) map[string]string {
	t.Helper()
	out, err := exec.CommandContext(ctx, bin, "version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s version: %v\n%s", bin, err, out)
	}
	values := map[string]string{}
	for line := range strings.Lines(string(out)) {
		key, value, _ := strings.Cut(line, ":")
		values[key] = strings.TrimSpace(value)
	}
	return values
}
