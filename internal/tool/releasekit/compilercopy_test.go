// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// compilerFixture is a repository whose script pins small packages, and the
// directory into which the script has installed them.
type compilerFixture struct {
	t       *testing.T
	o       compilerCopyOptions
	pins    []pinnedPackage
	reviews map[string][]heldSoftware
}

// fixtureRuntimelab is the commit that the packages of a compilerFixture name.
const fixtureRuntimelab = "89abcdef0123456789abcdef0123456789abcdef"

// newCompilerFixture returns the fixture of the packages pins, whose digests it
// sets. None holds the software of others.
func newCompilerFixture(t *testing.T, pins ...pinnedPackage) *compilerFixture {
	t.Helper()
	fx := &compilerFixture{t: t, pins: pins, reviews: map[string][]heldSoftware{}}
	fx.o = compilerCopyOptions{root: t.TempDir(), packages: t.TempDir(), out: filepath.Join(t.TempDir(), "copy")}
	for i, p := range pins {
		fx.reviews[p.ID+"@"+p.Version] = nil
		fx.pack(i, nil)
	}
	return fx
}

// sampleCompiler are the packages of a compiler for two hosts, and one of
// nuget.org, whose version is another.
func sampleCompiler() []pinnedPackage {
	return []pinnedPackage{
		{Feed: "experimental", ID: compilerPackage, Version: "9.8.7-rc.1"},
		{Feed: "experimental", ID: "runtime.linux-x64." + compilerPackage, Version: "9.8.7-rc.1"},
		{Feed: "experimental", ID: "runtime.win-x64." + compilerPackage, Version: "9.8.7-rc.1"},
		{Feed: "nuget.org", ID: "microsoft.net.illink.tasks", Version: "9.8.6"},
	}
}

// members are the files of the i-th package. Its manifest is as NuGet writes
// one, with a byte order mark, the line ends of Windows and an id that is not
// in lower case.
func (fx *compilerFixture) members(i int) map[string]string {
	p := fx.pins[i]
	return map[string]string{
		p.ID + ".nuspec": strings.ReplaceAll("\uFEFF"+`<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://schemas.microsoft.com/packaging/2013/05/nuspec.xsd">
  <metadata>
    <id>`+strings.ToUpper(p.ID)+`</id>
    <version>`+p.Version+`</version>
    <license type="expression">MIT</license>
    <repository type="git" url="https://github.com/dotnet/runtimelab" commit="`+fixtureRuntimelab+`" />
  </metadata>
</package>
`, "\n", "\r\n"),
		"THIRD-PARTY-NOTICES.TXT":   "notices\n",
		"tools/" + p.ID + ".nuspec": "a file of the tools\n",
	}
}

// pack writes the i-th package with a change of its members, and pins it.
func (fx *compilerFixture) pack(i int, change func(members map[string]string)) {
	fx.t.Helper()
	members := fx.members(i)
	if change != nil {
		change(members)
	}
	var ms []member
	for _, name := range slices.Sorted(maps.Keys(members)) {
		ms = append(ms, member{Path: name, Data: []byte(members[name])})
	}
	fx.write(i, zipBytes(fx.t, ms...))
}

// write writes the file of the i-th package, and pins it.
func (fx *compilerFixture) write(i int, data []byte) {
	fx.t.Helper()
	fx.pins[i].SHA256 = sha256Hex(data)
	writeFile(fx.t, filepath.Join(fx.o.packages, fx.pins[i].fileName()), string(data))
	fx.script(fx.list())
}

// list is the script's list of the packages.
func (fx *compilerFixture) list() string {
	var b strings.Builder
	for _, p := range fx.pins {
		fmt.Fprintf(&b, "%s %s %s %s\n", p.Feed, p.ID, p.Version, p.SHA256)
	}
	return b.String()
}

// script writes the repository's script, whose list of packages is list.
func (fx *compilerFixture) script(list string) {
	fx.t.Helper()
	writeFile(fx.t, filepath.Join(fx.o.root, filepath.FromSlash(packagesScript)), "nuget_packages() {\n  cat <<'PACKAGES'\n"+list+"PACKAGES\n}\n")
}

// TestCompilerCopy: the copy holds every pinned package as it is, a text that
// says what they are, where each comes from and under which licenses, each
// license text once, and the checksums of all of these files. Its release is
// named after the version of the compiler.
func TestCompilerCopy(t *testing.T) {
	fx := newCompilerFixture(t, sampleCompiler()...)
	llvm := []heldSoftware{{
		Name: "LLVM", Version: "1.2.3", License: "Apache-2.0 WITH LLVM-exception", Source: "https://example.com/llvm",
		Texts: []string{"llvm/LICENSE.TXT", "llvm/COPYRIGHT.regex"},
	}}
	fx.reviews["runtime.linux-x64."+compilerPackage+"@9.8.7-rc.1"] = llvm
	fx.reviews["runtime.win-x64."+compilerPackage+"@9.8.7-rc.1"] = llvm
	fx.reviews["microsoft.net.illink.tasks@9.8.6"] = []heldSoftware{{Name: "Mono.Cecil", License: "MIT", Texts: []string{"cecil/LICENSE.txt"}}}
	tag, findings, err := runCompilerCopy(fx.o, fx.reviews)
	if tag != "dotnet-compiler-9.8.7-rc.1" || len(findings) > 0 || err != nil {
		t.Fatalf("the release %q, findings %q, %v", tag, findings, err)
	}

	names := []string{"README.md"}
	for _, p := range fx.pins {
		names = append(names, p.fileName())
		if !bytes.Equal(readBack(t, filepath.Join(fx.o.out, p.fileName())), readBack(t, filepath.Join(fx.o.packages, p.fileName()))) {
			t.Errorf("%s has other bytes than the package", p.fileName())
		}
	}
	slices.Sort(names)
	var sums strings.Builder
	for _, name := range names {
		sums.WriteString(sha256Hex(readBack(t, filepath.Join(fx.o.out, name))) + "  " + name + "\n")
	}
	if got := string(readBack(t, filepath.Join(fx.o.out, "SHA256SUMS"))); got != sums.String() {
		t.Errorf("SHA256SUMS holds\n%swant\n%s", got, sums.String())
	}
	if got, want := filesBelow(t, fx.o.out), slices.Sorted(slices.Values(append(names, "SHA256SUMS"))); !slices.Equal(got, want) {
		t.Errorf("the copy holds %q, want %q", got, want)
	}

	want := `# Copy of the C# compiler 9.8.7-rc.1

This is no release of [Ruralz](https://github.com/ravindu-rev/ruralz). It is a copy of the NuGet packages with which the .NET SDK compiles a C# Plugin, for the day when a feed no longer has one of them. Each package is the file of its feed, byte for byte, and ` + "`sha256sum --check SHA256SUMS`" + ` checks them all. [A copy of the compiler](https://github.com/ravindu-rev/ruralz/blob/main/docs/architecture/05-wasm-plugin-system.md#a-copy-of-the-compiler) says how a Plugin project takes its packages from here.

| Package | Feed | Source |
|---|---|---|
| ` + "`microsoft.dotnet.ilcompiler.llvm.9.8.7-rc.1.nupkg`" + ` | dotnet-experimental | [dotnet/runtimelab at 89abcdef0123](https://github.com/dotnet/runtimelab/tree/` + fixtureRuntimelab + `) |
| ` + "`runtime.linux-x64.microsoft.dotnet.ilcompiler.llvm.9.8.7-rc.1.nupkg`" + ` | dotnet-experimental | [dotnet/runtimelab at 89abcdef0123](https://github.com/dotnet/runtimelab/tree/` + fixtureRuntimelab + `) |
| ` + "`runtime.win-x64.microsoft.dotnet.ilcompiler.llvm.9.8.7-rc.1.nupkg`" + ` | dotnet-experimental | [dotnet/runtimelab at 89abcdef0123](https://github.com/dotnet/runtimelab/tree/` + fixtureRuntimelab + `) |
| ` + "`microsoft.net.illink.tasks.9.8.6.nupkg`" + ` | nuget.org | [dotnet/runtimelab at 89abcdef0123](https://github.com/dotnet/runtimelab/tree/` + fixtureRuntimelab + `) |

- dotnet-experimental: <https://pkgs.dev.azure.com/dnceng/public/_packaging/dotnet-experimental/nuget/v3/index.json>
- nuget.org: <https://api.nuget.org/v3/index.json>

## Licenses

Microsoft publishes the packages under the MIT license of .NET, and ` + "`THIRD-PARTY-NOTICES.TXT`" + ` in each of them has the notices of the software of others that it holds. The texts that the packages lack are below:

- .NET: MIT. It is in every package.
- LLVM 1.2.3: Apache-2.0 WITH LLVM-exception. It is in ` + "`runtime.linux-x64.microsoft.dotnet.ilcompiler.llvm` and `runtime.win-x64.microsoft.dotnet.ilcompiler.llvm`" + `, and its source is at <https://example.com/llvm>.
- Mono.Cecil: MIT. It is in ` + "`microsoft.net.illink.tasks`" + `.
`
	for _, text := range [][2]string{{".NET", "dotnet/LICENSE.TXT"}, {"LLVM", "llvm/LICENSE.TXT"}, {"LLVM", "llvm/COPYRIGHT.regex"}, {"Mono.Cecil", "cecil/LICENSE.txt"}} {
		license := strings.Trim(readRepo(t, "internal/tool/releasekit/licenses/"+text[1]), "\n")
		want += "\n<details>\n<summary>" + text[0] + ": " + filepath.Base(filepath.FromSlash(text[1])) + "</summary>\n\n```text\n" + license + "\n```\n\n</details>\n"
	}
	if got := string(readBack(t, filepath.Join(fx.o.out, "README.md"))); got != want {
		t.Errorf("the text of the copy is\n%s\nwant\n%s", got, want)
	}
}

// TestCompilerCopyFindings: a package that is not the pinned one, and one of
// which the text of the copy would not be true, are findings, each for the
// package it is about, and then there is no copy.
func TestCompilerCopyFindings(t *testing.T) {
	const host = "runtime.linux-x64." + compilerPackage
	// replace is a change of the manifest of the package host.
	replace := func(old, now string) func(fx *compilerFixture) {
		return func(fx *compilerFixture) {
			fx.pack(1, func(members map[string]string) {
				members[host+".nuspec"] = strings.Replace(members[host+".nuspec"], old, now, 1)
			})
		}
	}
	const repository = `<repository type="git" url="https://github.com/dotnet/runtimelab" commit="` + fixtureRuntimelab + `" />`
	for name, c := range map[string]struct {
		change func(fx *compilerFixture)
		want   []string
	}{
		"two that are not installed": {
			func(fx *compilerFixture) {
				for _, i := range []int{1, 3} {
					if err := os.Remove(filepath.Join(fx.o.packages, fx.pins[i].fileName())); err != nil {
						fx.t.Fatal(err)
					}
				}
			},
			[]string{" is not in PACKAGES: run scripts/install-tools.sh nuget-packages", "microsoft.net.illink.tasks.9.8.6.nupkg is not in PACKAGES: run scripts/install-tools.sh nuget-packages"},
		},
		"other bytes": {
			func(fx *compilerFixture) {
				writeFile(fx.t, filepath.Join(fx.o.packages, fx.pins[1].fileName()), "other bytes")
			},
			[]string{" has the SHA-256 " + sha256Hex([]byte("other bytes")) + ", and scripts/install-tools.sh pins PINNED"},
		},
		"another id":            {replace("<id>RUNTIME.LINUX-X64.", "<id>RUNTIME.LINUX-ARM64."), []string{" is RUNTIME.LINUX-ARM64.MICROSOFT.DOTNET.ILCOMPILER.LLVM 9.8.7-rc.1"}},
		"another version":       {replace("9.8.7-rc.1", "9.8.7-rc.2"), []string{" is RUNTIME.LINUX-X64.MICROSOFT.DOTNET.ILCOMPILER.LLVM 9.8.7-rc.2"}},
		"another license":       {replace(">MIT<", ">BSD-3-Clause<"), []string{` is under the license "BSD-3-Clause", and the text of the copy says MIT of every package`}},
		"no repository":         {replace(repository, ""), []string{" names no commit of a repository as its source"}},
		"no commit":             {replace(` commit="`+fixtureRuntimelab+`"`, ""), []string{" names no commit of a repository as its source"}},
		"a repository over SSH": {replace("https://github.com/dotnet/runtimelab", "git@github.com:dotnet/runtimelab"), []string{" names no commit of a repository as its source"}},
		"no notices": {
			func(fx *compilerFixture) {
				fx.pack(1, func(members map[string]string) { delete(members, "THIRD-PARTY-NOTICES.TXT") })
			},
			[]string{" has no THIRD-PARTY-NOTICES.TXT, where the text of the copy says that its notices are"},
		},
		"no review": {
			func(fx *compilerFixture) { delete(fx.reviews, host+"@9.8.7-rc.1") },
			[]string{" has no review: look which software of others it holds whose license text its THIRD-PARTY-NOTICES.TXT lacks, and add the version to compilerReviews"},
		},
		"no notices and no review": {
			func(fx *compilerFixture) {
				fx.pack(1, func(members map[string]string) { delete(members, "THIRD-PARTY-NOTICES.TXT") })
				delete(fx.reviews, host+"@9.8.7-rc.1")
			},
			[]string{" has no THIRD-PARTY-NOTICES.TXT, ", " has no review: "},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCompilerFixture(t, sampleCompiler()...)
			c.change(fx)
			tag, findings, err := runCompilerCopy(fx.o, fx.reviews)
			if tag != "" || err != nil || len(findings) != len(c.want) {
				t.Fatalf("the release %q, findings %q, %v; want %d findings", tag, findings, err, len(c.want))
			}
			for i, want := range c.want {
				want = strings.NewReplacer("PACKAGES", filepath.ToSlash(fx.o.packages), "PINNED", fx.pins[1].SHA256).Replace(want)
				if strings.HasPrefix(want, " ") {
					want = fx.pins[1].fileName() + want
				}
				if !strings.HasPrefix(findings[i], want) {
					t.Errorf("finding %q, want %q", findings[i], want)
				}
			}
			if _, err := os.Stat(fx.o.out); !os.IsNotExist(err) {
				t.Errorf("there is a copy all the same: %v", err)
			}
		})
	}
}

// TestCompilerCopyErrors: a script that the tool does not read, a file that is
// no package, a review whose license text is not there, and a directory that
// holds something already are errors.
func TestCompilerCopyErrors(t *testing.T) {
	const digest = " 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for name, c := range map[string]struct {
		change func(fx *compilerFixture)
		want   string
	}{
		"no script": {func(fx *compilerFixture) { fx.o.root = fx.t.TempDir() }, "install-tools.sh"},
		"no list": {
			func(fx *compilerFixture) {
				writeFile(fx.t, filepath.Join(fx.o.root, filepath.FromSlash(packagesScript)), "nuget_packages() { :; }\n")
			},
			"scripts/install-tools.sh lists no packages",
		},
		"a list without an end": {
			func(fx *compilerFixture) {
				writeFile(fx.t, filepath.Join(fx.o.root, filepath.FromSlash(packagesScript)), "nuget_packages() {\n  cat <<'PACKAGES'\nnuget.org a 1.0.0"+digest+"\n")
			},
			"scripts/install-tools.sh lists no packages",
		},
		"no digest":    {func(fx *compilerFixture) { fx.script("nuget.org a 1.0.0\n") }, `scripts/install-tools.sh lists "nuget.org a 1.0.0", not a feed, an id, a version and a SHA-256`},
		"another feed": {func(fx *compilerFixture) { fx.script("elsewhere a 1.0.0" + digest + "\n") }, "scripts/install-tools.sh takes a from elsewhere, a feed that packageFeeds does not know"},
		"no compiler":  {func(fx *compilerFixture) { fx.script("nuget.org a 1.0.0" + digest + "\n") }, "scripts/install-tools.sh lists no microsoft.dotnet.ilcompiler.llvm"},
		"no package":   {func(fx *compilerFixture) { fx.write(1, []byte("<html></html>")) }, ".9.8.7-rc.1.nupkg: zip: "},
		"no manifest": {func(fx *compilerFixture) {
			fx.pack(1, func(m map[string]string) { delete(m, fx.pins[1].ID+".nuspec") })
		}, ".nupkg: it has no manifest"},
		"two manifests": {func(fx *compilerFixture) { fx.pack(1, func(m map[string]string) { m["z.nuspec"] = "<package />" }) }, ".nuspec and z.nuspec"},
		"another manifest": {func(fx *compilerFixture) {
			fx.pack(1, func(m map[string]string) { m[fx.pins[1].ID+".nuspec"] = "id: a" })
		}, ".nuspec: EOF"},
		"no license text": {
			func(fx *compilerFixture) {
				fx.reviews[compilerPackage+"@9.8.7-rc.1"] = []heldSoftware{{Name: "zlib", Texts: []string{"zlib/LICENSE"}}}
			},
			"licenses/zlib/LICENSE",
		},
		"a filled directory": {func(fx *compilerFixture) { writeFile(fx.t, filepath.Join(fx.o.out, "x"), "x") }, "is not empty"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newCompilerFixture(t, sampleCompiler()...)
			c.change(fx)
			before := 0
			if name == "a filled directory" {
				before = 1
			}
			tag, findings, err := runCompilerCopy(fx.o, fx.reviews)
			if tag != "" || len(findings) > 0 || err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("the release %q, findings %q, err %v; want an error with %q", tag, findings, err, c.want)
			}
			if entries, err := os.ReadDir(fx.o.out); len(entries) != before {
				t.Errorf("there is a copy all the same: %v, %v", entries, err)
			}
		})
	}
}

// scriptPackages are the packages that the repository's script pins, and the
// version of the compiler among them.
func scriptPackages(t *testing.T) (pins []pinnedPackage, compiler string) {
	t.Helper()
	pins, err := pinnedPackages(repoRoot())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pins {
		if p.ID == compilerPackage {
			return pins, p.Version
		}
	}
	t.Fatalf("%s pins no %s", packagesScript, compilerPackage)
	return nil, ""
}

// TestCompilerCopyCommand: the subcommand writes the copy of the packages that
// the repository pins, says that the release is an owner's to make and under
// which tag, exits 1 on a finding and 2 without a flag.
func TestCompilerCopyCommand(t *testing.T) {
	pins, compiler := scriptPackages(t)
	fx := newCompilerFixture(t, pins...)
	copyInto := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"compiler-copy", "-C", fx.o.root}, args...), &stdout, &stderr, testEnv(nil, nil))
		return code, stdout.String(), stderr.String()
	}
	if code, stdout, stderr := copyInto("-packages", fx.o.packages, "-out", fx.o.out); code != 0 || stderr != "" ||
		stdout != "releasekit: wrote the copy of the compiler into "+filepath.ToSlash(fx.o.out)+" and uploaded nothing: the release dotnet-compiler-"+compiler+" of it is an owner's to make\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if got := len(filesBelow(t, fx.o.out)); got != len(pins)+2 {
		t.Errorf("the copy holds %d files, want the %d packages, the text and the checksums", got, len(pins))
	}
	if code, stdout, stderr := copyInto("-packages", t.TempDir(), "-out", filepath.Join(t.TempDir(), "copy")); code != 1 || stdout != "" ||
		!strings.Contains(stderr, pins[0].fileName()+" is not in ") || !strings.Contains(stderr, fmt.Sprintf("releasekit compiler-copy: %d finding(s)", len(pins))) {
		t.Errorf("without the packages: exit %d, stdout %q, stderr %q; want 1", code, stdout, stderr)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "releasekit compiler-copy: -packages is required"},
		{[]string{"-packages", fx.o.packages}, "releasekit compiler-copy: -out is required"},
		{[]string{"-packages", fx.o.packages, "-out", fx.o.out}, "is not empty"},
	} {
		if code, _, stderr := copyInto(c.args...); code != 2 || !strings.Contains(stderr, c.want) {
			t.Errorf("compiler-copy %q: exit %d, stderr %q; want 2 and %q", c.args, code, stderr, c.want)
		}
	}
}

// TestCompilerReviews: each package that the script pins has a review, no
// review is of another one, and each license text of the copy belongs to what a
// package holds.
func TestCompilerReviews(t *testing.T) {
	pins, _ := scriptPackages(t)
	var pinned []string
	for _, p := range pins {
		pinned = append(pinned, p.ID+"@"+p.Version)
	}
	slices.Sort(pinned)
	if got := slices.Sorted(maps.Keys(compilerReviews())); !slices.Equal(got, pinned) {
		t.Errorf("reviews of %q, and the script pins %q", got, pinned)
	}
	used := map[string]bool{"dotnet/LICENSE.TXT": true}
	for _, held := range compilerReviews() {
		for _, s := range held {
			for _, text := range s.Texts {
				used[text] = true
			}
		}
	}
	var kept []string
	if err := fs.WalkDir(compilerTexts, "licenses", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			kept = append(kept, strings.TrimPrefix(name, "licenses/"))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if want := slices.Sorted(maps.Keys(used)); !slices.Equal(kept, want) {
		t.Errorf("licenses/ holds %q, and the reviews need %q", kept, want)
	}
}

// TestCompilerPackages: the packages of the copy are those that the lock file of
// a new C# project names beside the PDK, at its versions, and each comes from the
// feed from which the project's nuget.config takes it. So a project builds from
// the copy, whose packages it knows by their content.
func TestCompilerPackages(t *testing.T) {
	pins, _ := scriptPackages(t)
	const scaffold = "internal/cli/plugin/scaffold/csharp/"
	var lock struct {
		Dependencies map[string]map[string]struct{ Resolved string }
	}
	if err := json.Unmarshal([]byte(readRepo(t, scaffold+"packages.lock.json.tmpl")), &lock); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, packages := range lock.Dependencies {
		for id, p := range packages {
			if id != csharpPDKPackage {
				want[strings.ToLower(id)] = p.Resolved
			}
		}
	}
	got := map[string]string{}
	for _, p := range pins {
		got[p.ID] = p.Version
	}
	if !maps.Equal(got, want) {
		t.Errorf("the script pins %q, and a new project locks %q", got, want)
	}

	var config struct {
		Sources []struct {
			Key   string `xml:"key,attr"`
			Value string `xml:"value,attr"`
		} `xml:"packageSources>add"`
		Mapping []struct {
			Key      string `xml:"key,attr"`
			Packages []struct {
				Pattern string `xml:"pattern,attr"`
			} `xml:"package"`
		} `xml:"packageSourceMapping>packageSource"`
	}
	if err := xml.Unmarshal([]byte(readRepo(t, scaffold+"nuget.config.tmpl")), &config); err != nil {
		t.Fatal(err)
	}
	urls, feeds := map[string]string{}, map[string]string{}
	for _, s := range config.Sources {
		urls[s.Key] = s.Value
	}
	for _, m := range config.Mapping {
		for _, p := range m.Packages {
			feeds[strings.ToLower(p.Pattern)] = m.Key
		}
	}
	for _, p := range pins {
		want, ok := feeds[p.ID]
		if !ok {
			want = feeds["*"]
		}
		if got := packageFeeds()[p.Feed]; got.Name != want || got.URL != urls[want] {
			t.Errorf("%s comes from %q, and a new project takes it from %q at %s", p.ID, got, want, urls[want])
		}
	}
}

// TestCompilerCopyIsNoRelease: the tag of a copy of the compiler names no release
// of Ruralz and none of the Go PDK, whether an owner made it with gh, which
// makes a lightweight tag, or annotated, and whether it is on a released commit,
// on one between two releases or the newest tag of all. The version due, a
// release that resumes, the notes and the versions of the PDKs follow the
// release tags alone.
func TestCompilerCopyIsNoRelease(t *testing.T) {
	const schema = "api/schema/ruralz/v1alpha1/authoring.schema.json"
	r := newPDKRepo(t)
	r.write(schema, schemaDoc(`"Gateway"`, `"GatewaySpec":{}`))
	first := r.commitAll("feat(config): add the schema")
	r.git("tag", "dotnet-compiler-9.0.0")
	r.wantNext("before the first release", "HEAD", "0.1.0", "", false, "release 0.1.0: a feature change since the first commit")

	r.git("tag", "-a", "-m", "Ruralz 0.1.0", "v0.1.0")
	r.git("tag", "-a", "-m", "Ruralz Go PDK 1.0.0", "sdk/go/v1.0.0")
	r.write(schema, schemaDoc(`"Gateway","Route"`, `"GatewaySpec":{}`))
	r.write("sdk/dotnet/src/Ruralz.Pdk/Host.cs", "// changed\n")
	r.commitAll("fix(gateway): keep the Host header")
	r.git("tag", "dotnet-compiler-10.0.0-rc.1.26357.1")
	r.commitAll("docs(data-plane): explain the Drain")
	r.git("tag", "-a", "-m", "Copy of the C# compiler 10.0.0", "dotnet-compiler-10.0.0")
	r.wantNext("a resumed release", first, "0.1.0", "", true, "v0.1.0 names "+short(first)+" already: its release resumes")
	r.wantNext("the next release", "HEAD", "0.1.1", "v0.1.0", false, "release 0.1.1: a fix, performance or dependency change since v0.1.0")
	r.refused("the PDKs", "HEAD", "the previous release v0.1.0 published another Ruralz.Pdk 1.0.0 than ")

	notes := filepath.Join(t.TempDir(), notesName)
	if err := runNotes(t.Context(), notesOptions{root: r.dir, version: "0.1.1", to: "HEAD", out: notes}, runGit); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"changes since `v0.1.0`", "**gateway:** keep the Host header", "`ruralz/v1alpha1`: Kind `Route` added."} {
		if got := string(readBack(t, notes)); !strings.Contains(got, want) {
			t.Errorf("the notes lack %q:\n%s", want, got)
		}
	}
}

// TestCompilerCopyRunbook: the documents name the copy by the tag that the
// script asks, and the runbook makes its release with every file that make
// dotnet-compiler-copy writes and with its text, without making it the latest
// release of Ruralz.
func TestCompilerCopyRunbook(t *testing.T) {
	_, compiler := scriptPackages(t)
	tag := compilerCopyTag(compiler)
	named := map[string]bool{}
	if err := filepath.WalkDir(filepath.Join(repoRoot(), "docs"), func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(name) != ".md" {
			return err
		}
		for _, got := range regexp.MustCompile("dotnet-compiler-[0-9][0-9A-Za-z.-]*").FindAllString(string(readBack(t, name)), -1) {
			named[filepath.Base(name)] = true
			if got != tag {
				t.Errorf("%s names the copy %s, and the script asks %s", name, got, tag)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const runbook = "04-release-versioning-and-compatibility.md"
	if !named[runbook] || !named["05-wasm-plugin-system.md"] {
		t.Errorf("the documents %q name the copy, and the runbook and the guide to it have to", slices.Sorted(maps.Keys(named)))
	}
	want := "`gh release create " + tag + ` dist/dotnet-compiler/* --repo ravindu-rev/ruralz --target main --latest=false --title "Copy of the C# compiler ` + compiler + `" --notes-file dist/dotnet-compiler/README.md` + "`"
	if text := readRepo(t, "docs/engineering/"+runbook); !strings.Contains(text, want) {
		t.Errorf("the runbook lacks %s", want)
	}
}
