// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// examplePDK is the module of the Go PDK the tests gate.
const examplePDK = "example.com/pdk"

// examplePackages are what the example PDK links: its own package, a
// standard library package and the given third-party packages.
func examplePackages(third ...goPackage) []goPackage {
	return append([]goPackage{
		{ImportPath: "unsafe", Standard: true},
		pkg(examplePDK+"/pdk", &goModule{Path: examplePDK, Dir: "pdk", Main: true}),
	}, third...)
}

// TestAnalyzeGoModule: the Go gates run over the packages a Go PDK links
// for wasip1/wasm: G2, G3, the MaxMind DB reader denylist and the test
// support denial, their findings naming the PDK; a listing without a
// package of the module itself is an error.
func TestAnalyzeGoModule(t *testing.T) {
	read := fakeFS(map[string][]legalText{
		"example.com/mit": lic(mitText), "example.com/gpl": lic(gplText),
		"golang.org/x/crypto": lic(bsdText), "github.com/oschwald/maxminddb-golang/v2": lic(iscText),
	})
	res, err := analyzeGoModule(examplePackages(pkg("example.com/mit/codec", mod("example.com/mit", "v1.2.0"))), read)
	if err != nil || len(res.findings) != 0 || res.title != examplePDK || len(res.modules) != 1 || res.modules[0].Path != "example.com/mit" {
		t.Errorf("a PDK with an MIT module = %+v, %v", res, err)
	}
	for name, c := range map[string]struct {
		pkg  goPackage
		want string
	}{
		"license": {pkg("example.com/gpl/x", mod("example.com/gpl", "v1.0.0")), "example.com/pdk wasip1/wasm: example.com/gpl: license GPL is not allowed (G2)"},
		"crypto":  {pkg("golang.org/x/crypto/blake2b", mod("golang.org/x/crypto", "v0.60.0")), "example.com/pdk wasip1/wasm: golang.org/x/crypto/blake2b: golang.org/x/crypto package off the FIPS delegation allowlist (G3)"},
		"reader":  {pkg("github.com/oschwald/maxminddb-golang/v2", mod("github.com/oschwald/maxminddb-golang/v2", "v2.0.0")), "example.com/pdk wasip1/wasm: github.com/oschwald/maxminddb-golang/v2: only ruralzd links the MaxMind DB reader"},
		"testing": {goPackage{ImportPath: "testing", Standard: true}, "example.com/pdk wasip1/wasm: testing: standard library test support is never linked into a binary"},
	} {
		res, err := analyzeGoModule(examplePackages(c.pkg), read)
		if err != nil || !slices.ContainsFunc(res.findings, func(f string) bool { return strings.HasPrefix(f, c.want) }) {
			t.Errorf("%s: findings %q, %v, want %q", name, res.findings, err, c.want)
		}
	}
	if _, err := analyzeGoModule([]goPackage{{ImportPath: "unsafe", Standard: true}}, read); err == nil {
		t.Error("a listing without the module's own packages is not an error")
	}
	if _, err := analyzeGoModule(examplePackages(pkg("broken", mod("broken", "v1.0.0"))), read); err == nil {
		t.Error("an unreadable module is not an error")
	}
}

// TestGoModuleNotices: a Go PDK's THIRD_PARTY_LICENSES names the module
// without a version, which its tag gives, and lists each linked module
// with its source and texts, or none; its NOTICE is the repository NOTICE
// and the linked modules' NOTICE texts.
func TestGoModuleNotices(t *testing.T) {
	res := goModuleResult{title: examplePDK, modules: []moduleNotice{{
		Path: "example.com/Codec", Version: "v1.2.0", IDs: []string{"MIT"},
		Texts: append(lic(mitText), legalText{Rel: "NOTICE", Kind: kindNotice, Text: "Codec\nCopyright 2026 Example Codec Authors\n"}),
	}}}
	golden(t, "go-pdk.THIRD_PARTY_LICENSES", renderModuleThirdParty(res))
	golden(t, "go-pdk.NOTICE", renderModuleNotice(res, repoNoticeText))
	bare := goModuleResult{title: examplePDK}
	if got := renderModuleNotice(bare, repoNoticeText); got != repoNoticeText {
		t.Errorf("NOTICE without linked modules = %q, want the repository NOTICE", got)
	}
	if got := renderModuleThirdParty(bare); !strings.HasSuffix(got, "Components:\n  None.\n") {
		t.Errorf("THIRD_PARTY_LICENSES without linked modules:\n%s", got)
	}
}

// goPDKModule writes a module without requirements, whose package main
// files are given, and returns its directory.
func goPDKModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pdk")
	files["go.mod"] = "module " + examplePDK + "\n\ngo 1.26\n"
	for name, text := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestRunMainGoModule runs depgate -gomod end to end through the go
// command: a pass writes the PDK package's notices, or compares the
// committed ones, whose missing and stale files are findings; a package
// built only for a Plugin's platform is gated; a directory that is no
// module is an error.
func TestRunMainGoModule(t *testing.T) {
	root := noticeRoot(t)
	pdk := goPDKModule(t, map[string]string{"pdk/pdk.go": "package pdk\n"})
	depgate := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runMain(t.Context(), append([]string{"-C", root}, args...), nil, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	clean := "depgate: G2 and G3 pass over the 0 third-party modules example.com/pdk links for wasip1/wasm\n"
	if code, stdout, stderr := depgate("-gomod", pdk); code != 0 || stdout != clean {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	code, _, stderr := depgate("-gomod", pdk, "-check", pdk)
	if missing := "THIRD_PARTY_LICENSES is missing: the published package carries it"; code != 1 || !strings.Contains(stderr, missing) || !strings.Contains(stderr, "/NOTICE is missing") {
		t.Errorf("without committed notices: exit %d, stderr %q", code, stderr)
	}
	dir := filepath.Join(t.TempDir(), "notices")
	if code, stdout, stderr := depgate("-gomod", pdk, "-notices", dir); code != 0 || stdout != clean+"depgate: wrote THIRD_PARTY_LICENSES and NOTICE of example.com/pdk under "+dir+"\n" {
		t.Fatalf("-notices: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, stdout, stderr := depgate("-gomod", pdk, "-check", dir); code != 0 || stdout != clean+"depgate: the committed THIRD_PARTY_LICENSES and NOTICE of example.com/pdk in "+dir+" are current\n" {
		t.Errorf("-check of what -notices wrote: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if err := os.WriteFile(filepath.Join(root, "NOTICE"), []byte(repoNoticeText+"More.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, stdout, stderr := depgate("-gomod", pdk, "-check", dir); code != 1 || stdout != "" || !strings.Contains(stderr, "/NOTICE is stale") || strings.Contains(stderr, "THIRD_PARTY_LICENSES is stale") {
		t.Errorf("-check after the repository NOTICE changed: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	wasm := goPDKModule(t, map[string]string{"pdk/pdk.go": "package pdk\n", "pdk/exports_wasm.go": "package pdk\n\nimport _ \"testing/iotest\"\n"})
	if code, _, stderr := depgate("-gomod", wasm); code != 1 || !strings.Contains(stderr, "example.com/pdk wasip1/wasm: testing/iotest: standard library test support") {
		t.Errorf("test support in a wasm file: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := depgate("-gomod", filepath.Join(t.TempDir(), "absent")); code != 2 || !strings.HasPrefix(stderr, "depgate: go list in ") {
		t.Errorf("no module: exit %d, stderr %q", code, stderr)
	}
}

// TestPDKNoticeErrors: an unreadable listing, notices directory or
// repository NOTICE is an error, never a pass.
func TestPDKNoticeErrors(t *testing.T) {
	list := func(context.Context, string) ([]goPackage, error) { return examplePackages(), nil }
	failing := func(context.Context, string) ([]goPackage, error) { return nil, errors.New("go list failed") }
	for name, o := range map[string]options{
		"list":               {gomod: "x", listModule: failing},
		"repository NOTICE":  {gomod: "x", listModule: list, dir: t.TempDir(), check: t.TempDir()},
		"no main package":    {gomod: "x", listModule: func(context.Context, string) ([]goPackage, error) { return nil, nil }},
		"notices not empty":  {gomod: "x", listModule: list, dir: noticeRoot(t), notices: noticeRoot(t)},
		"notice a directory": {gomod: "x", listModule: list, dir: noticeRoot(t), check: withDirectory(t, noticeName)},
	} {
		if findings, summary, err := run(t.Context(), o); err == nil || summary != nil {
			t.Errorf("%s: findings %q, summary %q, no error", name, findings, summary)
		}
	}
}

// withDirectory returns a directory holding a directory named name.
func withDirectory(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, name), 0o750); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestRunMainFlagsOfPDKs: the gated artifacts exclude each other, and
// -check needs a PDK and excludes -notices.
func TestRunMainFlagsOfPDKs(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-cargo", "-", "-gomod", "sdk/go"}, "depgate: -cargo and -gomod gate different artifacts; give one of them"},
		{[]string{"-cargo", "-", "-gomod", "sdk/go", "-pnpm", "-"}, "depgate: -cargo and -gomod and -pnpm gate different artifacts; give one of them"},
		{[]string{"-check", "sdk/go"}, "depgate: -check compares the committed notices of a PDK; give -gomod, -cargo or -nuget with it"},
		{[]string{"-check", "sdk/go", "-pnpm", "-"}, "depgate: -check compares the committed notices of a PDK; give -gomod, -cargo or -nuget with it"},
		{[]string{"-check", "sdk/go", "-gomod", "sdk/go", "-notices", "n"}, "depgate: -check compares the notices that -notices writes; give one of them"},
	} {
		var stderr bytes.Buffer
		if code := runMain(t.Context(), c.args, strings.NewReader(""), &bytes.Buffer{}, &stderr); code != 2 || !strings.HasPrefix(stderr.String(), c.want) {
			t.Errorf("runMain(%q) = %d, %q; want 2, %q", c.args, code, stderr.String(), c.want)
		}
	}
}

// TestRunMainCargoCheck: -check compares the notices committed beside a
// Rust PDK with what the gate writes from its cargo metadata output.
func TestRunMainCargoCheck(t *testing.T) {
	root, dir := noticeRoot(t), t.TempDir()
	for file, name := range map[string]string{thirdPartyName: "cargo-pdk.THIRD_PARTY_LICENSES", noticeName: "cargo-pdk.NOTICE"} {
		data, err := os.ReadFile(filepath.Join("testdata", name)) //nolint:gosec // A golden file of this package.
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
			t.Fatal(err)
		}
	}
	check := func() (int, string) {
		var stdout, stderr bytes.Buffer
		code := runMain(t.Context(), []string{"-C", root, "-cargo", "-", "-check", dir}, strings.NewReader(fixture(t, "cargo-pdk.json")), &stdout, &stderr)
		return code, stdout.String() + stderr.String()
	}
	if code, out := check(); code != 0 || !strings.Contains(out, "depgate: the committed THIRD_PARTY_LICENSES and NOTICE of example-pdk 0.1.0 in "+dir+" are current\n") {
		t.Errorf("current notices: exit %d, %q", code, out)
	}
	if err := os.WriteFile(filepath.Join(dir, thirdPartyName), []byte("THIRD_PARTY_LICENSES for example-pdk 0.0.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := check(); code != 1 || !strings.Contains(out, "/THIRD_PARTY_LICENSES is stale: it is not what the gate writes; `make generate` rewrites it") {
		t.Errorf("stale notices: exit %d, %q", code, out)
	}
}

// TestGoPDKPasses runs the gates on the real Go PDK and holds the notices
// committed in sdk/go, which Go modules fetch with the tag, to what the
// gate writes.
func TestGoPDKPasses(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	pdk := filepath.Join(root, "sdk", "go")
	var stdout, stderr bytes.Buffer
	if code := runMain(t.Context(), []string{"-C", root, "-gomod", pdk, "-check", pdk}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("depgate exit %d:\n%s", code, stderr.String())
	}
}

// TestRustPDKNotices holds the notices committed in sdk/rust, which the
// published crate carries, to the PDK's own version and Cargo.lock without
// running cargo, which make supply-chain does: they name the version of
// Cargo.toml, list only crates the lock file resolves, and with none are
// exactly what the gate writes.
func TestRustPDKNotices(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	read := func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // A file of the Rust PDK under test.
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	version := regexp.MustCompile(`(?m)^version = "([^"]+)"$`).FindStringSubmatch(read("sdk/rust/Cargo.toml"))
	if version == nil {
		t.Fatal("sdk/rust/Cargo.toml declares no version")
	}
	title := "ruralz-pdk " + version[1]
	locked := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^name = "([^"]+)"\nversion = "([^"]+)"$`).FindAllStringSubmatch(read("sdk/rust/Cargo.lock"), -1) {
		locked[m[1]+" "+m[2]] = true
	}
	if !locked[title] {
		t.Errorf("sdk/rust/Cargo.lock names no %s: run cargo in sdk/rust after a version change", title)
	}
	third, notice := read("sdk/rust/"+thirdPartyName), read("sdk/rust/"+noticeName)
	if !strings.HasPrefix(third, "THIRD_PARTY_LICENSES for "+title+"\n") {
		t.Errorf("sdk/rust/THIRD_PARTY_LICENSES is not for %s: run make generate", title)
	}
	_, list, _ := strings.Cut(third, "\nComponents:\n")
	list, _, _ = strings.Cut(list, "\n\n")
	for _, line := range strings.Split(strings.TrimSpace(list), "\n") {
		if component, _, ok := strings.Cut(strings.TrimSpace(line), ": "); ok && !locked[component] {
			t.Errorf("sdk/rust/THIRD_PARTY_LICENSES lists %s, which sdk/rust/Cargo.lock does not resolve", component)
		}
	}
	if len(locked) == 1 {
		res := cargoResult{title: title}
		if third != renderCrateThirdParty(res) || notice != renderCrateNotice(res, read("NOTICE")) {
			t.Error("the notices of sdk/rust are not what the gate writes for a PDK without dependencies: run make generate")
		}
	}
}
