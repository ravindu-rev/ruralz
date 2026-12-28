// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package typescript

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/wasmlink"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestMain makes the test binary the tool it is started as: Node.js, npm or
// pnpm, of which these tests need none
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance suites"
// has the tests of the bundler on Node.js itself).
func TestMain(m *testing.M) {
	switch tool := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"); tool {
	case "node":
		os.Exit(runNode())
	case "npm", "pnpm":
		os.Exit(runInstaller(tool))
	}
	os.Exit(m.Run())
}

// The files by which a project of these tests tells the tools what to do.
const (
	// answerFile is what node writes once the packages are there.
	answerFile = "answer.json"
	// missingFile is what node writes before.
	missingFile = "missing.json"
	// refusalFile is what a tool that fails writes to standard error.
	refusalFile = "refusal.txt"
	// installFile gets the command line of the package manager, which makes
	// node_modules as real ones do.
	installFile = "install.txt"
)

// runNode is node: it answers for the project in its working directory.
func runNode() int {
	program, err := io.ReadAll(os.Stdin)
	if err != nil || !bytes.Equal(program, bundler) || !slices.Equal(os.Args[1:], []string{"--input-type=module", "-"}) {
		_, _ = fmt.Fprintf(os.Stderr, "node %q with %d bytes (%v)\n", os.Args[1:], len(program), err)
		return 3
	}
	file := answerFile
	if _, err := os.Stat("node_modules"); err != nil {
		file = missingFile
	}
	return copyOut(file)
}

// runInstaller is a package manager.
func runInstaller(tool string) int {
	line := strings.Join(append([]string{tool}, os.Args[1:]...), " ") + "\n"
	if err := os.WriteFile(installFile, []byte(line), 0o600); err != nil { //nolint:gosec // G703: a file of the test's own directory.
		return 3
	}
	if err := os.Mkdir("node_modules", 0o750); err != nil {
		return 3
	}
	_, _ = os.Stdout.WriteString("added 3 packages\n")
	return copyOut("")
}

// copyOut writes file to standard output, and fails with the project's
// refusal when it has one.
func copyOut(file string) int {
	if b, err := os.ReadFile(refusalFile); err == nil {
		_, _ = os.Stderr.Write(b)
		return 1
	}
	if file == "" {
		return 0
	}
	b, err := os.ReadFile(file) //nolint:gosec // G304: a file of the test's project.
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 3
	}
	_, _ = os.Stdout.Write(b)
	return 0
}

// setPath makes the test binary the only tools on PATH, under names.
func setPath(t *testing.T, names ...string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, name := range names {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		at := filepath.Join(dir, name)
		if os.Symlink(self, at) == nil || os.Link(self, at) == nil {
			continue
		}
		b, err := os.ReadFile(self) //nolint:gosec // G304: the test binary.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, b, 0o700); err != nil { //nolint:gosec // G306: a program.
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

// write writes the files of a project, by slash-separated name; a nil value
// is a directory.
func write(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, b := range files {
		at := filepath.Join(dir, filepath.FromSlash(name))
		if b == nil {
			if err := os.MkdirAll(at, 0o750); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(at), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// encode returns v as JSON.
func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// newEngine returns an engine that imports imports and has every Phase of
// phases, whose function continues.
func newEngine(imports ...string) *ht.Guest {
	g := ht.NewGuest(imports...)
	g.M.Export(wasmlink.ScriptExport, ht.KindGlobal, g.M.Global(ht.I32, false, 64))
	for _, phase := range []string{"rz_on_request_headers", "rz_on_response", "rz_on_log"} {
		g.Phase(phase, nil, ht.I32Const(0))
	}
	return g
}

// engine returns the engine of g, whose _initialize runs body.
func engine(g *ht.Guest, body ...[]byte) []byte {
	g.M.ExportFunc("_initialize", g.Func(ht.Sig(nil), nil, body...))
	return g.Encode()
}

// newProject writes a project that builds, with files over its own, and
// returns its directory.
func newProject(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, map[string][]byte{
		"package.json": []byte("{}"),
		"engine.wasm":  engine(newEngine("log", "request_header_get")),
		missingFile:    encode(t, answer{Missing: []string{PDK, "esbuild"}}),
		answerFile: encode(t, answer{
			Script:  "// é\nexport function onRequestHeaders() {}\n",
			Exports: []string{"onRequestHeaders"},
			Imports: []string{"ruralz:request_header_get"},
			Engine:  filepath.Join(dir, "engine.wasm"),
		}),
	})
	write(t, dir, files)
	return dir
}

// exitCode returns the exit code err states, 0 for another error and for
// none.
func exitCode(err error) int {
	if exit, ok := errors.AsType[*command.ExitError](err); ok {
		return exit.Code
	}
	return 0
}

// TestBuild: the project's bundle becomes a module that holds the script and
// states what the Plugin does, the same bytes each time.
func TestBuild(t *testing.T) {
	setPath(t, "node")
	dir := newProject(t, map[string][]byte{"node_modules": nil})
	var stderr bytes.Buffer
	p := Project{Dir: dir, Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}, Stderr: &stderr}
	out, err := Build(t.Context(), p)
	if err != nil {
		t.Fatalf("Build: %v\n%s", err, stderr.String())
	}
	if want := "// é\nexport function onRequestHeaders() {}\n"; string(out.Script) != want || !bytes.Contains(out.Module, []byte(want)) {
		t.Errorf("the script is %q and in the module %t, want %q", out.Script, bytes.Contains(out.Module, out.Script), want)
	}
	info, err := pluginhost.Inspect(out.Module)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(info.Phases, []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}) || !slices.Equal(info.Capabilities, p.Capabilities) {
		t.Errorf("the module states %+v", info)
	}
	if stderr.Len() > 0 {
		t.Errorf("Build wrote %q", stderr.String())
	}
	again, err := Build(t.Context(), p)
	if err != nil || !bytes.Equal(again.Module, out.Module) {
		t.Errorf("a second build gives another module (%v)", err)
	}
}

// TestBuildInstalls: a project whose packages are missing gets them from its
// package manager, development packages too and without running a script of
// any, before it builds: what a lockfile lists from the one that wrote it.
func TestBuildInstalls(t *testing.T) {
	const npmFlags = " --include=dev --ignore-scripts --no-audit --no-fund --no-update-notifier\n"
	for _, tc := range []struct {
		name     string
		lockfile string
		tools    []string
		want     string
	}{
		{"npm's lockfile", "package-lock.json", []string{"npm", "pnpm"}, "npm ci" + npmFlags},
		{"npm's published lockfile", "npm-shrinkwrap.json", []string{"npm", "pnpm"}, "npm ci" + npmFlags},
		{"pnpm's lockfile", "pnpm-lock.yaml", []string{"npm", "pnpm"}, "pnpm install --prod=false --ignore-scripts --frozen-lockfile\n"},
		{"no lockfile", "", []string{"npm", "pnpm"}, "npm install" + npmFlags},
		{"no lockfile and no npm", "", []string{"pnpm"}, "pnpm install --prod=false --ignore-scripts\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPath(t, append(tc.tools, "node")...)
			files := map[string][]byte{}
			if tc.lockfile != "" {
				files[tc.lockfile] = []byte("locked")
			}
			dir := newProject(t, files)
			var stderr bytes.Buffer
			out, err := Build(t.Context(), Project{Dir: dir, Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}, Stderr: &stderr})
			if err != nil || len(out.Module) == 0 {
				t.Fatalf("Build = %d bytes, %v\n%s", len(out.Module), err, stderr.String())
			}
			got, err := os.ReadFile(filepath.Join(dir, installFile)) //nolint:gosec // G304: the test's own project.
			if err != nil || string(got) != tc.want {
				t.Errorf("ran %q (%v), want %q", got, err, tc.want)
			}
			if stderr.String() != "added 3 packages\n" {
				t.Errorf("stderr is %q, want the package manager's output", stderr.String())
			}
		})
	}
}

// TestBuildRefuses: a tool or a package that is missing exits 2 with what to
// do about it; a project that does not build fails with the tool's reason on
// standard error.
func TestBuildRefuses(t *testing.T) {
	const absent = "\x00"
	for _, tc := range []struct {
		name  string
		tools []string
		files map[string]string
		// code is the exit code the error states, 0 for the caller's.
		code int
		want string
		// stderr is what the tools print.
		stderr string
	}{
		{
			name: "no Node.js", tools: []string{"npm"},
			code: command.ExitNoResult, want: "node is not on PATH: a TypeScript Plugin builds with Node.js",
		},
		{
			name: "no package manager", tools: []string{"node"},
			code: command.ExitNoResult, want: "npm is not on PATH: npm or pnpm installs the packages of a TypeScript Plugin",
		},
		{
			name: "npm's lockfile and no npm", tools: []string{"node", "pnpm"}, files: map[string]string{"package-lock.json": "locked"},
			code: command.ExitNoResult, want: "npm is not on PATH: it installs the packages of ",
		},
		{
			name: "pnpm's lockfile and no pnpm", tools: []string{"node", "npm"}, files: map[string]string{"pnpm-lock.yaml": "locked"},
			code: command.ExitNoResult, want: "pnpm is not on PATH: it installs the packages of ",
		},
		{
			name: "another package manager's lockfile", tools: []string{"node", "npm"}, files: map[string]string{"yarn.lock": "locked"},
			code: command.ExitNoResult, want: "install them with the package manager that wrote its yarn.lock",
		},
		{
			name: "no package.json", tools: []string{"node", "npm"}, files: map[string]string{"package.json": absent},
			code: command.ExitNoResult, want: "a TypeScript Plugin project has a package.json, which depends on @ruralz/pdk and esbuild",
		},
		{
			name: "a package the project does not depend on", tools: []string{"node", "npm"},
			files: map[string]string{answerFile: `{"missing": ["typescript"]}`},
			code:  command.ExitNoResult, want: "package.json does not depend on typescript, which a TypeScript Plugin builds with", stderr: "added 3 packages\n",
		},
		{
			name: "a failed bundle", tools: []string{"node"}, files: map[string]string{refusalFile: "src/plugin.ts(3,7): error TS2322\n"},
			want: "exit status 1", stderr: "src/plugin.ts(3,7): error TS2322\n",
		},
		{
			name: "an answer that is no JSON", tools: []string{"node"}, files: map[string]string{missingFile: "hello"},
			want: "node wrote no bundle",
		},
		{
			name: "no engine", tools: []string{"node", "npm"}, files: map[string]string{"engine.wasm": absent},
			want: "engine.wasm", stderr: "added 3 packages\n",
		},
		{
			name: "an engine that is none", tools: []string{"node", "npm"}, files: map[string]string{"engine.wasm": "\x00asm"},
			want: "the engine: ", stderr: "added 3 packages\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPath(t, tc.tools...)
			dir := newProject(t, nil)
			for name, text := range tc.files {
				if text == absent {
					if err := os.Remove(filepath.Join(dir, name)); err != nil {
						t.Fatal(err)
					}
					continue
				}
				write(t, dir, map[string][]byte{name: []byte(text)})
			}
			var stderr bytes.Buffer
			_, err := Build(t.Context(), Project{Dir: dir, Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}, Stderr: &stderr})
			if err == nil || !strings.Contains(err.Error(), tc.want) || exitCode(err) != tc.code {
				t.Errorf("Build = %v (exit code %d), want %q (%d)", err, exitCode(err), tc.want, tc.code)
			}
			if stderr.String() != tc.stderr {
				t.Errorf("stderr is %q, want %q", stderr.String(), tc.stderr)
			}
		})
	}
	t.Run("a failed install", func(t *testing.T) {
		setPath(t, "npm")
		dir := newProject(t, map[string][]byte{refusalFile: []byte("npm error 404\n")})
		var stderr bytes.Buffer
		err := install(t.Context(), Project{Dir: dir, Stderr: &stderr}, []string{PDK})
		if err == nil || exitCode(err) != 0 || !strings.Contains(err.Error(), "the install of its packages: exit status 1") {
			t.Errorf("install = %v (exit code %d)", err, exitCode(err))
		}
		if want := "added 3 packages\nnpm error 404\n"; stderr.String() != want {
			t.Errorf("stderr is %q, want %q", stderr.String(), want)
		}
	})
}

// TestLinkImports: the module imports a Host Function when the Plugin declares
// its Capability and the script or the engine calls it. A call the Plugin may
// not make has a warning.
func TestLinkImports(t *testing.T) {
	const (
		read, set     = v1alpha1.CapabilityRequestHeadersRead, v1alpha1.CapabilityRequestHeadersWrite
		logs          = v1alpha1.CapabilityLogWrite
		clock, random = v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead
	)
	warning := func(name string, c v1alpha1.Capability) string {
		return fmt.Sprintf("ruralz plugin: warning: the script calls the Host Function %s, which fails with ERR_DENIED: plugin.yaml does not declare the Capability %s\n", name, c)
	}
	for _, tc := range []struct {
		name     string
		calls    []string
		declares []v1alpha1.Capability
		want     []v1alpha1.Capability
		stderr   string
	}{
		{name: "nothing called, nothing declared"},
		{name: "called and declared", calls: []string{"ruralz:engine", "ruralz:request_header_get"}, declares: []v1alpha1.Capability{read}, want: []v1alpha1.Capability{read}},
		{name: "declared, not called", calls: []string{"ruralz:request_header_get"}, declares: []v1alpha1.Capability{set, read}, want: []v1alpha1.Capability{read}},
		{name: "the engine's own calls", declares: []v1alpha1.Capability{logs, random, clock}, want: []v1alpha1.Capability{logs, clock, random}},
		{
			name: "called, not declared", calls: []string{"ruralz:request_header_set", "ruralz:log", "ruralz:request_header_get", "ruralz:log"},
			declares: []v1alpha1.Capability{read}, want: []v1alpha1.Capability{read},
			stderr: warning("log", logs) + warning("request_header_set", set),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			bin, err := link(Project{Capabilities: tc.declares, Stderr: &stderr}, &answer{Imports: tc.calls},
				engine(newEngine("log", "clock_now", "random_bytes", "request_header_get", "request_header_set")))
			if err != nil {
				t.Fatal(err)
			}
			info, err := pluginhost.Inspect(bin)
			if err != nil || !slices.Equal(info.Capabilities, tc.want) {
				t.Errorf("the module requests %v (%v), want %v", info.Capabilities, err, tc.want)
			}
			if stderr.String() != tc.stderr {
				t.Errorf("stderr is %q, want %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// TestLinkLaterFunctions: a Host Function that this release does not know
// stays an import when the script calls it, which the check of the module
// refuses, as activation on this release would; an engine that merely has it
// builds.
func TestLinkLaterFunctions(t *testing.T) {
	// An engine of a later ABI level.
	later := bytes.ReplaceAll(engine(newEngine("log", "clock_now")), []byte("clock_now"), []byte("clock_new"))
	spec := v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: []v1alpha1.Phase{v1alpha1.PhaseOnLog}}
	for _, tc := range []struct {
		name  string
		calls []string
		code  string
	}{
		{name: "not called"},
		{name: "called", calls: []string{"ruralz:clock_new"}, code: "RZ-CFG-028"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			bin, err := link(Project{Stderr: &stderr}, &answer{Exports: []string{"onLog"}, Imports: tc.calls}, later)
			if err != nil {
				t.Fatal(err)
			}
			err = pluginhost.CheckModule(bin, &spec)
			if code, _ := errcode.CodeOf(err); code != tc.code || (err != nil) != (tc.code != "") {
				t.Errorf("CheckModule = %v, want code %q", err, tc.code)
			}
			if stderr.Len() > 0 {
				t.Errorf("stderr is %q", stderr.String())
			}
		})
	}
	t.Run("an import of another module", func(t *testing.T) {
		bin, err := link(Project{Stderr: io.Discard}, &answer{Exports: []string{"onLog"}}, engine(newEngine("wasi.fd_write")))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(bin, []byte("fd_write")) {
			t.Error("the import has a stub, which would hide it from the check of the module")
		}
	})
}

// TestLinkExports: each function of the script named as a Phase is one of the
// module's, no other export of the script is, and the engine starts with
// _initialize.
func TestLinkExports(t *testing.T) {
	bin, err := link(Project{Stderr: io.Discard}, &answer{Exports: []string{"configure", "default", "onEverything", "onLog", "onRequestHeaders"}},
		engine(newEngine(), ht.Op(ht.OpUnreachable)))
	if err != nil {
		t.Fatal(err)
	}
	want := []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog}
	info, err := pluginhost.Inspect(bin)
	if err != nil || !slices.Equal(info.Phases, want) {
		t.Errorf("the module runs in %v (%v), want %v", info.Phases, err, want)
	}
	p, err := harness.Load(t.Context(), harness.Options{Binary: bin, Spec: v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: want}})
	if code, _ := errcode.CodeOf(err); code != "RZ-CFG-051" {
		t.Errorf("Load = %v, want RZ-CFG-051 for the trap of _initialize", err)
	}
	if err == nil {
		p.Close()
	}
	if _, err := link(Project{Stderr: io.Discard}, &answer{Exports: []string{"onChunk"}}, engine(newEngine())); err == nil || !strings.Contains(err.Error(), "rz_on_chunk") {
		t.Errorf("link = %v, want an error for a Phase the engine does not have", err)
	}
}

// TestPDKVersion finds the package as Node.js does, in the nearest
// node_modules that has it.
func TestPDKVersion(t *testing.T) {
	const pkg = "node_modules/@ruralz/pdk/package.json"
	root := t.TempDir()
	write(t, root, map[string][]byte{
		pkg:                             []byte(`{"name": "@ruralz/pdk", "version": "1.2.3"}`),
		"plugins/own/" + pkg:            []byte(`{"name": "@ruralz/pdk", "version": "1.3.0"}`),
		"plugins/hoisted/node_modules":  nil,
		"plugins/broken/" + pkg:         []byte(`{`),
		"plugins/unversioned/" + pkg:    []byte(`{"name": "@ruralz/pdk"}`),
		"plugins/hoisted/src/plugin.ts": []byte(""),
	})
	for _, tc := range []struct{ dir, want, err string }{
		{dir: "plugins/own", want: "1.3.0"},
		{dir: "plugins/hoisted", want: "1.2.3"},
		{dir: "plugins/broken", err: "unexpected end of JSON input"},
		{dir: "plugins/unversioned", err: "has no version"},
	} {
		got, err := PDKVersion(filepath.Join(root, filepath.FromSlash(tc.dir)))
		if got != tc.want || (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("PDKVersion(%s) = %q, %v; want %q, %q", tc.dir, got, err, tc.want, tc.err)
		}
	}
	if _, err := PDKVersion(t.TempDir()); err == nil || !strings.Contains(err.Error(), "has no installed @ruralz/pdk") {
		t.Errorf("PDKVersion of a project without packages = %v", err)
	}
}
