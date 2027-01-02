// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The files of the C# PDK's package directory that the gate reads besides the
// package's manifest, its one .nuspec file
// (docs/engineering/02-repository-layout-and-conventions.md, "C# PDK toolchain").
const (
	// nugetVersionFile declares the package's version.
	nugetVersionFile = "Directory.Build.props"
	// nugetTargetsFile, below build/, names the WASI SDK that links a Plugin.
	nugetTargetsFile = "Ruralz.Pdk.targets"
)

// compilerPackage is the NuGet package of the compiler that builds a C#
// Plugin. It reaches each host that it runs on through a package of its own,
// "runtime.<host>.<compilerPackage>".
const compilerPackage = "Microsoft.DotNet.ILCompiler.LLVM"

// nugetPackage is what the gate reads of a NuGet PDK's package.
type nugetPackage struct {
	id, version  string
	dependencies []nugetDependency
	// wasiSDK is the version of the WASI SDK that links a Plugin.
	wasiSDK string
}

// nugetDependency is a package that a NuGet package depends on, with the range
// of versions that it takes.
type nugetDependency struct {
	ID      string `xml:"id,attr"`
	Version string `xml:"version,attr"`
}

// readNuGetPackage reads the package in the package directory dir.
func readNuGetPackage(dir string) (nugetPackage, error) {
	manifests, err := filepath.Glob(filepath.Join(dir, "*.nuspec"))
	if err != nil {
		return nugetPackage{}, err
	}
	if len(manifests) != 1 {
		return nugetPackage{}, fmt.Errorf("%s holds %d .nuspec files, want the one of the package", filepath.ToSlash(dir), len(manifests))
	}
	var spec struct {
		ID      string            `xml:"metadata>id"`
		Plain   []nugetDependency `xml:"metadata>dependencies>dependency"`
		Grouped []nugetDependency `xml:"metadata>dependencies>group>dependency"`
	}
	if err := readXML(manifests[0], &spec); err != nil {
		return nugetPackage{}, err
	}
	var props struct {
		Version []string `xml:"PropertyGroup>Version"`
	}
	if err := readXML(filepath.Join(dir, nugetVersionFile), &props); err != nil {
		return nugetPackage{}, err
	}
	var targets struct {
		WASISDK []string `xml:"PropertyGroup>RuralzWasiSdkVersion"`
	}
	if err := readXML(filepath.Join(dir, "build", nugetTargetsFile), &targets); err != nil {
		return nugetPackage{}, err
	}
	p := nugetPackage{id: strings.TrimSpace(spec.ID), dependencies: append(spec.Plain, spec.Grouped...)}
	if p.id == "" {
		return nugetPackage{}, fmt.Errorf("%s names no package", filepath.ToSlash(manifests[0]))
	}
	if p.version, err = one(props.Version); err != nil {
		return nugetPackage{}, fmt.Errorf("the Version of %s: %w", nugetVersionFile, err)
	}
	if p.wasiSDK, err = one(targets.WASISDK); err != nil {
		return nugetPackage{}, fmt.Errorf("the RuralzWasiSdkVersion of build/%s: %w", nugetTargetsFile, err)
	}
	return p, nil
}

// readXML reads the XML document in file into v.
func readXML(file string, v any) error {
	data, err := os.ReadFile(file) //nolint:gosec // A file of the package directory of the -nuget argument.
	if err != nil {
		return fmt.Errorf("reading the NuGet package: %w", err)
	}
	if err := xml.Unmarshal(data, v); err != nil {
		return fmt.Errorf("parsing %s: %w", filepath.ToSlash(file), err)
	}
	return nil
}

// one returns the value of a property that a build file sets once.
func one(values []string) (string, error) {
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", errors.New("it is not set once")
	}
	return strings.TrimSpace(values[0]), nil
}

// exactVersion returns the version that the range r pins, "[<version>]", or "".
func exactVersion(r string) string {
	v, opened := strings.CutPrefix(strings.TrimSpace(r), "[")
	v, closed := strings.CutSuffix(v, "]")
	if !opened || !closed || strings.ContainsAny(v, ",[]()") {
		return ""
	}
	return strings.TrimSpace(v)
}

// isCompiler reports whether a NuGet package is the compiler of a C# Plugin or
// its package for a host. NuGet reads the names of packages without case.
func isCompiler(id string) bool {
	if strings.EqualFold(id, compilerPackage) {
		return true
	}
	host, ok := strings.CutPrefix(strings.ToLower(id), "runtime.")
	host, hosted := strings.CutSuffix(host, "."+strings.ToLower(compilerPackage))
	return ok && hosted && host != "" && !strings.Contains(host, ".")
}

// analyzeNuGet applies G2 to what the package of the C# PDK in dir brings into
// a Plugin. The package itself holds no software of others. What a Plugin
// links are the runtime and the libraries of .NET, which the compiler that the
// package depends on brings, and the C and C++ libraries of the WASI SDK, so
// the package pins both, each version of them has a review, and it depends on
// nothing else.
func analyzeNuGet(dir string, pol spdxPolicy, compilers, sdks map[string][]bundledSoftware) (cargoResult, error) {
	p, err := readNuGetPackage(dir)
	if err != nil {
		return cargoResult{}, err
	}
	res := cargoResult{title: p.id + " " + p.version}
	compiler := ""
	for _, d := range p.dependencies {
		if strings.EqualFold(d.ID, compilerPackage) {
			compiler = exactVersion(d.Version)
		}
	}
	for _, d := range p.dependencies {
		switch version := exactVersion(d.Version); {
		case !isCompiler(d.ID):
			res.finding(d.ID, d.Version, "is not the compiler of a C# Plugin: the gate reviews what that compiler and the WASI SDK link, so the package depends on nothing else")
		case version == "":
			res.finding(d.ID, d.Version, "is no exact version, [<version>]: a review holds for one version of the compiler")
		case version != compiler && compiler != "":
			res.finding(d.ID, d.Version, "is of another version than the compiler, "+compiler)
		}
	}
	if compiler == "" {
		res.findings = append(res.findings, res.title+": pins no version of the compiler "+compilerPackage)
	} else if err := res.addReviewed(pol, compilerPackage, compiler, "its runtime and libraries", "compilerLibraries", compilers); err != nil {
		return cargoResult{}, err
	}
	if err := res.addReviewed(pol, "WASI SDK", p.wasiSDK, "its C and C++ libraries", "wasiLibraries", sdks); err != nil {
		return cargoResult{}, err
	}
	sortPackages(res.crates)
	return res, nil
}

// addReviewed gates what the tool name of a version links into a Plugin, which
// the review of that version in the table reviews lists.
func (res *cargoResult) addReviewed(pol spdxPolicy, name, version, links, table string, reviews map[string][]bundledSoftware) error {
	libraries, ok := reviews[version]
	if !ok {
		res.finding(name, version, fmt.Sprintf("links %s into a Plugin; review the licenses of what it links and add the version to %s (G2)", links, table))
	}
	return res.addBundled(pol, libraries, spdxPackage{}, readLegal)
}

// runNuGet applies G2 to what the package of the C# PDK brings into a Plugin
// and, when asked and the gate passed, writes the package's notices or compares
// the committed ones.
func runNuGet(o options) (findings, summary []string, err error) {
	pol, err := ecosystemPolicy(ecosystemNuGet)
	if err != nil {
		return nil, nil, err
	}
	res, err := analyzeNuGet(o.nuget, pol, compilerLibraries(), wasiLibraries())
	if err != nil {
		return nil, nil, err
	}
	if len(res.findings) > 0 {
		return sortedUnique(res.findings), nil, nil
	}
	return finishPackage(o, res.title, fmt.Sprintf("depgate: G2 passes over the %d components that a Plugin built with %s links", len(res.crates), res.title),
		func(notice string) packageNotices {
			return packageNotices{thirdParty: renderNuGetThirdParty(res), notice: renderNuGetNotice(res, notice)}
		})
}

// renderNuGetThirdParty renders the THIRD_PARTY_LICENSES of the C# PDK: each
// component that a Plugin built with it links, with where its source is
// available and its license texts.
func renderNuGetThirdParty(res cargoResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "THIRD_PARTY_LICENSES for %s\n\n", res.title)
	fmt.Fprintf(&b, "%s is licensed under the Apache License, Version 2.0 (see LICENSE\n", res.title)
	b.WriteString("and NOTICE), and holds no software of others. A Plugin built with it links\n")
	b.WriteString("the third-party software listed below: the runtime and the libraries of .NET,\n")
	b.WriteString("which the compiler that the package depends on brings, and the C and C++\n")
	b.WriteString("libraries of the WASI SDK that links the Plugin. Each section names a\n")
	b.WriteString("component, its license and where its source is available, then reproduces its\n")
	b.WriteString("license texts.\n\n")
	writePackageComponents(&b, res.crates)
	return b.String()
}

// renderNuGetNotice renders the NOTICE of the C# PDK: the repository NOTICE,
// then the NOTICE texts of what a Plugin built with it links and the license
// elections.
func renderNuGetNotice(res cargoResult, notice string) string {
	intro := fmt.Sprintf("A Plugin built with %s includes third-party software;\n", res.title) +
		"THIRD_PARTY_LICENSES holds the licenses. The notices of what it links and the\n" +
		"license elections follow.\n"
	return withThirdPartyNotices(notice, intro, res.crates)
}
