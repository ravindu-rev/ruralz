// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dev

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/cli/restclient/resttest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// Tests for ruralz dev run that launch no ruralzd: the usage errors, the
// inputs refused before the launch, and the watch over a first render
// that never becomes valid. The cases with the real ruralzd are
// integration-tagged (run_integration_test.go).

// helloBundle is a minimal Bundle: one listener, Upstream hello and a
// Route hello taking every path to it.
const helloBundle = `apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: hello
spec:
  listeners:
    - name: http
      protocol: http
      port: 8080
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: hello
spec:
  protocol: http
  endpoints:
    - address: "127.0.0.1:9000"
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: hello
spec:
  match:
    path: {prefix: /}
  upstreams:
    - name: hello
`

// pinnedUpstream is the document of a grpc Upstream whose descriptors pin
// the file at path with content.
func pinnedUpstream(path, content string) string {
	return "---\napiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: cart}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"cart:9090\"}]\n" +
		"  grpc: {descriptors: {file: " + path + ", digest: \"" + revision.Sum([]byte(content)).String() + "\"}}\n"
}

// selfBinary returns the test binary, an executable regular file that
// stands where --ruralzd must name one for the cases that never launch.
func selfBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// runOptions are testOptions with a launcher that finds no ruralzd beside
// ruralz.
func runOptions(t *testing.T, clk *clocktest.Fake) Options {
	t.Helper()
	o := testOptions(clk)
	empty := t.TempDir()
	o.Launch.Executable = func() (string, error) { return filepath.Join(empty, "ruralz"), nil }
	o.Notify = func(chan<- os.Signal, ...os.Signal) {}
	o.StopNotify = func(chan<- os.Signal) {}
	return o
}

// TestRunUsage checks the usage errors, exit 2 before any work.
func TestRunUsage(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", helloBundle)
	envs := writeFile(t, dir, "environments.yaml", "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata:\n  name: dev\nspec: {}\n")
	for _, c := range []struct {
		args   []string
		stderr string
	}{
		{[]string{src, "--env", "dev"}, "--env needs --environments, or --control and --token-file to read the Environment from Ruralz Control"},
		{[]string{src, "--env=", "--environments", envs}, "--env needs an Environment name"},
		{[]string{src, "--environments", envs}, "--environments needs --env: ruralz dev run renders one Environment"},
		{[]string{src, "--environments="}, "--environments needs a file"},
		{[]string{src, "--secret-overrides="}, "--secret-overrides needs a file"},
		{[]string{src, "--ruralzd="}, "--ruralzd needs a path"},
		{[]string{"-"}, "DIR cannot be -: ruralz dev run watches its source, so it takes a directory or a file"},
		{[]string{src, "--ready-timeout", "0"}, `invalid value "0" for --ready-timeout: must be greater than zero`},
		{[]string{src, "--output", "yaml"}, `unsupported --output "yaml" (want text or json)`},
	} {
		r := execute(t, runOptions(t, clocktest.New(epoch())), nil, append([]string{"dev", "run"}, c.args...)...)
		r.noResult(t, strings.Join(c.args, " "), "", "ruralz dev run: "+c.stderr+"\nRun 'ruralz dev run --help' for usage.\n")
	}
}

// TestRunRefusedInputs checks the inputs refused before the launch, exit
// 2: a missing source, an environments file without an Environment, an
// unusable secret overrides file, no ruralzd to launch.
func TestRunRefusedInputs(t *testing.T) {
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", helloBundle)
	missing := filepath.Join(dir, "absent")
	noEnv := writeFile(t, dir, "empty-envs.yaml", "")
	badOverrides := writeFile(t, dir, "overrides.yaml", "nocolon: x\n")
	empty := t.TempDir()
	// The file name the search looks for on this platform.
	ruralzd := "ruralzd"
	if runtime.GOOS == "windows" {
		ruralzd += ".exe"
	}
	for _, c := range []struct {
		name   string
		args   []string
		prefix string
	}{
		{"missing source", []string{missing}, "ruralz dev run: cannot read " + missing + ": "},
		{"no Environment", []string{src, "--env", "dev", "--environments", noEnv}, "ruralz dev run: no Environment in " + noEnv + "\n"},
		{"unusable overrides", []string{src, "--secret-overrides", badOverrides}, "ruralz dev run: --secret-overrides " + badOverrides + ": "},
		{"no ruralzd", []string{src}, "ruralz dev run: no " + ruralzd + " beside ruralz in " + empty + " or on PATH; name it with --ruralzd PATH\n"},
		{"missing --ruralzd", []string{src, "--ruralzd", missing}, "ruralz dev run: --ruralzd " + missing + ": "},
	} {
		o := runOptions(t, clocktest.New(epoch()))
		o.Launch.Executable = func() (string, error) { return filepath.Join(empty, "ruralz"), nil }
		r := execute(t, o, []string{"PATH=" + empty}, append([]string{"dev", "run"}, c.args...)...)
		if r.code != command.ExitNoResult || r.stdout != "" || !strings.HasPrefix(r.stderr, c.prefix) {
			t.Errorf("%s = exit %d, stdout %q, stderr %q; want 2 and %q", c.name, r.code, r.stdout, r.stderr, c.prefix)
		}
	}
}

// TestRunWatchesInvalidFirstRender checks that a first render that fails
// prints its diagnostics and the command keeps watching, launching
// nothing: a settled change renders again; Ctrl-C ends the watch with exit
// 130 and the private directory is removed.
func TestRunWatchesInvalidFirstRender(t *testing.T) {
	tmp := t.TempDir()
	// os.TempDir reads TMPDIR on Unix and TMP, then TEMP, on Windows.
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	clk := clocktest.New(epoch())
	dir := t.TempDir()
	bad := strings.Replace(helloBundle, "    - name: hello\n", "    - name: missing\n", 1)
	src := writeFile(t, dir, "bundle.yaml", bad)
	inv := start(t, runOptions(t, clk), nil, "dev", "run", src, "--ruralzd", selfBinary(t))
	waitFor(t, "the first diagnostics", func() bool { return strings.Count(inv.stderr.String(), "RZ-CFG-009") == 1 && clk.Pending() == 1 })
	if entries, _ := os.ReadDir(tmp); len(entries) != 1 {
		t.Errorf("private directories %v, want one", entries)
	}

	// No change: the polls render nothing.
	clk.Advance(launch.PollInterval)
	waitFor(t, "the next poll", func() bool { return clk.Pending() == 1 })
	worse := strings.Replace(bad, `"127.0.0.1:9000"`, `"127.0.0.1:9001"`, 1)
	writeFile(t, dir, "bundle.yaml", worse)
	future := clk.Now().Add(time.Hour)
	if err := os.Chtimes(src, future, future); err != nil {
		t.Fatal(err)
	}
	clk.Advance(launch.PollInterval)
	waitFor(t, "the settle wait", func() bool { return clk.Pending() == 1 })
	if n := strings.Count(inv.stderr.String(), "RZ-CFG-009"); n != 1 {
		t.Fatalf("rendered %d times before the change settled", n)
	}
	clk.Advance(launch.SettleTime)
	waitFor(t, "the second diagnostics", func() bool { return strings.Count(inv.stderr.String(), "RZ-CFG-009") == 2 })
	waitFor(t, "the next poll", func() bool { return clk.Pending() == 1 })
	inv.interrupt(os.Interrupt)
	if code := inv.wait(t); code != command.ExitInterrupted || inv.stdout.String() != "" {
		t.Errorf("dev run = exit %d, stdout %q; want 130 and nothing", code, inv.stdout)
	}
	for _, l := range lines(inv.stderr.String()) {
		if !strings.Contains(l, " error RZ-CFG-009 Route/hello ") {
			t.Errorf("stderr line %q is not the diagnostic", l)
		}
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("the private directory stays: %v", entries)
	}
}

// TestRunWatchFault: a panic of the command while it waits for a change, before it
// launched anything, ends it as an internal error, and the private directory goes.
func TestRunWatchFault(t *testing.T) {
	tmp := t.TempDir()
	// os.TempDir reads TMPDIR on Unix and TMP, then TEMP, on Windows.
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	o := runOptions(t, clocktest.New(epoch()))
	o.Clock = goroutinetest.OnUse(o.Clock, goroutinetest.PanicIn("(*runner).awaitChange("))
	src := writeFile(t, t.TempDir(), "bundle.yaml", strings.Replace(helloBundle, "    - name: hello\n", "    - name: missing\n", 1))
	r := execute(t, o, nil, "dev", "run", src, "--ruralzd", selfBinary(t))
	if r.code != command.ExitNoResult || r.stdout != "" || !strings.Contains(r.stderr, "\nruralz dev run: internal error: "+goroutinetest.Value+"\n") || !strings.Contains(r.stderr, goroutinetest.Place) {
		t.Errorf("dev run = exit %d, stdout %q, stderr\n%s\nwant 2 with the internal error", r.code, r.stdout, r.stderr)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Errorf("the private directory stays: %v", entries)
	}
}

// TestRunWatchesPinnedFiles: the pinned files that a render looked for are
// watched as DIR is, also those that no walk of DIR finds: one that appears
// renders again. That a render looked for them is no change, nor is it that
// the source and they are gone, once a render said so.
func TestRunWatchesPinnedFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	for _, tc := range []struct {
		name, bundle, file, missing string
	}{
		{"beside a one-file Bundle", "all.yaml", "pb/cart.pb", `file "pb/cart.pb" is not beside all.yaml`},
		{"below a name that starts with a dot", "ruralz.yaml", ".pins/cart.pb", `file ".pins/cart.pb" is not in the Bundle`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			dir := t.TempDir()
			src := writeFile(t, dir, tc.bundle, helloBundle+pinnedUpstream(tc.file, "cart"))
			if tc.bundle == loader.RootFile {
				src = dir
			}
			inv := start(t, runOptions(t, clk), nil, "dev", "run", src, "--ruralzd", selfBinary(t))
			printed := func(text string, n int) {
				t.Helper()
				waitFor(t, "a render that prints "+text, func() bool { return strings.Count(inv.stderr.String(), text) == n && clk.Pending() == 1 })
				for range 4 {
					clk.Advance(launch.PollInterval)
					waitFor(t, "the next poll", func() bool { return clk.Pending() == 1 })
				}
				if got := strings.Count(inv.stderr.String(), text); got != n {
					t.Fatalf("%d renders print %s without a change, want %d:\n%s", got, text, n, inv.stderr)
				}
			}
			settle := func() {
				t.Helper()
				clk.Advance(launch.PollInterval)
				waitFor(t, "the settle wait", func() bool { return clk.Pending() == 1 })
				clk.Advance(launch.SettleTime)
			}
			printed(tc.missing, 1)
			writeFile(t, dir, tc.file, "another cart")
			settle()
			printed(" error RZ-CFG-027 Upstream/cart spec.grpc.descriptors: ", 1)
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			settle()
			printed("ruralz dev run: cannot read ", 1)
			inv.interrupt(os.Interrupt)
			if code := inv.wait(t); code != command.ExitInterrupted {
				t.Errorf("dev run = exit %d, want 130", code)
			}
		})
	}
}

// TestRunEnvironmentOfControl: --env without --environments renders with
// the Environment of Ruralz Control, which is read once, at the start:
// every later render of the watch uses it, also once Ruralz Control
// answers no more. A refusal ends the command before the launch.
func TestRunEnvironmentOfControl(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	clk := clocktest.New(epoch())
	dir := t.TempDir()
	src := writeFile(t, dir, "bundle.yaml", strings.Replace(helloBundle, "127.0.0.1:9000", "${HELLO_ADDRESS}", 1))
	ctl := resttest.New(t, map[string]http.HandlerFunc{
		"GET /api/v1/environments/dev": resttest.InTurn(
			resttest.JSON(http.StatusOK, `{"name":"dev","spec":{"variables":{"HELLO_ADDRESS":"no port here"}}}`),
			resttest.Problem(http.StatusServiceUnavailable, "RZ-CP-004", "no leader")),
		"GET /api/v1/environments/prod": resttest.Problem(http.StatusForbidden, "RZ-CP-007", "the token holds no role in prod"),
	})
	args := func(env string) []string {
		return append([]string{"dev", "run", src, "--env", env, "--ruralzd", selfBinary(t)}, ctl.Args()...)
	}

	r := execute(t, runOptions(t, clk), nil, args("prod")...)
	r.noResult(t, "an Environment the token may not read", "",
		"ruralz dev run: RZ-CP-007: the token holds no role in prod\n")

	inv := start(t, runOptions(t, clk), nil, args("dev")...)
	finding := func(n int) func() bool {
		return func() bool { return strings.Count(inv.stderr.String(), "Upstream/hello") == n && clk.Pending() == 1 }
	}
	waitFor(t, "the first diagnostics", finding(1))
	writeFile(t, dir, "bundle.yaml", strings.Replace(helloBundle, "127.0.0.1:9000", "${HELLO_ADDRESS}", 1)+"# changed\n")
	future := clk.Now().Add(time.Hour)
	if err := os.Chtimes(src, future, future); err != nil {
		t.Fatal(err)
	}
	clk.Advance(launch.PollInterval)
	waitFor(t, "the settle wait", func() bool { return clk.Pending() == 1 })
	clk.Advance(launch.SettleTime)
	waitFor(t, "the second diagnostics", finding(2))
	inv.interrupt(os.Interrupt)
	if code := inv.wait(t); code != command.ExitInterrupted {
		t.Errorf("dev run = exit %d, want 130", code)
	}
	if got, want := ctl.Lines(), []string{"GET /api/v1/environments/prod", "GET /api/v1/environments/dev"}; !slices.Equal(got, want) {
		t.Errorf("requests %q, want %q", got, want)
	}
}

// TestRunSignalWithoutChild: a SIGTERM delivered while no ruralzd runs
// ends the command with 143.
func TestRunSignalWithoutChild(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	clk := clocktest.New(epoch())
	src := writeFile(t, t.TempDir(), "bundle.yaml", strings.Replace(helloBundle, "    - name: hello\n", "    - name: missing\n", 1))
	o := runOptions(t, clk)
	sigs := make(chan chan<- os.Signal, 1)
	o.Notify = func(c chan<- os.Signal, _ ...os.Signal) { sigs <- c }
	inv := start(t, o, nil, "dev", "run", src, "--ruralzd", selfBinary(t))
	var ch chan<- os.Signal
	select {
	case ch = <-sigs:
	case <-time.After(30 * time.Second):
		t.Fatal("dev run registered no signal channel")
	}
	waitFor(t, "the watch", func() bool { return clk.Pending() == 1 })
	ch <- syscall.SIGTERM
	if code := inv.wait(t); code != command.ExitTerminated {
		t.Errorf("dev run = exit %d, want 143", code)
	}
}

// TestRunFailureColors: on a terminal that takes color, a failed render's
// severities are colored; NO_COLOR keeps them plain.
func TestRunFailureColors(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	src := writeFile(t, t.TempDir(), "bundle.yaml", strings.Replace(helloBundle, "    - name: hello\n", "    - name: missing\n", 1))
	for _, c := range []struct {
		environ []string
		want    string
	}{
		{[]string{"TERM=xterm"}, " \x1b[31merror\x1b[0m RZ-CFG-009 "},
		{[]string{"NO_COLOR=1"}, " error RZ-CFG-009 "},
	} {
		clk := clocktest.New(epoch())
		o := runOptions(t, clk)
		o.terminal = func(io.Writer) bool { return true }
		inv := start(t, o, c.environ, "dev", "run", src, "--ruralzd", selfBinary(t))
		waitFor(t, "the diagnostics", func() bool { return strings.Contains(inv.stderr.String(), "RZ-CFG-009") && clk.Pending() == 1 })
		inv.interrupt(os.Interrupt)
		inv.wait(t)
		if !strings.Contains(inv.stderr.String(), c.want) {
			t.Errorf("%q: stderr %q lacks %q", c.environ, inv.stderr, c.want)
		}
	}
}

// TestDiagnosticsArePrintable: what a diagnostic quotes from a Bundle or an
// artifact stays on its line and cannot drive the terminal, with and without
// color.
func TestDiagnosticsArePrintable(t *testing.T) {
	ds := diag.List{{
		Code: "RZ-CFG-005", Severity: diag.SeverityWarning, Location: diag.Location{File: "a\x1b[2J.yaml", Line: 3, Column: 7},
		Message: "the value is \"\x1b]0;title\a\u202e\r\nerror\"",
	}}
	for _, c := range []struct {
		name  string
		color bool
		want  string
	}{
		{"plain", false, "a\ufffd[2J.yaml:3:7 warning RZ-CFG-005: "},
		{"colored", true, "a\ufffd[2J.yaml:3:7 \x1b[33mwarning\x1b[0m RZ-CFG-005: "},
	} {
		var out bytes.Buffer
		r := &runner{errw: command.NewLineWriter(&out), colorErr: c.color}
		r.printDiagnostics(ds)
		text, ok := strings.CutPrefix(out.String(), c.want)
		if !ok || strings.Count(text, "\n") != 1 || !strings.HasSuffix(text, "\n") || strings.ContainsAny(text, "\x1b\a\r\u202e") {
			t.Errorf("%s: printed %q, want one line without control characters after %q", c.name, out.String(), c.want)
		}
	}
}

// TestShellWord checks the quoting of the dev tap command line.
func TestShellWord(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // G101: token file paths, not credentials.
		"http://127.0.0.1:9901":   "http://127.0.0.1:9901",
		"/tmp/ruralz-dev-1/token": "/tmp/ruralz-dev-1/token",
		"/tmp/a b/token":          "'/tmp/a b/token'",
		"/tmp/it's/token":         `'/tmp/it'\''s/token'`,
		"":                        "''",
		"/tmp/$HOME":              "'/tmp/$HOME'",
	} {
		if got := shellWord(in); got != want {
			t.Errorf("shellWord(%q) = %q, want %q", in, got, want)
		}
	}
}
