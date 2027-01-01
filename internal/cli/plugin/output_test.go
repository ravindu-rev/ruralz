// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/typescript"
	"github.com/ravindu-rev/ruralz/internal/cli/wasmlink"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
)

// TestMain makes the test binary the tool it is started as: a compiler of Go or Node.js, of
// which the tests of this file need none.
func TestMain(m *testing.M) {
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "tinygo", "go":
		os.Exit(runCompiler())
	case "node":
		os.Exit(runNode())
	}
	os.Exit(m.Run())
}

// The files by which a project of these tests tells the tools what to do.
const (
	// compiledFile is the module that the compiler writes. A project without it does not
	// compile, which the compiler finds after it has begun to write.
	compiledFile = "compiled.bin"
	// answerFile is what node writes.
	answerFile = "answer.json"
)

// runCompiler is tinygo or go in the project of its working directory: it prints the path
// that -o names and writes the module there.
func runCompiler() int {
	at := slices.Index(os.Args, "-o") + 1
	if at == 0 || at == len(os.Args) {
		return 3
	}
	out, code := os.Args[at], 0
	_, _ = fmt.Fprintln(os.Stderr, out)
	module, err := os.ReadFile(compiledFile)
	if err != nil {
		module, code = []byte("a part"), 1
	}
	if err := os.WriteFile(out, module, 0o600); err != nil { //nolint:gosec // G703: the path that the command gives its compiler.
		return 3
	}
	return code
}

// runNode is node in the project of its working directory.
func runNode() int {
	answer, err := os.ReadFile(answerFile)
	if _, readErr := io.Copy(io.Discard, os.Stdin); err != nil || readErr != nil {
		return 3
	}
	_, _ = os.Stdout.Write(answer)
	return 0
}

// setTool makes the test binary the only program on PATH, under name.
func setTool(t *testing.T, name string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dir := t.TempDir()
	if at := filepath.Join(dir, name); os.Symlink(self, at) != nil && os.Link(self, at) != nil {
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

// link makes the symbolic link at to target. Windows lets only some users do that, and the
// test ends there for the others.
func link(t *testing.T, target, at string) {
	t.Helper()
	err := os.Symlink(target, at)
	if err != nil && runtime.GOOS == "windows" {
		t.Skipf("no symbolic link: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// put writes b as the file at, with the folders that lead there.
func put(t *testing.T, at string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(at), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// contents returns what every regular file below dir holds, by its slash-separated path.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test's own folder.
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		files[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// scriptProject writes a TypeScript project, for the node of these tests, whose bundle is
// script.
func scriptProject(t *testing.T, script string) string {
	t.Helper()
	dir := writeProject(t, strings.Replace(project("[onRequestHeaders]", "[]"), "language: rust", "language: typescript", 1), nil)
	engine := ht.NewGuest("log")
	engine.M.Export(wasmlink.ScriptExport, ht.KindGlobal, engine.M.Global(ht.I32, false, 64))
	engine.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	engine.M.ExportFunc("_initialize", engine.Func(ht.Sig(nil), nil))
	put(t, filepath.Join(dir, "engine.wasm"), engine.Encode())
	answer, err := json.Marshal(map[string]any{"script": script, "exports": []string{"onRequestHeaders"}, "engine": filepath.Join(dir, "engine.wasm")})
	if err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(dir, answerFile), answer)
	return dir
}

// TestBuildWritesInsideTheProject: whatever links a project holds, a build changes nothing
// outside its folder. A link in the place of a file that it writes is replaced, the folder
// build/ may be a link to another folder of the project, and one that leads out of the
// project is refused. That holds for the module, which each language has, and for the script
// of a TypeScript Plugin.
func TestBuildWritesInsideTheProject(t *testing.T) {
	setTool(t, "node")
	const script = "export function onRequestHeaders() {}\n"
	outputs := []struct {
		name, file string
		project    func(t *testing.T) (dir string, want map[string]string)
	}{
		{name: "the module", file: "demo.wasm", project: func(t *testing.T) (string, map[string]string) {
			dir := writeProject(t, project("[onRequestHeaders]", "[request.headers.write, log.write]"), nil)
			return dir, map[string]string{"demo.wasm": string(headerGuest())}
		}},
		{name: "the script", file: typescript.ScriptName, project: func(t *testing.T) (string, map[string]string) {
			return scriptProject(t, script), map[string]string{typescript.ScriptName: script, "demo.wasm": ""}
		}},
	}
	for _, tc := range []struct {
		name string
		// prepare puts the links into the project dir, for the output file, and to the folder
		// outside, which has a file of that name.
		prepare func(t *testing.T, dir, outside, file string)
		// in is the folder of the project that has the output then, "" when the build is refused.
		in string
	}{
		{name: "a link at build/ to a folder outside", prepare: func(t *testing.T, dir, outside, _ string) {
			link(t, outside, filepath.Join(dir, "build"))
		}},
		{name: "a relative link at build/ to a folder outside", prepare: func(t *testing.T, dir, outside, _ string) {
			to, err := filepath.Rel(dir, outside)
			if err != nil {
				t.Fatal(err)
			}
			link(t, to, filepath.Join(dir, "build"))
		}},
		{name: "a link at build/ to a folder outside that is missing", prepare: func(t *testing.T, dir, outside, _ string) {
			link(t, filepath.Join(outside, "missing"), filepath.Join(dir, "build"))
		}},
		{name: "a link at the file to a file outside", in: "build", prepare: func(t *testing.T, dir, outside, file string) {
			put(t, filepath.Join(dir, "build", "other"), nil)
			link(t, filepath.Join(outside, file), filepath.Join(dir, "build", file))
		}},
		{name: "a link at the file to a file outside that is missing", in: "build", prepare: func(t *testing.T, dir, outside, file string) {
			put(t, filepath.Join(dir, "build", "other"), nil)
			link(t, filepath.Join(outside, "missing"), filepath.Join(dir, "build", file))
		}},
		{name: "a second name of a file outside", in: "build", prepare: func(t *testing.T, dir, outside, file string) {
			put(t, filepath.Join(dir, "build", "other"), nil)
			if err := os.Link(filepath.Join(outside, file), filepath.Join(dir, "build", file)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a link at build/ to a folder of the project", in: "out", prepare: func(t *testing.T, dir, _, _ string) {
			put(t, filepath.Join(dir, "out", "other"), nil)
			link(t, "out", filepath.Join(dir, "build"))
		}},
		{name: "an absolute link at build/ to a folder of the project", in: "out", prepare: func(t *testing.T, dir, _, _ string) {
			put(t, filepath.Join(dir, "out", "other"), nil)
			link(t, filepath.Join(dir, "out"), filepath.Join(dir, "build"))
		}},
	} {
		for _, output := range outputs {
			t.Run(tc.name+", "+output.name, func(t *testing.T) {
				dir, want := output.project(t)
				outside := t.TempDir()
				put(t, filepath.Join(outside, output.file), []byte("outside"))
				before := contents(t, outside)
				tc.prepare(t, dir, outside, output.file)
				o := serving(3)
				if output.file != typescript.ScriptName {
					o.Compile = compileTo(headerGuest())
				}
				r := execute(t, o, nil, "plugin", "build", dir)
				if after := contents(t, outside); !maps.Equal(after, before) {
					t.Errorf("the folder outside has %q, want %q", after, before)
				}
				if tc.in == "" {
					at := filepath.Join(dir, "build", output.file)
					if r.code != command.ExitNoResult || !strings.Contains(r.stderr, "ruralz plugin: cannot write "+at+": the path leaves the project folder\n") {
						t.Errorf("build = %d %q, want 2 refusing %s", r.code, r.stderr, at)
					}
					return
				}
				if r.code != command.ExitOK {
					t.Fatalf("build = %d %q", r.code, r.stderr)
				}
				got := contents(t, filepath.Join(dir, tc.in))
				delete(got, "other")
				for name, text := range want {
					if b, ok := got[name]; !ok || text != "" && b != text {
						t.Errorf("%s/%s holds %d bytes (%t), want the output of the build", tc.in, name, len(b), ok)
					}
					delete(got, name)
				}
				if len(got) > 0 {
					t.Errorf("%s/ has more files: %q", tc.in, slices.Sorted(maps.Keys(got)))
				}
				if fi, err := os.Lstat(filepath.Join(dir, "build")); err != nil || (fi.Mode()&os.ModeSymlink != 0) != (tc.in != "build") {
					t.Errorf("build/ is %v (%v)", fi.Mode(), err)
				}
			})
		}
	}
}

// TestBuildLeavesNoPart: a module that cannot take its name leaves no part of itself, and
// the error names the file.
func TestBuildLeavesNoPart(t *testing.T) {
	dir := writeProject(t, project("[onRequestHeaders]", "[request.headers.write, log.write]"), nil)
	at := filepath.Join(dir, "build", "demo.wasm")
	put(t, filepath.Join(at, "file"), []byte("kept"))
	r := execute(t, Options{Compile: compileTo(headerGuest())}, nil, "plugin", "build", dir)
	if r.code != command.ExitNoResult || !strings.Contains(r.stderr, "ruralz plugin: cannot write "+at+": ") {
		t.Errorf("build = %d %q, want 2 naming %s", r.code, r.stderr, at)
	}
	if got, want := contents(t, filepath.Join(dir, "build")), map[string]string{"demo.wasm/file": "kept"}; !maps.Equal(got, want) {
		t.Errorf("build/ has %q, want %q", got, want)
	}
}

// TestGoBuildOutput: the compiler of a Plugin in Go and that of a filter write into a
// temporary folder, which is gone when the command ends, whether or not the project
// compiles. The module of one that does is then in build/.
func TestGoBuildOutput(t *testing.T) {
	for tool, tc := range map[string]struct {
		body   string
		module []byte
	}{
		"tinygo": {strings.Replace(project("[onRequestHeaders]", "[request.headers.write, log.write]"), "language: rust", "language: go", 1), headerGuest()},
		"go":     {filterProject("language: go", "[onRequestHeaders]", "[]"), headerFilter()},
	} {
		for _, compiles := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, compiles %t", tool, compiles), func(t *testing.T) {
				setTool(t, tool)
				dir, temporary := writeProject(t, tc.body, nil), t.TempDir()
				for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
					t.Setenv(name, temporary)
				}
				code, want := command.ExitNegative, map[string]string{ProjectFile: tc.body}
				if compiles {
					put(t, filepath.Join(dir, compiledFile), tc.module)
					code, want[compiledFile], want["build/demo.wasm"] = command.ExitOK, string(tc.module), string(tc.module)
				}
				r := execute(t, serving(4), nil, "plugin", "build", dir)
				if r.code != code {
					t.Errorf("build = %d %q, want %d", r.code, r.stderr, code)
				}
				if out, _, _ := strings.Cut(r.stderr, "\n"); !strings.HasPrefix(out, temporary+string(filepath.Separator)) || filepath.Base(strings.TrimSpace(out)) != "demo.wasm" {
					t.Errorf("the compiler wrote %q, want a file below %s", out, temporary)
				}
				if left, err := os.ReadDir(temporary); err != nil || len(left) > 0 {
					t.Errorf("the temporary folder has %v (%v), want nothing", left, err)
				}
				if got := contents(t, dir); !maps.Equal(got, want) {
					t.Errorf("the project has %q, want %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
				}
				if !compiles && !bytes.Contains([]byte(r.stderr), []byte("the go build of demo failed: exit status 1")) {
					t.Errorf("build wrote %q", r.stderr)
				}
			})
		}
	}
}
