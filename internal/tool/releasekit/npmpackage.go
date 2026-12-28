// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/wasmlink"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// npmRoot is the directory every file of an npm package lies below in its
// tarball.
const npmRoot = "package/"

// npmEngine is the engine in the TypeScript PDK's package.
const npmEngine = "dist/engine.wasm"

// cargoSources is part of the path of every crate that cargo unpacked from a
// registry, below the CARGO_HOME of a machine. Rust's own release, whose
// standard library the engine links, names its crates by other paths.
const cargoSources = "/registry/src/"

// npmManifest is what the release reads of a package.json.
type npmManifest struct {
	Name       string `json:"name"`
	Version    string `json:"version"`
	Private    bool   `json:"private"`
	License    string `json:"license"`
	Repository struct {
		URL       string `json:"url"`
		Directory string `json:"directory"`
	} `json:"repository"`
	Scripts              map[string]string `json:"scripts"`
	Dependencies         map[string]string `json:"dependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	// Exports is what the package lets others import, a tree of files.
	Exports any `json:"exports"`
}

// readNPMManifest reads the package.json of the TypeScript PDK.
func readNPMManifest(data []byte) (m npmManifest, err error) {
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("package.json: %w", err)
	}
	if m.Name != typeScriptPDKPackage {
		return m, fmt.Errorf("package.json names the package %q, not %s", m.Name, typeScriptPDKPackage)
	}
	if m.Version == "" {
		return m, errors.New("package.json declares no version")
	}
	return m, nil
}

// packedManifest is what a package.json gives the package, in one form: all
// but the pins of the development dependencies, which no installation of the
// package brings, save that of TypeScript, whose tsc writes the package's
// JavaScript and declarations.
func packedManifest(manifest []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, err
	}
	tools, _ := m["devDependencies"].(map[string]any)
	delete(m, "devDependencies")
	if compiler, ok := tools["typescript"]; ok {
		m["devDependencies"] = compiler
	}
	return json.Marshal(m)
}

// npmPackage is a package of the TypeScript PDK.
type npmPackage struct {
	Manifest npmManifest
	// Files are its files by path below npmRoot.
	Files map[string][]byte
}

// fileName is how npm pack names the package's file.
func (p npmPackage) fileName() string {
	return strings.ReplaceAll(strings.TrimPrefix(p.Manifest.Name, "@"), "/", "-") + "-" + p.Manifest.Version + ".tgz"
}

// readNPMPackage reads a package of the TypeScript PDK as npm pack writes it.
func readNPMPackage(data []byte) (p npmPackage, err error) {
	stored, _, err := readTarGz(data)
	if err != nil {
		return p, err
	}
	p.Files = map[string][]byte{}
	for _, m := range stored {
		rel, ok := strings.CutPrefix(m.Path, npmRoot)
		if !ok || rel == "" || !m.Regular {
			return p, fmt.Errorf("member %s is no file below %s", m.Path, npmRoot)
		}
		if _, twice := p.Files[rel]; twice {
			return p, fmt.Errorf("member %s appears twice", m.Path)
		}
		p.Files[rel] = m.Data
	}
	manifest, ok := p.Files["package.json"]
	if !ok {
		return p, errors.New("the package has no package.json")
	}
	p.Manifest, err = readNPMManifest(manifest)
	return p, err
}

// npmMembers lists the files of the package of the TypeScript PDK, whose
// directory tree holds: those it keeps as they are there, and those that make
// pdk-typescript builds, tsc's JavaScript and declarations of each source and
// the engine.
func npmMembers(tree repoTree) (kept, built []string) {
	kept = append([]string{"package.json"}, pdkLegalFiles()...)
	built = []string{npmEngine}
	for _, name := range tree.names() {
		source, ok := strings.CutPrefix(name, "src/")
		if !ok || !strings.HasSuffix(source, ".ts") || strings.HasSuffix(source, ".d.ts") {
			continue
		}
		source = "dist/" + strings.TrimSuffix(source, ".ts")
		built = append(built, source+".js", source+".d.ts")
	}
	return kept, built
}

// npmProblems audits a package of the TypeScript PDK: exactly the files of
// npmMembers, its manifest and legal files byte for byte those of
// sdk/typescript; a manifest that states the license and this repository,
// which npm holds the package's provenance to, runs no script where the
// package is installed, depends on no other package and exports only files it
// has; a version the pipeline publishes; the legal files of the package; and
// an engine that a Node activates once a script is linked into it and that
// names no path of the machine which built it in the checkout at root, since
// a build elsewhere would then have other bytes.
func npmProblems(p npmPackage, tree repoTree, repo repoFiles, root string) []string {
	var a audit
	kept, built := npmMembers(tree)
	for _, name := range slices.Sorted(maps.Keys(p.Files)) {
		switch {
		case slices.Contains(built, name):
		case !slices.Contains(kept, name):
			a.add("holds %s, which the package does not include", name)
		case !bytes.Equal(p.Files[name], tree[name]):
			a.add("%s differs from %s/%s", name, typeScriptPDKDir, name)
		}
	}
	for _, name := range built {
		if _, ok := p.Files[name]; !ok {
			a.add("lacks %s: run make pdk-typescript", name)
		}
	}
	a.findings = append(a.findings, npmManifestProblems(p)...)
	a.findings = append(a.findings, legalFileProblems(p.Files, repo, typeScriptPDKPackage+" "+p.Manifest.Version)...)
	if engine, ok := p.Files[npmEngine]; ok {
		if err := engineProblem(engine); err != nil {
			a.add("%s: %v", npmEngine, err)
		}
		// The sources of this repository that the engine is built from, and
		// make pdk-typescript's target directory.
		sources, target := filepath.Join(root, "sdk"), filepath.Join(root, "dist")
		for _, dir := range []string{sources + string(filepath.Separator), target + string(filepath.Separator), cargoSources} {
			if bytes.Contains(engine, []byte(dir)) {
				a.add("%s names a path of the machine that built it, below %s: another machine would build other bytes", npmEngine, dir)
			}
		}
	}
	return a.findings
}

// npmManifestProblems audits the package's manifest.
func npmManifestProblems(p npmPackage) []string {
	var a audit
	m := p.Manifest
	if _, ok := parseReleaseTag("v" + m.Version); !ok {
		a.add("version %q is not X.Y.Z, the only versions a PDK is published at", m.Version)
	}
	for _, f := range []struct{ field, got, want string }{
		{"license", m.License, "Apache-2.0"},
		{"repository.url", m.Repository.URL, "git+" + repoURL + ".git"},
		{"repository.directory", m.Repository.Directory, typeScriptPDKDir},
	} {
		if f.got != f.want {
			a.add("package.json: %s is %q, want %q", f.field, f.got, f.want)
		}
	}
	for _, name := range []string{"preinstall", "install", "postinstall"} {
		if _, ok := m.Scripts[name]; ok {
			a.add("package.json: the script %s runs on every machine that installs the package", name)
		}
	}
	for _, d := range []struct {
		field    string
		packages map[string]string
	}{
		{"dependencies", m.Dependencies}, {"optionalDependencies", m.OptionalDependencies}, {"peerDependencies", m.PeerDependencies},
	} {
		if len(d.packages) > 0 {
			a.add("package.json: %s names %s: the package depends on no other", d.field, strings.Join(slices.Sorted(maps.Keys(d.packages)), ", "))
		}
	}
	for _, name := range exported(m.Exports) {
		if _, ok := p.Files[strings.TrimPrefix(name, "./")]; !ok {
			a.add("package.json exports %s, which the package lacks", name)
		}
	}
	return a.findings
}

// exported lists the files that the exports of a manifest name, sorted.
func exported(exports any) []string {
	var out []string
	switch e := exports.(type) {
	case string:
		out = append(out, e)
	case map[string]any:
		for _, v := range e {
			out = append(out, exported(v)...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// engineProblem audits the engine as ruralz plugin build uses it, and
// returns nil for a good one: a script links into it; it imports Host
// Functions of the Plugin ABI alone, not even the WASI functions that a Node
// serves; and the module, with every Phase and every import the engine has,
// passes the check of a Node's activation for a Plugin that declares every
// Capability.
func engineProblem(engine []byte) error {
	var phases []v1alpha1.Phase
	for p := range phase.Count {
		phases = append(phases, p.V1alpha1())
	}
	var others []string
	module, err := wasmlink.Link(engine, wasmlink.Options{
		Exports: append(pluginhost.Exports(phases), "_initialize"),
		Deny: func(module, name string) bool {
			if module != string(v1alpha1.PluginABIV1) {
				others = append(others, module+"."+name)
			}
			return false
		},
	})
	if err != nil {
		return err
	}
	if len(others) > 0 {
		return fmt.Errorf("the engine imports %s, not the Host Functions of the Plugin ABI alone", strings.Join(others, ", "))
	}
	return pluginhost.CheckModule(module, &v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: phases, Capabilities: pluginhost.Capabilities()})
}

// realPath is the absolute path of dir without symbolic links, as the
// programs that run in it see it.
func realPath(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// packageNPM reads the package npm packed of the TypeScript PDK and audits
// it: its bytes, its file name and the findings. Without a package the bytes
// are nil, which is a finding for a release.
func packageNPM(ctx context.Context, o pdkPackageOptions, git gitRunner, repo repoFiles) (data []byte, name string, findings []string, err error) {
	if o.npm == "" {
		if versionKind(o.version) == kindRelease {
			findings = []string{fmt.Sprintf("%s: the release %s has no package of it: build it with make pdk-typescript and package it with npm", typeScriptPDKPackage, o.version)}
		}
		return nil, "", findings, nil
	}
	data, err = os.ReadFile(o.npm)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%w (run npm pack first)", err)
	}
	p, err := readNPMPackage(data)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%s: %w", o.npm, err)
	}
	tree, err := readRepoTree(ctx, git, o.root, typeScriptPDKDir)
	if err != nil {
		return nil, "", nil, err
	}
	root, err := realPath(o.root)
	if err != nil {
		return nil, "", nil, err
	}
	for _, f := range npmProblems(p, tree, repo, root) {
		findings = append(findings, typeScriptPDKPackage+": "+f)
	}
	return data, p.fileName(), findings, nil
}
