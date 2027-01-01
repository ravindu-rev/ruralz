// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package csharp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/wasmlink"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestMain makes the test binary the .NET SDK where it is started as dotnet, so
// that these tests need none
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance suites" has
// those that build with the SDK itself).
func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "dotnet" {
		os.Exit(runDotnet())
	}
	os.Exit(m.Run())
}

// The files by which a project of these tests tells dotnet what to do.
const (
	// versionFile is the version of the SDK, SDKVersion without it.
	versionFile = "version.txt"
	// wasiFile is the WASI SDK that the project's PDK names.
	wasiFile = "wasi.txt"
	// linkedFile is the module that the SDK links; without it, none.
	linkedFile = "linked.wasm"
	// refusalFile, after a verb and a hyphen, is what that command prints as it
	// fails.
	refusalFile = "refusal.txt"
	// callsFile gets one call in a line.
	callsFile = "calls.json"
)

// invocation is one call of dotnet.
type invocation struct {
	Args    []string
	Environ []string
}

// runDotnet is dotnet, for the project in its working directory.
func runDotnet() int {
	line, err := json.Marshal(invocation{Args: os.Args[1:], Environ: os.Environ()})
	if err != nil {
		return 3
	}
	calls, err := os.OpenFile(callsFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 3
	}
	_, werr := calls.Write(append(line, '\n'))
	if err := errors.Join(werr, calls.Close()); err != nil {
		return 3
	}
	verb := strings.TrimLeft(os.Args[1], "-")
	if b, err := os.ReadFile(verb + "-" + refusalFile); err == nil { //nolint:gosec // G304: a file the test wrote.
		// The SDK writes the errors of a project to standard output.
		_, _ = os.Stdout.Write(b)
		return 1
	}
	switch verb {
	case "version":
		return answer(versionFile, SDKVersion)
	case "msbuild":
		return answer(wasiFile, "29.0")
	case "publish":
		at, ok := strings.CutPrefix(os.Args[len(os.Args)-1], "-p:RuralzModulePath=")
		if !ok {
			return 3
		}
		b, err := os.ReadFile(linkedFile)
		if err != nil {
			return 0 // A project that is none of a Plugin.
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(at), 0o750), os.WriteFile(at, b, 0o600)); err != nil { //nolint:gosec // G703: a file of the test's own directory.
			return 3
		}
	}
	return 0
}

// answer prints what file holds, or else text, as the SDK prints a value.
func answer(file, text string) int {
	if b, err := os.ReadFile(file); err == nil { //nolint:gosec // G304: a file of the test's project.
		text = string(b)
	}
	_, _ = fmt.Fprintln(os.Stdout, text)
	return 0
}

// setPath makes the test binary the only tool on PATH, as dotnet where the
// machine has one.
func setPath(t *testing.T, has bool) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if !has {
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	at := filepath.Join(dir, "dotnet")
	if runtime.GOOS == "windows" {
		at += ".exe"
	}
	if os.Symlink(self, at) == nil || os.Link(self, at) == nil {
		return
	}
	b, err := os.ReadFile(self) //nolint:gosec // G304: the test binary.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(at, b, 0o700); err != nil { //nolint:gosec // G306: a program.
		t.Fatal(err)
	}
}

// write writes files below dir, by slash-separated name.
func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		at := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(at), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(at, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// linked returns a module as the SDK links one: it imports the clock, the
// random source and the standard output of WASI 0.2 beside a Host Function.
func linked() string {
	g := ht.NewGuest("request_header_get")
	now := g.M.ImportFunc("wasi:clocks/monotonic-clock@0.2.0", "now", ht.Sig(nil, ht.I64))
	g.M.ImportFunc("wasi:random/random@0.2.0", "get-random-u64", ht.Sig(nil, ht.I64))
	g.M.ImportFunc("wasi:io/streams@0.2.0", "[method]output-stream.blocking-write-and-flush",
		ht.Sig(ht.Params(ht.I32, ht.I32, ht.I32, ht.I32)))
	g.M.Export(wasmlink.StackPointerExport, ht.KindGlobal, g.M.Global(ht.I32, true, 1<<15))
	g.M.ExportFunc(wasmlink.ReallocExport, g.Func(ht.Sig(ht.Params(ht.I32, ht.I32, ht.I32, ht.I32), ht.I32), nil, ht.Addr(ht.Scratch)))
	g.Phase("rz_on_request_headers", nil, ht.Call(now), ht.Op(ht.OpDrop), ht.I32Const(0))
	return string(g.Encode())
}

// newProject writes a project that builds on a platform of the compiler, with
// WASI SDK 29.0 as its tool. Under the race detector every dotnet would sleep
// for a second before it exits: here none does.
func newProject(t *testing.T) Project {
	t.Helper()
	dir, wasi := t.TempDir(), t.TempDir()
	write(t, wasi, map[string]string{"VERSION": "29.0\nwasi-libc: 0123456789ab\n"})
	write(t, dir, map[string]string{lockFile: "{}", linkedFile: linked()})
	env := append(os.Environ(), wasiSDKPath+"="+wasi, "GORACE=atexit_sleep_ms=0")
	return Project{Dir: dir, GOOS: "linux", GOARCH: "amd64", Environ: env, Stderr: &bytes.Buffer{}}
}

// output returns what the tools of a build of p printed.
func output(p Project) string { return p.Stderr.(*bytes.Buffer).String() }

// calls returns the calls of dotnet for p.
func calls(t *testing.T, p Project) []invocation {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(p.Dir, callsFile))
	if err != nil {
		t.Fatal(err)
	}
	var all []invocation
	for line := range strings.Lines(string(b)) {
		var c invocation
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		all = append(all, c)
	}
	return all
}

// exitCode returns the exit code err states, 0 for another error and for
// none.
func exitCode(err error) int {
	if exit, ok := errors.AsType[*command.ExitError](err); ok {
		return exit.Code
	}
	return 0
}

// TestBuild: the SDK restores what the lock file pins, no more, and publishes
// the project without leaving a program behind, and its module asks a Node for
// what the Plugin declares alone.
func TestBuild(t *testing.T) {
	setPath(t, true)
	const clock, random, logs = v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead, v1alpha1.CapabilityLogWrite
	headers := v1alpha1.CapabilityRequestHeadersRead
	for _, tc := range []struct {
		name           string
		declares, want []v1alpha1.Capability
	}{
		// The module has the import of a Host Function, which the check of
		// the module holds to the declared Capabilities.
		{name: "no Capability", want: []v1alpha1.Capability{headers}},
		{name: "clock.read", declares: []v1alpha1.Capability{clock, headers}, want: []v1alpha1.Capability{headers, clock}},
		{name: "random.read", declares: []v1alpha1.Capability{random, headers}, want: []v1alpha1.Capability{headers, random}},
		{name: "log.write", declares: []v1alpha1.Capability{logs, headers}, want: []v1alpha1.Capability{headers, logs}},
		{name: "all", declares: []v1alpha1.Capability{headers, clock, random, logs}, want: []v1alpha1.Capability{headers, logs, clock, random}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProject(t)
			p.Capabilities = tc.declares
			module, err := Build(t.Context(), p)
			if err != nil {
				t.Fatalf("Build: %v\n%s", err, output(p))
			}
			info, err := pluginhost.Inspect(module)
			if err != nil || !slices.Equal(info.Phases, []v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders}) || !slices.Equal(info.Capabilities, tc.want) {
				t.Errorf("the module states %+v (%v), want %v", info, err, tc.want)
			}
			if bytes.Contains(module, []byte("wasi:")) {
				t.Error("the module imports from WASI 0.2")
			}
			if out := output(p); out != "" {
				t.Errorf("Build printed %q", out)
			}
			var got []string
			for _, c := range calls(t, p) {
				got = append(got, strings.Join(c.Args, " "))
			}
			if want := []string{
				"--version",
				"restore --locked-mode --disable-build-servers",
				"msbuild -nologo -nodeReuse:false -getProperty:RuralzWasiSdkVersion",
				"publish --configuration Release --no-restore --disable-build-servers -p:RuralzModulePath=obj/ruralz/plugin.wasm",
			}; !slices.Equal(got, want) {
				t.Errorf("dotnet ran with\n%q\nwant\n%q", got, want)
			}
			again, err := Build(t.Context(), p)
			if err != nil || !bytes.Equal(again, module) {
				t.Errorf("a second build gives another module (%v)", err)
			}
		})
	}
}

// TestBuildEnvironment: every command of a build tells the .NET SDK to send no
// telemetry and, at its first use on a machine, to leave the author's PATH as it
// is and to make no certificate, whatever the author's environment says of it.
// The rest of that environment reaches the SDK, the WASI SDK by its absolute
// path.
func TestBuildEnvironment(t *testing.T) {
	setPath(t, true)
	p := newProject(t)
	wasi := lookup(p.Environ, wasiSDKPath)
	t.Chdir(filepath.Dir(wasi))
	p.Environ = append(p.Environ,
		"DOTNET_CLI_TELEMETRY_OPTOUT=0", "DOTNET_NOLOGO=0", "DOTNET_ADD_GLOBAL_TOOLS_TO_PATH=true", "DOTNET_GENERATE_ASPNET_CERTIFICATE=true",
		"DOTNET_CLI_WORKLOAD_UPDATE_NOTIFY_DISABLE=false",
		"NUGET_PACKAGES=/the/author's", wasiSDKPath+"="+filepath.Base(wasi))
	if _, err := Build(t.Context(), p); err != nil {
		t.Fatalf("Build: %v\n%s", err, output(p))
	}
	ran := calls(t, p)
	if len(ran) != 4 {
		t.Fatalf("dotnet ran %d times", len(ran))
	}
	for _, c := range ran {
		for name, want := range map[string]string{
			"DOTNET_CLI_TELEMETRY_OPTOUT":               "1",
			"DOTNET_NOLOGO":                             "1",
			"DOTNET_ADD_GLOBAL_TOOLS_TO_PATH":           "false",
			"DOTNET_GENERATE_ASPNET_CERTIFICATE":        "false",
			"DOTNET_CLI_WORKLOAD_UPDATE_NOTIFY_DISABLE": "true",
			"NUGET_PACKAGES":                            "/the/author's",
			"PATH":                                      os.Getenv("PATH"),
		} {
			if got := lookup(c.Environ, name); got != want {
				t.Errorf("dotnet %s has %s=%q, want %q", c.Args[0], name, got, want)
			}
		}
	}
	// The project's own directory is the working directory of the tools.
	got, err := os.Stat(lookup(ran[3].Environ, wasiSDKPath))
	if err != nil {
		t.Fatalf("dotnet publish has the WASI SDK in %q: %v", lookup(ran[3].Environ, wasiSDKPath), err)
	}
	if want, err := os.Stat(wasi); err != nil || !os.SameFile(got, want) || !filepath.IsAbs(lookup(ran[3].Environ, wasiSDKPath)) {
		t.Errorf("dotnet publish has the WASI SDK in %q, want %q", lookup(ran[3].Environ, wasiSDKPath), wasi)
	}

	t.Run("without one of its own", func(t *testing.T) {
		t.Setenv("RURALZ_TEST_OF_THE_ENVIRONMENT", "passed on")
		if got := lookup(environ(nil), "RURALZ_TEST_OF_THE_ENVIRONMENT"); got != "passed on" {
			t.Errorf("the SDK gets no environment of the process: %q", got)
		}
	})
}

// TestBuildRefuses: a tool that is missing or has another version exits 2 with
// what to install and where; a project that does not build fails with the
// SDK's reason on standard error.
func TestBuildRefuses(t *testing.T) {
	const (
		absent  = "\x00"
		sdk     = "https://dotnet.microsoft.com/download/dotnet/10.0"
		wasiSDK = "a C# Plugin builds with WASI SDK 29.0: install it from https://github.com/WebAssembly/wasi-sdk/releases/tag/wasi-sdk-29 and set WASI_SDK_PATH to its directory"
	)
	for _, tc := range []struct {
		name string
		// without leaves dotnet off PATH.
		without bool
		files   map[string]string
		// wasi is the VERSION file of the WASI SDK, the right one for none.
		wasi string
		// code is the exit code the error states, 0 for the caller's.
		code int
		want string
		// stderr is what the tools print.
		stderr string
	}{
		{
			name: "no .NET SDK", without: true, code: command.ExitNoResult,
			want: "dotnet is not on PATH: a C# Plugin builds with the .NET SDK 10.0.401: install it from " + sdk,
		},
		{
			name: "a .NET SDK that is not installed", files: map[string]string{"version-" + refusalFile: "Requested SDK version: 10.0.401\n"}, code: command.ExitNoResult,
			want:   "exit status 1): a C# Plugin builds with the one that its global.json pins, 10.0.401 in a new project: install it from " + sdk,
			stderr: "Requested SDK version: 10.0.401\n",
		},
		{
			name: "an older .NET SDK", files: map[string]string{versionFile: "10.0.310"}, code: command.ExitNoResult,
			want: "a C# Plugin builds with 10.0.401 or a later 10.0: pin one in its global.json, and install it from " + sdk,
		},
		{
			name: "no lock file", files: map[string]string{lockFile: absent}, code: command.ExitNoResult,
			want: " has no packages.lock.json, which pins the packages of a C# Plugin: dotnet restore --use-lock-file writes it",
		},
		{
			name: "a package with another digest", files: map[string]string{"restore-" + refusalFile: "error NU1403: Package content hash validation failed\n"},
			want: "the restore of its packages: exit status 1", stderr: "error NU1403: Package content hash validation failed\n",
		},
		{
			name: "a compiler that its feed has lost", files: map[string]string{"restore-" + refusalFile: "error NU1101: Unable to find package Microsoft.DotNet.ILCompiler.LLVM\n"},
			want:   "the restore of its packages: exit status 1: if the feed no longer has the compiler, take its packages from the copy: " + CopyGuide,
			stderr: "error NU1101: Unable to find package Microsoft.DotNet.ILCompiler.LLVM\n",
		},
		{
			name: "no reference to the PDK", files: map[string]string{wasiFile: ""}, code: command.ExitNoResult,
			want: " has no reference to the package Ruralz.Pdk, which a C# Plugin builds with",
		},
		{
			name: "a project that has no properties", files: map[string]string{"msbuild-" + refusalFile: "error MSB4025\n"},
			want: "exit status 1", stderr: "error MSB4025\n",
		},
		{name: "no WASI SDK", wasi: absent, code: command.ExitNoResult, want: "WASI_SDK_PATH is not set: " + wasiSDK},
		{name: "another directory", wasi: absent + absent, code: command.ExitNoResult, want: "WASI_SDK_PATH names no WASI SDK ("},
		{name: "an older WASI SDK", wasi: "25.0\n", code: command.ExitNoResult, want: "WASI_SDK_PATH names WASI SDK 25.0: " + wasiSDK},
		{name: "a WASI SDK without a version", wasi: "\n", code: command.ExitNoResult, want: "WASI_SDK_PATH names WASI SDK of no version: " + wasiSDK},
		{
			name: "a project that does not compile", files: map[string]string{"publish-" + refusalFile: "Plugin.cs(3,7): error CS0103\n"},
			want: "exit status 1", stderr: "Plugin.cs(3,7): error CS0103\n",
		},
		{
			name: "a project of another platform", files: map[string]string{linkedFile: absent, moduleFile: linked()},
			want: "the .NET SDK wrote no module, as it does for the RuntimeIdentifier wasi-wasm: ",
		},
		{name: "a module that is none", files: map[string]string{linkedFile: "\x00asm"}, want: "the module: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPath(t, !tc.without)
			p := newProject(t)
			for name, text := range tc.files {
				if text == absent {
					if err := os.Remove(filepath.Join(p.Dir, name)); err != nil {
						t.Fatal(err)
					}
					continue
				}
				write(t, p.Dir, map[string]string{name: text})
			}
			switch tc.wasi {
			case "":
			case absent:
				p.Environ = append(p.Environ, wasiSDKPath+"=")
			case absent + absent:
				p.Environ = append(p.Environ, wasiSDKPath+"="+t.TempDir())
			default:
				write(t, lookup(p.Environ, wasiSDKPath), map[string]string{"VERSION": tc.wasi})
			}
			_, err := Build(t.Context(), p)
			if err == nil || !strings.Contains(err.Error(), tc.want) || exitCode(err) != tc.code {
				t.Errorf("Build = %v (exit code %d), want %q (%d)", err, exitCode(err), tc.want, tc.code)
			}
			if got := output(p); got != tc.stderr {
				t.Errorf("the tools printed %q, want %q", got, tc.stderr)
			}
		})
	}
}

// TestCopyGuide: the documentation has the section that a restore which fails
// leads to.
func TestCopyGuide(t *testing.T) {
	file, anchor, _ := strings.Cut(strings.TrimPrefix(CopyGuide, "https://github.com/ravindu-rev/ruralz/blob/main/"), "#")
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", filepath.FromSlash(file))) //nolint:gosec // G304: a document of the repository.
	if err != nil {
		t.Fatal(err)
	}
	for _, heading := range regexp.MustCompile(`(?m)^#+ (.+)$`).FindAllStringSubmatch(string(b), -1) {
		if strings.ReplaceAll(strings.ToLower(heading[1]), " ", "-") == anchor {
			return
		}
	}
	t.Errorf("%s has no section #%s", file, anchor)
}

// TestBuildPlatforms: a build starts nothing on a platform that the compiler
// has no program for, and says so by its name.
func TestBuildPlatforms(t *testing.T) {
	setPath(t, true)
	for _, tc := range []struct{ goos, goarch, refused string }{
		{"windows", "amd64", ""},
		{"linux", "amd64", ""},
		{"linux", "arm64", ""},
		{"darwin", "arm64", "macOS"},
		{"darwin", "amd64", "macOS"},
		{"windows", "arm64", "windows/arm64"},
		{"linux", "riscv64", "linux/riscv64"},
		{"freebsd", "amd64", "freebsd/amd64"},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			p := newProject(t)
			p.GOOS, p.GOARCH = tc.goos, tc.goarch
			_, err := Build(t.Context(), p)
			if tc.refused == "" {
				if err != nil {
					t.Errorf("Build: %v\n%s", err, output(p))
				}
				return
			}
			want := "a C# Plugin does not build on " + tc.refused + ": its compiler, NativeAOT-LLVM, runs on Windows x64 and on Linux x64 and arm64"
			if err == nil || err.Error() != want || exitCode(err) != command.ExitNoResult {
				t.Errorf("Build = %v (exit code %d), want %q", err, exitCode(err), want)
			}
			if _, err := os.Stat(filepath.Join(p.Dir, callsFile)); err == nil {
				t.Error("dotnet ran")
			}
		})
	}
}

// TestBuildsWith: the PDK builds with its own .NET SDK and with a later one of
// .NET 10, whose C# compiler loads its source generator.
func TestBuildsWith(t *testing.T) {
	for version, want := range map[string]bool{
		"10.0.401": true, "10.0.405": true, "10.0.500": true, "10.0.1000": true, "10.0.500-preview.0.25555.1": true,
		"10.0.400": false, "10.0.310": false, "10.0.100": false, "10.1.401": false, "11.0.401": false, "9.0.500": false, "10.0.": false, "": false, "10.0.x": false,
	} {
		if got := buildsWith(version); got != want {
			t.Errorf("buildsWith(%q) = %v, want %v", version, got, want)
		}
	}
}

// TestPDKVersion reads the version that a lock file resolves.
func TestPDKVersion(t *testing.T) {
	for _, tc := range []struct{ name, lock, want, err string }{
		{
			name: "a project of ruralz plugin init", want: "0.3.1",
			lock: `{"version": 1, "dependencies": {"net10.0": {"Ruralz.Pdk": {"type": "Direct", "requested": "[0.3.1, )", "resolved": "0.3.1"}}, "net10.0/wasi-wasm": {"Microsoft.DotNet.ILCompiler.LLVM": {"resolved": "10.0.0"}}}}`,
		},
		{name: "an id in another case", want: "0.1.0", lock: `{"dependencies": {"net10.0": {"ruralz.pdk": {"resolved": "0.1.0"}}}}`},
		{name: "no PDK", lock: `{"dependencies": {"net10.0": {"Other": {"resolved": "1.0.0"}}}}`, err: "packages.lock.json resolves no Ruralz.Pdk"},
		{name: "no version", lock: `{"dependencies": {"net10.0": {"Ruralz.Pdk": {}}}}`, err: "packages.lock.json resolves no Ruralz.Pdk"},
		{name: "no JSON", lock: `{`, err: "packages.lock.json: unexpected end of JSON input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, map[string]string{lockFile: tc.lock})
			got, err := PDKVersion(dir)
			if got != tc.want || (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("PDKVersion = %q, %v; want %q, %q", got, err, tc.want, tc.err)
			}
		})
	}
	if _, err := PDKVersion(t.TempDir()); err == nil {
		t.Error("PDKVersion of a project without a lock file succeeded")
	}
}

// TestVersionsMatchTheSDK holds what ruralz plugin init pins to the PDK of this
// tree. releasekit holds the content hash to the package it builds.
func TestVersionsMatchTheSDK(t *testing.T) {
	sdk := filepath.Join("..", "..", "..", "..", "sdk", "dotnet")
	for _, tc := range []struct{ file, pattern, name, want string }{
		{"Directory.Build.props", `<Version>([^<]+)</Version>`, "Version", Version},
		{"global.json", `"version": "([^"]+)"`, "SDKVersion", SDKVersion},
		{"Ruralz.Pdk.nuspec", `<id>([^<]+)</id>`, "PDK", PDK},
	} {
		b, err := os.ReadFile(filepath.Join(sdk, tc.file)) //nolint:gosec // G304: a file of the repository.
		if err != nil {
			t.Fatal(err)
		}
		if m := regexp.MustCompile(tc.pattern).FindSubmatch(b); m == nil || string(m[1]) != tc.want {
			t.Errorf("sdk/dotnet/%s has %q, %s is %q", tc.file, m, tc.name, tc.want)
		}
	}
}
