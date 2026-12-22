// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// pdkPackageOptions are the flags of `releasekit pdk-package`.
type pdkPackageOptions struct {
	// root is the repository root.
	root string
	// version and commit are the product version and full commit the PDKs
	// are packaged at; a release X.Y.Z takes only what the commit holds.
	version, commit string
	// crate is the .crate file `cargo package` wrote; empty packages the Go
	// PDK alone, which only a development build may.
	crate string
	// out receives the packages; absent or empty.
	out string
}

// pdkPackages describes the packages of both PDKs.
type pdkPackages struct {
	// Module is the Go PDK's module path and ModuleVersion its version,
	// vX.Y.Z.
	Module, ModuleVersion string
	// Sum and ModSum are the h1 checksums that go.sum lists for the module
	// and for its go.mod.
	Sum, ModSum string
	// Crate is the crate's file name and CrateSHA256 its digest, the
	// checksum of crates.io's index; both are empty without a crate.
	Crate, CrateSHA256 string
}

// pdkTree is a PDK's directory: its files by slash-separated path below it.
type pdkTree map[string][]byte

// names lists the tree's paths, sorted.
func (t pdkTree) names() []string { return slices.Sorted(maps.Keys(t)) }

// readPDKTree reads the files Git would commit below a PDK's directory:
// tracked ones and new ones no ignore rule names, as the working tree holds
// them. A Go module and a crate hold regular files only, so anything else
// is an error.
func readPDKTree(ctx context.Context, git gitRunner, root, dir string) (pdkTree, error) {
	out, err := git(ctx, root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", dir)
	if err != nil {
		return nil, err
	}
	t := pdkTree{}
	for _, file := range strings.Split(string(out), "\x00") {
		rel, ok := strings.CutPrefix(file, dir+"/")
		if !ok {
			continue
		}
		name := filepath.Join(root, filepath.FromSlash(file))
		info, err := os.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			// Deleted, not yet committed.
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file, so no package holds it", file)
		}
		if t[rel], err = os.ReadFile(name); err != nil { //nolint:gosec // A file Git lists below the repository root given on the command line.
			return nil, err
		}
	}
	if len(t) == 0 {
		return nil, fmt.Errorf("no files below %s", dir)
	}
	return t, nil
}

// uncommitted lists the files below the PDK directories that differ from
// the commit, new ones included.
func uncommitted(ctx context.Context, git gitRunner, root, commit string) ([]string, error) {
	var files []string
	for _, args := range [][]string{
		{"diff", "--name-only", "-z", "--no-renames", "--no-ext-diff", commit, "--"},
		{"ls-files", "-z", "--others", "--exclude-standard", "--"},
	} {
		out, err := git(ctx, root, append(args, goPDKDir, rustPDKDir)...)
		if err != nil {
			return nil, err
		}
		files = append(files, strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })...)
	}
	return files, nil
}

// hash1 is Go's "h1:" checksum of named files, which go.sum lists: the
// base64 SHA-256 of one line "<hex sha256>  <name>" per file, in name
// order.
func hash1(files map[string][]byte) string {
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(files)) {
		_, _ = fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(files[name]), name)
	}
	return "h1:" + base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// legalFileProblems audits the legal files of a PDK's package: the
// repository's LICENSE, a NOTICE that starts with the repository's, and a
// THIRD_PARTY_LICENSES of the package itself, titled title.
func legalFileProblems(files map[string][]byte, repo repoFiles, title string) []string {
	var out []string
	for _, name := range pdkLegalFiles() {
		if _, ok := files[name]; !ok {
			out = append(out, name+" is missing")
		}
	}
	if len(out) > 0 {
		return out
	}
	if !bytes.Equal(files[licenseMember], repo.license) {
		out = append(out, "LICENSE differs from the repository LICENSE")
	}
	if !bytes.HasPrefix(files[noticeMember], bytes.TrimRight(repo.notice, "\r\n")) {
		out = append(out, "NOTICE does not start with the repository NOTICE")
	}
	if want := thirdPartyMember + " for " + title + "\n"; !bytes.HasPrefix(files[thirdPartyMember], []byte(want)) {
		out = append(out, fmt.Sprintf("THIRD_PARTY_LICENSES is not for %s: run make generate", title))
	}
	return out
}

// moduleProblems audits the zip of the Go PDK's module, as the go command
// reads it: every member lies below <module>@<version>/ and equals the
// file of sdk/go, none is missing, the version is the one the package
// declares, the legal files are the package's own, and go.mod holds the
// module path of the version's major and no replace directive, which only
// the main module's build honors, so the PDK's tests would cover other code
// than a Plugin links.
func moduleProblems(data []byte, module, version string, tree pdkTree, repo repoFiles) (files map[string][]byte, problems []string, err error) {
	stored, err := readZip(data)
	if err != nil {
		return nil, nil, err
	}
	files = map[string][]byte{}
	var a audit
	for _, m := range stored {
		rel, ok := strings.CutPrefix(m.Path, module+"@"+version+"/")
		want, listed := tree[rel]
		switch {
		case !ok || !m.Regular:
			a.add("holds %s, which is no file of the module", m.Path)
		case !listed:
			a.add("holds %s, which %s lacks", rel, goPDKDir)
		case !bytes.Equal(m.Data, want):
			a.add("%s differs from %s/%s", rel, goPDKDir, rel)
		}
		files[rel] = m.Data
	}
	for _, name := range tree.names() {
		if _, ok := files[name]; !ok {
			a.add("lacks %s", name)
		}
		if base := path.Base(name); name != base && base == "go.mod" {
			a.add("%s/%s starts a nested module, which the published module leaves out", goPDKDir, name)
		}
		if slices.Contains(strings.Split(path.Dir(name), "/"), "vendor") {
			a.add("%s/%s is vendored, which the published module leaves out", goPDKDir, name)
		}
	}
	if declared, err := goPDKVersion(files["pdk/version.go"]); err != nil {
		a.add("%v", err)
	} else if "v"+declared != version {
		a.add("declares version %s, but is packaged as %s", declared, version)
	}
	if named, err := goModulePath(files["go.mod"]); err != nil {
		a.add("%v", err)
	} else if named != module {
		a.add("go.mod names module %s, not %s", named, module)
	}
	if regexp.MustCompile(`(?m)^[ \t]*replace[ \t(]`).Match(files["go.mod"]) {
		a.add("go.mod has a replace directive, which the module's dependents ignore")
	}
	a.findings = append(a.findings, legalFileProblems(files, repo, module)...)
	return files, a.findings, nil
}

// writeGoModule packages the Go PDK, the module the tag sdk/go/vX.Y.Z
// publishes, as a file tree the go command reads as a module proxy
// (GOPROXY=file://<out>/go), and audits what it wrote.
func writeGoModule(out string, tree pdkTree, repo repoFiles, mtime time.Time) (p pdkPackages, problems []string, err error) {
	declared, err := goPDKVersion(tree["pdk/version.go"])
	if err != nil {
		return p, nil, err
	}
	v, ok := parseReleaseTag("v" + declared)
	if !ok {
		return p, []string{fmt.Sprintf("%s: version %q is not X.Y.Z, the only versions a PDK is published at", goPDKVersionFile, declared)}, nil
	}
	p.Module, p.ModuleVersion = goPDKModuleAt(v), v.tag()
	var ms []member
	for name, data := range tree {
		ms = append(ms, member{Path: p.Module + "@" + p.ModuleVersion + "/" + name, Mode: modeFile, Data: data})
	}
	var zip bytes.Buffer
	if err := writeZip(&zip, ms, mtime); err != nil {
		return p, nil, err
	}
	files, problems, err := moduleProblems(zip.Bytes(), p.Module, p.ModuleVersion, tree, repo)
	if err != nil || len(problems) > 0 {
		return p, problems, err
	}
	info, err := json.Marshal(struct {
		Version string
		Time    time.Time
	}{p.ModuleVersion, mtime})
	if err != nil {
		return p, nil, err
	}
	// The path holds no upper-case letter, which the protocol would escape.
	dir := filepath.Join(out, "go", filepath.FromSlash(p.Module), "@v")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return p, nil, err
	}
	for name, data := range map[string][]byte{
		"list": []byte(p.ModuleVersion + "\n"), p.ModuleVersion + ".info": append(info, '\n'),
		p.ModuleVersion + ".mod": files["go.mod"], p.ModuleVersion + ".zip": zip.Bytes(),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return p, nil, err
		}
	}
	prefixed := map[string][]byte{}
	for name, data := range files {
		prefixed[p.Module+"@"+p.ModuleVersion+"/"+name] = data
	}
	p.Sum, p.ModSum = hash1(prefixed), hash1(map[string][]byte{"go.mod": files["go.mod"]})
	return p, nil, nil
}

// The members cargo writes into a crate besides the files its manifest
// includes.
const (
	crateManifest     = "Cargo.toml"
	crateManifestOrig = "Cargo.toml.orig"
	crateLock         = "Cargo.lock"
	crateVCSInfo      = ".cargo_vcs_info.json"
)

// cratesIOSource is how a lock file names crates.io.
const cratesIOSource = "registry+https://github.com/rust-lang/crates.io-index"

// crateFiles reads a crate of the Rust PDK: its version, from the
// directory every member lies below, and its files by path below it.
func crateFiles(data []byte) (version string, files map[string][]byte, err error) {
	stored, _, err := readTarGz(data)
	if err != nil {
		return "", nil, err
	}
	files = map[string][]byte{}
	for _, m := range stored {
		dir, rel, ok := strings.Cut(m.Path, "/")
		v, named := strings.CutPrefix(dir, rustPDKCrate+"-")
		switch {
		case !ok || !named || !m.Regular:
			return "", nil, fmt.Errorf("member %s is no file below %s-<version>/", m.Path, rustPDKCrate)
		case version != "" && v != version:
			return "", nil, fmt.Errorf("member %s is not of version %s", m.Path, version)
		}
		version = v
		files[rel] = m.Data
	}
	if version == "" {
		return "", nil, errors.New("the crate is empty")
	}
	return version, files, nil
}

// crateProblems audits the files of the Rust PDK's crate: exactly the
// sources, manifest and legal files of sdk/rust, byte for byte, beside
// cargo's own members; the crate's name, version and license in the
// manifest dependents read; no dependency outside crates.io, in the
// manifest or the lock file; the legal files of the package; and the commit
// cargo recorded, which a release needs from a clean checkout.
func crateProblems(version string, files map[string][]byte, tree pdkTree, repo repoFiles, o pdkPackageOptions) []string {
	var a audit
	want := map[string][]byte{crateManifestOrig: tree[crateManifest]}
	for name, data := range tree {
		if strings.HasPrefix(name, "src/") && strings.HasSuffix(name, ".rs") || slices.Contains(pdkLegalFiles(), name) {
			want[name] = data
		}
	}
	generated := []string{crateManifest, crateLock, crateVCSInfo}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		data, ok := want[name]
		switch {
		case slices.Contains(generated, name):
		case !ok:
			a.add("holds %s, which the package does not include", name)
		case !bytes.Equal(files[name], data):
			a.add("%s differs from %s/%s", name, rustPDKDir, strings.TrimSuffix(name, ".orig"))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if _, ok := files[name]; !ok && !slices.Contains(pdkLegalFiles(), name) {
			a.add("lacks %s", name)
		}
	}
	declared, err := rustPDKVersion(tree[crateManifest])
	switch {
	case err != nil:
		a.add("%v", err)
	case declared != version:
		a.add("is of version %s, but %s declares %s", version, rustPDKManifest, declared)
	}
	if _, ok := parseReleaseTag("v" + version); !ok {
		a.add("version %q is not X.Y.Z, the only versions a PDK is published at", version)
	}
	a.findings = append(a.findings, crateManifestProblems(version, files[crateManifest])...)
	a.findings = append(a.findings, crateLockProblems(version, files[crateLock])...)
	a.findings = append(a.findings, legalFileProblems(files, repo, rustPDKCrate+" "+version)...)
	a.findings = append(a.findings, crateVCSProblems(files[crateVCSInfo], o)...)
	return a.findings
}

// crateManifestProblems audits the manifest cargo writes for dependents,
// where each dependency is a table of its own.
func crateManifestProblems(version string, manifest []byte) []string {
	var a audit
	packages := 0
	for _, t := range tomlTables(manifest) {
		if t.name == "package" {
			packages++
			for key, want := range map[string]string{"name": rustPDKCrate, "version": version, "license": "Apache-2.0"} {
				if got := t.text(key); got != want {
					a.add("Cargo.toml: %s is %q, want %q", key, got, want)
				}
			}
			continue
		}
		if !regexp.MustCompile(`(^|\.)(dev-|build-)?dependencies\.`).MatchString(t.name) {
			continue
		}
		for _, key := range []string{"path", "git", "registry", "registry-index"} {
			if _, ok := t.values[key]; ok {
				a.add("Cargo.toml: [%s] is a %s dependency: a published crate depends on crates.io alone", t.name, key)
			}
		}
	}
	if packages != 1 {
		a.add("Cargo.toml is missing or has no [package] table")
	}
	slices.Sort(a.findings)
	return a.findings
}

// crateLockProblems audits the lock file: the crate itself at its version,
// and every other package from crates.io; a path dependency has no source
// there and a Git one a git+ source.
func crateLockProblems(version string, lock []byte) []string {
	var a audit
	found := false
	for _, t := range tomlTables(lock) {
		if t.name != "package" {
			continue
		}
		name, v, source := t.text("name"), t.text("version"), t.text("source")
		switch {
		case name == rustPDKCrate && source == "":
			found = v == version
		case source != cratesIOSource:
			a.add("Cargo.lock: %s %s is not from crates.io but %q", name, v, source)
		}
	}
	if !found {
		a.add("Cargo.lock lacks %s %s", rustPDKCrate, version)
	}
	return a.findings
}

// crateVCSProblems audits the commit cargo recorded.
func crateVCSProblems(data []byte, o pdkPackageOptions) []string {
	release := versionKind(o.version) == kindRelease
	if data == nil {
		if release {
			return []string{crateVCSInfo + " is missing: cargo packaged the crate outside its commit"}
		}
		return nil
	}
	var info struct {
		Git struct {
			SHA1  string `json:"sha1"`
			Dirty bool   `json:"dirty"`
		} `json:"git"`
		PathInVCS string `json:"path_in_vcs"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return []string{fmt.Sprintf("%s: %v", crateVCSInfo, err)}
	}
	var out []string
	if info.Git.SHA1 != o.commit || info.PathInVCS != rustPDKDir {
		out = append(out, fmt.Sprintf("%s names %s at %q, want %s at %s", crateVCSInfo, info.PathInVCS, info.Git.SHA1, rustPDKDir, o.commit))
	}
	if release && info.Git.Dirty {
		out = append(out, crateVCSInfo+" says the checkout was modified")
	}
	return out
}

// runPDKPackage packages both PDKs into o.out without publishing them, the
// Go PDK as a module proxy's file tree below go/ and the Rust PDK as the
// crate cargo packaged, and audits both packages against the repository
// (docs/engineering/04-release-versioning-and-compatibility.md, "Packaging
// and audit"). A release's packages hold only what its commit does.
func runPDKPackage(ctx context.Context, o pdkPackageOptions, git gitRunner) (pdkPackages, error) {
	var p pdkPackages
	if err := checkVersion(o.version); err != nil {
		return p, err
	}
	if err := checkCommit(o.commit); err != nil {
		return p, err
	}
	mtime, err := commitTime(ctx, git, o.root, o.commit)
	if err != nil {
		return p, err
	}
	repo, err := readRepoLegal(o.root)
	if err != nil {
		return p, err
	}
	if versionKind(o.version) == kindRelease {
		files, err := uncommitted(ctx, git, o.root, o.commit)
		if err != nil {
			return p, err
		}
		if len(files) > 0 {
			return p, &findingsError{[]string{fmt.Sprintf("the release %s packages PDKs that %s does not hold: %s", o.version, short(o.commit), someFiles(files))}}
		}
	}
	goTree, err := readPDKTree(ctx, git, o.root, goPDKDir)
	if err != nil {
		return p, err
	}
	crate, crateName, findings, err := packageCrate(ctx, o, git, repo)
	if err != nil {
		return p, err
	}
	if err := ensureEmptyDir(o.out); err != nil {
		return p, err
	}
	p, problems, err := writeGoModule(o.out, goTree, repo, mtime)
	if err != nil {
		return p, err
	}
	for _, f := range problems {
		findings = append(findings, goPDKModule+": "+f)
	}
	if len(findings) > 0 {
		return p, &findingsError{findings}
	}
	if crate == nil {
		return p, nil
	}
	p.Crate, p.CrateSHA256 = crateName, sha256Hex(crate)
	return p, os.WriteFile(filepath.Join(o.out, p.Crate), crate, 0o600)
}

// packageCrate reads the crate cargo packaged and audits it: its bytes, its
// file name <crate>-<version>.crate and the findings. Without a crate the
// bytes are nil, which is a finding for a release.
func packageCrate(ctx context.Context, o pdkPackageOptions, git gitRunner, repo repoFiles) (data []byte, name string, findings []string, err error) {
	if o.crate == "" {
		if versionKind(o.version) == kindRelease {
			findings = []string{fmt.Sprintf("%s: the release %s has no crate: package it with cargo", rustPDKCrate, o.version)}
		}
		return nil, "", findings, nil
	}
	data, err = os.ReadFile(o.crate)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%w (run cargo package first)", err)
	}
	version, files, err := crateFiles(data)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%s: %w", o.crate, err)
	}
	rustTree, err := readPDKTree(ctx, git, o.root, rustPDKDir)
	if err != nil {
		return nil, "", nil, err
	}
	for _, f := range crateProblems(version, files, rustTree, repo, o) {
		findings = append(findings, rustPDKCrate+": "+f)
	}
	return data, rustPDKCrate + "-" + version + ".crate", findings, nil
}
