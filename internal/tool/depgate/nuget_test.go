// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// compilerVersion and wasiVersion are the versions that the fixtures pin, which
// the reviews hold.
const (
	compilerVersion = "10.0.0-rc.1.26357.1"
	wasiVersion     = "29.0"
)

// depends is a dependency element of a .nuspec file.
func depends(id, version string) string {
	return fmt.Sprintf("<dependency id=%q version=%q include=\"All\" />", id, version)
}

// nugetTree returns the package directory of a NuGet PDK, Example.Pdk 1.2.0,
// with the given dependencies, WASI SDK and further or other files.
func nugetTree(t *testing.T, dependencies, wasiSDK string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"Example.Pdk.nuspec": `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://schemas.microsoft.com/packaging/2013/05/nuspec.xsd">
  <metadata><id>Example.Pdk</id><version>$version$</version><dependencies>` + dependencies + `</dependencies></metadata>
</package>
`,
		"Directory.Build.props":    "<Project>\n  <PropertyGroup><Version>1.2.0</Version></PropertyGroup>\n  <PropertyGroup><Nullable>enable</Nullable></PropertyGroup>\n</Project>\n",
		"build/Ruralz.Pdk.targets": "<Project><PropertyGroup><RuralzWasiSdkVersion>" + wasiSDK + "</RuralzWasiSdkVersion></PropertyGroup></Project>\n",
	})
	writeTree(t, dir, files)
	return dir
}

// pinned are the dependencies of a PDK on the reviewed compiler.
func pinned() string {
	return `<group targetFramework="net10.0">` +
		depends(compilerPackage, "["+compilerVersion+"]") +
		depends("runtime.linux-x64."+compilerPackage, "["+compilerVersion+"]") +
		depends("runtime.win-x64."+compilerPackage, "[ "+compilerVersion+" ]") + `</group>`
}

// TestAnalyzeNuGet: what a Plugin built with a NuGet PDK links are the
// components that the reviews of its pinned compiler and of its WASI SDK list,
// each with its texts, and the title is the version of the build file.
func TestAnalyzeNuGet(t *testing.T) {
	res, err := analyzeNuGet(nugetTree(t, pinned(), wasiVersion, nil), realPolicy(t, ecosystemNuGet),
		map[string][]bundledSoftware{compilerVersion: {{name: "runtime", version: "1.0.0", license: "MIT", source: "https://example.com/runtime", texts: "dotnet"}}},
		map[string][]bundledSoftware{wasiVersion: {{name: "libc", version: "2.0.0", license: "CC0-1.0", source: "https://example.com/libc", texts: "dlmalloc-c"}}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"libc 2.0.0", "runtime 1.0.0"}; len(res.findings) > 0 || res.title != "Example.Pdk 1.2.0" || !slices.Equal(components(res.crates), want) {
		t.Errorf("%s links %q with findings %q, want %q and none", res.title, components(res.crates), res.findings, want)
	}
	third := renderNuGetThirdParty(res)
	for _, want := range []string{
		"THIRD_PARTY_LICENSES for Example.Pdk 1.2.0\n",
		"\nComponents:\n  libc 2.0.0: CC0-1.0\n  runtime 1.0.0: MIT\n",
		"\nruntime 1.0.0\nLicense: MIT\nSource: https://example.com/runtime\n",
		"\nTHIRD-PARTY-NOTICES.TXT:\n\n.NET Runtime uses third-party libraries",
		"\nLICENSE:\n\nThis is a version (aka dlmalloc)",
	} {
		if !strings.Contains(third, want) {
			t.Errorf("THIRD_PARTY_LICENSES lacks %q", want)
		}
	}
	if got := renderNuGetNotice(res, repoNoticeText); got != repoNoticeText {
		t.Errorf("NOTICE without notices or elections = %q, want the repository NOTICE", got)
	}
	res.crates[0].Texts = append(res.crates[0].Texts, legalText{Rel: "NOTICE", Kind: kindNotice, Text: "Thanks.\n"})
	if got := renderNuGetNotice(res, repoNoticeText); !strings.Contains(got, "A Plugin built with Example.Pdk 1.2.0 includes third-party software;\n") || !strings.HasSuffix(got, "\nNOTICE:\n\nThanks.\n\n") {
		t.Errorf("NOTICE with a notice of a component:\n%s", got)
	}
}

// TestAnalyzeNuGetFindings: a package that brings more than its compiler, that
// leaves the version of the compiler open or that pins a version which nobody
// reviewed, of the compiler or of the WASI SDK, fails the gate, as does a
// component under a license that G2 does not admit.
func TestAnalyzeNuGetFindings(t *testing.T) {
	const title = "Example.Pdk 1.2.0: "
	host := "runtime.linux-x64." + compilerPackage
	nothingElse := " is not the compiler of a C# Plugin: the gate reviews what that compiler and the WASI SDK link, so the package depends on nothing else"
	noVersion := title + "pins no version of the compiler " + compilerPackage
	for name, tt := range map[string]struct {
		dependencies, wasiSDK string
		want                  []string
	}{
		"none":             {pinned(), wasiVersion, nil},
		"without a group":  {depends(compilerPackage, "["+compilerVersion+"]"), wasiVersion, nil},
		"names in capital": {depends(strings.ToUpper(compilerPackage), "["+compilerVersion+"]") + depends(strings.ToUpper(host), "["+compilerVersion+"]"), wasiVersion, nil},
		"no dependency":    {"", wasiVersion, []string{noVersion}},
		"another package": {
			pinned() + depends("Newtonsoft.Json", "[13.0.3]") + depends("runtime.native."+host, "["+compilerVersion+"]"), wasiVersion,
			[]string{title + "Newtonsoft.Json [13.0.3]:" + nothingElse, title + "runtime.native." + host + " [" + compilerVersion + "]:" + nothingElse},
		},
		"an open range of the compiler": {
			depends(compilerPackage, compilerVersion), wasiVersion,
			[]string{title + compilerPackage + " " + compilerVersion + ": is no exact version, [<version>]: a review holds for one version of the compiler", noVersion},
		},
		"ranges of a host": {
			depends(compilerPackage, "["+compilerVersion+"]") + depends(host, "["+compilerVersion+",)") + depends(host, "["+compilerVersion+", 11.0.0]"), wasiVersion,
			[]string{
				title + host + " [" + compilerVersion + ", 11.0.0]: is no exact version, [<version>]: a review holds for one version of the compiler",
				title + host + " [" + compilerVersion + ",): is no exact version, [<version>]: a review holds for one version of the compiler",
			},
		},
		"another version of a host": {
			depends(compilerPackage, "["+compilerVersion+"]") + depends(host, "[10.0.0]"), wasiVersion,
			[]string{title + host + " [10.0.0]: is of another version than the compiler, " + compilerVersion},
		},
		"a compiler without a review": {
			depends(compilerPackage, "[11.0.0]"), wasiVersion,
			[]string{title + compilerPackage + " 11.0.0: links its runtime and libraries into a Plugin; review the licenses of what it links and add the version to compilerLibraries (G2)"},
		},
		"a WASI SDK without a review": {
			pinned(), "30.0",
			[]string{title + "WASI SDK 30.0: links its C and C++ libraries into a Plugin; review the licenses of what it links and add the version to wasiLibraries (G2)"},
		},
	} {
		res, err := analyzeNuGet(nugetTree(t, tt.dependencies, tt.wasiSDK, nil), realPolicy(t, ecosystemNuGet), compilerLibraries(), wasiLibraries())
		if got := sortedUnique(res.findings); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: findings %q, %v; want %q", name, got, err, tt.want)
		}
	}

	res, err := analyzeNuGet(nugetTree(t, pinned(), wasiVersion, nil), realPolicy(t, ecosystemNuGet), compilerLibraries(),
		map[string][]bundledSoftware{wasiVersion: {{name: "readline", version: "8.2", license: "GPL-3.0-or-later", source: "https://example.com/readline.tar.gz"}}})
	if want := []string{title + "readline 8.2: license expression GPL-3.0-or-later does not resolve to the G2 list or the nuget addendum; not admitted: GPL-3.0-or-later (G2)"}; err != nil || !slices.Equal(res.findings, want) {
		t.Errorf("a component under the GPL: findings %q, %v; want %q", res.findings, err, want)
	}
}

// TestAnalyzeNuGetErrors: a package directory that the gate cannot read is an
// error, never a pass.
func TestAnalyzeNuGetErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		files map[string]string
		want  string
	}{
		"two manifests":           {map[string]string{"Other.nuspec": "<package/>"}, " holds 2 .nuspec files, want the one of the package"},
		"no XML":                  {map[string]string{"Example.Pdk.nuspec": "{}"}, "parsing "},
		"no name":                 {map[string]string{"Example.Pdk.nuspec": "<package><metadata/></package>"}, "Example.Pdk.nuspec names no package"},
		"no version":              {map[string]string{"Directory.Build.props": "<Project/>"}, "the Version of Directory.Build.props: it is not set once"},
		"an empty version":        {map[string]string{"Directory.Build.props": "<Project><PropertyGroup><Version> </Version></PropertyGroup></Project>"}, "the Version of Directory.Build.props: it is not set once"},
		"two versions":            {map[string]string{"Directory.Build.props": "<Project><PropertyGroup><Version>1.0.0</Version></PropertyGroup><PropertyGroup><Version>1.0.1</Version></PropertyGroup></Project>"}, "the Version of Directory.Build.props: it is not set once"},
		"no WASI SDK":             {map[string]string{"build/Ruralz.Pdk.targets": "<Project/>"}, "the RuralzWasiSdkVersion of build/Ruralz.Pdk.targets: it is not set once"},
		"a build file that is no": {map[string]string{"build/Ruralz.Pdk.targets": "<Project>"}, "parsing "},
	} {
		if _, err := analyzeNuGet(nugetTree(t, pinned(), wasiVersion, tt.files), realPolicy(t, ecosystemNuGet), compilerLibraries(), wasiLibraries()); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error containing %q", name, err, tt.want)
		}
	}
	if _, err := analyzeNuGet(t.TempDir(), realPolicy(t, ecosystemNuGet), nil, nil); err == nil || !strings.Contains(err.Error(), " holds 0 .nuspec files") {
		t.Errorf("an empty directory: %v", err)
	}
	for _, file := range []string{"Directory.Build.props", "build/Ruralz.Pdk.targets"} {
		dir := nugetTree(t, pinned(), wasiVersion, nil)
		if err := os.Remove(filepath.Join(dir, filepath.FromSlash(file))); err != nil {
			t.Fatal(err)
		}
		if _, err := analyzeNuGet(dir, realPolicy(t, ecosystemNuGet), compilerLibraries(), wasiLibraries()); err == nil || !strings.HasPrefix(err.Error(), "reading the NuGet package: ") {
			t.Errorf("without %s: %v", file, err)
		}
	}
	absent := map[string][]bundledSoftware{compilerVersion: {{name: "a", version: "1.0.0", license: "MIT", source: "s", texts: "absent"}}}
	if _, err := analyzeNuGet(nugetTree(t, pinned(), wasiVersion, nil), realPolicy(t, ecosystemNuGet), absent, wasiLibraries()); err == nil {
		t.Error("a review without its legal texts is no error")
	}
}

// TestRunMainNuGet runs depgate -nuget end to end: a pass writes the notices of
// the package or compares the committed ones, findings exit 1, and what cannot
// be read exits 2.
func TestRunMainNuGet(t *testing.T) {
	root := noticeRoot(t)
	depgate := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runMain(t.Context(), append([]string{"-C", root}, args...), nil, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	pdk := nugetTree(t, pinned(), wasiVersion, nil)
	const pass = "depgate: G2 passes over the 5 components that a Plugin built with Example.Pdk 1.2.0 links\n" //nolint:gosec // G101: a line of the report.
	if code, stdout, stderr := depgate("-nuget", pdk); code != 0 || stdout != pass {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	dir := filepath.Join(t.TempDir(), "notices")
	if code, stdout, stderr := depgate("-nuget", pdk, "-notices", dir); code != 0 || stdout != pass+"depgate: wrote THIRD_PARTY_LICENSES and NOTICE of Example.Pdk 1.2.0 under "+dir+"\n" {
		t.Fatalf("-notices: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, stdout, stderr := depgate("-nuget", pdk, "-check", dir); code != 0 || !strings.HasPrefix(stdout, pass) {
		t.Errorf("-check of what -notices wrote: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if err := os.WriteFile(filepath.Join(dir, thirdPartyName), []byte("THIRD_PARTY_LICENSES for Example.Pdk 1.1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := depgate("-nuget", pdk, "-check", dir); code != 1 || !strings.Contains(stderr, "/THIRD_PARTY_LICENSES is stale") {
		t.Errorf("-check of another version's: exit %d, stderr %q", code, stderr)
	}
	if code, stdout, stderr := depgate("-nuget", nugetTree(t, pinned(), "28.0", nil)); code != 1 || stdout != "" || !strings.HasPrefix(stderr, "Example.Pdk 1.2.0: WASI SDK 28.0: ") {
		t.Errorf("a WASI SDK without a review: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, _, stderr := depgate("-nuget", t.TempDir()); code != 2 || !strings.Contains(stderr, " holds 0 .nuspec files") {
		t.Errorf("no package: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := depgate("-nuget", pdk, "-gomod", "sdk/go"); code != 2 || !strings.HasPrefix(stderr, "depgate: -gomod and -nuget gate different artifacts; give one of them") {
		t.Errorf("-nuget with -gomod: exit %d, stderr %q", code, stderr)
	}
}

// TestCSharpPDKNotices holds the notices committed in sdk/dotnet, which the
// published NuGet package carries, to the package and the reviews of what it
// pins, as make supply-chain does.
func TestCSharpPDKNotices(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	dir := filepath.Join(root, "sdk", "dotnet")
	findings, summary, err := run(t.Context(), options{dir: root, nuget: dir, check: dir})
	if err != nil || len(findings) > 0 || len(summary) != 2 {
		t.Errorf("findings %q, summary %q, %v; run make generate", findings, summary, err)
	}
}
