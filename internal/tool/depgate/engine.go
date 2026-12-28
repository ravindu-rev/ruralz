// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// engineModule is the prebuilt module that the npm package of an
// engine-based PDK ships (docs/architecture/05-wasm-plugin-system.md, "Import
// shim").
const engineModule = "dist/engine.wasm"

// npmPackage is the part of the package.json of an npm PDK the gate reads.
type npmPackage struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// The fields that make an installation of the package bring others.
	Dependencies         map[string]string `json:"dependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
	BundleDependencies   json.RawMessage   `json:"bundleDependencies"`
	BundledDependencies  json.RawMessage   `json:"bundledDependencies"`
}

// readNPMPackage reads the package.json of the package directory dir.
func readNPMPackage(dir string, readFile func(string) ([]byte, error)) (npmPackage, error) {
	file := filepath.Join(dir, "package.json")
	data, err := readFile(file)
	if err != nil {
		return npmPackage{}, fmt.Errorf("reading the manifest of the npm package: %w", err)
	}
	var p npmPackage
	if err := json.Unmarshal(data, &p); err != nil {
		return npmPackage{}, fmt.Errorf("parsing %s: %w", filepath.ToSlash(file), err)
	}
	if p.Name == "" || p.Version == "" {
		return npmPackage{}, fmt.Errorf("%s names no package and version", filepath.ToSlash(file))
	}
	return p, nil
}

// brings lists the packages that an installation of p brings with it.
func (p npmPackage) brings() []string {
	names := slices.Concat(
		slices.Collect(maps.Keys(p.Dependencies)),
		slices.Collect(maps.Keys(p.OptionalDependencies)),
		slices.Collect(maps.Keys(p.PeerDependencies)),
	)
	for _, raw := range []json.RawMessage{p.BundleDependencies, p.BundledDependencies} {
		if v := strings.TrimSpace(string(raw)); v != "" && v != "null" && v != "false" && v != "[]" {
			names = append(names, "bundled "+v)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// analyzeEngine applies G2 to what the npm package in dir ships: an engine
// built from the crates of md, which holds those crates, the software they
// bring and the libraries of the Rust toolchain that builds it. The package
// itself depends on no other, so nothing else reaches a Plugin.
func analyzeEngine(md cargoMetadata, dir string, pol spdxPolicy, read dirReader, readFile func(string) ([]byte, error)) (cargoResult, error) {
	pkg, err := readNPMPackage(dir, readFile)
	if err != nil {
		return cargoResult{}, err
	}
	a, err := cargoShipped(md)
	if err != nil {
		return cargoResult{}, err
	}
	if len(a.roots) != 1 {
		return cargoResult{}, fmt.Errorf("the cargo metadata output is of %d crates: run cargo metadata in the directory of the engine alone", len(a.roots))
	}
	res := cargoResult{title: pkg.Name + " " + pkg.Version}
	if names := pkg.brings(); len(names) > 0 {
		res.findings = append(res.findings, fmt.Sprintf("%s: package.json depends on %s: the gate reads the crates of the engine and no npm package, so the package depends on none", res.title, strings.Join(names, ", ")))
	}
	if err := res.addCrates(md, a, pol, nativeReviews(), read, readFile); err != nil {
		return cargoResult{}, err
	}
	rust, err := pinnedRust(filepath.Dir(a.roots[0].ManifestPath), md.WorkspaceRoot, readFile)
	if err != nil {
		return cargoResult{}, err
	}
	libraries, ok := rustLibraries()[rust]
	if !ok {
		res.finding("Rust", rust, "links its standard library into the engine; review the licenses of what it links and add the version to rustLibraries (G2)")
	}
	if err := res.addBundled(pol, libraries, spdxPackage{}, read); err != nil {
		return cargoResult{}, err
	}
	sortPackages(res.crates)
	return res, nil
}

// pinnedRust returns the toolchain that builds the crate in dir, where cargo
// runs: the one that the closest rust-toolchain.toml pins, as rustup finds it,
// in dir or above it up to the root of its workspace.
func pinnedRust(dir, workspace string, readFile func(string) ([]byte, error)) (string, error) {
	for workspace = filepath.Clean(workspace); ; dir = filepath.Dir(dir) {
		file := filepath.Join(dir, "rust-toolchain.toml")
		data, err := readFile(file)
		if errors.Is(err, fs.ErrNotExist) && dir != workspace && dir != filepath.Dir(dir) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("reading the toolchain of the engine: %w", err)
		}
		m := regexp.MustCompile(`(?m)^channel = "(\d+\.\d+\.\d+)"$`).FindStringSubmatch(normalizeText(string(data)))
		if m == nil {
			return "", fmt.Errorf("%s pins no release of Rust", filepath.ToSlash(file))
		}
		return m[1], nil
	}
}

// renderEngineThirdParty renders the THIRD_PARTY_LICENSES of an npm PDK: each
// component of the engine it ships, with where its source is available and its
// license and patent texts.
func renderEngineThirdParty(res cargoResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "THIRD_PARTY_LICENSES for %s\n\n", res.title)
	fmt.Fprintf(&b, "%s is licensed under the Apache License, Version 2.0 (see\n", res.title)
	fmt.Fprintf(&b, "LICENSE and NOTICE). Its engine, %s, which is part of every Plugin\n", engineModule)
	b.WriteString("built with it, holds the third-party software listed below: the crates its\n")
	b.WriteString("normal dependencies resolve to, as `cargo metadata` reports them, the software\n")
	b.WriteString("those crates bring, and the standard library of the Rust toolchain that builds\n")
	b.WriteString("the engine. Each section names a component, its license and where its source\n")
	b.WriteString("is available, then reproduces its license texts.\n\n")
	writePackageComponents(&b, res.crates)
	return b.String()
}

// renderEngineNotice renders the NOTICE of an npm PDK: the repository NOTICE,
// then the NOTICE texts of what its engine holds and the license elections.
func renderEngineNotice(res cargoResult, notice string) string {
	intro := fmt.Sprintf("A Plugin built with %s includes third-party software;\n", res.title) +
		"THIRD_PARTY_LICENSES holds the licenses. The notices of what its engine holds\n" +
		"and the license elections follow.\n"
	return withThirdPartyNotices(notice, intro, res.crates)
}
