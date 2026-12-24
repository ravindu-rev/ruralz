// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// pdkRepo is a Git repository holding both PDKs.
type pdkRepo struct{ *repo }

// newPDKRepo returns a repository whose first commit holds both PDKs at
// version 1.0.0.
func newPDKRepo(t *testing.T) pdkRepo {
	t.Helper()
	r := pdkRepo{newRepo(t)}
	r.goPDK("1.0.0", goPDKModule)
	r.write("sdk/go/pdk/pdk.go", "package pdk\n")
	r.rustPDK("1.0.0")
	r.write("sdk/rust/Cargo.lock", "version = 4\n\n[[package]]\nname = \"ruralz-pdk\"\nversion = \"1.0.0\"\n")
	r.write("sdk/rust/rust-toolchain.toml", "[toolchain]\nchannel = \"1.100.1\"\n")
	r.write("sdk/rust/src/lib.rs", "#![no_std]\n")
	for _, name := range pdkLegalFiles() {
		r.write("sdk/go/"+name, name+"\n")
		r.write("sdk/rust/"+name, name+"\n")
	}
	r.commitAll("feat(sdk): add the PDKs")
	return r
}

func (r pdkRepo) write(rel, text string) {
	r.t.Helper()
	writeFile(r.t, filepath.Join(r.dir, filepath.FromSlash(rel)), text)
}

// goPDK writes the Go PDK's version and module path.
func (r pdkRepo) goPDK(version, module string) {
	r.t.Helper()
	r.write(goPDKVersionFile, "package pdk\n\nconst Version = \""+version+"\"\n")
	r.write("sdk/go/go.mod", "module "+module+"\n\ngo 1.26\n")
}

// rustPDK writes the crate's manifest.
func (r pdkRepo) rustPDK(version string) {
	r.t.Helper()
	r.write(rustPDKManifest, "[package]\nname = \"ruralz-pdk\"\nversion = \""+version+"\"\n")
}

// commitAll commits the working tree and returns the commit.
func (r pdkRepo) commitAll(message string) string {
	r.t.Helper()
	r.git("add", "--all")
	return r.commit(message)
}

// plan runs the PDK decision for ref.
func (r pdkRepo) plan(ref string) (pdkNextResult, error) {
	r.t.Helper()
	return runPDKNext(r.t.Context(), pdkNextOptions{root: r.dir, to: ref}, runGit)
}

// want checks the decision for ref: the Go PDK tag to push, empty for
// none, whether the Rust PDK is due, and texts of the explanation.
func (r pdkRepo) want(name, ref, goTag string, rustDue bool, texts ...string) {
	r.t.Helper()
	got, err := r.plan(ref)
	if err != nil {
		r.t.Errorf("%s: %v", name, err)
		return
	}
	if got.goTag() != goTag || got.Rust.Due != rustDue {
		r.t.Errorf("%s: Go PDK tag %q, Rust PDK due %t; want %q, %t\n%s", name, got.goTag(), got.Rust.Due, goTag, rustDue, got)
	}
	for _, text := range texts {
		if !strings.Contains(got.String(), text) {
			r.t.Errorf("%s: %q lacks %q", name, got, text)
		}
	}
}

// refused checks that the decision for ref is the findings want, each by a
// part of its text.
func (r pdkRepo) refused(name, ref string, want ...string) {
	r.t.Helper()
	_, err := r.plan(ref)
	var fe *findingsError
	if !errors.As(err, &fe) || len(fe.findings) != len(want) {
		r.t.Errorf("%s: err %v, want %d findings", name, err, len(want))
		return
	}
	for i, w := range want {
		if !strings.Contains(fe.findings[i], w) {
			r.t.Errorf("%s: finding %q lacks %q", name, fe.findings[i], w)
		}
	}
}

// TestPDKVersions: each PDK's version has one source, the constant Version
// of sdk/go/pdk/version.go and the package version of
// sdk/rust/Cargo.toml.
func TestPDKVersions(t *testing.T) {
	for name, c := range map[string]struct {
		read       func([]byte) (string, error)
		text, want string
	}{
		"Go":                     {goPDKVersion, "package pdk\n\n// Version is it.\nconst Version = \"1.2.3\"\n", "1.2.3"},
		"Go in a group":          {goPDKVersion, "package pdk\n\nconst (\n\tLevel = 1\n\tVersion = \"1.2.3\"\n)\n", "1.2.3"},
		"Go without it":          {goPDKVersion, "package pdk\n\nconst Level = \"1.2.3\"\n", ""},
		"Go variable":            {goPDKVersion, "package pdk\n\nvar Version = \"1.2.3\"\n", ""},
		"Go number":              {goPDKVersion, "package pdk\n\nconst Version = 123\n", ""},
		"no Go":                  {goPDKVersion, "Version = 1", ""},
		"Rust":                   {rustPDKVersion, "# version = \"9.9.9\"\n[package]\nname = \"ruralz-pdk\"\nversion = \"1.2.3\" # the version\n\n[dependencies]\nversion = \"2\"\n", "1.2.3"},
		"Rust of another crate":  {rustPDKVersion, "[package]\nname = \"other\"\nversion = \"1.2.3\"\n", ""},
		"Rust without a version": {rustPDKVersion, "[package]\nname = \"ruralz-pdk\"\n[dependencies.version]\nversion = \"1\"\n", ""},
		"Rust workspace version": {rustPDKVersion, "[package]\nname = \"ruralz-pdk\"\nversion.workspace = true\n", ""},
	} {
		got, err := c.read([]byte(c.text))
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%s: %q, %v; want %q", name, got, err, c.want)
		}
	}
	for v, want := range map[releaseVersion]string{
		{1, 4, 0}: "github.com/ravindu-rev/ruralz/sdk/go",
		{2, 0, 0}: "github.com/ravindu-rev/ruralz/sdk/go/v2",
	} {
		if got := goPDKModuleAt(v); got != want {
			t.Errorf("goPDKModuleAt(%s) = %s, want %s", v, got, want)
		}
	}
}

// TestTOMLTables reads the tables, basic strings and comments of a
// manifest and a lock file.
func TestTOMLTables(t *testing.T) {
	tables := tomlTables([]byte("version = 4\r\n[package] # it\nname = \"a\\\"b\" # name\nedition = '2024'\nkeywords = [\n    \"[x]\",\n]\n" +
		"[target.'cfg(unix)'.dependencies.x]\npath = \"../x\"\n[[package]]\n\"name\" = \"c\"\n"))
	var names []string
	for _, tb := range tables {
		names = append(names, tb.name)
	}
	if want := []string{"", "package", "target.'cfg(unix)'.dependencies.x", "package"}; !slices.Equal(names, want) {
		t.Fatalf("tables %q, want %q", names, want)
	}
	if got := tables[1].text("name"); got != `a"b` {
		t.Errorf("name = %q", got)
	}
	if got := tables[1].text("edition"); got != "" {
		t.Errorf("a literal string reads as the basic string %q", got)
	}
	if tables[2].text("path") != "../x" || tables[3].text("name") != "c" || tables[0].values["version"] != "4" {
		t.Errorf("tables = %+v", tables)
	}
}

// TestGoPDKDecision: the tags sdk/go/vX.Y.Z decide what the release of a
// commit publishes: a version no tag names is due, on the commit's own
// tag and later ones it is published, and the product's tags count for
// nothing.
func TestGoPDKDecision(t *testing.T) {
	r := newPDKRepo(t)
	first := r.git("rev-parse", "HEAD")
	r.git("tag", "v0.1.0")
	r.want("first version", "HEAD", "sdk/go/v1.0.0", true, "Go PDK 1.0.0: sdk/go/v1.0.0 is due", "Rust PDK 1.0.0: no earlier release published it")
	r.git("tag", "-a", "-m", "Go PDK 1.0.0", "sdk/go/v1.0.0")
	r.want("a resumed release", "HEAD", "", true, "Go PDK 1.0.0: sdk/go/v1.0.0 publishes it already")

	r.write("README.md", "Ruralz\n")
	r.commitAll("docs: add the README")
	r.want("an unchanged PDK", "HEAD", "", false, "sdk/go/v1.0.0 publishes it already", "the previous release v0.1.0 published it")

	r.goPDK("1.1.0", goPDKModule)
	r.write("sdk/go/pdk/kv.go", "package pdk\n")
	raised := r.commitAll("feat(sdk): add the key-value calls")
	r.want("a raised version", "HEAD", "sdk/go/v1.1.0", false, "Go PDK 1.1.0: sdk/go/v1.1.0 is due")
	r.write("sdk/go/pdk/kv_test.go", "package pdk\n")
	later := r.commitAll("test(sdk): cover the key-value calls")
	r.want("a change before the version is published", "HEAD", "sdk/go/v1.1.0", false)

	// The later commit's release tags the version first: the earlier
	// commit's release would pin another module under it.
	r.git("tag", "sdk/go/v1.1.0", later)
	r.refused("a version a later commit published with other files", raised,
		"sdk/go/v1.1.0 publishes another sdk/go than "+short(raised)+" holds (sdk/go/pdk/kv_test.go): the release of this commit would pin a Go PDK that no tag publishes")
	r.want("a version below a later one, whose release resumes", first, "", true, "sdk/go/v1.0.0 publishes it already")
	r.git("tag", "-d", "sdk/go/v1.0.0")
	r.want("a version whose release resumes after a later version", first, "sdk/go/v1.0.0", true)

	r.write("README.md", "Ruralz Gateway\n")
	last := r.commitAll("docs: name the gateway")
	r.git("tag", "-d", "sdk/go/v1.1.0")
	r.git("tag", "sdk/go/v1.1.0", last)
	r.want("a version a later commit published with the same files", later, "", false, "sdk/go/v1.1.0, of a later commit, publishes it already")
}

// TestGoPDKRefusals: a changed module under a published version, a version
// below a published one, one that is no X.Y.Z, a module path of another
// major and a tag on an unrelated commit stop the run.
func TestGoPDKRefusals(t *testing.T) {
	r := newPDKRepo(t)
	base := r.git("rev-parse", "HEAD")
	r.git("tag", "sdk/go/v1.0.0")
	for _, name := range []string{"a", "b", "c", "d"} {
		r.write("sdk/go/pdk/"+name+".go", "package pdk\n")
	}
	r.commitAll("feat(sdk): add calls")
	r.refused("a change without a new version", "HEAD",
		"holds (sdk/go/pdk/a.go, sdk/go/pdk/b.go, sdk/go/pdk/c.go and 1 more): raise Version in sdk/go/pdk/version.go")
	r.goPDK("0.9.0", goPDKModule)
	r.commitAll("fix(sdk): lower the version")
	r.refused("a version below the published one", "HEAD", "sdk/go/pdk/version.go: version 0.9.0 is below the published sdk/go/v1.0.0: a PDK's version only rises")
	r.goPDK("1.1.0-rc.1", goPDKModule)
	r.commitAll("feat(sdk): try a pre-release")
	r.refused("a pre-release", "HEAD", `sdk/go/pdk/version.go: version "1.1.0-rc.1" is not X.Y.Z`)
	r.goPDK("2.0.0", goPDKModule)
	r.commitAll("feat(sdk)!: change the calls")
	r.refused("a major without its module path", "HEAD", "sdk/go/go.mod: module github.com/ravindu-rev/ruralz/sdk/go, but version 2.0.0 of sdk/go/pdk/version.go needs module github.com/ravindu-rev/ruralz/sdk/go/v2")
	r.goPDK("2.0.0", goPDKModule+"/v2")
	due := r.commitAll("fix(sdk): name the module of major 2")
	r.want("a major with its module path", "HEAD", "sdk/go/v2.0.0", true)

	r.git("checkout", "--quiet", "--detach", base)
	side := r.commit("docs: a commit off main")
	r.git("tag", "sdk/go/v1.5.0", side)
	r.want("an unrelated tag of a lower version", due, "sdk/go/v2.0.0", true)
	r.git("tag", "sdk/go/v2.0.0", side)
	r.refused("the tag on an unrelated commit", due, "sdk/go/v2.0.0 is due for "+short(due)+", but sdk/go/v2.0.0 names "+short(side)+", which neither contains it nor follows it")
	r.git("tag", "-d", "sdk/go/v2.0.0")
	r.git("tag", "sdk/go/v2.1.0", side)
	r.refused("a higher tag on an unrelated commit", due, "sdk/go/v2.0.0 is due for "+short(due)+", but sdk/go/v2.1.0 names")
}

// TestRustPDKDecision: the previous release published the crate version of
// its commit, so the package's files need a higher version to change;
// Cargo.lock and the toolchain pin are free to.
func TestRustPDKDecision(t *testing.T) {
	r := pdkRepo{newRepo(t)}
	r.commit("feat: add the gateway")
	r.git("tag", "v0.1.0")
	r.want("a commit without PDKs", "HEAD", "", false, "Go PDK: ", "Rust PDK: ", " holds none")
	r.rustPDK("1.0.0")
	r.write("sdk/rust/src/lib.rs", "#![no_std]\n")
	r.commitAll("feat(sdk): add the Rust PDK")
	r.want("a previous release without the crate", "HEAD", "", true, "Rust PDK 1.0.0: the previous release v0.1.0 published none")
	r.git("tag", "v0.2.0")
	r.want("the release's own tag", "HEAD", "", true, "the previous release v0.1.0 published none")

	r.write("sdk/rust/Cargo.lock", "version = 4\n")
	r.write("sdk/rust/rust-toolchain.toml", "[toolchain]\nchannel = \"1.101.0\"\n")
	r.commitAll("build(deps): move the Rust toolchain")
	r.want("a changed lock file and toolchain", "HEAD", "", false, "Rust PDK 1.0.0: the previous release v0.2.0 published it")
	for _, name := range pdkLegalFiles() {
		r.write("sdk/rust/"+name, name+"\n")
	}
	r.commitAll("fix(sdk): ship the legal files")
	r.refused("changed legal files", "HEAD", "the previous release v0.2.0 published another ruralz-pdk 1.0.0 than ")
	r.write("sdk/rust/src/lib.rs", "#![no_std]\npub fn host() {}\n")
	r.commitAll("feat(sdk): add a call")
	r.refused("a changed crate", "HEAD", "(sdk/rust/LICENSE, sdk/rust/NOTICE, sdk/rust/THIRD_PARTY_LICENSES and 1 more): raise version in sdk/rust/Cargo.toml")
	r.rustPDK("0.9.0")
	r.commitAll("fix(sdk): lower the version")
	r.refused("a version below the published one", "HEAD", "sdk/rust/Cargo.toml: version 0.9.0 is below the 1.0.0 of the previous release v0.2.0: a PDK's version only rises")
	r.rustPDK("1.1")
	r.commitAll("fix(sdk): shorten the version")
	r.refused("no X.Y.Z", "HEAD", `sdk/rust/Cargo.toml: version "1.1" is not X.Y.Z`)
	r.rustPDK("1.1.0")
	r.commitAll("fix(sdk): raise the version")
	r.want("a raised version", "HEAD", "", true, "Rust PDK 1.1.0: the previous release v0.2.0 published 1.0.0")
}

// TestPDKFindingsOfBoth: one run reports what both PDKs refuse.
func TestPDKFindingsOfBoth(t *testing.T) {
	r := newPDKRepo(t)
	r.git("tag", "v0.1.0")
	r.git("tag", "sdk/go/v1.0.0")
	r.write("sdk/go/pdk/kv.go", "package pdk\n")
	r.write("sdk/rust/src/kv.rs", "\n")
	r.commitAll("feat(sdk): add the key-value calls")
	r.refused("both changed", "HEAD", "raise Version in sdk/go/pdk/version.go", "raise version in sdk/rust/Cargo.toml")
}

// TestRustPDKFilesArePackaged holds the files whose change needs a new
// crate version to the files the crate includes, by its manifest.
func TestRustPDKFilesArePackaged(t *testing.T) {
	manifest := readRepo(t, rustPDKManifest)
	want := `include = ["/src/**/*.rs", "/LICENSE", "/NOTICE", "/THIRD_PARTY_LICENSES"]`
	if !strings.Contains(manifest, "\n"+want+"\n") {
		t.Errorf("sdk/rust/Cargo.toml does not include exactly %s", want)
	}
	if got, want := rustPDK().Files, []string{"sdk/rust/Cargo.toml", "sdk/rust/src", "sdk/rust/LICENSE", "sdk/rust/NOTICE", "sdk/rust/THIRD_PARTY_LICENSES"}; !slices.Equal(got, want) {
		t.Errorf("the crate's files are %q, want %q", got, want)
	}
}

// TestPDKNextErrors: a history that hides tags, a commit that is none and
// a PDK without a readable version are errors, never a decision.
func TestPDKNextErrors(t *testing.T) {
	r := newPDKRepo(t)
	if _, err := r.plan("absent"); err == nil {
		t.Error("an unknown ref is not an error")
	}
	r.write(goPDKVersionFile, "package pdk\n")
	r.commitAll("fix(sdk): drop the version")
	if _, err := r.plan("HEAD"); err == nil || !strings.Contains(err.Error(), "sdk/go/pdk/version.go declares no string constant Version") {
		t.Errorf("no Go version: err %v", err)
	}
	r.goPDK("1.0.0", goPDKModule)
	r.write("sdk/go/go.mod", "go 1.26\n")
	r.commitAll("fix(sdk): drop the module path")
	if _, err := r.plan("HEAD"); err == nil || !strings.Contains(err.Error(), "sdk/go/go.mod names no module") {
		t.Errorf("no module path: err %v", err)
	}
	r.goPDK("1.0.0", goPDKModule)
	r.write(rustPDKManifest, "[package]\nname = \"other\"\nversion = \"1.0.0\"\n")
	r.commitAll("fix(sdk): rename the crate")
	if _, err := r.plan("HEAD"); err == nil || !strings.Contains(err.Error(), `names the crate "other", not ruralz-pdk`) {
		t.Errorf("another crate: err %v", err)
	}

	r = newPDKRepo(t)
	r.commit("docs: a second commit")
	shallow := filepath.Join(t.TempDir(), "shallow")
	r.git("clone", "--quiet", "--depth=1", "file://"+filepath.ToSlash(r.dir), shallow)
	if _, err := runPDKNext(t.Context(), pdkNextOptions{root: shallow, to: "HEAD"}, runGit); !errors.Is(err, errShallow) {
		t.Errorf("a shallow clone: err %v, want errShallow", err)
	}
}

// TestPDKNextCommand: the subcommand prints both decisions and go-tag, or
// appends go-tag to -outputs; it is empty without a due Go PDK, and
// findings exit 1.
func TestPDKNextCommand(t *testing.T) {
	r := newPDKRepo(t)
	pdkNext := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"pdk-next", "-C", r.dir}, args...), &stdout, &stderr, testEnv(nil, nil))
		return code, stdout.String(), stderr.String()
	}
	explained := "releasekit: Go PDK 1.0.0: sdk/go/v1.0.0 is due\nreleasekit: Rust PDK 1.0.0: no earlier release published it\n"
	if code, stdout, stderr := pdkNext(); code != 0 || stdout != explained+"go-tag=sdk/go/v1.0.0\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	outputs := filepath.Join(t.TempDir(), "outputs")
	writeFile(t, outputs, "version=0.2.0\n")
	if code, stdout, stderr := pdkNext("-outputs", outputs); code != 0 || stdout != explained {
		t.Errorf("-outputs: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	r.git("tag", "sdk/go/v1.0.0")
	if code, _, stderr := pdkNext("-outputs", outputs); code != 0 {
		t.Errorf("-outputs once published: exit %d, stderr %q", code, stderr)
	}
	if got, want := string(readBack(t, outputs)), "version=0.2.0\ngo-tag=sdk/go/v1.0.0\ngo-tag=\n"; got != want {
		t.Errorf("outputs %q, want %q", got, want)
	}
	r.write("sdk/go/pdk/kv.go", "package pdk\n")
	r.commitAll("feat(sdk): add the key-value calls")
	if code, stdout, stderr := pdkNext(); code != 1 || stdout != "" || !strings.Contains(stderr, "raise Version in sdk/go/pdk/version.go\nreleasekit pdk-next: 1 finding(s)\n") {
		t.Errorf("findings: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

// TestPDKNotes: the release notes name the PDK versions of the release
// commit, which `ruralz plugin init` of its CLI pins, and none for a
// commit without PDKs.
func TestPDKNotes(t *testing.T) {
	r := pdkRepo{newRepo(t)}
	r.commit("feat: add the gateway")
	notes := func(ref string) string {
		t.Helper()
		out := filepath.Join(t.TempDir(), notesName)
		if err := runNotes(t.Context(), notesOptions{root: r.dir, version: "0.2.0", from: rootRef, to: ref, out: out}, runGit); err != nil {
			t.Fatal(err)
		}
		return string(readBack(t, out))
	}
	if got := notes("HEAD"); strings.Contains(got, "PDK") {
		t.Errorf("notes of a commit without PDKs name one:\n%s", got)
	}
	r.goPDK("1.2.0", goPDKModule)
	r.rustPDK("1.1.0")
	r.commitAll("feat(sdk): add the PDKs")
	want := "\nPlugin PDKs, which `ruralz plugin init` of this release pins: Go `github.com/ravindu-rev/ruralz/sdk/go` v1.2.0 and Rust `ruralz-pdk` 1.1.0.\n"
	if got := notes("HEAD"); !strings.Contains(got, want) {
		t.Errorf("notes lack %q:\n%s", want, got)
	}
}

// TestRepositoryPDKs: the PDKs of this repository declare versions the
// pipeline can publish, the Go PDK under the module path of its major.
func TestRepositoryPDKs(t *testing.T) {
	for _, p := range []pdk{goPDK(), rustPDK()} {
		declared, err := p.declared([]byte(readRepo(t, p.VersionFile)))
		if err != nil {
			t.Fatal(err)
		}
		v, ok := parseReleaseTag("v" + declared)
		if !ok {
			t.Errorf("%s: version %q is not X.Y.Z", p.VersionFile, declared)
		}
		if p.Name != "Go PDK" {
			continue
		}
		if module, err := goModulePath([]byte(readRepo(t, "sdk/go/go.mod"))); err != nil || module != goPDKModuleAt(v) {
			t.Errorf("sdk/go/go.mod names module %s, %v; want %s", module, err, goPDKModuleAt(v))
		}
	}
	if _, err := os.Stat(filepath.Join(repoRoot(), "sdk", "go", "go.work")); err == nil {
		t.Error("sdk/go holds a workspace file, which the published module would carry")
	}
}
