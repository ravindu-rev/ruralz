// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The Go PDK, a module of its own that a tag of this repository publishes
// (docs/engineering/04-release-versioning-and-compatibility.md,
// "Publishing the PDKs").
const (
	goPDKDir = "sdk/go"
	// goPDKModule is the module path of majors 0 and 1; major N from 2 on
	// appends "/vN", as Go modules require.
	goPDKModule = modulePath + "/" + goPDKDir
	// goPDKVersionFile declares the version, its constant Version.
	goPDKVersionFile = goPDKDir + "/pdk/version.go"
	// goPDKTagPrefix comes before vX.Y.Z in the tag that publishes it.
	goPDKTagPrefix = goPDKDir + "/"
)

// The Rust PDK, a crate that crates.io publishes.
const (
	rustPDKDir      = "sdk/rust"
	rustPDKCrate    = "ruralz-pdk"
	rustPDKManifest = rustPDKDir + "/Cargo.toml"
)

// The TypeScript PDK, a package that npm publishes.
const (
	typeScriptPDKDir      = "sdk/typescript"
	typeScriptPDKPackage  = "@ruralz/pdk"
	typeScriptPDKManifest = typeScriptPDKDir + "/package.json"
	// engineWorkspace and engineLock are the root manifest and the lock file
	// of the Cargo workspace of its engine, which lie above the package.
	engineWorkspace = "sdk/Cargo.toml"
	engineLock      = "sdk/Cargo.lock"
)

// The C# PDK, a package that nuget.org publishes.
const (
	csharpPDKDir        = "sdk/dotnet"
	csharpPDKPackage    = "Ruralz.Pdk"
	csharpPDKProperties = csharpPDKDir + "/Directory.Build.props"
)

// pdkLegalFiles are the legal files every published PDK package carries
// (ADR-0002).
func pdkLegalFiles() []string {
	return []string{licenseMember, noticeMember, thirdPartyMember}
}

// pdk is one Plugin PDK as the release sees it in a commit.
type pdk struct {
	// Name names the PDK in messages.
	Name string
	// Package is its name in the registry that publishes it; empty for the
	// Go PDK, which a tag publishes.
	Package string
	// VersionFile is the one file that declares its version, which declared
	// reads.
	VersionFile string
	declared    func(data []byte) (string, error)
	// private reports whether the version file keeps the package from every
	// registry; nil where nothing does.
	private func(data []byte) bool
	// packed is what the version file gives the package; nil for the whole
	// file.
	packed func(data []byte) ([]byte, error)
	// Files are the repository paths its published package holds: a change
	// under one of them needs a new version.
	Files []string
}

// goPDK is the Go PDK. Its module is the whole directory, so a change to
// any file, tests included, changes the module's checksum, which
// `ruralz plugin init` pins.
func goPDK() pdk {
	return pdk{Name: "Go PDK", VersionFile: goPDKVersionFile, declared: goPDKVersion, Files: []string{goPDKDir}}
}

// rustPDK is the Rust PDK. Cargo.lock, which the crate holds too, is left
// out: no dependent reads it, so moving a locked dependency alone publishes
// nothing new.
func rustPDK() pdk {
	files := []string{rustPDKManifest, rustPDKDir + "/src"}
	for _, name := range pdkLegalFiles() {
		files = append(files, path.Join(rustPDKDir, name))
	}
	return pdk{Name: "Rust PDK", Package: rustPDKCrate, VersionFile: rustPDKManifest, declared: rustPDKVersion, Files: files}
}

// typeScriptPDK is the TypeScript PDK. Its package holds what tsc makes of
// the sources, whose settings and version package.json and tsconfig.json
// pin, and the engine: every file of the engine's directory, its toolchain
// pins included, its Cargo workspace and the Rust PDK it links change its
// bytes. The lock file of the PDK's tools is left out: package.json pins the
// one that makes the package.
func typeScriptPDK() pdk {
	files := []string{typeScriptPDKManifest}
	for _, name := range append([]string{"tsconfig.json", "src", "engine"}, pdkLegalFiles()...) {
		files = append(files, path.Join(typeScriptPDKDir, name))
	}
	return pdk{
		Name: "TypeScript PDK", Package: typeScriptPDKPackage, VersionFile: typeScriptPDKManifest,
		declared: typeScriptPDKVersion, private: typeScriptPDKPrivate, packed: packedManifest,
		Files: append(files, engineWorkspace, engineLock, rustPDKManifest, rustPDKDir+"/src"),
	}
}

// csharpPDK is the C# PDK. Its package holds what the compiler of the .NET
// SDK that global.json pins makes of the sources, with the settings of both
// Directory.Build files, and the nuspec, the readme, the build files and the
// legal files as they are.
func csharpPDK() pdk {
	files := []string{csharpPDKProperties}
	for _, name := range append([]string{"Directory.Build.targets", "global.json", nugetNuspec, "README.md", "build", "src"}, pdkLegalFiles()...) {
		files = append(files, path.Join(csharpPDKDir, name))
	}
	return pdk{
		Name: "C# PDK", Package: csharpPDKPackage, VersionFile: csharpPDKProperties,
		declared: csharpPDKVersion, private: csharpPDKPrivate, Files: files,
	}
}

// goPDKVersion reads the constant Version of the Go PDK's version file.
func goPDKVersion(src []byte) (string, error) {
	lit, err := constant(goPDKVersionFile, "Version", token.STRING, src)
	if err != nil {
		return "", err
	}
	return strconv.Unquote(lit)
}

// constant returns the literal, of the kind given, of the constant name that
// src, the content of the Go file at path, declares.
func constant(path, name string, kind token.Token, src []byte) (string, error) {
	f, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
	if err != nil {
		return "", err
	}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			v, ok := s.(*ast.ValueSpec)
			if !ok || len(v.Names) != 1 || v.Names[0].Name != name || len(v.Values) != 1 {
				continue
			}
			if lit, ok := v.Values[0].(*ast.BasicLit); ok && lit.Kind == kind {
				return lit.Value, nil
			}
		}
	}
	return "", fmt.Errorf("%s declares no %s constant %s", path, strings.ToLower(kind.String()), name)
}

// rustPDKVersion reads the version of the Rust PDK's manifest.
func rustPDKVersion(manifest []byte) (string, error) {
	for _, t := range tomlTables(manifest) {
		if t.name != "package" {
			continue
		}
		if name := t.text("name"); name != rustPDKCrate {
			return "", fmt.Errorf("%s names the crate %q, not %s", rustPDKManifest, name, rustPDKCrate)
		}
		if v := t.text("version"); v != "" {
			return v, nil
		}
	}
	return "", fmt.Errorf("%s declares no package version", rustPDKManifest)
}

// typeScriptPDKVersion reads the version of the TypeScript PDK's manifest.
func typeScriptPDKVersion(manifest []byte) (string, error) {
	m, err := readNPMManifest(manifest)
	if err != nil {
		return "", fmt.Errorf("%s: %w", typeScriptPDKManifest, err)
	}
	return m.Version, nil
}

// typeScriptPDKPrivate reports whether the manifest is private, which npm
// refuses to publish: so it is while no release serves the language.
func typeScriptPDKPrivate(manifest []byte) bool {
	m, err := readNPMManifest(manifest)
	return err == nil && m.Private
}

// tomlTable is one table of a TOML document and its keys' values as
// written.
type tomlTable struct {
	name   string
	values map[string]string
}

// text returns a key's basic string value; empty for an absent key and any
// other value.
func (t tomlTable) text(key string) string {
	m := regexp.MustCompile(`^"(?:[^"\\]|\\.)*"`).FindString(t.values[key])
	s, err := strconv.Unquote(m)
	if err != nil {
		return ""
	}
	return s
}

// tomlTables reads the tables of a Cargo manifest or lock file, written as
// cargo and this repository write them: a header or a key starts its own
// line. Of a value that runs over several lines it keeps the first; keys
// before the first header belong to the table "".
func tomlTables(data []byte) []tomlTable {
	header := regexp.MustCompile(`^\[{1,2}([^\[\]]+)\]{1,2}\s*(?:#.*)?$`)
	key := regexp.MustCompile(`^("[^"]+"|[A-Za-z0-9_.-]+)\s*=\s*(.*)$`)
	out := []tomlTable{{values: map[string]string{}}}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if m := header.FindStringSubmatch(line); m != nil {
			out = append(out, tomlTable{name: strings.TrimSpace(m[1]), values: map[string]string{}})
		} else if m := key.FindStringSubmatch(line); m != nil {
			out[len(out)-1].values[strings.Trim(m[1], `"`)] = m[2]
		}
	}
	return out
}

// goModulePath reads the module path of a go.mod.
func goModulePath(mod []byte) (string, error) {
	m := regexp.MustCompile(`(?m)^module[ \t]+"?([^\s"]+)"?`).FindSubmatch(mod)
	if m == nil {
		return "", fmt.Errorf("%s/go.mod names no module", goPDKDir)
	}
	return string(m[1]), nil
}

// goPDKModuleAt is the Go PDK's module path at a version.
func goPDKModuleAt(v releaseVersion) string {
	if v.Major < 2 {
		return goPDKModule
	}
	return fmt.Sprintf("%s/v%d", goPDKModule, v.Major)
}

// fileAt returns the content a commit holds at a repository path; ok is
// false when it holds no file there.
func fileAt(ctx context.Context, git gitRunner, dir, commit, file string) (data []byte, ok bool, err error) {
	out, err := git(ctx, dir, "ls-tree", "-z", "--full-tree", commit, file)
	if err != nil || len(out) == 0 {
		return nil, false, err
	}
	data, err = git(ctx, dir, "cat-file", "blob", commit+":"+file)
	return data, err == nil, err
}

// pdkVersion is what the version file of a PDK declares at a commit.
type pdkVersion struct {
	releaseVersion
	// Private reports that no release of the commit publishes the version.
	Private bool
}

// versionAt returns the version the PDK declares at a commit: nil when the
// commit holds no such PDK, and a problem when the version is no X.Y.Z, the
// only one the pipeline publishes.
func (p pdk) versionAt(ctx context.Context, git gitRunner, dir, commit string) (v *pdkVersion, problem string, err error) {
	data, ok, err := fileAt(ctx, git, dir, commit, p.VersionFile)
	if err != nil || !ok {
		return nil, "", err
	}
	declared, err := p.declared(data)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", short(commit), err)
	}
	parsed, ok := parseReleaseTag("v" + declared)
	if !ok {
		return nil, fmt.Sprintf("%s: version %q is not X.Y.Z, the only versions a PDK is published at", p.VersionFile, declared), nil
	}
	return &pdkVersion{parsed, p.private != nil && p.private(data)}, "", nil
}

// changed lists the files of the PDK's package that differ between two
// commits.
func (p pdk) changed(ctx context.Context, git gitRunner, dir, from, to string) ([]string, error) {
	out, err := git(ctx, dir, append([]string{"diff-tree", "-r", "-z", "--name-only", "--no-renames", from, to, "--"}, p.Files...)...)
	if err != nil {
		return nil, err
	}
	files := strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })
	if i := slices.Index(files, p.VersionFile); i >= 0 && p.packed != nil {
		var packed [2][]byte
		for j, commit := range []string{from, to} {
			data, _, err := fileAt(ctx, git, dir, commit, p.VersionFile)
			if err != nil {
				return nil, err
			}
			if packed[j], err = p.packed(data); err != nil {
				return nil, fmt.Errorf("%s at %s: %w", p.VersionFile, short(commit), err)
			}
		}
		if bytes.Equal(packed[0], packed[1]) {
			files = slices.Delete(files, i, i+1)
		}
	}
	return files, nil
}

// someFiles lists the first files of a finding, and how many more there
// are.
func someFiles(files []string) string {
	const most = 3
	if len(files) <= most {
		return strings.Join(files, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(files[:most], ", "), len(files)-most)
}

// pdkDecision is what the release of a commit does about one PDK.
type pdkDecision struct {
	// Version is the PDK's version at the commit; empty when the commit
	// holds no such PDK.
	Version string
	// Due reports that the release publishes this version.
	Due bool
	// Reason explains the decision.
	Reason string
}

// planGoPDK decides whether the release of a commit tags the Go PDK. A tag
// sdk/go/vX.Y.Z is what publishes a version, for good, so the tags decide:
//   - a version at a tag the commit contains is published: sdk/go must then
//     be the tagged one;
//   - a version below such a tag never comes, since a PDK's version only
//     rises;
//   - any other version is due, unless a later commit's release tagged it,
//     with the same sdk/go, or an unrelated commit holds its tag or a
//     higher one.
func planGoPDK(ctx context.Context, git gitRunner, dir, commit string) (d pdkDecision, findings []string, err error) {
	p := goPDK()
	v, problem, err := p.versionAt(ctx, git, dir, commit)
	switch {
	case err != nil:
		return d, nil, err
	case problem != "":
		return d, []string{problem}, nil
	case v == nil:
		d.Reason = short(commit) + " holds none"
		return d, nil, nil
	}
	mod, _, err := fileAt(ctx, git, dir, commit, goPDKDir+"/go.mod")
	if err != nil {
		return d, nil, err
	}
	module, err := goModulePath(mod)
	if err != nil {
		return d, nil, err
	}
	if want := goPDKModuleAt(v.releaseVersion); module != want {
		return d, []string{fmt.Sprintf("%s/go.mod: module %s, but version %s of %s needs module %s", goPDKDir, module, v, goPDKVersionFile, want)}, nil
	}
	tags, err := readReleaseTags(ctx, git, dir, goPDKTagPrefix, commit)
	if err != nil {
		return d, nil, err
	}
	d.Version = v.String()
	tag := goPDKTagPrefix + v.tag()
	// published ends the decision on the tag of the commit's own version.
	published := func(t releaseTag, reason, raise string) (pdkDecision, []string, error) {
		files, err := p.changed(ctx, git, dir, t.Commit, commit)
		if err != nil {
			return d, nil, err
		}
		if len(files) > 0 {
			return d, []string{fmt.Sprintf("%s publishes another %s than %s holds (%s): %s", t.Name, goPDKDir, short(commit), someFiles(files), raise)}, nil
		}
		d.Reason = reason
		return d, nil, nil
	}
	if last, ok := highestTag(slices.Concat(tags.before, tags.at)); ok {
		switch c := compareVersions(v.releaseVersion, last.Version); {
		case c < 0:
			return d, []string{fmt.Sprintf("%s: version %s is below the published %s: a PDK's version only rises", goPDKVersionFile, v, last.Name)}, nil
		case c == 0:
			return published(last, last.Name+" publishes it already", "raise Version in "+goPDKVersionFile)
		}
	}
	for _, t := range tags.after {
		if t.Version == v.releaseVersion {
			return published(t, fmt.Sprintf("%s, of a later commit, publishes it already", t.Name),
				"the release of this commit would pin a Go PDK that no tag publishes; release a later commit instead")
		}
	}
	for _, t := range tags.unrelated() {
		if compareVersions(t.Version, v.releaseVersion) >= 0 {
			return d, []string{fmt.Sprintf("%s is due for %s, but %s names %s, which neither contains it nor follows it", tag, short(commit), t.Name, short(t.Commit))}, nil
		}
	}
	d.Due, d.Reason = true, tag+" is due"
	return d, nil, nil
}

// planRegistryPDK decides, from the repository alone, whether the release of
// a commit publishes a new version of a PDK that a registry publishes: every
// one but the Go PDK. The release before it published the version its commit
// declares, unless that was private, so a changed package needs a higher one;
// the registry itself says whether a version is published, which publish-crate,
// publish-npm and publish-nuget ask before the release tags anything.
func planRegistryPDK(ctx context.Context, git gitRunner, dir, commit string, p pdk) (d pdkDecision, findings []string, err error) {
	v, problem, err := p.versionAt(ctx, git, dir, commit)
	switch {
	case err != nil:
		return d, nil, err
	case problem != "":
		return d, []string{problem}, nil
	case v == nil:
		d.Reason = short(commit) + " holds none"
		return d, nil, nil
	}
	d.Version = v.String()
	if v.Private {
		d.Reason = p.VersionFile + " is private, so no release publishes it"
		return d, nil, nil
	}
	tags, err := readReleaseTags(ctx, git, dir, "", commit)
	if err != nil {
		return d, nil, err
	}
	prev, ok := tags.previous()
	if !ok {
		d.Due, d.Reason = true, "no earlier release published it"
		return d, nil, nil
	}
	before, _, err := p.versionAt(ctx, git, dir, prev.Commit)
	if err != nil {
		return d, nil, err
	}
	if before == nil || before.Private {
		d.Due, d.Reason = true, fmt.Sprintf("the previous release %s published none", prev.Name)
		return d, nil, nil
	}
	switch c := compareVersions(v.releaseVersion, before.releaseVersion); {
	case c < 0:
		return d, []string{fmt.Sprintf("%s: version %s is below the %s of the previous release %s: a PDK's version only rises", p.VersionFile, v, before, prev.Name)}, nil
	case c > 0:
		d.Due, d.Reason = true, fmt.Sprintf("the previous release %s published %s", prev.Name, before)
		return d, nil, nil
	}
	files, err := p.changed(ctx, git, dir, prev.Commit, commit)
	if err != nil {
		return d, nil, err
	}
	if len(files) > 0 {
		return d, []string{fmt.Sprintf("the previous release %s published another %s %s than %s holds (%s): raise version in %s", prev.Name, p.Package, v, short(commit), someFiles(files), p.VersionFile)}, nil
	}
	d.Reason = fmt.Sprintf("the previous release %s published it", prev.Name)
	return d, nil, nil
}

// pdkNextOptions are the flags of `releasekit pdk-next`.
type pdkNextOptions struct {
	// root is the repository: a clone with its whole history and tags.
	root string
	// to is the commit to release.
	to string
	// outputs, when set, receives the step outputs ($GITHUB_OUTPUT).
	outputs string
}

// pdkNextResult is what the release of a commit publishes of the PDKs.
type pdkNextResult struct {
	Go, Rust, TypeScript, CSharp pdkDecision
}

// goTag is the Go PDK tag the release pushes; empty when none is due.
func (r pdkNextResult) goTag() string {
	if !r.Go.Due {
		return ""
	}
	return goPDKTagPrefix + "v" + r.Go.Version
}

// writeOutputs writes go-tag, empty when no Go PDK is due, as a key=value
// line, the $GITHUB_OUTPUT format.
func (r pdkNextResult) writeOutputs(w io.Writer) error {
	_, err := fmt.Fprintf(w, "go-tag=%s\n", r.goTag())
	return err
}

// String explains the decisions, one per line.
func (r pdkNextResult) String() string {
	line := func(p pdk, d pdkDecision) string {
		if d.Version == "" {
			return fmt.Sprintf("%s: %s", p.Name, d.Reason)
		}
		return fmt.Sprintf("%s %s: %s", p.Name, d.Version, d.Reason)
	}
	return strings.Join([]string{
		line(goPDK(), r.Go), line(rustPDK(), r.Rust), line(typeScriptPDK(), r.TypeScript), line(csharpPDK(), r.CSharp),
	}, "\n")
}

// runPDKNext decides which PDKs the release of the commit o.to publishes,
// each on its own version, and reports as findings a changed PDK whose
// version was not raised and a version below a published one
// (docs/engineering/04-release-versioning-and-compatibility.md,
// "Publishing the PDKs"). It reads only the repository's Git objects, so
// the PR pipeline runs it on every change.
func runPDKNext(ctx context.Context, o pdkNextOptions, git gitRunner) (pdkNextResult, error) {
	commit, err := resolveCommit(ctx, git, o.root, o.to)
	if err != nil {
		return pdkNextResult{}, err
	}
	var r pdkNextResult
	var findings []string
	r.Go, findings, err = planGoPDK(ctx, git, o.root, commit)
	if err != nil {
		return pdkNextResult{}, err
	}
	for _, x := range []struct {
		p pdk
		d *pdkDecision
	}{{rustPDK(), &r.Rust}, {typeScriptPDK(), &r.TypeScript}, {csharpPDK(), &r.CSharp}} {
		d, more, err := planRegistryPDK(ctx, git, o.root, commit, x.p)
		if err != nil {
			return pdkNextResult{}, err
		}
		*x.d = d
		findings = append(findings, more...)
	}
	if len(findings) > 0 {
		return pdkNextResult{}, &findingsError{findings}
	}
	if o.outputs != "" {
		return r, appendOutputs(o.outputs, r.writeOutputs)
	}
	return r, nil
}

// pdkNotes names the PDKs that the release of a commit publishes or has
// published, each with its version, for the release notes: `ruralz plugin
// init` of the commit's CLI pins them. It names no private one, whose
// language that CLI does not serve.
func pdkNotes(ctx context.Context, git gitRunner, dir, commit string) ([]string, error) {
	var out []string
	for _, p := range []struct {
		pdk
		format string
	}{
		{goPDK(), "Go `" + goPDKModule + "` v%s"},
		{rustPDK(), "Rust `" + rustPDKCrate + "` %s"},
		{typeScriptPDK(), "TypeScript `" + typeScriptPDKPackage + "` %s"},
		{csharpPDK(), "C# `" + csharpPDKPackage + "` %s"},
	} {
		data, ok, err := fileAt(ctx, git, dir, commit, p.VersionFile)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		v, err := p.declared(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", short(commit), err)
		}
		if p.private != nil && p.private(data) {
			continue
		}
		out = append(out, fmt.Sprintf(p.format, v))
	}
	return out, nil
}
