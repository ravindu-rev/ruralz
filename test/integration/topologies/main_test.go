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

	"github.com/ravindu-rev/ruralz/internal/milestone"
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

// nextVersion is the version of the ruralzd that a scenario upgrades a Node
// to. For the run of a scenario in its namespaces, envNext names that one, and
// envNewer the directory with the programs that a whole deployment is
// upgraded to.
const (
	nextVersion = "0.0.0-next"
	envNext     = "RURALZ_TOPOLOGIES_NEXT"
	envNewer    = "RURALZ_TOPOLOGIES_NEWER"
)

// The builds of a test binary: the controllable-clock one that every
// scenario but the systemd one drives, the same as a preview build, the release
// one of the systemd scenario, the ruralzd of the next version of each, and the
// programs as the release after the previous one. buildDir holds them.
var (
	buildDir                    string
	commanded, released         build
	commandedPreview            build
	commandedNext, releasedNext build
	afterRelease                build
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

// make returns the binaries that o asks for, built with the release flags
// into the directory name, or those RURALZ_TEST_BIN_DIR names.
func (b *build) make(t *testing.T, name string, o binaries.BuildOptions) binaries.Set {
	t.Helper()
	b.once.Do(func() {
		root, err := binaries.RepoRoot(".")
		if err != nil {
			b.err = err
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
		defer cancel()
		b.set, b.err = binaries.Build(ctx, root, filepath.Join(buildDir, name), o)
	})
	if b.err != nil {
		t.Fatalf("build the binaries under test: %v", b.err)
	}
	if b.set.TestClock != o.TestClock {
		t.Skipf("%s names other binaries than this test drives: controllable clock %t, want %t", binaries.EnvBinDir, b.set.TestClock, o.TestClock)
	}
	return b.set
}

// all are the commands a scenario runs.
func all() []string { return []string{binaries.Ruralzd, binaries.RuralzControl, binaries.Ruralz} }

// scenario runs the calling test again in a network and a PID namespace of
// its own, where a topology can give every replica and Node a host, with
// the controllable-clock binaries. It reports whether this process is that
// run; the other one has nothing left to do. bound ends a run that hangs.
func scenario(t *testing.T, bound time.Duration) (binaries.Set, bool) {
	t.Helper()
	set := commanded.make(t, "commanded", binaries.BuildOptions{TestClock: true, Commands: all()})
	return set, isolated(t, set, bound)
}

// previewed is scenario for one of an item that a release does not serve yet,
// with preview builds of the binaries. beside starts what the scenario needs
// outside of its namespaces, and returns the environment that tells it of that.
func previewed(t *testing.T, item milestone.Item, bound time.Duration, beside func() []string) (binaries.Set, bool) {
	t.Helper()
	set := commandedPreview.make(t, "commanded-preview", binaries.BuildOptions{TestClock: true, Preview: true, Commands: all()})
	set.NeedServed(t, item)
	var env []string
	if os.Getenv(proc.EnvInNetNS) != "1" {
		env = beside()
	}
	return set, isolated(t, set, bound, env...)
}

// upgrade is scenario for one that upgrades a Node, to the ruralzd that it
// returns, of nextVersion. The binaries follow the controllable clock, or
// are those of a release.
func upgrade(t *testing.T, clock bool, bound time.Duration) (set binaries.Set, next string, here bool) {
	t.Helper()
	b, n, name := &released, &releasedNext, "released"
	if clock {
		b, n, name = &commanded, &commandedNext, "commanded"
	}
	set = b.make(t, name, binaries.BuildOptions{TestClock: clock, Commands: all()})
	if next = os.Getenv(envNext); next == "" {
		next = n.make(t, name+"-next", binaries.BuildOptions{TestClock: clock, Commands: []string{binaries.Ruralzd}, Version: nextVersion}).Ruralzd
	}
	return set, next, isolated(t, set, bound, envNext+"="+next)
}

// isolated runs the calling test again in its namespaces with the binaries
// of set, and with env in its environment.
func isolated(t *testing.T, set binaries.Set, bound time.Duration, env ...string) bool {
	t.Helper()
	if proc.NetNSChild(t) {
		return true
	}
	// Root creates the namespaces alone; anyone else needs a user namespace
	// that maps them to root inside it.
	_, err := proc.RunInNetNS(t.Context(), proc.NetNSOptions{
		TestName: t.Name(), PID: true, User: os.Geteuid() != 0,
		Env: append(env, binaries.EnvBinDir+"="+filepath.Dir(set.Ruralzd)), Args: []string{"-test.timeout=" + bound.String()},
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
