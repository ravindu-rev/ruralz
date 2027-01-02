// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// goModule is the module part of `go list -json` output.
type goModule struct {
	Path    string
	Version string
	Dir     string
	Main    bool
	Replace *goModule
}

// goPackage is the part of `go list -json` output the gates read.
type goPackage struct {
	ImportPath string
	Standard   bool
	Dir        string
	Module     *goModule
	Imports    []string
}

// goList lists the packages a binary links on one platform.
func goList(ctx context.Context, dir string, t target) ([]goPackage, error) {
	//nolint:gosec // Arguments come from the fixed target table, never from input.
	cmd := exec.CommandContext(ctx, "go", "list", "-deps", "-test=false", "-json=ImportPath,Standard,Dir,Module,Imports", "./cmd/"+t.binary)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS="+t.goos, "GOARCH="+t.goarch, "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s for %s/%s: %w: %s", t.binary, t.goos, t.goarch, err, strings.TrimSpace(stderr.String()))
	}
	return decodePackages(bytes.NewReader(out))
}

func decodePackages(r io.Reader) ([]goPackage, error) {
	dec := json.NewDecoder(r)
	var pkgs []goPackage
	for {
		var p goPackage
		err := dec.Decode(&p)
		if errors.Is(err, io.EOF) {
			return pkgs, nil
		}
		if err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
}

// moduleNotice is what an artifact's THIRD_PARTY_LICENSES and NOTICE say
// about one third-party component: a linked Go module, or a crate or npm
// package the artifact ships.
type moduleNotice struct {
	// Path and Version identify a Go module as go.mod requires it, and a
	// crate or npm package by its manifest's name and version.
	Path, Version string
	// ReplacePath and ReplaceVersion name a replacement; ReplaceVersion is
	// empty for a directory replacement.
	ReplacePath, ReplaceVersion string
	// IDs are the classified licenses of every license text of a Go
	// module, sorted.
	IDs []string
	// Expression is the SPDX license expression of a crate or npm package,
	// rendered canonically.
	Expression string
	// Source is where a crate's or npm package's source is available; a
	// Go module's address follows from Path and Version.
	Source string
	// MPL marks a crate or npm package used under MPL-2.0, which only its
	// named exception admits.
	MPL bool
	// Texts are the license, patent and notice texts at the module root
	// and in the nested directories that govern linked packages, or at the
	// package root, sorted by Rel.
	Texts []legalText
	// Override is the reviewed license that replaced an unreadable text,
	// or the reviewed expression of a crate or npm package.
	Override string
	// Election is the license Ruralz elects for a dual-licensed component.
	Election string
}

// analysis is the result of the gates on one target.
type analysis struct {
	findings []string
	// modules are the linked third-party modules, sorted by path.
	modules []moduleNotice
}

// governing finds, for a package directory inside a module, the nearest
// directory from the package up to the module root that holds a license
// text, and returns its slash path relative to the root ("." for the
// root) with its texts. The texts of that directory govern the package;
// none at all returns "." and no texts.
func governing(root, pkgDir string, read func(dir string) ([]legalText, error)) (string, []legalText, error) {
	rel, err := filepath.Rel(root, pkgDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		rel = "."
	}
	for {
		texts, err := read(filepath.Join(root, rel))
		if err != nil {
			return "", nil, err
		}
		if slices.ContainsFunc(texts, func(t legalText) bool { return t.Kind == kindLicense }) {
			return filepath.ToSlash(rel), texts, nil
		}
		if rel == "." {
			return ".", texts, nil
		}
		rel = filepath.Dir(rel)
	}
}

// analyze applies every gate to the packages one target links and
// collects the legal texts of each linked third-party module.
func analyze(t target, pkgs []goPackage, read dirReader) (analysis, error) {
	var out []string
	where := fmt.Sprintf("%s %s/%s", t.binary, t.goos, t.goarch)
	add := func(subject, msg string) { out = append(out, fmt.Sprintf("%s: %s: %s", where, subject, msg)) }

	// Each directory is read once per target.
	cache := map[string][]legalText{}
	cached := func(dir string) ([]legalText, error) {
		if texts, ok := cache[dir]; ok {
			return texts, nil
		}
		texts, err := read(dir)
		if err != nil {
			return nil, err
		}
		cache[dir] = texts
		return texts, nil
	}

	// importedBy maps each linked package to the linked packages that
	// import it.
	importedBy := map[string][]goPackage{}
	for _, p := range pkgs {
		for _, imp := range p.Imports {
			importedBy[imp] = append(importedBy[imp], p)
		}
	}

	modules := map[string]*moduleNotice{}
	checked := map[string]bool{} // module path, or module path + "/" + governing directory
	for _, p := range pkgs {
		if msg := checkTestSupport(p, importedBy); msg != "" {
			add(p.ImportPath, msg)
		}
		if p.Standard || p.Module == nil || p.Module.Main {
			continue
		}
		mod := p.Module
		if msg := checkCrypto(p.ImportPath, mod.Path, importedBy); msg != "" {
			add(p.ImportPath, msg)
		}
		m, seen := modules[mod.Path]
		if !seen {
			m = &moduleNotice{Path: mod.Path, Version: mod.Version, Election: licenseElections()[mod.Path]}
			if mod.Replace != nil {
				m.ReplacePath, m.ReplaceVersion = mod.Replace.Path, mod.Replace.Version
			}
			modules[mod.Path] = m
			if t.binary == "ruralzd" && denied(mod.Path, controlStoreModules()) {
				add(mod.Path, "ruralzd never links Raft or pgx, which are the Control Store's (P2, ADR-0006)")
			}
			if t.binary == "ruralz" && denied(mod.Path, jwxModules()) {
				add(mod.Path, "ruralz never links jwx: the offline Policy checks it links import no module the CLI does not link (Dependency graph)")
			}
			if t.binary == "ruralz" && denied(mod.Path, awsModules()) {
				add(mod.Path, "ruralz never links the AWS SDK: the offline Policy checks it links import no module the CLI does not link (Dependency graph)")
			}
			if t.binary == chartHelper && denied(mod.Path, chartHelperModules()) {
				add(mod.Path, "the Helm chart's helper links no Raft, pgx, jwx or AWS SDK: it opens no Control Store and runs neither a Filter nor a signer (Dependency graph)")
			}
			if t.binary != "ruralzd" && denied(mod.Path, gatewayOnlyModules()) {
				add(mod.Path, "only ruralzd links the MaxMind DB reader: the authz.geoip Filter runs on Nodes alone, and its offline check imports no reader (Library catalog)")
			}
			if floor, ok := advisoryFloors()[mod.Path]; ok && compareSemver(mod.Version, floor) < 0 {
				out = append(out, fmt.Sprintf("%s: %s %s is below the advisory floor %s", where, mod.Path, mod.Version, floor))
			}
		}
		src := mod
		if mod.Replace != nil {
			src = mod.Replace
		}
		if src.Dir == "" {
			if !checked[mod.Path] {
				checked[mod.Path] = true
				add(mod.Path, "module source not downloaded; run `go mod download`")
			}
			continue
		}
		// The module root's texts always enter the notices; a nested
		// directory's enter when it governs a linked package.
		rootTexts, err := cached(src.Dir)
		if err != nil {
			return analysis{}, err
		}
		dir, texts, err := governing(src.Dir, p.Dir, cached)
		if err != nil {
			return analysis{}, err
		}
		key := mod.Path
		if dir != "." {
			key = mod.Path + "/" + dir
		}
		m.Texts = mergeTexts(m.Texts, "", rootTexts)
		if of := moduleTexts()[mod.Path]; of != "" && !seen {
			reviewed, err := reviewedTexts(of)
			if err != nil {
				return analysis{}, err
			}
			m.Texts = mergeTexts(m.Texts, "", reviewed)
		}
		if dir != "." {
			m.Texts = mergeTexts(m.Texts, dir, texts)
		}
		if checked[key] {
			continue
		}
		checked[key] = true
		ids, override, msg := checkLicense(key, mod.Path, texts)
		if override != "" {
			m.Override = override
		}
		for _, id := range ids {
			if !slices.Contains(m.IDs, id) {
				m.IDs = append(m.IDs, id)
			}
		}
		if msg != "" {
			subject := mod.Path
			if dir != "." {
				subject = mod.Path + " (" + dir + ")"
			}
			add(subject, msg)
		}
	}

	a := analysis{findings: out}
	for _, m := range modules {
		slices.Sort(m.IDs)
		a.modules = append(a.modules, *m)
	}
	slices.SortFunc(a.modules, func(x, y moduleNotice) int { return strings.Compare(x.Path, y.Path) })
	return a, nil
}

// mergeTexts adds the texts of one directory (slash path relative to the
// module root, "" for the root) to a module's texts, once each, sorted by
// Rel.
func mergeTexts(have []legalText, dir string, texts []legalText) []legalText {
	for _, t := range texts {
		if dir != "" {
			t.Rel = path.Join(dir, t.Rel)
		}
		if !slices.ContainsFunc(have, func(h legalText) bool { return h.Rel == t.Rel }) {
			have = append(have, t)
		}
	}
	slices.SortFunc(have, func(a, b legalText) int { return strings.Compare(a.Rel, b.Rel) })
	return have
}

// checkLicense applies G2 to the license texts that govern some linked
// packages of a module. key is the module path, or the module path and the
// governing directory, as licenseOverrides keys them. It returns the
// classified licenses, the reviewed override if one applied, and a finding
// or "".
//
// Texts naming several licenses mean either a choice (dual licensing, one
// license OR another) or files under different licenses (one AND another),
// which the texts alone cannot tell apart. So a module passes either
// through a licenseElections entry, a reviewed choice that names one of its
// licenses and is recorded in NOTICE, or when every license it names is
// allowed (docs/engineering/01-tech-stack-and-libraries.md, "License
// rules").
func checkLicense(key, modulePath string, texts []legalText) (ids []string, override, finding string) {
	if id, ok := licenseOverrides()[key]; ok {
		ids, override = []string{id}, id
	} else {
		for _, t := range texts {
			if t.Kind == kindLicense {
				if id := classify(t.Text); !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			}
		}
		slices.Sort(ids)
	}
	if len(ids) == 0 {
		return ids, override, "no license text found; add a reviewed override (G2)"
	}
	if elected, ok := licenseElections()[modulePath]; ok {
		if slices.Contains(ids, elected) {
			return ids, override, ""
		}
		return ids, override, fmt.Sprintf("elected license %s is not among the module's licenses %s (G2)", elected, strings.Join(ids, ", "))
	}
	var refused []string
	for _, id := range ids {
		if !slices.Contains(allowedLicenses(), id) && (id != "MPL-2.0" || !slices.Contains(mplExceptions(), modulePath)) {
			refused = append(refused, id)
		}
	}
	switch {
	case len(refused) == 0:
		return ids, override, ""
	case len(ids) > 1:
		return ids, override, fmt.Sprintf("licenses %s include %s, which is not allowed; a module licensed under any one of them needs an election, and one under all of them is refused (G2)", strings.Join(ids, ", "), strings.Join(refused, ", "))
	default:
		return ids, override, fmt.Sprintf("license %s is not allowed (G2)", strings.Join(ids, ", "))
	}
}

// checkCrypto applies G3 to one package and returns a finding or "". A
// golang.org/x/crypto package passes on the FIPS delegation allowlist, or
// when the binary links it only for modules with a G3 exception row
// (linkedForExceptions), whose rows cover the packages they link.
func checkCrypto(importPath, modulePath string, importedBy map[string][]goPackage) string {
	if isXCrypto(importPath) {
		if slices.Contains(cryptoDelegation(), importPath) || linkedForExceptions(importPath, importedBy, map[string]bool{}) {
			return ""
		}
		return "golang.org/x/crypto package off the FIPS delegation allowlist (G3)"
	}
	if strings.Contains(importPath, "crypto") {
		if _, ok := cryptoExceptions()[modulePath]; ok {
			return ""
		}
		return "cryptography outside Go crypto/... needs a G3 exception row"
	}
	return ""
}

// isXCrypto reports whether importPath is a golang.org/x/crypto package.
func isXCrypto(importPath string) bool {
	return importPath == "golang.org/x/crypto" || strings.HasPrefix(importPath, "golang.org/x/crypto/")
}

// linkedForExceptions reports whether every linked package that imports
// the golang.org/x/crypto package path belongs to a module with a G3
// exception row, or is a golang.org/x/crypto package linked only that way
// itself, so the binary links path only for those modules, as go-git's
// SSH and OpenPGP packages are (docs/engineering/01-tech-stack-and-libraries.md
// "CI tooling"). memo holds the packages decided so far; import graphs
// have no cycles.
func linkedForExceptions(path string, importedBy map[string][]goPackage, memo map[string]bool) bool {
	if v, ok := memo[path]; ok {
		return v
	}
	importers := importedBy[path]
	ok := len(importers) > 0
	for _, i := range importers {
		if !ok {
			break
		}
		switch {
		case i.Module != nil && !i.Module.Main && isXCrypto(i.ImportPath):
			ok = slices.Contains(cryptoDelegation(), i.ImportPath) || linkedForExceptions(i.ImportPath, importedBy, memo)
		case i.Module != nil && !i.Module.Main:
			_, ok = cryptoExceptions()[i.Module.Path]
		default:
			ok = false
		}
	}
	memo[path] = ok
	return ok
}

// denied reports whether module path is one of roots, a later major
// version or a path below one ("<root>/v4"), or a sibling module named
// after one ("<root>-boltdb/v2").
func denied(path string, roots []string) bool {
	return slices.ContainsFunc(roots, func(r string) bool {
		return path == r || strings.HasPrefix(path, r+"-") || strings.HasPrefix(path, r+"/")
	})
}

// under reports whether p is root or a path below it.
func under(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}

// checkTestSupport denies test support in a binary: this module's test
// support, CI tool and suite packages, the standard library's test
// packages unless only testingLinkers import them, and the test-only
// third-party modules. importedBy maps each linked package to those that
// import it. It returns a finding or "".
func checkTestSupport(p goPackage, importedBy map[string][]goPackage) string {
	switch {
	case p.Standard:
		if isStandardTest(p) && !onlyTestingLinkers(p.ImportPath, importedBy) {
			return "standard library test support is never linked into a binary"
		}
	case p.Module == nil:
	case p.Module.Main:
		if rel, ok := strings.CutPrefix(p.ImportPath, p.Module.Path+"/"); ok && isTestSupport(rel) {
			return "test support and CI tools are never linked into a binary"
		}
	default:
		if slices.ContainsFunc(testOnlyModules(), func(m string) bool { return under(p.Module.Path, m) }) {
			return "test-only module is never linked into a binary"
		}
	}
	return ""
}

// isStandardTest reports whether p is a test support package of the standard
// library.
func isStandardTest(p goPackage) bool {
	return p.Standard && slices.ContainsFunc(testOnlyStandard(), func(s string) bool { return under(p.ImportPath, s) })
}

// onlyTestingLinkers reports whether the standard library test package path
// is imported, and only by packages of the testingLinkers modules, whose
// non-test packages import it, so a binary that links one of them links it, or
// by standard library test packages linked that way themselves, as
// net/http/httptest imports testing (docs/engineering/
// 01-tech-stack-and-libraries.md "Dependency graph"). Import graphs have no
// cycles.
func onlyTestingLinkers(path string, importedBy map[string][]goPackage) bool {
	importers := importedBy[path]
	return len(importers) > 0 && !slices.ContainsFunc(importers, func(i goPackage) bool {
		if isStandardTest(i) {
			return !onlyTestingLinkers(i.ImportPath, importedBy)
		}
		return i.Module == nil || !slices.ContainsFunc(testingLinkers(), func(m string) bool { return under(i.Module.Path, m) })
	})
}

// isTestSupport reports whether a package path relative to this module is
// test support: under a testSupportRoots tree, or a "<name>test" package
// directly below "<name>" (internal/clock/clocktest) or below one.
func isTestSupport(rel string) bool {
	if slices.ContainsFunc(testSupportRoots(), func(root string) bool { return under(rel, root) }) {
		return true
	}
	elems := strings.Split(rel, "/")
	for i := 1; i < len(elems); i++ {
		if elems[i] == elems[i-1]+"test" {
			return true
		}
	}
	return false
}

// compareSemver compares two vMAJOR.MINOR.PATCH[-pre] versions.
func compareSemver(a, b string) int {
	coreA, preA := splitSemver(a)
	coreB, preB := splitSemver(b)
	for i := range 3 {
		if c := coreA[i] - coreB[i]; c != 0 {
			if c < 0 {
				return -1
			}
			return 1
		}
	}
	switch {
	case preA == preB:
		return 0
	case preA == "":
		return 1
	case preB == "":
		return -1
	default:
		return strings.Compare(preA, preB)
	}
}

func splitSemver(v string) ([3]int, string) {
	v = strings.TrimPrefix(v, "v")
	v, _, _ = strings.Cut(v, "+")
	core, pre, _ := strings.Cut(v, "-")
	var out [3]int
	for i, part := range strings.SplitN(core, ".", 3) {
		out[i], _ = strconv.Atoi(part)
	}
	return out, pre
}

// options are the command-line settings of a run.
type options struct {
	// dir is the module root.
	dir string
	// notices, when set, is the directory that receives each artifact's
	// THIRD_PARTY_LICENSES and NOTICE once every gate passes.
	notices string
	// check, when set, is the PDK's package directory, whose committed
	// NOTICE and THIRD_PARTY_LICENSES must be what -notices would write.
	check string
	// cargo, when set, names the `cargo metadata --format-version 1`
	// output of a Rust PDK, "-" for standard input; the run gates that PDK
	// instead of the Go binaries.
	cargo string
	// npm, when set, is the package directory of an npm PDK, which ships the
	// module that the crates of cargo build, its engine, instead of the
	// crates.
	npm string
	// gomod, when set, is the directory of a Go PDK's module; the run gates
	// that PDK instead of the Go binaries.
	gomod string
	// nuget, when set, is the package directory of a NuGet PDK; the run gates
	// what a Plugin built with that PDK links instead of the Go binaries.
	nuget string
	// pnpm, when set, names the `pnpm licenses list --prod --json` output
	// of Ruralz Console, "-" for standard input; the run gates its
	// packages too, and ruralz-control, which embeds the Console, lists
	// them in its notices.
	pnpm string
	// stdin is the standard input "-" reads.
	stdin io.Reader
	// list, listModule and std run the go command; tests replace them.
	list       func(ctx context.Context, dir string, t target) ([]goPackage, error)
	listModule func(ctx context.Context, dir string) ([]goPackage, error)
	std        func(ctx context.Context, dir string) (standardLibrary, error)
}

// goGatesLine is the line a run prints when every Go gate passes.
const goGatesLine = "depgate: G2, G3, the Raft, pgx, jwx, AWS SDK and MaxMind DB reader denylists, advisory floors and test support denial pass"

// run applies the gates and, when asked and no gate failed, writes the
// notices. It returns the findings, or the lines a passing run prints.
func run(ctx context.Context, o options) (findings, summary []string, err error) {
	if o.cargo != "" {
		return runCargo(o)
	}
	if o.gomod != "" {
		return runGoModule(ctx, o)
	}
	if o.nuget != "" {
		return runNuGet(o)
	}
	if o.list == nil {
		o.list = goList
	}
	if o.std == nil {
		o.std = goStandardLibrary
	}
	var console consoleResult
	if o.pnpm != "" {
		if console, err = readConsole(o); err != nil {
			return nil, nil, err
		}
	}
	all := slices.Clone(console.findings)
	results := map[target]analysis{}
	for _, t := range targets() {
		pkgs, err := o.list(ctx, o.dir, t)
		if err != nil {
			return nil, nil, err
		}
		a, err := analyze(t, pkgs, readLegal)
		if err != nil {
			return nil, nil, err
		}
		all = append(all, a.findings...)
		results[t] = a
	}
	if len(all) > 0 {
		return sortedUnique(all), nil, nil
	}
	summary = []string{goGatesLine}
	if o.pnpm != "" {
		summary = append(summary, fmt.Sprintf("depgate: G2 passes over the %d npm packages %s ships", len(console.packages), consoleName))
	}
	if o.notices == "" {
		return nil, summary, nil
	}
	std, err := o.std(ctx, o.dir)
	if err != nil {
		return nil, nil, err
	}
	notice, err := os.ReadFile(filepath.Join(o.dir, "NOTICE"))
	if err != nil {
		return nil, nil, fmt.Errorf("reading the repository NOTICE: %w", err)
	}
	if err := writeNotices(o.notices, targets(), results, std, string(notice), console.packages); err != nil {
		return nil, nil, err
	}
	return nil, append(summary, fmt.Sprintf("depgate: wrote THIRD_PARTY_LICENSES and NOTICE of %d artifacts under %s", len(targets()), o.notices)), nil
}

// readConsole reads the -pnpm input and applies G2 to the packages of
// Ruralz Console.
func readConsole(o options) (consoleResult, error) {
	in, err := openInput(o.pnpm, o.stdin)
	if err != nil {
		return consoleResult{}, err
	}
	defer func() { _ = in.Close() }()
	entries, err := decodePnpm(in)
	if err != nil {
		return consoleResult{}, err
	}
	pol, err := ecosystemPolicy(ecosystemNPM)
	if err != nil {
		return consoleResult{}, err
	}
	return analyzeConsole(entries, pol, readLegal, os.ReadFile)
}

// sortedUnique returns the findings in order, each once.
func sortedUnique(findings []string) []string {
	slices.Sort(findings)
	return slices.Compact(findings)
}

// runCargo applies G2 to the crates a Rust PDK ships, or to what the engine
// of an npm PDK holds, and, when asked and the gate passed, writes the PDK
// package's notices or compares the committed ones.
func runCargo(o options) (findings, summary []string, err error) {
	in, err := openInput(o.cargo, o.stdin)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = in.Close() }()
	md, err := decodeCargo(in)
	if err != nil {
		return nil, nil, err
	}
	pol, err := ecosystemPolicy(ecosystemCargo)
	if err != nil {
		return nil, nil, err
	}
	if o.npm != "" {
		return runEngine(o, md, pol)
	}
	res, err := analyzeCargo(md, pol, readLegal, os.ReadFile)
	if err != nil {
		return nil, nil, err
	}
	if len(res.findings) > 0 {
		return sortedUnique(res.findings), nil, nil
	}
	return finishPackage(o, res.title, fmt.Sprintf("depgate: G2 passes over the %d crates %s ships", len(res.crates), res.title),
		func(notice string) packageNotices {
			return packageNotices{thirdParty: renderCrateThirdParty(res), notice: renderCrateNotice(res, notice)}
		})
}

// runEngine is runCargo for the npm package in o.npm, whose engine is built
// from the crates of md.
func runEngine(o options, md cargoMetadata, pol spdxPolicy) (findings, summary []string, err error) {
	res, err := analyzeEngine(md, o.npm, pol, readLegal, os.ReadFile)
	if err != nil {
		return nil, nil, err
	}
	if len(res.findings) > 0 {
		return sortedUnique(res.findings), nil, nil
	}
	return finishPackage(o, res.title, fmt.Sprintf("depgate: G2 passes over the %d components of the engine %s ships", len(res.crates), res.title),
		func(notice string) packageNotices {
			return packageNotices{thirdParty: renderEngineThirdParty(res), notice: renderEngineNotice(res, notice)}
		})
}

// finishPackage ends a run over a PDK whose gates passed: it writes the
// notices of the PDK's package with -notices, compares the ones committed
// in its directory with -check, and returns the lines to print, passed
// first.
func finishPackage(o options, title, passed string, render func(notice string) packageNotices) (findings, summary []string, err error) {
	summary = []string{passed}
	if o.notices == "" && o.check == "" {
		return nil, summary, nil
	}
	notice, err := os.ReadFile(filepath.Join(o.dir, "NOTICE"))
	if err != nil {
		return nil, nil, fmt.Errorf("reading the repository NOTICE: %w", err)
	}
	rendered := render(string(notice))
	if o.check != "" {
		stale, err := rendered.check(o.check)
		if err != nil {
			return nil, nil, err
		}
		if len(stale) > 0 {
			return stale, nil, nil
		}
		return nil, append(summary, fmt.Sprintf("depgate: the committed THIRD_PARTY_LICENSES and NOTICE of %s in %s are current", title, o.check)), nil
	}
	if err := rendered.write(o.notices); err != nil {
		return nil, nil, err
	}
	return nil, append(summary, fmt.Sprintf("depgate: wrote THIRD_PARTY_LICENSES and NOTICE of %s under %s", title, o.notices)), nil
}
