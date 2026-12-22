// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package topologies_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// buildTimeout bounds each build of the binaries under test.
const buildTimeout = 10 * time.Minute

// build is one build of the binaries under test, made on first use, so a
// run whose every case skips builds nothing.
type build struct {
	once sync.Once
	set  binaries.Set
	err  error
}

// The builds of a test binary: the controllable-clock one that every
// scenario but the systemd one drives, and the release one of that. buildDir
// holds both.
var (
	buildDir  string
	commanded build
	released  build
)

// TestMain owns the directory of the builds and removes it when the tests
// end.
func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ruralz-topologies-")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "topologies: %v\n", err)
		return 2
	}
	defer func() { _ = os.RemoveAll(dir) }()
	buildDir = dir
	return m.Run()
}

// make returns the binaries of the build, with the release flags, or those
// RURALZ_TEST_BIN_DIR names.
func (b *build) make(t *testing.T, name string, clock bool) binaries.Set {
	t.Helper()
	b.once.Do(func() {
		root, err := binaries.RepoRoot(".")
		if err != nil {
			b.err = err
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		defer cancel()
		b.set, b.err = binaries.Build(ctx, root, filepath.Join(buildDir, name), binaries.BuildOptions{
			TestClock: clock, Commands: []string{binaries.Ruralzd, binaries.RuralzControl, binaries.Ruralz},
		})
	})
	if b.err != nil {
		t.Fatalf("build the binaries under test: %v", b.err)
	}
	if b.set.TestClock != clock {
		t.Skipf("%s names other binaries than this test drives: controllable clock %t, want %t", binaries.EnvBinDir, b.set.TestClock, clock)
	}
	return b.set
}

// scenario runs the calling test again in a network and a PID namespace of
// its own, where a topology can give every replica and Node a host, with
// the controllable-clock binaries. It reports whether this process is that
// run; the other one has nothing left to do. bound ends a run that hangs.
func scenario(t *testing.T, bound time.Duration) (binaries.Set, bool) {
	t.Helper()
	set := commanded.make(t, "commanded", true)
	return set, isolated(t, set, bound)
}

// isolated is scenario for the binaries of set.
func isolated(t *testing.T, set binaries.Set, bound time.Duration) bool {
	t.Helper()
	if proc.NetNSChild(t) {
		return true
	}
	// Root creates the namespaces alone; anyone else needs a user namespace
	// that maps them to root inside it.
	_, err := proc.RunInNetNS(t.Context(), proc.NetNSOptions{
		TestName: t.Name(), PID: true, User: os.Geteuid() != 0,
		Env: []string{binaries.EnvBinDir + "=" + filepath.Dir(set.Ruralzd)}, Args: []string{"-test.timeout=" + bound.String()},
		Output: t.Output(),
	})
	switch {
	case errors.Is(err, proc.ErrNamespace), errors.Is(err, proc.ErrChildSkipped):
		t.Skip(err)
	case err != nil:
		t.Fatal(err)
	}
	return false
}

// step runs the next step of a scenario, and ends the scenario when it
// fails, since the steps after it start from what it leaves.
func step(t *testing.T, name string, f func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, f) {
		t.FailNow()
	}
}
