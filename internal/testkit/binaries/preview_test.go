// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package binaries

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Tests for the preview build (BuildOptions.Preview): the tag reaches every
// command, beside the controllable clock's on the servers, Set.Preview and
// FromDir report it, and the build compiles the repository's real
// internal/milestone pair
// (docs/engineering/03-testing-and-quality-strategy.md "Preview builds").

// previewProbe is the fixture's commands: each prints whether its build
// serves the milestone in progress.
const previewProbe = `package main

import (
	"os"
	"strconv"

	"` + Module + `/internal/milestone"
)

func main() {
	next := milestone.Item{Milestone: milestone.Release + 1}
	_, _ = os.Stdout.WriteString("preview " + strconv.FormatBool(milestone.PreviewBuild) + ", serves M" + strconv.Itoa(next.Milestone) + " " + strconv.FormatBool(milestone.Current().Serves(next)) + "\n")
}
`

// previewFixture is clockFixture with a copy of the repository's
// internal/milestone sources, the tagged pair included, and previewProbe as
// every command.
func previewFixture(t *testing.T) string {
	t.Helper()
	root := clockFixture(t)
	repo, err := RepoRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	sources, err := filepath.Glob(filepath.Join(repo, "internal", "milestone", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "internal", "milestone")
	if err := os.MkdirAll(dst, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, src := range sources {
		if strings.HasSuffix(src, "_test.go") {
			continue
		}
		data, err := os.ReadFile(src) //nolint:gosec // G304: a repository source file
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, filepath.Base(src)), data, 0o600); err != nil { //nolint:gosec // G703: a file in the test's temporary directory
			t.Fatal(err)
		}
	}
	for _, c := range everyCommand() {
		if err := os.WriteFile(filepath.Join(root, "cmd", c, "main.go"), []byte(previewProbe), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestBuildPreviewTagsEveryCommand(t *testing.T) {
	t.Setenv(EnvBinDir, "")
	root := previewFixture(t)
	paths := func(s Set) map[string]string {
		return map[string]string{Ruralzd: s.Ruralzd, RuralzControl: s.RuralzControl, Ruralz: s.Ruralz}
	}
	both := TestClockTag + "," + PreviewTag
	// next is the milestone in progress, whose items the fixture asks for.
	next := "serves M" + strconv.Itoa(milestone.Release+1)
	tests := []struct {
		name string
		o    BuildOptions
		tags map[string]string
		out  string
	}{
		{"release", BuildOptions{}, map[string]string{}, "preview false, " + next + " false"},
		{"preview", BuildOptions{Preview: true}, map[string]string{Ruralzd: PreviewTag, RuralzControl: PreviewTag, Ruralz: PreviewTag}, "preview true, " + next + " true"},
		{"controllable clock", BuildOptions{TestClock: true}, map[string]string{Ruralzd: TestClockTag, RuralzControl: TestClockTag}, "preview false, " + next + " false"},
		{"preview on the controllable clock", BuildOptions{TestClock: true, Preview: true}, map[string]string{Ruralzd: both, RuralzControl: both, Ruralz: PreviewTag}, "preview true, " + next + " true"},
	}
	built := map[string]Set{}
	for _, tc := range tests {
		tc.o.Commands = everyCommand()
		set, err := Build(t.Context(), root, filepath.Join(t.TempDir(), "bin"), tc.o)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		built[tc.name] = set
		if set.Preview != tc.o.Preview || set.TestClock != tc.o.TestClock {
			t.Errorf("%s: Set = %+v", tc.name, set)
		}
		for name, path := range paths(set) {
			s := settings(t, path)
			if s["-tags"] != tc.tags[name] {
				t.Errorf("%s: %s -tags = %q, want %q", tc.name, name, s["-tags"], tc.tags[name])
			}
			if s["CGO_ENABLED"] != "0" || s["-trimpath"] != "true" {
				t.Errorf("%s: %s build settings = %v, want the release flags", tc.name, name, s)
			}
			if got := run(t, path); got != tc.out {
				t.Errorf("%s: %s printed %q, want %q", tc.name, name, got, tc.out)
			}
		}
		if got, err := FromDir(filepath.Dir(set.Ruralzd), everyCommand()...); err != nil || got != set {
			t.Errorf("%s: FromDir = %+v, %v; want %+v", tc.name, got, err, set)
		}
	}
	// A directory that mixes both kinds serves no one set of items.
	mixed := t.TempDir()
	for _, from := range []string{built["preview"].Ruralzd, built["release"].Ruralz} {
		if err := os.Link(from, filepath.Join(mixed, filepath.Base(from))); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		cmds []string
		want bool
	}{{[]string{Ruralzd}, true}, {[]string{Ruralz}, false}, {[]string{Ruralzd, Ruralz}, false}} {
		if got, err := FromDir(mixed, tc.cmds...); err != nil || got.Preview != tc.want {
			t.Errorf("FromDir(both kinds, %v) = %+v, %v; want Preview %v", tc.cmds, got, err, tc.want)
		}
	}
}

// TestSetServes checks which items a suite may use on a Set: the release's
// own and, on a preview build, those of the milestone in progress too.
func TestSetServes(t *testing.T) {
	released := milestone.Item{Milestone: milestone.Release}
	next := milestone.Item{Milestone: milestone.Release + 1}
	later := milestone.Item{Milestone: milestone.Release + 2}
	tests := []struct {
		name  string
		set   Set
		items []milestone.Item
		want  bool
	}{
		{"the release's own item", Set{}, []milestone.Item{released}, true},
		{"an item of the milestone in progress on a release build", Set{}, []milestone.Item{next}, false},
		{"one unserved item among served ones", Set{}, []milestone.Item{released, next}, false},
		{"an item of the milestone in progress on a preview build", Set{Preview: true}, []milestone.Item{released, next}, true},
		{"an item of a later milestone on a preview build", Set{Preview: true}, []milestone.Item{later}, false},
	}
	for _, tc := range tests {
		serves := true
		for _, i := range tc.items {
			serves = serves && tc.set.Serves(i)
		}
		if serves != tc.want {
			t.Errorf("%s: Serves = %v, want %v", tc.name, serves, tc.want)
		}
		ran := false
		t.Run(tc.name, func(t *testing.T) {
			tc.set.NeedServed(t, tc.items...)
			ran = true
		})
		if ran != tc.want {
			t.Errorf("%s: NeedServed let the test run: %v, want %v", tc.name, ran, tc.want)
		}
	}
}
