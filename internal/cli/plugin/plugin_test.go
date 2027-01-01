// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// fixedNow is the time of the tests' invocations.
func fixedNow() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }

// result is one invocation's exit code and streams.
type result struct {
	code           int
	stdout, stderr string
}

// execute runs ruralz with args against the plugin noun's rows, with the
// environment env. Without a Clock in o it runs on a manually advanced one
// that nothing advances, so no Plugin limit of ruralz plugin test fires.
func execute(t *testing.T, o Options, env []string, args ...string) result {
	t.Helper()
	if o.Clock == nil {
		o.Clock = clocktest.New(fixedNow())
	}
	var out, errb bytes.Buffer
	sio := command.NewIO(&out, &errb, env, fixedNow, "linux")
	code := command.Execute(t.Context(), sio, "ruralz", Specs(o), args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// serving returns the Options of a build that serves every milestone up to a
// release, whose commands take the PDK languages of those.
func serving(release int) Options { return Options{Serves: milestone.Serving{Release: release}.Serves} }

// compileTo returns a Compile hook that "builds" every project into bin.
func compileTo(bin []byte) func(context.Context, command.IO, *Project) ([]byte, error) {
	return func(context.Context, command.IO, *Project) ([]byte, error) { return bin, nil }
}

// headerGuest sets x-plugin: yes in onRequestHeaders and logs "set".
func headerGuest() []byte {
	g := ht.NewGuest("request_header_set", "log")
	g.Phase("rz_on_request_headers", nil,
		ht.Check(g.Call("log", ht.I32Const(1), g.Str("set x-plugin")), 0),
		ht.Check(g.Call("request_header_set", g.Str("x-plugin"), g.Str("yes")), 0),
		ht.I32Const(0))
	return g.Encode()
}

// stateGuest answers 503 when its State Store read fails, else continues.
func stateGuest() []byte {
	g := ht.NewGuest("state_get", "response_send")
	g.Phase("rz_on_request_headers", nil,
		g.Call("state_get", g.Str("hits"), ht.I32Const(int32(ht.Scratch)), ht.I32Const(int32(ht.ScratchLen))),
		ht.I32Const(-5), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty),
		g.Call("response_send", ht.I32Const(503), g.Str("store down")), ht.Op(ht.OpDrop), ht.I32Const(1), ht.Op(ht.OpReturn),
		ht.End(),
		ht.I32Const(0))
	return g.Encode()
}

// writeProject writes a project of language with the plugin.yaml body
// and the case files, returning its directory.
func writeProject(t *testing.T, body string, cases map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ProjectFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	writeCases(t, dir, cases)
	return dir
}

// writeCases writes the case files of the project in dir.
func writeCases(t *testing.T, dir string, cases map[string]string) {
	t.Helper()
	for name, c := range cases {
		p := filepath.Join(dir, "tests", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// project is a plugin.yaml of the Phases and Capabilities given.
func project(phases, caps string) string {
	return "format: ruralz.plugin-project.v1\nname: demo\nlanguage: rust\nabi: ruralz.plugin.v1\nphases: " + phases + "\ncapabilities: " + caps + "\n"
}

// TestInit writes each language's scaffold, whose plugin.yaml loads and
// whose PDK pin is this CLI's: go.mod and the checksums of go.sum for Go,
// which build without go mod tidy, an exact requirement for Rust and
// TypeScript, which no newer package satisfies, with the releases of esbuild
// and TypeScript that the PDK is tested with, and for C# the digest of its
// package in the lock file and the .NET SDK that the PDK is built with.
func TestInit(t *testing.T) {
	const module = "github.com/ravindu-rev/ruralz/sdk/go "
	for _, tc := range []struct {
		language, pin, pinned string
	}{
		{language: "go", pin: "go.mod", pinned: "require " + module + GoPDKVersion + "\n"},
		{language: "go", pin: "go.sum", pinned: module + GoPDKVersion + " " + goPDKSum + "\n" + module + GoPDKVersion + "/go.mod " + goPDKModSum + "\n"},
		{language: "rust", pin: "Cargo.toml", pinned: `ruralz-pdk = { version = "=` + RustPDKVersion + `"`},
		{language: "typescript", pin: "package.json", pinned: `"dependencies": {
    "@ruralz/pdk": "` + TypeScriptPDKVersion + `"
  },
  "devDependencies": {
    "esbuild": "` + esbuildVersion + `",
    "typescript": "` + typescriptVersion + `"
  }`},
		{language: "csharp", pin: "geo-block.csproj", pinned: `<PackageReference Include="Ruralz.Pdk" Version="` + csharp.Version + `" />`},
		{language: "csharp", pin: "packages.lock.json", pinned: `"Ruralz.Pdk": {
        "type": "Direct",
        "requested": "[` + csharp.Version + `, )",
        "resolved": "` + csharp.Version + `",
        "contentHash": "` + csharp.ContentHash + `",`},
		{language: "csharp", pin: "global.json", pinned: `"version": "` + csharp.SDKVersion + `",
    "rollForward": "disable"`},
	} {
		t.Run(tc.language+" "+tc.pin, func(t *testing.T) {
			t.Chdir(t.TempDir())
			r := execute(t, serving(4), nil, "plugin", "init", "geo-block", "--language", tc.language)
			if r.code != command.ExitOK {
				t.Fatalf("init = %d, stderr %q", r.code, r.stderr)
			}
			for _, f := range []string{ProjectFile, tc.pin, "tests/plugin.yaml", ".gitignore"} {
				if !strings.Contains(r.stdout, "created geo-block/"+f+"\n") {
					t.Errorf("init did not report geo-block/%s:\n%s", f, r.stdout)
				}
			}
			pin, err := os.ReadFile(filepath.Join("geo-block", tc.pin))
			if err != nil || !strings.Contains(string(pin), tc.pinned) {
				t.Errorf("%s = %q, %v; want it to hold %q", tc.pin, pin, err, tc.pinned)
			}
			var errb bytes.Buffer
			p, err := serving(4).loadProject(t.Context(), command.NewIO(&bytes.Buffer{}, &errb, nil, fixedNow, "linux"), "geo-block")
			if err != nil || p.Name != "geo-block" || p.Language != tc.language {
				t.Fatalf("the scaffold's project = %+v, %v; stderr %q", p, err, errb.String())
			}
			if r := execute(t, serving(4), nil, "plugin", "init", "geo-block", "--language", tc.language); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "not empty") {
				t.Errorf("init into a written directory = %d %q, want 2", r.code, r.stderr)
			}
		})
	}
}

// TestInitRefuses: a NAME that is no RFC 1123 label, no --language, an
// unknown one and one of a later release, whose --help names it too.
func TestInitRefuses(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name string
		o    Options
		args []string
		want string
	}{
		{name: "a name with an underscore", o: serving(2), args: []string{"Geo_Block", "--language", "go"}, want: "RFC 1123"},
		{name: "no language", o: serving(2), args: []string{"geo"}, want: "--language is required: rust or go\n"},
		{name: "no language, M3 served", o: serving(3), args: []string{"geo"}, want: "--language is required: rust, go or typescript\n"},
		{name: "an unknown language", o: serving(2), args: []string{"geo", "--language", "java"}, want: "--language must be rust or go\n"},
		{name: "an unknown language, M3 served", o: serving(3), args: []string{"geo", "--language", "java"}, want: "--language must be rust, go or typescript\n"},
		{name: "typescript", o: serving(2), args: []string{"geo", "--language", "typescript"}, want: "--language typescript is Planned (M3) and not in this build\n"},
		{name: "csharp", o: serving(3), args: []string{"geo", "--language", "csharp"}, want: "--language csharp is Planned (M4: Traffic and Plugins) and not in this build\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := execute(t, tc.o, nil, append([]string{"plugin", "init"}, tc.args...)...)
			if r.code != command.ExitNoResult || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("init %q = %d %q, want 2 naming %q", tc.args, r.code, r.stderr, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		o     Options
		usage string
	}{
		{"the help of M2", serving(2), "The PDK language: rust or go (typescript Planned (M3), csharp Planned (M4: Traffic and Plugins))\n"},
		{"the help of M3", serving(3), "The PDK language: rust, go or typescript (csharp Planned (M4: Traffic and Plugins))\n"},
		{"the help of M4", serving(4), "The PDK language: rust, go, typescript or csharp (csharp is experimental)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if r := execute(t, tc.o, nil, "plugin", "init", "--help"); r.code != command.ExitOK || !strings.Contains(r.stdout, tc.usage) {
				t.Errorf("init --help = %d\n%s\nwant it to hold %q", r.code, r.stdout, tc.usage)
			}
		})
	}
}

// TestInitFolderThatCannotBeListed: whether a directory is empty is unknown
// when nobody may list it, so init refuses it and its files stay as they are.
func TestInitFolderThatCannotBeListed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("a mode keeps only a unix user other than root from listing a directory")
	}
	t.Chdir(t.TempDir())
	if err := os.Mkdir("geo-block", 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join("geo-block", ProjectFile)
	if err := os.WriteFile(file, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod("geo-block", 0o300); err != nil { //nolint:gosec // G302: the directory can be entered and not listed.
		t.Fatal(err)
	}
	r := execute(t, serving(4), nil, "plugin", "init", "geo-block", "--language", "go")
	if r.code != command.ExitNoResult || !strings.Contains(r.stderr, "ruralz plugin init: open geo-block: permission denied\n") {
		t.Errorf("init = %d %q, want 2 naming the directory", r.code, r.stderr)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "kept" { //nolint:gosec // G304: the test wrote it.
		t.Errorf("%s = %q, %v; want it kept", file, b, err)
	}
	if err := os.Chmod("geo-block", 0o700); err != nil { //nolint:gosec // G302: the test's folder is removed after it.
		t.Fatal(err)
	}
}

// TestBuildHelp: the help of build names the tool of each language that the
// build of the CLI serves, and no other.
func TestBuildHelp(t *testing.T) {
	for release := 2; release <= 4; release++ {
		r := execute(t, serving(release), nil, "plugin", "build", "--help")
		for word, since := range map[string]int{"tinygo": 2, "cargo": 2, "node": 3, "dotnet": 4, "experimental": 4} {
			if got, want := strings.Contains(r.stdout, word), release >= since; got != want {
				t.Errorf("build --help of M%d has the word %s: %t, want %t\n%s", release, word, got, want, r.stdout)
			}
		}
	}
}

// TestCSharpIsExperimental: init and build, and test and push with it, say on
// the standard error that the C# PDK is experimental and where it builds, and no
// other language has such a line.
func TestCSharpIsExperimental(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	const notice = "ruralz plugin: the C# PDK is experimental: its compiler, NativeAOT-LLVM, is an experiment of Microsoft that may change or end, and runs on Windows x64 and on Linux x64 and arm64\n"
	for _, language := range []string{LanguageGo, LanguageRust, LanguageTypeScript, LanguageCSharp} {
		for _, args := range [][]string{{"init", language, "--language", language}, {"build", language}, {"test", language}} {
			r := execute(t, serving(4), nil, append([]string{"plugin"}, args...)...)
			if got := strings.Count(r.stderr, notice); got != map[bool]int{true: 1}[language == LanguageCSharp] || strings.Contains(r.stdout, "experimental") {
				t.Errorf("%q says so %d times: %q", args, got, r.stderr)
			}
		}
	}
}

// TestCSharpBuildsOnNoMac: on macOS a build of a C# Plugin says that the
// compiler does not run there, whatever the machine has installed.
func TestCSharpBuildsOnNoMac(t *testing.T) {
	dir := writeProject(t, strings.Replace(project("[onRequestHeaders]", "[]"), "language: rust", "language: csharp", 1), nil)
	var out, errb bytes.Buffer
	code := command.Execute(t.Context(), command.NewIO(&out, &errb, nil, fixedNow, "darwin"), "ruralz", Specs(serving(4)), []string{"plugin", "build", dir})
	if want := "a C# Plugin does not build on macOS: its compiler, NativeAOT-LLVM, runs on Windows x64 and on Linux x64 and arm64"; code != command.ExitNoResult || !strings.Contains(errb.String(), want) {
		t.Errorf("build = %d %q, want 2 and %q", code, errb.String(), want)
	}
}

// TestCSharpScaffoldPins holds the compiler that a C# scaffold locks to the one
// that the PDK depends on, and the scaffold's package sources to the lock file:
// the feed that has the compiler serves its packages and no other.
func TestCSharpScaffoldPins(t *testing.T) {
	nuspec, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "dotnet", "Ruralz.Pdk.nuspec"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if r := execute(t, serving(4), nil, "plugin", "init", "x", "--language", "csharp"); r.code != command.ExitOK {
		t.Fatalf("init = %d %q", r.code, r.stderr)
	}
	depends := map[string]string{}
	for _, m := range regexp.MustCompile(`<dependency id="([^"]+)" version="([^"]+)"`).FindAllStringSubmatch(string(nuspec), -1) {
		depends[m[1]] = m[2]
	}
	data, err := os.ReadFile(filepath.Join("x", "packages.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		Dependencies map[string]map[string]struct {
			Resolved, ContentHash string
			Dependencies          map[string]string
		}
	}
	if err := json.Unmarshal(data, &lock); err != nil {
		t.Fatal(err)
	}
	if got := lock.Dependencies["net10.0"]["Ruralz.Pdk"].Dependencies; len(depends) == 0 || !maps.Equal(got, depends) {
		t.Errorf("the lock file has the PDK depend on %v, its package on %v", got, depends)
	}
	var compiler []string
	for framework, packages := range lock.Dependencies {
		for id, p := range packages {
			if p.Resolved == "" || len(p.ContentHash) != base64.StdEncoding.EncodedLen(64) {
				t.Errorf("%s of %s is at %q with the digest %q", id, framework, p.Resolved, p.ContentHash)
			}
			if !strings.HasSuffix(id, ".ILCompiler.LLVM") {
				continue
			}
			compiler = append(compiler, id)
			if want, ok := depends[id]; ok && want != "["+p.Resolved+"]" || p.Resolved != lock.Dependencies["net10.0"]["Microsoft.DotNet.ILCompiler.LLVM"].Resolved {
				t.Errorf("the lock file has %s at %s, the PDK needs %s", id, p.Resolved, want)
			}
		}
	}
	config, err := os.ReadFile(filepath.Join("x", "nuget.config"))
	if err != nil {
		t.Fatal(err)
	}
	_, mapping, ok := strings.Cut(string(config), `<packageSource key="dotnet-experimental">`)
	mapping, _, closed := strings.Cut(mapping, "</packageSource>")
	if !ok || !closed {
		t.Fatalf("nuget.config maps no package to the experimental feed:\n%s", config)
	}
	var served []string
	for _, m := range regexp.MustCompile(`<package pattern="([^"]+)" />`).FindAllStringSubmatch(mapping, -1) {
		served = append(served, m[1])
	}
	slices.Sort(compiler)
	if compiler = slices.Compact(compiler); !slices.Equal(served, compiler) {
		t.Errorf("the experimental feed serves %q, the lock file takes %q of the compiler", served, compiler)
	}
}

// TestPDKVersionsMatchTheSDK holds init's pins to the PDKs of this tree.
func TestPDKVersionsMatchTheSDK(t *testing.T) {
	goVersion, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "go", "pdk", "version.go"))
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`const Version = "([^"]+)"`).FindSubmatch(goVersion); m == nil || "v"+string(m[1]) != GoPDKVersion {
		t.Errorf("sdk/go/pdk.Version = %q, GoPDKVersion %s", m, GoPDKVersion)
	}
	cargo, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "rust", "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if m := regexp.MustCompile(`(?m)^version = "([^"]+)"`).FindSubmatch(cargo); m == nil || string(m[1]) != RustPDKVersion {
		t.Errorf("sdk/rust's version = %q, RustPDKVersion %s", m, RustPDKVersion)
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "typescript", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Version         string
		DevDependencies map[string]string
	}
	if err := json.Unmarshal(data, &pkg); err != nil || pkg.Version != TypeScriptPDKVersion {
		t.Errorf("sdk/typescript's version = %q (%v), TypeScriptPDKVersion %s", pkg.Version, err, TypeScriptPDKVersion)
	}
	if e, c := pkg.DevDependencies["esbuild"], pkg.DevDependencies["typescript"]; e != esbuildVersion || c != typescriptVersion {
		t.Errorf("sdk/typescript is tested with esbuild %q and typescript %q, a scaffold pins %s and %s", e, c, esbuildVersion, typescriptVersion)
	}
	toolchain, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "rust", "rust-toolchain.toml"))
	if err != nil || !strings.Contains(string(toolchain), `channel = "`+rustToolchain+`"`) {
		t.Errorf("sdk/rust/rust-toolchain.toml does not pin %s (%v)", rustToolchain, err)
	}
}

// TestTypeScriptPDKIsPrivateUntilItIsServed holds the npm package to the
// language: it is private, so that no release publishes it, exactly while a
// release does not serve TypeScript
// (docs/engineering/04-release-versioning-and-compatibility.md "Publishing
// the PDKs").
func TestTypeScriptPDKIsPrivateUntilItIsServed(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "typescript", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct{ Private bool }
	if err := json.Unmarshal(data, &pkg); err != nil {
		t.Fatal(err)
	}
	if ok, _ := (Options{Serves: milestone.Released().Serves}).serves(LanguageTypeScript); ok == pkg.Private {
		t.Errorf("a release serves TypeScript: %t; sdk/typescript/package.json is private: %t", ok, pkg.Private)
	}
}

// TestCSharpPDKIsPrivateUntilItIsServed holds the NuGet package to the
// language in the same way: IsPackable is false exactly while a release does not
// serve C#.
func TestCSharpPDKIsPrivateUntilItIsServed(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "sdk", "dotnet", "Directory.Build.props"))
	if err != nil {
		t.Fatal(err)
	}
	private := strings.Contains(string(data), "<IsPackable>false</IsPackable>")
	if ok, _ := (Options{Serves: milestone.Released().Serves}).serves(LanguageCSharp); ok == private {
		t.Errorf("a release serves C#: %t; sdk/dotnet/Directory.Build.props keeps its package private: %t", ok, private)
	}
}

// TestPDKSumsMatchTheSDK holds the checksums of init's go.sum to sdk/go,
// whose files at the tag sdk/go/<GoPDKVersion> are the module
// (docs/engineering/04-release-versioning-and-compatibility.md "Publishing
// the PDKs"): any change to the PDK, its tests and legal texts included,
// is another module, so it needs new checksums here and, once GoPDKVersion
// is published, a new version.
func TestPDKSumsMatchTheSDK(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := filepath.Join("..", "..", "..")
	out, err := exec.CommandContext(t.Context(), "git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "sdk/go").Output() //nolint:gosec // G204: git on this checkout.
	if err != nil {
		t.Skipf("no Git checkout, which names the module's files: %v", err)
	}
	files := map[string][]byte{}
	for _, file := range strings.Split(string(out), "\x00") {
		rel, ok := strings.CutPrefix(file, "sdk/go/")
		if !ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file))) //nolint:gosec // G304: a file Git lists in this checkout.
		if errors.Is(err, fs.ErrNotExist) {
			continue // Deleted, not yet committed.
		}
		if err != nil {
			t.Fatal(err)
		}
		files[rel] = data
	}
	// The h1 checksum hashes one line "<hex sha256>  <name>" per file, by
	// name.
	h1 := func(prefix string, names ...string) string {
		h := sha256.New()
		slices.Sort(names)
		for _, name := range names {
			_, _ = fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(files[name]), prefix+name)
		}
		return "h1:" + base64.StdEncoding.EncodeToString(h.Sum(nil))
	}
	sum := h1("github.com/ravindu-rev/ruralz/sdk/go@"+GoPDKVersion+"/", slices.Collect(maps.Keys(files))...)
	if modSum := h1("", "go.mod"); sum != goPDKSum || modSum != goPDKModSum {
		t.Errorf("sdk/go is another module than %s, whose checksums init writes; set in plugin.go\n\tgoPDKSum    = %q\n\tgoPDKModSum = %q\nand raise pdk.Version and GoPDKVersion when that version is published", GoPDKVersion, sum, modSum)
	}
}

// TestProjectProblems: every problem of plugin.yaml prints with its
// position and exits 2.
func TestProjectProblems(t *testing.T) {
	for _, tc := range []struct {
		name string
		// release is the milestone the build serves, M3 for 0.
		release    int
		body, want string
	}{
		{name: "an unknown field", body: project("[onRequestHeaders]", "[]") + "image: x\n", want: `7:1: unknown field "image"`},
		{name: "another abi", body: strings.Replace(project("[onRequestHeaders]", "[]"), "ruralz.plugin.v1", "proxy-wasm", 1), want: "4:6: abi proxy-wasm is Planned (M4: Traffic and Plugins)"},
		{name: "an unknown Phase", body: project("[onEverything]", "[]"), want: `"onEverything" is no Phase`},
		{name: "a Capability listed twice", body: project("[onRequestHeaders]", "[log.write, log.write]"), want: "Capability log.write is listed twice"},
		{name: "a language of a later release", body: strings.Replace(project("[onRequestHeaders]", "[]"), "language: rust", "language: csharp", 1), want: "3:11: language csharp is Planned (M4: Traffic and Plugins)"},
		{name: "an unknown language", body: strings.Replace(project("[onRequestHeaders]", "[]"), "language: rust", "language: java", 1), want: "3:11: language must be rust, go or typescript\n"},
		{name: "an unknown language, M2 served", release: 2, body: strings.Replace(project("[onRequestHeaders]", "[]"), "language: rust", "language: java", 1), want: "3:11: language must be rust or go\n"},
		{name: "a misplaced marker", body: project("[onRequestHeaders]", "[]") + "configSchema:\n  allOf:\n    - x-ruralz-secret: true\n", want: "configSchema:"},
		{name: "a schema that does not compile", body: project("[onRequestHeaders]", "[]") + "configSchema:\n  type: 7\n", want: "configSchema"},
		{name: "a negative timeout", body: project("[onRequestHeaders]", "[]") + "limits:\n  timeout: -5ms\n", want: "limits"},
		{name: "no phases", body: "format: ruralz.plugin-project.v1\nname: demo\nlanguage: go\nabi: ruralz.plugin.v1\n", want: "phases is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeProject(t, tc.body, nil)
			o := serving(cmp.Or(tc.release, 3))
			o.Compile = compileTo(headerGuest())
			r := execute(t, o, nil, "plugin", "build", dir)
			if r.code != command.ExitNoResult || !strings.Contains(r.stderr, filepath.Join(dir, ProjectFile)+":") || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("build = %d %q, want 2 naming %q at a position", r.code, r.stderr, tc.want)
			}
		})
	}
}

// TestBuild writes the module, prints what it states, and refuses one
// whose Phases or Capabilities the project does not declare.
func TestBuild(t *testing.T) {
	dir := writeProject(t, project("[onRequestHeaders]", "[request.headers.write, log.write]"), nil)
	o := Options{Compile: compileTo(headerGuest())}
	r := execute(t, o, nil, "plugin", "build", dir)
	if r.code != command.ExitOK {
		t.Fatalf("build = %d %q", r.code, r.stderr)
	}
	mod := filepath.ToSlash(filepath.Join(dir, "build", "demo.wasm"))
	if !strings.HasPrefix(r.stdout, mod+": ") || !strings.Contains(r.stdout, "phases: onRequestHeaders\ncapabilities: request.headers.write, log.write\n") {
		t.Errorf("build printed:\n%s", r.stdout)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "build", "demo.wasm")); err != nil || !bytes.Equal(b, headerGuest()) { //nolint:gosec // G304: the test's own project.
		t.Errorf("the module was not written: %v", err)
	}
	r = execute(t, o, nil, "plugin", "build", dir, "--output", "json")
	var got struct {
		Module, Digest string
		Size           int
		Phases         []string
		Capabilities   []string
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.Module != mod || !strings.HasPrefix(got.Digest, "sha256:") || got.Size != len(headerGuest()) || len(got.Phases) != 1 || len(got.Capabilities) != 2 {
		t.Errorf("build --output json = %q (%v)", r.stdout, err)
	}
	for _, tc := range []struct {
		name, body, want string
	}{
		{name: "a Capability not granted", body: project("[onRequestHeaders]", "[request.headers.write]"), want: "RZ-CFG-050"},
		{name: "a Phase the module does not export", body: project("[onRequestHeaders, onResponse]", "[request.headers.write, log.write]"), want: "RZ-CFG-028"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeProject(t, tc.body, nil)
			r := execute(t, o, nil, "plugin", "build", dir)
			if r.code != command.ExitNegative || !strings.Contains(r.stderr, tc.want) {
				t.Errorf("build = %d %q, want 1 naming %s", r.code, r.stderr, tc.want)
			}
		})
	}
	t.Run("a failing compile", func(t *testing.T) {
		failing := Options{Compile: func(context.Context, command.IO, *Project) ([]byte, error) { return nil, errors.New("exit status 1") }}
		if r := execute(t, failing, nil, "plugin", "build", dir); r.code != command.ExitNegative || !strings.Contains(r.stderr, "build of demo failed") {
			t.Errorf("build = %d %q, want 1", r.code, r.stderr)
		}
	})
	for language, want := range map[string]string{
		LanguageGo:         "tinygo is not on PATH: a Go Plugin builds with TinyGo",
		LanguageRust:       "cargo is not on PATH: a Rust Plugin builds with cargo",
		LanguageTypeScript: "node is not on PATH: a TypeScript Plugin builds with Node.js",
		LanguageCSharp:     "dotnet is not on PATH: a C# Plugin builds with the .NET SDK " + csharp.SDKVersion,
	} {
		t.Run("a missing "+language+" toolchain", func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			dir := writeProject(t, strings.Replace(project("[onRequestHeaders]", "[]"), "language: rust", "language: "+language, 1), nil)
			for _, verb := range []string{"build", "test"} {
				if verb == "test" {
					writeCases(t, dir, map[string]string{"x.yaml": "format: ruralz.plugintest.v1\nname: x\ncases:\n  - name: y\n    phases: [onRequestHeaders]\n    expect: {result: continue}\n"})
				}
				if r := execute(t, serving(4), nil, "plugin", verb, dir); r.code != command.ExitNoResult || !strings.Contains(r.stderr, want) {
					t.Errorf("%s = %d %q, want 2 naming %q", verb, r.code, r.stderr, want)
				}
			}
		})
	}
	t.Run("a language of a later release", func(t *testing.T) {
		older := serving(2)
		older.Compile = compileTo(headerGuest())
		dir := writeProject(t, strings.Replace(project("[onRequestHeaders]", "[]"), "language: rust", "language: typescript", 1), nil)
		if r := execute(t, older, nil, "plugin", "build", dir); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "language typescript is Planned (M3)") {
			t.Errorf("build = %d %q, want 2 naming the milestone", r.code, r.stderr)
		}
	})
}

// TestPluginTest runs the cases on the harness: passes and failures, the
// summary, JSON, case problems and a Plugin that does not activate.
func TestPluginTest(t *testing.T) {
	cases := `format: ruralz.plugintest.v1
name: demo
cases:
  - name: sets the header
    request: {method: GET, path: /a?b=1, headers: {x-plugin: client}}
    phases: [onRequestHeaders]
    expect:
      result: continue
      requestHeaders: {x-plugin: "yes", x-absent: null}
      logs: [set x-plugin]
  - name: expects the wrong value
    phases: [onRequestHeaders]
    expect:
      requestHeaders: {x-plugin: "no"}
`
	dir := writeProject(t, project("[onRequestHeaders]", "[request.headers.write, log.write]"), map[string]string{"plugin.yaml": cases})
	o := Options{Compile: compileTo(headerGuest())}
	r := execute(t, o, nil, "plugin", "test", dir)
	file := filepath.ToSlash(filepath.Join(dir, "tests", "plugin.yaml"))
	want := "PASS " + file + ": sets the header\nFAIL " + file + `: expects the wrong value: request header x-plugin "yes", want "no"` + "\n1/2 cases passed\n"
	if r.code != command.ExitNegative || r.stdout != want {
		t.Fatalf("test = %d\n%s\nwant 1 and\n%s\nstderr %q", r.code, r.stdout, want, r.stderr)
	}
	r = execute(t, o, nil, "plugin", "test", dir, "--output", "json")
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	var first struct {
		File, Name, Case string
		Passed           bool
		Failures         []string
	}
	if len(lines) != 2 || json.Unmarshal([]byte(lines[0]), &first) != nil || first.File != file || first.Name != "demo" || first.Case != "sets the header" || !first.Passed || first.Failures == nil {
		t.Errorf("test --output json = %q", r.stdout)
	}

	t.Run("case problems", func(t *testing.T) {
		bad := "format: ruralz.plugintest.v1\nname: bad\ncases:\n  - name: x\n    phases: [onNever]\n    expect: {result: maybe}\n    extra: 1\n"
		dir := writeProject(t, project("[onRequestHeaders]", "[request.headers.write, log.write]"), map[string]string{"bad.yaml": bad})
		r := execute(t, o, nil, "plugin", "test", dir)
		for _, w := range []string{`"onNever" is no Phase`, "result must be continue", `unknown field "extra"`} {
			if r.code != command.ExitNoResult || !strings.Contains(r.stderr, w) {
				t.Errorf("test = %d %q, want 2 naming %q", r.code, r.stderr, w)
			}
		}
	})
	t.Run("no case file", func(t *testing.T) {
		dir := writeProject(t, project("[onRequestHeaders]", "[request.headers.write, log.write]"), map[string]string{"other.yaml": "a: 1\n"})
		if r := execute(t, o, nil, "plugin", "test", dir); r.code != command.ExitNoResult || !strings.Contains(r.stderr, "no ruralz.plugintest.v1 case file") {
			t.Errorf("test = %d %q, want 2", r.code, r.stderr)
		}
	})
	t.Run("a Plugin that does not activate", func(t *testing.T) {
		c := "format: ruralz.plugintest.v1\nname: x\ncases:\n  - name: refused config\n    config: {unknown: 1}\n    phases: [onRequestHeaders]\n    expect: {result: continue}\n"
		body := project("[onRequestHeaders]", "[request.headers.write, log.write]") + "configSchema:\n  type: object\n  additionalProperties: false\n"
		dir := writeProject(t, body, map[string]string{"x.yaml": c})
		if r := execute(t, o, nil, "plugin", "test", dir); r.code != command.ExitNegative || !strings.Contains(r.stdout, "does not activate: RZ-CFG-021") {
			t.Errorf("test = %d %q %q, want 1 naming RZ-CFG-021", r.code, r.stdout, r.stderr)
		}
	})
}

// TestPluginTestGuestLog: when a Plugin does not activate, or the host fails
// its call, the case lists what the guest logged about it, each line on the
// case's own.
func TestPluginTestGuestLog(t *testing.T) {
	const (
		failing = "format: ruralz.plugintest.v1\nname: x\ncases:\n  - name: y\n    phases: [onRequestHeaders]\n    expect: {result: continue}\n"
		trapped = "format: ruralz.plugintest.v1\nname: x\ncases:\n  - name: y\n    phases: [onRequestHeaders]\n    expect: {result: cannotDecide, code: RZ-PLG-001}\n"
	)
	// guest logs a line that names where and traps in the Phase, or as it
	// takes its config.
	guest := func(where string) []byte {
		g := ht.NewGuest("log")
		trap := ht.Code(g.Call("log", ht.I32Const(3), g.Str(where+": boom\n    at line 3")), ht.Op(ht.OpDrop), ht.Op(ht.OpUnreachable))
		if where == "configure" {
			g.Configure(trap)
			trap = ht.I32Const(0)
		}
		g.Phase("rz_on_request_headers", nil, trap)
		return g.Encode()
	}
	for _, tc := range []struct {
		name, where, cases string
		code               int
		want               []string
	}{
		{
			name: "a trap as it takes its config", where: "configure", cases: failing, code: command.ExitNegative,
			want: []string{"the Plugin does not activate: RZ-CFG-051", `; the guest logged "configure: boom\n    at line 3"` + "\n0/1 cases passed\n"},
		},
		{
			name: "a trap in a Phase", where: "a Phase", cases: failing, code: command.ExitNegative,
			want: []string{`: y: result cannotDecide, want continue; the guest logged "a Phase: boom\n    at line 3"` + "\n0/1 cases passed\n"},
		},
		{name: "a trap the case expects", where: "a Phase", cases: trapped, want: []string{": y\n1/1 cases passed\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeProject(t, project("[onRequestHeaders]", "[log.write]"), map[string]string{"x.yaml": tc.cases})
			r := execute(t, Options{Compile: compileTo(guest(tc.where))}, nil, "plugin", "test", dir)
			if r.code != tc.code {
				t.Errorf("test = %d, want %d; stderr %q", r.code, tc.code, r.stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(r.stdout, want) {
					t.Errorf("test printed\n%s\nwant it to hold %q", r.stdout, want)
				}
			}
		})
	}
}

// TestPluginTestStateStore: a case's injected State Store failure, seeded
// keys and latency reach the guest, and a latency past the Gateway's
// default State Store timeout fails the call once that timeout passes on
// the command's clock, as on a Node.
func TestPluginTestStateStore(t *testing.T) {
	cases := `format: ruralz.plugintest.v1
name: state
cases:
  - name: answers 503 when the State Store fails
    state: {fail: [timeout]}
    phases: [onRequestHeaders]
    expect: {result: respond, response: {status: 503, body: store down}}
  - name: continues after a slow read of a seeded key
    state: {keys: {hits: 3}, latency: 1ms}
    time: 2026-01-02T03:04:05Z
    phases: [onRequestHeaders]
    expect: {result: continue}
  - name: answers 503 past the State Store timeout
    state: {latency: 60ms}
    phases: [onRequestHeaders]
    expect: {result: respond, response: {status: 503, body: store down}}
`
	dir := writeProject(t, project("[onRequestHeaders]", "[state.read, response.send]"), map[string]string{"state.yaml": cases})
	base := clocktest.New(fixedNow())
	done := make(chan result, 1)
	go func() {
		done <- execute(t, Options{Compile: compileTo(stateGuest()), Clock: base}, nil, "plugin", "test", dir)
	}()
	at := fixedNow()
	for _, wait := range []time.Duration{time.Millisecond, statestore.DefaultTimeout} {
		at = at.Add(wait)
		if err := base.BlockUntilDue(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		base.Set(at)
	}
	if r := <-done; r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "3/3 cases passed\n") {
		t.Errorf("state cases = %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// TestPDKVersionOfProjects reads the PDK version of a Go project's go.mod,
// a Rust project's Cargo.lock, a TypeScript project's packages and a C#
// project's packages.lock.json.
func TestPDKVersionOfProjects(t *testing.T) {
	for _, tc := range []struct {
		name, language, file, body, want string
	}{
		{name: "a require line", language: LanguageGo, file: "go.mod", body: "module x\n\nrequire github.com/ravindu-rev/ruralz/sdk/go v1.2.3 // pinned\n", want: "v1.2.3"},
		{name: "a require block", language: LanguageGo, file: "go.mod", body: "module x\n\nrequire (\n\texample.com/a v0.1.0\n\tgithub.com/ravindu-rev/ruralz/sdk/go v1.0.0\n)\n", want: "v1.0.0"},
		{name: "Cargo.lock", language: LanguageRust, file: "Cargo.lock", body: "version = 4\n\n[[package]]\nname = \"demo\"\nversion = \"0.1.0\"\n\n[[package]]\nname = \"ruralz-pdk\"\nversion = \"1.0.0\"\n", want: "1.0.0"},
		{name: "node_modules", language: LanguageTypeScript, file: "node_modules/@ruralz/pdk/package.json", body: `{"name": "@ruralz/pdk", "version": "1.4.0"}`, want: "1.4.0"},
		{name: "packages.lock.json", language: LanguageCSharp, file: "packages.lock.json", body: `{"dependencies": {"net10.0": {"Ruralz.Pdk": {"resolved": "0.2.0"}}}}`, want: "0.2.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(dir, filepath.FromSlash(tc.file))
			if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := pdkVersion(&Project{Dir: dir, Language: tc.language})
			if err != nil || got != tc.want {
				t.Errorf("pdkVersion = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := pdkVersion(&Project{Dir: t.TempDir(), Language: LanguageGo}); err == nil {
		t.Error("pdkVersion without go.mod succeeded")
	}
}
