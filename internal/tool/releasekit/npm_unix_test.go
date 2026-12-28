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

// TestRunNPMCommand runs a stand-in for npm: it runs in the directory with
// the environment of npmEnviron, what it writes to standard output comes back
// apart from the rest, and both with its failure.
func TestRunNPMCommand(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	npm := filepath.Join(bin, "npm")
	writeFile(t, npm, "#!/bin/sh\npwd\necho \"$*\"\nenv | grep -e ^ACTIONS_ -e ^NPM_ >&2\nexit 7\n")
	if err := os.Chmod(npm, 0o700); err != nil { //nolint:gosec // The stand-in must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", fakeRequestToken)
	t.Setenv("NPM_TOKEN", "stored")
	for _, identity := range []bool{false, true} {
		stdout, stderr, err := runNPMCommand(t.Context(), dir, identity, "publish", "--provenance")
		if err == nil {
			t.Fatal("a failing npm is not an error")
		}
		if want := filepath.Base(dir) + "\npublish --provenance\n"; !strings.HasSuffix(string(stdout), want) {
			t.Errorf("standard output %q, want %q", stdout, want)
		}
		if !strings.Contains(string(stderr), "NPM_CONFIG_USERCONFIG="+dir) || strings.Contains(string(stderr), "stored") {
			t.Errorf("npm runs with %q", stderr)
		}
		if got := strings.Contains(string(stderr), fakeRequestToken); got != identity {
			t.Errorf("npm sees the job's identity: %t, want %t", got, identity)
		}
	}
}
