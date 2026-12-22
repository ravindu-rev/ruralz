// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package config

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// buildTimeout bounds the build of the binaries under test.
const buildTimeout = 10 * time.Minute

// builtBinaries holds the binaries TestMain built, or took from
// RURALZ_TEST_BIN_DIR, for the whole test binary.
var builtBinaries binaries.Set

// builtControl is the deployment of the built ruralz-control, which every
// case shares (deployment).
var builtControl *lateDeployment

// TestMain builds the binaries the suite runs, once per test binary, with
// the release flags: ruralz, ruralz-control, and ruralzd as the
// controllable-clock build (internal/testkit/binaries), or takes the prebuilt
// ones RURALZ_TEST_BIN_DIR names; it stops ruralz-control and removes what it
// built when the tests end.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ruralz-conformance-bin-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "conformance: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	root, err := binaries.RepoRoot(".")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "conformance: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()
	commands := []string{binaries.Ruralzd, binaries.Ruralz, binaries.RuralzControl}
	if builtBinaries, err = binaries.Build(ctx, root, dir, binaries.BuildOptions{Commands: commands, TestClock: true}); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "conformance: %v\n", err)
		return 2
	}
	run, stop := context.WithCancel(context.Background())
	defer stop()
	builtControl = &lateDeployment{
		dir:   filepath.Join(dir, "deployment"),
		start: func(s proc.Spec) (*proc.Process, error) { return proc.Start(run, s) },
	}
	defer builtControl.close()
	return m.Run()
}

// binaryRunners returns the runners of the built binaries, after the
// in-process ones (suite.runners): every case of the suite runs through
// them too. The built ruralzd joins where it can start: a release build,
// or the controllable-clock build where a process inherits its clock
// socket (clockSockets).
func binaryRunners(t testing.TB, s *suite) []runner {
	t.Helper()
	out := append([]runner{ruralzBinary{path: builtBinaries.Ruralz}}, builtControlPaths(t, s)...)
	if builtBinaries.Ruralzd != "" && (!builtBinaries.TestClock || clockSockets) {
		out = append(out, ruralzdBinary{set: builtBinaries})
	}
	return out
}
