// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgresserver

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
)

// TestImages checks that the containers run the oldest and the newest major
// version that the driver supports, each pinned by its digest beside its tag.
func TestImages(t *testing.T) {
	pinned := regexp.MustCompile(`^postgres:([0-9]+)\.[0-9]+@sha256:[0-9a-f]{64}$`)
	for k, major := range map[Kind]string{Oldest: "15", Newest: "19"} {
		m := pinned.FindStringSubmatch(k.Image())
		if m == nil || m[1] != major || string(k) != "postgres-"+major {
			t.Errorf("%s runs %q, want PostgreSQL %s with its digest", k, k.Image(), major)
		}
	}
	if got := Process.Image(); got != "" {
		t.Errorf("the process kind runs the image %q", got)
	}
}

// TestGate checks where each kind runs: the process kind wherever its programs
// are, a container kind when the environment asks for it. What the environment
// asks for and cannot run here is an error, and never a skip.
func TestGate(t *testing.T) {
	inPath := []string{"initdb", "pg_ctl", "postgres"}
	named := []string{filepath.Join("bin", "initdb"), filepath.Join("bin", "pg_ctl"), filepath.Join("bin", "postgres")}
	for _, tc := range []struct {
		name  string
		kind  Kind
		bin   string
		store string
		found []string
		root  bool
		// skip and fail are parts of the reason, both empty when the kind runs.
		skip, fail string
	}{
		{name: "programs in PATH", kind: Process, found: inPath},
		{name: "programs in a directory", kind: Process, bin: "bin", found: named},
		{name: "no programs", kind: Process, skip: "no initdb in PATH, and RURALZ_TEST_POSTGRES_BIN is unset"},
		{name: "one program missing", kind: Process, found: inPath[:2], skip: "no postgres in PATH"},
		{name: "directory without programs", kind: Process, bin: "bin", found: inPath, fail: `RURALZ_TEST_POSTGRES_BIN="bin"`},
		{name: "root", kind: Process, found: inPath, root: true, skip: "does not run as root"},
		{name: "root with a directory", kind: Process, bin: "bin", found: named, root: true, fail: "does not run as root"},
		{name: "containers not asked for", kind: Oldest, store: "process", skip: "RURALZ_TEST_STATESTORE=container"},
		{name: "oldest container", kind: Oldest, store: "container"},
		{name: "newest container", kind: Newest, store: "process,container"},
		{name: "unknown flavor", kind: Newest, store: "docker", fail: "RURALZ_TEST_STATESTORE"},
		{name: "unknown kind", kind: "postgres-16", store: "container", fail: "unknown kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := host{
				root: tc.root,
				getenv: func(name string) string {
					return map[string]string{EnvBin: tc.bin, redisserver.EnvStateStore: tc.store}[name]
				},
				lookPath: func(name string) (string, error) {
					if slices.Contains(tc.found, name) {
						return "found " + name, nil
					}
					return "", fmt.Errorf("%s: %w", name, exec.ErrNotFound)
				},
			}
			p, skip, err := h.gate(tc.kind)
			if (err != nil) != (tc.fail != "") || err != nil && !strings.Contains(err.Error(), tc.fail) {
				t.Errorf("gate = %v, want an error with %q", err, tc.fail)
			}
			if (skip != "") != (tc.skip != "") || !strings.Contains(skip, tc.skip) {
				t.Errorf("gate skips for %q, want %q", skip, tc.skip)
			}
			if tc.kind == Process && tc.skip == "" && tc.fail == "" {
				want := programs{initdb: "found " + tc.found[0], pgctl: "found " + tc.found[1], postgres: "found " + tc.found[2]}
				if p != want {
					t.Errorf("gate found %+v, want %+v", p, want)
				}
			}
		})
	}
}
