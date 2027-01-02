// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package binaries builds the Ruralz binaries under test: once per test
// binary, from TestMain, with the release flags (CGO_ENABLED=0, -trimpath
// and -ldflags "-s -w -X ..."; the shipped binary is the stripped one), or
// taken prebuilt from RURALZ_TEST_BIN_DIR.
//
// BuildOptions.TestClock builds ruralzd and ruralz-control as the
// controllable-clock test builds the correctness suites drive
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule
// scope"): the release flags plus the build tag TestClockTag, which picks
// the commanded process clock in internal/clock and changes nothing else.
// No other binary is built with it. BuildOptions.Preview builds every
// binary as a preview build, which serves the whole milestone in progress
// (docs/engineering/03-testing-and-quality-strategy.md "Preview builds"):
// the release flags plus the build tag PreviewTag, which sets one constant
// of internal/milestone. Neither kind is ever released: release tooling
// refuses every binary built with a tag. Set.TestClock and Set.Preview
// report which kind of binaries a Set holds, read from the binaries' build
// information for prebuilt ones, so a suite run against a release build in
// RURALZ_TEST_BIN_DIR skips the cases that need the controllable clock or an
// item the release does not serve.
//
// Nothing is cached in package state: TestMain builds a Set and passes it
// down.
//
//	func TestMain(m *testing.M) {
//		dir, _ := os.MkdirTemp("", "ruralz-bin-")
//		root, _ := binaries.RepoRoot(".")
//		bins, err := binaries.Build(context.Background(), root, dir, binaries.BuildOptions{TestClock: true})
//		...
//	}
package binaries

import (
	"cmp"
	"context"
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Module is the Ruralz module path.
const Module = "github.com/ravindu-rev/ruralz"

// EnvBinDir names a directory holding prebuilt binaries, each under its
// command's name (for example dist/linux_amd64); Build uses them instead of
// building.
const EnvBinDir = "RURALZ_TEST_BIN_DIR"

// EnvReleasedDir names the directory with the ruralzd, ruralz-control,
// ruralz-control-kube and ruralz of the previous release, the servers on the
// controllable clock, which make released builds from its tag: what a test upgrades to
// the binaries of this commit. Beside them are the release's Helm chart, in chart/,
// the values files that tested it, in values/, the document that says how to install
// it, topologies.md, and its CRDs, crds.yaml.
const EnvReleasedDir = "RURALZ_TEST_RELEASED_DIR"

// The build metadata Build sets.
const (
	DefaultVersion = "0.0.0-test"
	DefaultCommit  = "unknown"
	DefaultFlavor  = "default"
)

// Binary names.
const (
	Ruralzd           = "ruralzd"
	Ruralz            = "ruralz"
	RuralzControl     = "ruralz-control"
	RuralzControlKube = "ruralz-control-kube"
)

// TestClockTag is the build tag of the controllable-clock builds of ruralzd
// and ruralz-control; it sits only on the pair of internal/clock files that
// picks the process clock.
const TestClockTag = "ruralz_testclock"

// PreviewTag is the build tag of the preview builds, which serve every item
// of the milestone in progress; it sits only on the pair of
// internal/milestone files that says which build this is.
const PreviewTag = "ruralz_preview"

// Set holds absolute paths of the built binaries; a binary not built is "".
type Set struct {
	Ruralzd           string
	Ruralz            string
	RuralzControl     string
	RuralzControlKube string
	// TestClock reports that every server the Set holds, Ruralzd and
	// RuralzControl, is the controllable-clock build: it follows the
	// process harness's clock commands on file descriptor 3 and exits 2
	// when started without them.
	TestClock bool
	// Preview reports that every binary the Set holds is a preview build.
	Preview bool
}

// Serves reports whether the binaries of s, built from this commit, serve i:
// what its release serves and, in a preview build, every item of the
// milestone in progress.
func (s Set) Serves(i milestone.Item) bool {
	if s.Preview {
		return milestone.Preview().Serves(i)
	}
	return milestone.Released().Serves(i)
}

// NeedServed skips t, naming its tag, for the first of items that the
// binaries of s do not serve, so a suite run against a release build in
// RURALZ_TEST_BIN_DIR covers exactly what that release serves.
func (s Set) NeedServed(t testing.TB, items ...milestone.Item) {
	t.Helper()
	for _, i := range items {
		if !s.Serves(i) {
			t.Skipf("the binaries under test do not serve this item: %s", i.Tag())
		}
	}
}

// BuildOptions selects a build.
type BuildOptions struct {
	// Commands lists the cmd/ directories to build; default ruralzd and
	// ruralz.
	Commands []string
	// TestClock builds ruralzd and ruralz-control as the controllable-clock
	// test builds, with the build tag TestClockTag; the others are built
	// without it. With RURALZ_TEST_BIN_DIR set, the prebuilt binaries are
	// used whatever their kind, and Set.TestClock reports it.
	TestClock bool
	// Preview builds every command as a preview build, with the build tag
	// PreviewTag. With RURALZ_TEST_BIN_DIR set, the prebuilt binaries are
	// used whatever their kind, and Set.Preview reports it.
	Preview bool
	// Version is the version the binaries carry, such as that of a second
	// build which a server under test is upgraded to; default
	// DefaultVersion. A build with one is always made, as prebuilt binaries
	// carry a version of their own.
	Version string
}

// LDFlags returns the release -ldflags value: stripped (-s -w) with the
// build metadata set in internal/buildinfo, matching the Makefile's
// LDFLAGS.
func LDFlags(version, commit, flavor string) string {
	bi := Module + "/internal/buildinfo."
	return "-s -w -X " + bi + "version=" + version + " -X " + bi + "commit=" + commit + " -X " + bi + "flavor=" + flavor
}

// Build compiles the commands under repoRoot/cmd into dir for the host
// platform with CGO_ENABLED=0, -trimpath and LDFlags of o.Version,
// DefaultCommit and DefaultFlavor, ruralzd and ruralz-control also with the
// tag TestClockTag when o.TestClock is set, and every command with the tag
// PreviewTag when o.Preview is. When RURALZ_TEST_BIN_DIR is set, the prebuilt
// binaries there are returned instead, unless o.Version asks for others.
func Build(ctx context.Context, repoRoot, dir string, o BuildOptions) (Set, error) {
	cmds := o.Commands
	if len(cmds) == 0 {
		cmds = []string{Ruralzd, Ruralz}
	}
	if d := os.Getenv(EnvBinDir); d != "" && o.Version == "" {
		return FromDir(d, cmds...)
	}
	for _, c := range cmds {
		if c == "" || strings.ContainsAny(c, `/\`) || c == "." || c == ".." {
			return Set{}, fmt.Errorf("binaries: bad command name %q", c)
		}
	}
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		return Set{}, fmt.Errorf("binaries: %w", err)
	}
	out, err := filepath.Abs(dir)
	if err != nil {
		return Set{}, fmt.Errorf("binaries: %w", err)
	}
	if err := os.MkdirAll(out, 0o750); err != nil {
		return Set{}, fmt.Errorf("binaries: %w", err)
	}
	base := []string{"build", "-trimpath", "-ldflags", LDFlags(cmp.Or(o.Version, DefaultVersion), DefaultCommit, DefaultFlavor), "-o", out + string(filepath.Separator)}
	goCmd, err := goCommand()
	if err != nil {
		return Set{}, err
	}
	// Build tags apply to a whole go build, so the controllable-clock
	// servers get their own.
	var clocked, others []string
	for _, c := range cmds {
		if o.TestClock && onProcessClock(c) {
			clocked = append(clocked, c)
		} else {
			others = append(others, c)
		}
	}
	for _, g := range []struct {
		tags []string
		cmds []string
	}{{[]string{TestClockTag}, clocked}, {nil, others}} {
		if len(g.cmds) == 0 {
			continue
		}
		args, tags := slices.Clone(base), g.tags
		if o.Preview {
			tags = append(tags, PreviewTag)
		}
		if len(tags) > 0 {
			args = append(args, "-tags", strings.Join(tags, ","))
		}
		for _, c := range g.cmds {
			args = append(args, "./cmd/"+c)
		}
		cmd := exec.CommandContext(ctx, goCmd, args...) //nolint:gosec // G204: the go command with arguments built above
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
		if outb, err := cmd.CombinedOutput(); err != nil {
			return Set{}, fmt.Errorf("binaries: go %s: %w\n%s", strings.Join(args, " "), err, outb)
		}
	}
	set, err := collect(out, runtime.GOOS, cmds)
	if err != nil {
		return Set{}, err
	}
	set.TestClock, set.Preview = len(clocked) > 0, o.Preview
	return set, nil
}

// onProcessClock reports whether the command takes its clock from
// clock.Process, so that TestClockTag changes it.
func onProcessClock(cmd string) bool { return cmd == Ruralzd || cmd == RuralzControl }

// FromDir returns the binaries named cmds in dir (with ".exe" when the
// files carry it), failing when one is missing or not a regular file.
// Set.TestClock reports whether the ruralzd and ruralz-control among them
// were built with TestClockTag, and Set.Preview whether all of them were
// built with PreviewTag: a directory that mixes both kinds, whose processes
// no one clock moves or which serve different items, and a file without Go
// build information, such as a stand-in script, count as builds without
// the tag.
func FromDir(dir string, cmds ...string) (Set, error) {
	if len(cmds) == 0 {
		cmds = []string{Ruralzd, Ruralz}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Set{}, fmt.Errorf("binaries: %w", err)
	}
	goos := runtime.GOOS
	if _, err := os.Stat(filepath.Join(abs, cmds[0]+".exe")); err == nil { //nolint:gosec // G703: a directory the calling test supplies
		goos = "windows"
	}
	s, err := collect(abs, goos, cmds)
	if err != nil {
		return Set{}, err
	}
	servers := []string{s.Ruralzd, s.RuralzControl}
	s.TestClock = allTagged(TestClockTag, servers)
	s.Preview = allTagged(PreviewTag, append(servers, s.Ruralz, s.RuralzControlKube))
	return s, nil
}

// allTagged reports whether paths names a binary and every one it names was
// built with tag.
func allTagged(tag string, paths []string) bool {
	found := false
	for _, p := range paths {
		if p == "" {
			continue
		}
		if ok, _ := hasTag(p, tag); !ok {
			return false
		}
		found = true
	}
	return found
}

// HasTestClock reports whether the Go binary at path was built with the
// tag TestClockTag, read from its build information. It fails for a file
// that is not a Go binary.
func HasTestClock(path string) (bool, error) { return hasTag(path, TestClockTag) }

// hasTag reports whether the Go binary at path was built with tag, read
// from its build information. It fails for a file that is not a Go binary.
func hasTag(path, tag string) (bool, error) {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("binaries: %w", err)
	}
	for _, s := range info.Settings {
		if s.Key != "-tags" {
			continue
		}
		for t := range strings.SplitSeq(s.Value, ",") {
			if t == tag {
				return true, nil
			}
		}
	}
	return false, nil
}

func collect(dir, goos string, cmds []string) (Set, error) {
	var s Set
	for _, c := range cmds {
		p := filepath.Join(dir, c)
		if goos == "windows" {
			p += ".exe"
		}
		st, err := os.Stat(p) //nolint:gosec // G703: a binary name under a directory the calling test supplies
		if err != nil {
			return Set{}, fmt.Errorf("binaries: %w", err)
		}
		if !st.Mode().IsRegular() {
			return Set{}, fmt.Errorf("binaries: %s is not a regular file", p)
		}
		switch c {
		case Ruralzd:
			s.Ruralzd = p
		case Ruralz:
			s.Ruralz = p
		case RuralzControl:
			s.RuralzControl = p
		case RuralzControlKube:
			s.RuralzControlKube = p
		}
	}
	return s, nil
}

// goCommand resolves the go command: $GOROOT/bin/go when GOROOT is set
// and holds one, else "go" from PATH.
func goCommand() (string, error) {
	if gr := os.Getenv("GOROOT"); gr != "" {
		p := filepath.Join(gr, "bin", "go")
		if runtime.GOOS == "windows" {
			p += ".exe"
		}
		if _, err := os.Stat(p); err == nil { //nolint:gosec // G703: the go command under the caller's GOROOT
			return p, nil
		}
	}
	p, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("binaries: go command not found: %w", err)
	}
	return p, nil
}

// RepoRoot walks up from start to the directory whose go.mod declares
// Module.
func RepoRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", fmt.Errorf("binaries: %w", err)
	}
	for {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod")) //nolint:gosec // G304: fixed file name under a walked directory
		if err == nil && modulePath(data) == Module {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("binaries: no go.mod for " + Module + " above " + start)
		}
		dir = parent
	}
}

// modulePath returns the module directive of a go.mod file.
func modulePath(gomod []byte) string {
	for line := range strings.SplitSeq(string(gomod), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}
