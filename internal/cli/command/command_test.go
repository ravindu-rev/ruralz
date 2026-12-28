// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Tests for the IO and the command table model and checks.

func TestNewIO(t *testing.T) {
	env := []string{"A=1", "B=x=y", "A=2", "NOEQ", "=C:=C:\\dir", "Path=/bin"}
	now := func() time.Time { return time.Unix(0, 0) }
	sio := NewIO(nil, nil, env, now, "linux")
	env[0] = "A=changed" // the snapshot is a copy
	cases := []struct {
		key, val string
		ok       bool
	}{
		{"A", "1", true},
		{"B", "x=y", true},
		{"NOEQ", "", false},
		{"=C:", "C:\\dir", true},
		{"PATH", "", false},
		{"Path", "/bin", true},
		{"missing", "", false},
	}
	for _, c := range cases {
		if v, ok := sio.LookupEnv(c.key); v != c.val || ok != c.ok {
			t.Errorf("LookupEnv(%q) = %q, %v; want %q, %v", c.key, v, ok, c.val, c.ok)
		}
	}
	if sio.GOOS != "linux" || !sio.Now().Equal(time.Unix(0, 0)) || len(sio.Environ) != 6 {
		t.Errorf("NewIO fields: %+v", sio)
	}
	win := NewIO(nil, nil, env, now, "windows")
	if v, ok := win.LookupEnv("PATH"); !ok || v != "/bin" {
		t.Errorf("windows LookupEnv(PATH) = %q, %v", v, ok)
	}
	if d := NewIO(nil, nil, nil, now, ""); d.GOOS != runtime.GOOS || d.platform() != runtime.GOOS {
		t.Errorf("default GOOS = %q", d.GOOS)
	}
	if (IO{}).platform() != runtime.GOOS {
		t.Error("zero IO platform")
	}
}

func TestNotPlannedOn(t *testing.T) {
	reasons := map[string]string{"windows": "no ruralzd"}
	gate := NotPlannedOn(reasons)
	reasons["linux"] = "later change" // copied
	if err := gate("windows"); err == nil || err.Error() != "no ruralzd" {
		t.Errorf("windows: %v", err)
	}
	if err := gate("linux"); err != nil {
		t.Errorf("linux: %v", err)
	}
}

func TestCompletionString(t *testing.T) {
	for c, want := range map[Completion]string{
		CompleteNone: "none", CompleteFile: "file", CompleteDir: "dir", CompleteValues: "values", Completion(9): "unknown",
	} {
		if c.String() != want {
			t.Errorf("%d.String() = %q", c, c.String())
		}
	}
}

func TestExitError(t *testing.T) {
	if ExitOK != 0 || ExitNegative != 1 || ExitNoResult != 2 || ExitWaiting != 3 || ExitInterrupted != 130 || ExitTerminated != 143 {
		t.Fatal("exit codes changed; they never change once released")
	}
	if got := (&ExitError{Code: 3}).Error(); got != "exit status 3" {
		t.Errorf("Error() = %q", got)
	}
	cause := errors.New("cause")
	e := &ExitError{Code: 2, Err: cause}
	if e.Error() != "cause" || !errors.Is(e, cause) {
		t.Errorf("ExitError does not wrap its cause")
	}
	u := Usagef("bad %s: %w", "flag", cause)
	if !errors.Is(u, cause) || u.Error() != "bad flag: cause" {
		t.Errorf("Usagef = %v", u)
	}
	if ue, ok := errors.AsType[*UsageError](u); !ok || ue.Unwrap() == nil {
		t.Error("Usagef is not a UsageError")
	}
	if Code(context.Background(), NoResult(cause)) != 2 || !errors.Is(NoResult(cause), cause) {
		t.Error("NoResult")
	}
	if Code(context.Background(), Exit(1)) != 1 {
		t.Error("Exit")
	}
	stopped, cancel := context.WithCancelCause(context.Background())
	cancel(Interrupted{Signal: syscall.SIGTERM})
	for _, c := range []struct {
		name string
		err  error
		want int
	}{
		{"no error", nil, ExitTerminated},
		{"an exit code of the command", Exit(1), ExitTerminated},
		{"a stopped program's 0", Pass(ExitOK), ExitOK},
		{"a stopped program's 7", fmt.Errorf("serve: %w", Pass(7)), 7},
	} {
		if got := Code(stopped, c.err); got != c.want {
			t.Errorf("Code after SIGTERM with %s = %d, want %d", c.name, got, c.want)
		}
	}
}

func noop() Command { return &nopCommand{} }

type nopCommand struct{ bind func(*Flags) }

func (n *nopCommand) Flags(f *Flags) {
	if n.bind != nil {
		n.bind(f)
	}
}

func (n *nopCommand) Run(context.Context, IO, []string) error { return nil }

// TestCheck covers the table rules Check enforces for cli.Registry().
func TestCheck(t *testing.T) {
	var s string
	cases := []struct {
		name  string
		specs []Spec
		want  string
	}{
		{"valid", []Spec{
			{Path: []string{"bundle"}, Summary: "Bundles"},
			{
				Path: []string{"bundle", "build"}, Summary: "Build", New: noop,
				Args: []Arg{{Name: "DIR", Optional: true, Default: "."}},
			},
			{Path: []string{"bundle", "push"}, Summary: "Push", Planned: milestone.Item{Milestone: 2}},
			{Path: []string{"version"}, Summary: "Version", New: noop},
		}, ""},
		{"empty path", []Spec{{Summary: "x", New: noop}}, "one or two words"},
		{"long path", []Spec{{Path: []string{"a", "b", "c"}, Summary: "x", New: noop}}, "one or two words"},
		{"bad word", []Spec{{Path: []string{"Bundle"}, Summary: "x", New: noop}}, "invalid path word"},
		{"help word", []Spec{{Path: []string{"help"}, Summary: "x", New: noop}}, "invalid path word"},
		{"duplicate", []Spec{{Path: []string{"v"}, Summary: "x", New: noop}, {Path: []string{"v"}, Summary: "x", New: noop}}, "duplicate path"},
		{"noun without verbs", []Spec{{Path: []string{"dev"}, Summary: "x"}}, "noun description without verbs"},
		{"noun with args", []Spec{
			{Path: []string{"dev"}, Summary: "x", Args: []Arg{{Name: "X"}}},
			{Path: []string{"dev", "run"}, Summary: "x", New: noop},
		}, "only a summary"},
		{"command and noun", []Spec{
			{Path: []string{"dev"}, Summary: "x", New: noop},
			{Path: []string{"dev", "run"}, Summary: "x", New: noop},
		}, "both a command and a noun"},
		{"missing summary", []Spec{{Path: []string{"v"}, New: noop}}, "missing summary"},
		{"planned with New", []Spec{{Path: []string{"v"}, Summary: "x", Planned: milestone.Item{Milestone: 2}, New: noop}}, "has no New"},
		{"runnable without New", []Spec{{Path: []string{"a", "b"}, Summary: "x"}}, "needs New"},
		{"optional before required", []Spec{{
			Path: []string{"v"}, Summary: "x", New: noop,
			Args: []Arg{{Name: "A", Optional: true}, {Name: "B"}},
		}}, "follows an optional"},
		{"repeat not last", []Spec{{
			Path: []string{"v"}, Summary: "x", New: noop,
			Args: []Arg{{Name: "A", Repeat: true}, {Name: "B"}},
		}}, "only the last positional"},
		{"unnamed", []Spec{{Path: []string{"v"}, Summary: "x", New: noop, Args: []Arg{{}}}}, "has no name"},
		{"required default", []Spec{{
			Path: []string{"v"}, Summary: "x", New: noop,
			Args: []Arg{{Name: "A", Default: "."}},
		}}, "has a default"},
		{"default outside values", []Spec{{
			Path: []string{"v"}, Summary: "x", New: noop,
			Args: []Arg{{Name: "A", Optional: true, Default: "c", Values: []string{"a", "b"}}},
		}}, "not one of its values"},
		{"flag panic", []Spec{{Path: []string{"v"}, Summary: "x", New: func() Command {
			return &nopCommand{bind: func(f *Flags) { f.Bool(new(bool), "Bad", "") }}
		}}}, "invalid flag name"},
		{"mode condition", []Spec{{Path: []string{"v"}, Summary: "x", New: func() Command {
			return &nopCommand{bind: func(f *Flags) {
				f.Output(&s, "text", "text", "json")
				f.EnumMode("output", []string{"effective"}, "json", "json")
			}}
		}}}, "names undefined flag --effective"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Check(c.specs)
			if c.want == "" {
				if err != nil {
					t.Fatalf("Check = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Check = %v, want %q", err, c.want)
			}
		})
	}
}

// TestServe: a built command runs once the build serves its milestone or
// track, a command without a New stays Planned whatever the build serves,
// and the table given stays as it was.
func TestServe(t *testing.T) {
	noop := func() Command { return &nopCommand{} }
	ai, http3, m4 := milestone.Item{Milestone: 3, Track: milestone.AI}, milestone.Item{Milestone: 3, Track: milestone.HTTP3}, milestone.Item{Milestone: 4}
	specs := []Spec{
		{Path: []string{"ai"}, Summary: "AI"},
		{Path: []string{"ai", "models"}, Summary: "x", Planned: ai, New: noop},
		{Path: []string{"ai", "cost"}, Summary: "x", Planned: ai},
		{Path: []string{"a", "b"}, Summary: "x", Planned: http3, New: noop},
		{Path: []string{"a", "c"}, Summary: "x", Planned: m4, New: noop},
		{Path: []string{"version"}, Summary: "x", New: noop},
	}
	tests := []struct {
		name string
		s    milestone.Serving
		runs []string
	}{
		{"no track exited", milestone.Serving{Release: 2}, []string{"version"}},
		{"the AI gateway exited", milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI}}, []string{"ai models", "version"}},
		{"every track of M3", milestone.Serving{Release: 2, InProgress: true}, []string{"ai models", "a b", "version"}},
		{"M3 exited", milestone.Serving{Release: 3}, []string{"ai models", "a b", "version"}},
		{"M4 exited", milestone.Serving{Release: 4}, []string{"ai models", "a b", "a c", "version"}},
	}
	for _, tc := range tests {
		var runs []string
		for i, s := range Serve(specs, tc.s) {
			if (s.New == nil) == s.Planned.IsZero() && !s.IsNoun() {
				t.Errorf("%s: %s has New %v and Planned %s", tc.name, s.Name(), s.New != nil, s.Planned)
			}
			if s.New != nil {
				runs = append(runs, s.Name())
			} else if s.Planned != specs[i].Planned {
				t.Errorf("%s: %s is %s, want %s", tc.name, s.Name(), s.Planned.Tag(), specs[i].Planned.Tag())
			}
		}
		if !slices.Equal(runs, tc.runs) {
			t.Errorf("%s: runs %q, want %q", tc.name, runs, tc.runs)
		}
	}
	if specs[1].New == nil || specs[1].Planned != ai {
		t.Error("Serve changed the table it was given")
	}
}

// TestFlagSpecsOf covers the flag view help and completion read.
func TestFlagSpecsOf(t *testing.T) {
	if FlagSpecsOf(Spec{Path: []string{"x"}, Planned: milestone.Item{Milestone: 2}}) != nil {
		t.Error("Planned spec has flags")
	}
	var s string
	var b bool
	spec := Spec{Path: []string{"v"}, New: func() Command {
		return &nopCommand{bind: func(f *Flags) {
			f.Bool(&b, "zeta", "Z")
			f.String(&s, "alpha", "A", "", "A", CompleteFile)
		}}
	}}
	got := FlagSpecsOf(spec)
	if len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "zeta" || !got[1].Bool {
		t.Errorf("FlagSpecsOf = %+v", got)
	}
	if h := HelpFlag(); h.Name != "help" || !h.Bool {
		t.Errorf("HelpFlag = %+v", h)
	}
}

type failAfter struct{ n int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("closed pipe")
	}
	f.n--
	return len(p), nil
}

// TestHelpWriteFailure covers a help destination that fails.
func TestHelpWriteFailure(t *testing.T) {
	specs := []Spec{{Path: []string{"a", "b"}, Summary: "x", New: noop}}
	for _, args := range [][]string{{"--help"}, {"a", "--help"}, {"a", "b", "--help"}, {"help", "a", "b"}} {
		var errOut bytes.Buffer
		sio := IO{Stdout: &failAfter{}, Stderr: &errOut}
		if code := Execute(context.Background(), sio, "ruralz", specs, args); code != ExitNoResult ||
			!strings.HasPrefix(errOut.String(), "write help: closed pipe") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
	}
}

func TestIsHelpToken(t *testing.T) {
	for tok, want := range map[string]bool{
		"-h": true, "--h": true, "-help": true, "--help": true, "--help=true": true,
		"help": false, "-": false, "--": false, "---help": false, "--helpx": false, "-x": false,
	} {
		if isHelpToken(tok) != want {
			t.Errorf("isHelpToken(%q) = %v", tok, !want)
		}
	}
}

func TestOneLine(t *testing.T) {
	if got := oneLine("a\nb\n"); got != "a; b" {
		t.Errorf("oneLine = %q", got)
	}
	if !isCancellation(context.Canceled) || isCancellation(errors.New("x")) {
		t.Error("isCancellation")
	}
}

// nilCause unwraps to nil.
type nilCause struct{}

func (nilCause) Error() string { return "no cause" }
func (nilCause) Unwrap() error { return nil }

// TestPrintable covers the stderr line when an ExitError without a cause
// sits in the chain; print false means silent.
func TestPrintable(t *testing.T) {
	neg := Negative()
	cases := []struct {
		name  string
		err   error
		want  string
		print bool
	}{
		{"plain", errors.New("boom"), "boom", true},
		{"bare exit", neg, "", false},
		{"exit with cause", NoResultf("cannot read %s", "dir"), "cannot read dir", true},
		{"prefix wrapper", fmt.Errorf("check: %w", neg), "", false},
		{"two prefix wrappers", fmt.Errorf("a: %w", fmt.Errorf("b: %w", neg)), "", false},
		{"wrapper of a cause", fmt.Errorf("a: %w", errors.New("b")), "a: b", true},
		{"join", errors.Join(errors.New("real failure"), neg), "real failure", true},
		{"join, failure last", errors.Join(neg, errors.New("real failure")), "real failure", true},
		{"join of bare exits", errors.Join(neg, Exit(ExitWaiting)), "", false},
		{"wrapped join", fmt.Errorf("x: %w", errors.Join(neg, errors.New("y"))), "x: y", true},
		{"join inside a cause", NoResult(errors.Join(errors.New("a"), neg)), "a", true},
		{"suffix wrapper kept whole", fmt.Errorf("%w (while checking)", neg), "exit status 1 (while checking)", true},
		{"several %w kept whole", fmt.Errorf("%w; %w", errors.New("a"), neg), "a; exit status 1", true},
		{"nil cause", nilCause{}, "no cause", true},
		{"usage", Usagef("bad %s", "flag"), "bad flag", true},
		{"empty cause kept", fmt.Errorf("failed: %w", errors.New("")), "failed: ", true},
		{"empty member kept", errors.Join(errors.New(""), neg), "", true},
	}
	for _, c := range cases {
		if got, ok := printable(c.err); got != c.want || ok != c.print {
			t.Errorf("printable(%s) = %q, %v, want %q, %v", c.name, got, ok, c.want, c.print)
		}
	}
}
