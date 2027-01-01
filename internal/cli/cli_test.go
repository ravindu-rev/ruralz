// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/buildinfo"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/completion"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	pluginv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/plugin/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

// Tests for the root: the command table against the CLI command registry
// and the reference's command table, the golden help of every level, the
// Planned rows, ruralz version and completion over the real table.

// update rewrites the golden files: go test ./internal/cli -update.
var update = flag.Bool("update", false, "rewrite testdata golden files")

// referenceDoc is the CLI and API surface reference, read in place.
const referenceDoc = "../../docs/reference/01-cli-and-api-surface.md"

// packDoc is the foundation pack, read in place.
const packDoc = "../../docs/_meta/foundation-pack.md"

// testVersion is the CLI build version of the tests.
const testVersion = "0.4.0"

func epoch() time.Time { return time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC) }

// testOptions are the CLI's options on a fake clock.
func testOptions() Options { return Options{Clock: clocktest.New(epoch()), Version: testVersion} }

// result is what one command.Execute returned.
type result struct {
	code           int
	stdout, stderr string
}

// execute runs ruralz args... over Registry(o) on goos.
func execute(t *testing.T, o Options, goos string, args ...string) result {
	t.Helper()
	return executeOf(t, Registry(o), goos, args...)
}

// executeOf runs ruralz args... over the command table specs on goos.
func executeOf(t *testing.T, specs []command.Spec, goos string, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	sio := command.NewIO(&out, &errOut, []string{"HOME=/home/test"}, epoch, goos)
	code := command.Execute(t.Context(), sio, Program, specs, args)
	return result{code: code, stdout: out.String(), stderr: errOut.String()}
}

// golden compares got with testdata/<name>, rewriting it with -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", filepath.FromSlash(name))
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path) //nolint:gosec // G304: a golden file under testdata.
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if got != string(want) {
		t.Errorf("%s mismatch (run with -update to accept)\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

// TestRegistryIsValid checks the real table with command.Check.
func TestRegistryIsValid(t *testing.T) {
	if err := command.Check(Registry(testOptions())); err != nil {
		t.Fatalf("Check(Registry) = %v", err)
	}
}

// runnablePaths are the runnable commands: the rows of the reference's
// command table that carry no Planned tag of their own.
func runnablePaths() [][]string {
	return [][]string{
		{"ai", "calibrate"},
		{"ai", "cost"},
		{"ai", "models"},
		{"bundle", "audit"},
		{"bundle", "build"},
		{"bundle", "diff"},
		{"bundle", "export"},
		{"bundle", "import"},
		{"bundle", "push"},
		{"bundle", "render"},
		{"bundle", "validate"},
		{"completion"},
		{"control", "backup"},
		{"control", "confirm"},
		{"control", "finalize"},
		{"control", "join"},
		{"control", "restore"},
		{"control", "serve"},
		{"dev", "run"},
		{"dev", "tap"},
		{"node", "drain"},
		{"node", "dump"},
		{"node", "list"},
		{"node", "revoke"},
		{"node", "token"},
		{"plugin", "build"},
		{"plugin", "init"},
		{"plugin", "inspect"},
		{"plugin", "push"},
		{"plugin", "test"},
		{"rollout", "approve"},
		{"rollout", "pause"},
		{"rollout", "reject"},
		{"rollout", "resume"},
		{"rollout", "rollback"},
		{"rollout", "start"},
		{"rollout", "status"},
		{"test", "run"},
		{"trust", "sign"},
		{"version"},
	}
}

// specIndex returns the specs of the table by name.
func specIndex(specs []command.Spec) map[string]command.Spec {
	out := map[string]command.Spec{}
	for _, s := range specs {
		out[s.Name()] = s
	}
	return out
}

// TestRegistryRunsTheReleasedCommands pins the runnable commands: exactly
// the rows of the reference's command table that carry no Planned tag of
// their own (runnablePaths).
func TestRegistryRunsTheReleasedCommands(t *testing.T) {
	var got [][]string
	for _, s := range Registry(testOptions()) {
		if s.New != nil {
			got = append(got, s.Path)
		}
	}
	slices.SortFunc(got, slices.Compare)
	if want := runnablePaths(); !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("runnable commands = %q, want %q", got, want)
	}
}

// TestPreviewRunsTheBuiltCommands pins what a build that serves the
// milestone in progress runs beside the released commands: every command of
// it that is built. The table stays valid with them.
func TestPreviewRunsTheBuiltCommands(t *testing.T) {
	specs := registry(testOptions(), milestone.Preview())
	if err := command.Check(specs); err != nil {
		t.Fatalf("Check(registry of the preview build) = %v", err)
	}
	var built []string
	for _, s := range specs {
		if s.New != nil && !slices.ContainsFunc(runnablePaths(), func(p []string) bool { return slices.Equal(p, s.Path) }) {
			built = append(built, s.Name())
		}
	}
	if want := []string{"control allow"}; !slices.Equal(built, want) {
		t.Errorf("the preview build runs %q beside the released commands, want %q", built, want)
	}
}

// parseStatus returns the item that delivers the command of a row whose
// Planned cell is cell, the zero Item for a command the release runs. An
// empty cell is such a command; a cell that opens with a Planned tag is a
// command the release does not serve; a cell of later parts only, each
// "<part> <tag>", is a command the release runs whose parts are planned.
// Parts after the first follow "; ", as in "Planned (M3: AI gateway); costs
// Planned (M4)" or "Revision sources Planned (M4)".
func parseStatus(cell string) (milestone.Item, error) {
	cell = strings.TrimSpace(cell)
	var own milestone.Item
	if cell == "" {
		return own, nil
	}
	for i, p := range strings.Split(cell, "; ") {
		if it, err := milestone.ParseTag(p); err == nil && i == 0 {
			own = it
			continue
		}
		at := strings.LastIndex(p, " Planned (")
		if at < 1 || strings.Contains(p[:at], "Planned (") {
			return milestone.Item{}, fmt.Errorf("the Planned cell %q is neither empty, a tag nor later parts each with a tag", cell)
		}
		if _, err := milestone.ParseTag(p[at+1:]); err != nil {
			return milestone.Item{}, fmt.Errorf("the Planned cell %q: part %q: %w", cell, p, err)
		}
	}
	return own, nil
}

// checkStatus checks the registered command s against planned, the item its
// row's Planned cell names: a row without a tag of its own runs it, and any
// other leaves it Planned at that item.
func checkStatus(planned milestone.Item, s command.Spec) error {
	switch {
	case planned.IsZero() && s.New == nil:
		return errors.New("does not run, but its row carries no Planned tag of its own")
	case planned.IsZero():
		return nil
	case s.New != nil:
		return fmt.Errorf("runs, but its row is %s", planned.Tag())
	case s.Planned != planned:
		return fmt.Errorf("is %s, but its row is %s", s.Planned.Tag(), planned.Tag())
	}
	return nil
}

// commandRow is one row of a command table: the reference's command table
// or the CLI command registry of the foundation pack.
type commandRow struct {
	command string         // "ruralz bundle export openapi"
	purpose string         // backticks removed
	planned milestone.Item // the last cell; zero when the release runs it
}

// commandRows parses the command table in section: its lines of exactly
// columns cells whose first cell is a ruralz command. doc names the
// document in failures.
func commandRows(t *testing.T, doc, section string, columns int) []commandRow {
	t.Helper()
	var rows []commandRow
	for _, line := range strings.Split(section, "\n") {
		cells := strings.Split(strings.Trim(line, "|"), "|")
		cmd := strings.Trim(strings.TrimSpace(cells[0]), "`")
		if len(cells) != columns || !strings.HasPrefix(cmd, Program+" ") {
			continue
		}
		planned, err := parseStatus(cells[columns-1])
		if err != nil {
			t.Fatalf("%s: row %q: %v", doc, line, err)
		}
		rows = append(rows, commandRow{
			command: cmd,
			purpose: strings.ReplaceAll(strings.TrimSpace(cells[1]), "`", ""),
			planned: planned,
		})
	}
	if len(rows) < 30 {
		t.Fatalf("%s: parsed %d rows of the command table", doc, len(rows))
	}
	return rows
}

// docSection returns the text of the document doc after its heading line,
// up to next, the start of the following heading.
func docSection(t *testing.T, doc, heading, next string) string {
	t.Helper()
	data, err := os.ReadFile(doc) //nolint:gosec // G304: a fixed document of the repository.
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(data), heading+"\n")
	if !ok {
		t.Fatalf("%s has no %q section", doc, heading)
	}
	section, _, _ = strings.Cut(section, next)
	return section
}

// referenceRows parses the "### Command table" section of the reference.
func referenceRows(t *testing.T) []commandRow {
	t.Helper()
	return commandRows(t, referenceDoc, docSection(t, referenceDoc, "### Command table", "\n### "), 4)
}

// packRows parses the "## 9. CLI command registry" section of the
// foundation pack.
func packRows(t *testing.T) []commandRow {
	t.Helper()
	return commandRows(t, packDoc, docSection(t, packDoc, "## 9. CLI command registry", "\n## "), 3)
}

// TestParseStatus reads the Planned cells of command rows: empty, a tag of
// the command's own, alone or before tagged later parts, or tagged later
// parts only; anything else fails.
func TestParseStatus(t *testing.T) {
	var runs milestone.Item
	ai := milestone.Item{Milestone: 3, Track: milestone.AI}
	tests := []struct {
		name string
		cell string
		want milestone.Item
		err  bool
	}{
		{name: "an empty cell", cell: "", want: runs},
		{name: "a cell of spaces", cell: "  ", want: runs},
		{name: "a tag of a milestone", cell: " Planned (M4) ", want: milestone.Item{Milestone: 4}},
		{name: "a tag of a track", cell: "Planned (M3: AI gateway)", want: ai},
		{name: "a tag before later parts", cell: "Planned (M3: AI gateway); TypeScript Planned (M3); C# Planned (M4)", want: ai},
		{name: "a later part of a command that runs", cell: "Revision sources Planned (M3)", want: runs},
		{name: "later parts of a command that runs", cell: "gRPC cases Planned (M3: gRPC and GraphQL); OCI sources Planned (M4)", want: runs},
		{name: "a word", cell: "Shipped", err: true},
		{name: "a release", cell: "0.1.0", err: true},
		{name: "a release before later parts", cell: "0.1.0; Revision sources Planned (M3)", err: true},
		{name: "a bare milestone", cell: "M1", err: true},
		{name: "a part without a tag", cell: "Revision sources", err: true},
		{name: "a tag run into later text", cell: "Planned (M3) HTTP", err: true},
		{name: "a track the milestone lacks", cell: "Planned (M4: AI gateway)", err: true},
		{name: "a part of a track the milestone lacks", cell: "TypeScript Planned (M4: AI gateway)", err: true},
		{name: "a later part without a tag", cell: "Planned (M3); TypeScript", err: true},
		{name: "a second tag of the command's own", cell: "Planned (M3); Planned (M4)", err: true},
		{name: "a tag of the command's own after a part", cell: "Revision sources Planned (M3); Planned (M4)", err: true},
		{name: "a part of two tags", cell: "Planned (M3) Planned (M4)", err: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseStatus(tc.cell)
			if (err != nil) != tc.err || got != tc.want {
				t.Errorf("parseStatus(%q) = %+v, %v; want %+v, error %v", tc.cell, got, err, tc.want, tc.err)
			}
		})
	}
}

// TestCheckStatus: a row without a Planned tag of its own needs a runnable
// command, and a tagged row a command that does not run and is Planned at
// the milestone and track of the tag.
func TestCheckStatus(t *testing.T) {
	ai, m4 := milestone.Item{Milestone: 3, Track: milestone.AI}, milestone.Item{Milestone: 4}
	runs := command.Spec{Path: []string{"bundle", "build"}, New: func() command.Command { return nil }}
	planned := command.Spec{Path: []string{"ai", "cost"}, Planned: ai}
	tests := []struct {
		name string
		row  milestone.Item
		spec command.Spec
		want string // a substring of the error; empty for none
	}{
		{name: "an untagged row whose command runs", spec: runs},
		{name: "an untagged row whose command is Planned", spec: planned, want: "does not run, but its row carries no Planned tag of its own"},
		{name: "a tagged row whose command is Planned there", row: ai, spec: planned},
		{name: "a tagged row whose command runs", row: ai, spec: runs, want: "runs, but its row is Planned (M3: AI gateway)"},
		{name: "a tagged row whose command is Planned at another milestone", row: m4, spec: planned, want: "is Planned (M3: AI gateway), but its row is Planned (M4)"},
		{name: "a tagged row whose command is Planned with another track", row: milestone.Item{Milestone: 3}, spec: planned, want: "is Planned (M3: AI gateway), but its row is Planned (M3)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStatus(tc.row, tc.spec)
			if tc.want == "" {
				if err != nil {
					t.Errorf("checkStatus() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("checkStatus() = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// specPath returns the table path of a reference command: its noun and
// verb, or its one word; formats such as openapi are arguments.
func specPath(command string) string {
	words := strings.Fields(strings.TrimPrefix(command, Program+" "))
	if len(words) > 2 {
		words = words[:2]
	}
	return strings.Join(words, " ")
}

// TestRegistryMatchesReference checks every row of the reference's command
// table against the table: the command is registered, runnable exactly
// when the row's Planned cell carries no tag of the command's own, else
// Planned at the milestone and track of that tag, and a command that one
// row describes alone has the row's purpose as its summary.
func TestRegistryMatchesReference(t *testing.T) {
	specs := specIndex(Registry(testOptions()))
	rows := referenceRows(t)
	perPath := map[string]int{}
	for _, r := range rows {
		perPath[specPath(r.command)]++
	}
	for _, r := range rows {
		p := specPath(r.command)
		s, ok := specs[p]
		if !ok {
			t.Errorf("%s is not registered", r.command)
			continue
		}
		if err := checkStatus(r.planned, s); err != nil {
			t.Errorf("%s %v", r.command, err)
		}
		if perPath[p] == 1 && s.Summary != r.purpose {
			t.Errorf("%s: summary %q, want the reference's purpose %q", r.command, s.Summary, r.purpose)
		}
	}
	for name, s := range specs {
		if s.IsNoun() {
			continue
		}
		if !slices.ContainsFunc(rows, func(r commandRow) bool { return specPath(r.command) == name }) {
			t.Errorf("ruralz %s is registered but the reference's command table lacks it", name)
		}
	}
}

// TestRegistryCoversThePack checks that the table holds every command of
// the CLI command registry (foundation pack section 9), runnable exactly
// when the row's Planned cell carries no tag of the command's own, else
// Planned at the milestone and track of that tag, and only the registry's
// nouns.
func TestRegistryCoversThePack(t *testing.T) {
	specs := specIndex(Registry(testOptions()))
	for _, r := range packRows(t) {
		s, ok := specs[specPath(r.command)]
		if !ok {
			t.Errorf("%s of the CLI command registry is not registered", r.command)
			continue
		}
		if err := checkStatus(r.planned, s); err != nil {
			t.Errorf("%s of the CLI command registry %v", r.command, err)
		}
	}
	nouns := []string{"bundle", "rollout", "plugin", "ai", "dev", "node", "control", "test", "trust"}
	for name := range specs {
		word, _, two := strings.Cut(name, " ")
		if two && !slices.Contains(nouns, word) {
			t.Errorf("ruralz %s uses the noun %q, which the CLI command registry does not fix", name, word)
		}
		if !two && name != "version" && name != "completion" && !slices.Contains(nouns, word) {
			t.Errorf("ruralz %s is a one-word command besides version and completion", name)
		}
	}
}

// TestGoldenHelp pins the help of the root, every noun with a runnable
// verb and every runnable command; each help form prints the same text to
// standard output and exits 0.
func TestGoldenHelp(t *testing.T) {
	o := testOptions()
	type form struct {
		name  string
		forms [][]string
	}
	cases := []form{{"root", [][]string{{"--help"}, {"-h"}, {"help"}}}}
	for _, noun := range []string{"ai", "bundle", "control", "dev", "node", "plugin", "rollout", "trust"} {
		cases = append(cases, form{noun, [][]string{{noun, "--help"}, {"help", noun}}})
	}
	for _, p := range runnablePaths() {
		cases = append(cases, form{strings.Join(p, "-"), [][]string{
			append(slices.Clone(p), "--help"),
			append([]string{"help"}, p...),
		}})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var first string
			for i, args := range c.forms {
				r := execute(t, o, "linux", args...)
				if r.code != ExitOK || r.stderr != "" {
					t.Fatalf("%q: exit %d, stderr %q", args, r.code, r.stderr)
				}
				if i == 0 {
					first = r.stdout
					golden(t, "help/"+c.name+".golden", r.stdout)
				} else if r.stdout != first {
					t.Errorf("%q printed different help:\n%s", args, r.stdout)
				}
			}
		})
	}
}

// TestBareInvocation: ruralz alone prints the root help to standard error
// and exits 2.
func TestBareInvocation(t *testing.T) {
	r := execute(t, testOptions(), "linux")
	help := execute(t, testOptions(), "linux", "--help")
	if r.code != ExitNoResult || r.stdout != "" || r.stderr != help.stdout {
		t.Fatalf("bare: exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
}

// TestPlannedCommands: every Planned row exits 2 naming its milestone and
// track, help included, and no help lists it.
func TestPlannedCommands(t *testing.T) {
	o := testOptions()
	root := execute(t, o, "linux", "--help").stdout
	for _, s := range Registry(o) {
		if s.Planned.IsZero() {
			continue
		}
		want := "ruralz " + s.Name() + " is " + s.Planned.Tag() + " and not in this build\n"
		for _, args := range [][]string{s.Path, append(slices.Clone(s.Path), "--help"), append([]string{"help"}, s.Path...)} {
			r := execute(t, o, "linux", args...)
			if r.code != ExitNoResult || r.stdout != "" || r.stderr != want {
				t.Errorf("%q = exit %d, stdout %q, stderr %q; want 2 and %q", args, r.code, r.stdout, r.stderr, want)
			}
		}
		if strings.Contains(root, "  "+s.Name()+" ") {
			t.Errorf("the root help lists the Planned %s", s.Name())
		}
	}
}

// TestPluginLanguages: the plugin commands take the PDK languages this build
// serves, as the table takes its commands.
func TestPluginLanguages(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, c := range []struct {
		name string
		s    milestone.Serving
		code int
		want string
	}{
		{"M2", milestone.Serving{Release: 2}, ExitNoResult, "--language typescript is Planned (M3) and not in this build\n"},
		{"the preview build", milestone.Preview(), ExitOK, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			sio := command.NewIO(&out, &errOut, nil, epoch, "linux")
			code := command.Execute(t.Context(), sio, Program, registry(testOptions(), c.s), []string{"plugin", "init", "hello", "--language", "typescript"})
			if code != c.code || !strings.HasSuffix(errOut.String(), c.want) {
				t.Errorf("exit %d, stderr %q; want %d and %q", code, errOut.String(), c.code, c.want)
			}
		})
	}
}

// TestControlJoinOfARelay: ruralz control join takes the token of a regional
// relay, as the table takes its commands, where the build serves relays. Any
// other build refuses it with the tag and dials nobody.
func TestControlJoinOfARelay(t *testing.T) {
	token := join.Token{
		ID: "01JTOKEN", Secret: make([]byte, 32), Peer: "control.example.com:8092", PeerCA: "sha256:" + strings.Repeat("0", 64),
		Expires: epoch().Add(time.Hour), Role: controlstore.RoleRelay, Clusters: []string{"prod-eu"},
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(token.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		s     milestone.Serving
		dials int
		want  string
	}{
		{"M3", milestone.Serving{Release: 3}, 0, "Planned (M4: Multi-region)"},
		{"the preview build", milestone.Preview(), 1, "nobody answers"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, dials := testOptions(), 0
			o.Control.Dial = func(_ context.Context, _, address string) (net.Conn, error) {
				if address != token.Peer {
					t.Errorf("the join dialed %s, want %s", address, token.Peer)
				}
				dials++
				return nil, errors.New("nobody answers")
			}
			r := executeOf(t, registry(o, c.s), "linux", "control", "join", "--data-dir", filepath.Join(t.TempDir(), "data"),
				"--advertise", "control.eu.example.com:8091", "--join-token-file", file)
			if r.code != ExitNoResult || r.stdout != "" || !strings.Contains(r.stderr, c.want) || dials != c.dials {
				t.Errorf("join = exit %d, stdout %q, stderr %q after %d dials; want 2 and %q after %d", r.code, r.stdout, r.stderr, dials, c.want, c.dials)
			}
		})
	}
}

// TestPlatformGates: dev run, control serve, control join and control
// restore are not planned on Windows, node drain on macOS and Windows, each
// exiting 2 with the reason; the others run there.
func TestPlatformGates(t *testing.T) {
	o := testOptions()
	cases := []struct {
		goos   string
		args   []string
		stderr string
	}{
		{"windows", []string{"dev", "run"}, "ruralz dev run is not planned on windows: there is no ruralzd build; use WSL\n"},
		{"darwin", []string{"node", "drain"}, "ruralz node drain is not planned on darwin: it needs /proc/locks\n"},
		{"windows", []string{"node", "drain"}, "ruralz node drain is not planned on windows: there is no ruralzd and no SIGTERM\n"},
		{"windows", []string{"control", "serve"}, "ruralz control serve is not planned on windows: there is no ruralz-control build\n"},
		{"windows", []string{"control", "join"}, "ruralz control join is not planned on windows: there is no ruralz-control build\n"},
		{"windows", []string{"control", "restore"}, "ruralz control restore is not planned on windows: there is no ruralz-control build\n"},
	}
	for _, c := range cases {
		r := execute(t, o, c.goos, c.args...)
		if r.code != ExitNoResult || r.stdout != "" || r.stderr != c.stderr {
			t.Errorf("%s %q = exit %d, stdout %q, stderr %q; want 2 and %q", c.goos, c.args, r.code, r.stdout, r.stderr, c.stderr)
		}
	}
	if r := execute(t, o, "windows", "version"); r.code != ExitOK {
		t.Errorf("version on windows = exit %d, stderr %q", r.code, r.stderr)
	}
	if r := execute(t, o, "windows", "control", "backup"); r.code != ExitNoResult || !strings.Contains(r.stderr, "--output-file is required") {
		t.Errorf("control backup on windows = exit %d, stderr %q", r.code, r.stderr)
	}
	if r := execute(t, o, "windows", "dev", "run", "--help"); r.code != ExitOK || !strings.HasPrefix(r.stdout, "Usage: ruralz dev run") {
		t.Errorf("dev run --help on windows = exit %d, %q", r.code, r.stdout)
	}
}

// servedLevel returns the schema level of ruralz/v1alpha1 the embedded
// schema serves, and servedLevelOf that of any apiVersion: the highest level
// of a field and of an enum value.
func servedLevel(t *testing.T) int { return servedLevelOf(t, "ruralz/v1alpha1") }

func servedLevelOf(t *testing.T, apiVersion string) int {
	t.Helper()
	set, err := schemaidx.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := set.Index(apiVersion)
	if !ok {
		t.Fatalf("the embedded schemas serve no %s", apiVersion)
	}
	return idx.Level()
}

// build is what one build of this source serves: the milestones, and the
// configuration apiVersions with the schema level of each.
type build struct {
	name    string
	serving milestone.Serving
	levels  map[string]int
}

// builds are a release build before milestone M3 exits, which serves
// ruralz/v1alpha1 alone, and one that serves the whole milestone, ruralz/v1beta1
// with it.
func builds(t *testing.T) []build {
	t.Helper()
	level := servedLevel(t)
	return []build{
		{"a release before M3 exits", milestone.Serving{Release: 2}, map[string]int{"ruralz/v1alpha1": level}},
		{"the preview build", milestone.Preview(), map[string]int{"ruralz/v1alpha1": level, "ruralz/v1beta1": servedLevelOf(t, "ruralz/v1beta1")}},
	}
}

// TestVersionText checks the text form: aligned lines, the Version option
// replacing the build version, the apiVersions the build serves, the schema
// levels as <apiVersion>=<level>, and the contracts of the release.
func TestVersionText(t *testing.T) {
	bi := buildinfo.Get()
	for _, b := range builds(t) {
		versions := slices.Sorted(maps.Keys(b.levels))
		var rows []string
		for _, v := range versions {
			rows = append(rows, fmt.Sprintf("%s=%d", v, b.levels[v]))
		}
		want := "version:       " + testVersion + "\n" +
			"commit:        " + bi.Commit + "\n" +
			"flavor:        " + bi.Flavor + "\n" +
			"apiVersions:   " + strings.Join(versions, ", ") + "\n" +
			"schemaLevels:  " + strings.Join(rows, ", ") + "\n" +
			"pluginAbi:     ruralz.plugin.v1\n" +
			"controlStream: ruralz.control.v1\n"
		if r := executeOf(t, registry(testOptions(), b.serving), "linux", "version"); r.code != ExitOK || r.stdout != want || r.stderr != "" {
			t.Errorf("version of %s = exit %d\n%s\nstderr %q\nwant\n%s", b.name, r.code, r.stdout, r.stderr, want)
		}
	}
}

// TestVersionJSON checks the JSON form: version, commit, flavor,
// apiVersions, schemaLevels, pluginAbi and controlStream in that order, the
// last two the protobuf packages of the contracts.
func TestVersionJSON(t *testing.T) {
	for _, b := range builds(t) {
		var got struct {
			APIVersions  []string       `json:"apiVersions"`
			SchemaLevels map[string]int `json:"schemaLevels"`
		}
		r := executeOf(t, registry(testOptions(), b.serving), "linux", "version", "--output", "json")
		if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || r.code != ExitOK {
			t.Fatalf("version --output json = exit %d, %v\n%s\nstderr %q", r.code, err, r.stdout, r.stderr)
		}
		if !slices.Equal(got.APIVersions, slices.Sorted(maps.Keys(b.levels))) || !maps.Equal(got.SchemaLevels, b.levels) {
			t.Errorf("%s names %v at %v, want %v", b.name, got.APIVersions, got.SchemaLevels, b.levels)
		}
	}
	r := execute(t, testOptions(), "linux", "version", "--output", "json")
	if r.code != ExitOK || r.stderr != "" {
		t.Fatalf("version --output json = exit %d, stderr %q", r.code, r.stderr)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, r.stdout)
	}
	if string(got["version"]) != `"`+testVersion+`"` {
		t.Errorf("version = %s", got["version"])
	}
	if want := `"` + string(pluginv1.File_ruralz_plugin_v1_abi_proto.Package()) + `"`; string(got["pluginAbi"]) != want {
		t.Errorf("pluginAbi = %s, want %s", got["pluginAbi"], want)
	}
	if want := `"` + string(controlv1.File_ruralz_control_v1_control_stream_proto.Package()) + `"`; string(got["controlStream"]) != want {
		t.Errorf("controlStream = %s, want %s", got["controlStream"], want)
	}
	order := []string{`"version"`, `"commit"`, `"flavor"`, `"apiVersions"`, `"schemaLevels"`, `"pluginAbi"`, `"controlStream"`}
	last := -1
	for _, k := range order {
		i := strings.Index(r.stdout, k)
		if i <= last {
			t.Fatalf("members out of order:\n%s", r.stdout)
		}
		last = i
	}
}

// TestVersionUsage: unsupported formats and arguments are usage errors.
func TestVersionUsage(t *testing.T) {
	for _, args := range [][]string{{"version", "--output", "yaml"}, {"version", "extra"}, {"version", "--no-such-flag"}} {
		r := execute(t, testOptions(), "linux", args...)
		if r.code != ExitNoResult || r.stdout != "" || r.stderr == "" {
			t.Errorf("%q = exit %d, stdout %q, stderr %q", args, r.code, r.stdout, r.stderr)
		}
	}
}

// TestCompletionCoversRegistry: the script of each shell holds every noun,
// verb and flag of the runnable commands.
func TestCompletionCoversRegistry(t *testing.T) {
	o := testOptions()
	specs := Registry(o)
	for _, sh := range completion.ShellNames() {
		r := execute(t, o, "linux", "completion", sh)
		if r.code != ExitOK || r.stderr != "" || r.stdout == "" {
			t.Fatalf("completion %s = exit %d, stderr %q", sh, r.code, r.stderr)
		}
		for _, s := range specs {
			if s.New == nil {
				continue
			}
			for _, w := range s.Path {
				if !strings.Contains(r.stdout, w) {
					t.Errorf("%s script lacks %q", sh, w)
				}
			}
			for _, f := range command.FlagSpecsOf(s) {
				if !strings.Contains(r.stdout, f.Name) {
					t.Errorf("%s script lacks --%s of %s", sh, f.Name, s.Name())
				}
			}
		}
	}
}

// TestRunUsesTheRealTable runs Run itself: it dispatches over Registry,
// with the process's streams.
func TestRunUsesTheRealTable(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"version", "--output", "json"}, &out, &errOut); code != ExitOK || errOut.Len() != 0 {
		t.Fatalf("Run(version) = %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"schemaLevels"`) {
		t.Errorf("Run(version) printed %q", out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), nil, &out, &errOut); code != ExitNoResult || out.Len() != 0 || !strings.HasPrefix(errOut.String(), "Usage: ruralz") {
		t.Errorf("Run() = %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}

// TestRunFault: a panic beside the command, here of what takes the signals, ends an
// invocation with the message of an internal error and the exit code of no result, also
// once the command has its result.
func TestRunFault(t *testing.T) {
	signals := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return ctx, goroutinetest.Panic
	}
	var out, errOut bytes.Buffer
	code := run(t.Context(), []string{"version"}, &out, &errOut, signals)
	if code != ExitNoResult || !strings.HasPrefix(out.String(), "version: ") {
		t.Errorf("run(version) = %d, stdout %q; want %d after the version", code, out.String(), ExitNoResult)
	}
	if got := errOut.String(); !strings.HasPrefix(got, "ruralz: internal error: "+goroutinetest.Value+"\n") || !strings.Contains(got, goroutinetest.Place) {
		t.Errorf("stderr is\n%s\nwant the internal error with the stack of the panic", got)
	}
}

// TestExitCodes pins the root's exit codes, which never change once
// released.
func TestExitCodes(t *testing.T) {
	got := []int{ExitOK, ExitNegative, ExitNoResult, ExitWaiting, ExitInterrupted, ExitTerminated}
	if want := []int{0, 1, 2, 3, 130, 143}; !slices.Equal(got, want) {
		t.Fatalf("exit codes %v, want %v", got, want)
	}
}
