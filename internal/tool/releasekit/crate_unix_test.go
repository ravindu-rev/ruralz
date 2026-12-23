// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunCargoCommand runs a stand-in for cargo: it gets the extra
// variables and never the workflow's identity, runs in the directory, and
// its whole output comes back with its failure.
func TestRunCargoCommand(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	cargo := filepath.Join(bin, "cargo")
	writeFile(t, cargo, "#!/bin/sh\npwd\necho \"$*\"\nenv | grep -e ^ACTIONS_ -e ^CARGO_REGISTRY_TOKEN= -e ^RURALZ_TEST_KEPT= >&2\nexit 7\n")
	if err := os.Chmod(cargo, 0o700); err != nil { //nolint:gosec // The stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://actions.example.com")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", fakeRequestToken)
	t.Setenv("RURALZ_TEST_KEPT", "kept")
	out, err := runCargoCommand(t.Context(), dir, []string{"CARGO_REGISTRY_TOKEN=t"}, "publish", "--locked")
	if err == nil {
		t.Fatal("a failing cargo is not an error")
	}
	got := string(out)
	for _, want := range []string{"publish --locked\n", "CARGO_REGISTRY_TOKEN=t\n", "RURALZ_TEST_KEPT=kept\n", filepath.Base(dir) + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "ACTIONS_ID_TOKEN_REQUEST") {
		t.Errorf("cargo sees the workflow's identity: %q", got)
	}
}
