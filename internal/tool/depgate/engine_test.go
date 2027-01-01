// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// npmPDK is the package directory of the npm PDK whose engine
// cargo-engine.json describes.
func npmPDK() string { return filepath.Join("testdata", "ci", "work", "npm-pdk") }

// components lists notices as "<name> <version>".
func components(ms []moduleNotice) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Path + " " + m.Version
	}
	return out
}

// engineTree returns the package directory of an npm PDK with the given
// package.json and toolchain file, and the cargo metadata output of its
// engine.
func engineTree(t *testing.T, manifest, toolchain string) (string, cargoMetadata) {
	t.Helper()
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"package.json": manifest, "engine/rust-toolchain.toml": toolchain})
	md := decodeFixture(t, "cargo-engine.json")
	md.WorkspaceRoot = dir
	for i := range md.Packages {
		if md.Packages[i].ID == md.WorkspaceMembers[0] {
			md.Packages[i].ManifestPath = filepath.Join(dir, "engine", "Cargo.toml")
		}
	}
	return dir, md
}

// writeTree writes files below dir, by their slash-separated paths.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAnalyzeEngine: an npm PDK ships what its engine holds, the crates it is
// built from, the software the reviews found in them and the libraries of its
// toolchain, each with its texts, and neither the Rust PDK, which is Ruralz's
// own, nor a crate that only a build script uses.
func TestAnalyzeEngine(t *testing.T) {
	res, err := analyzeEngine(decodeFixture(t, "cargo-engine.json"), npmPDK(), realPolicy(t, ecosystemCargo), readLegal, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.findings) > 0 {
		t.Errorf("findings: %q", res.findings)
	}
	if want := []string{"QuickJS-ng 0.18.0", "Rust standard library 1.100.1", "dlmalloc 0.2.14", "rquickjs-sys 0.15.0", "wasi-libc wasi-sdk-24"}; res.title != "@example/pdk 1.2.0" || !slices.Equal(components(res.crates), want) {
		t.Errorf("%s ships %q, want %q", res.title, components(res.crates), want)
	}
	golden(t, "npm-pdk.THIRD_PARTY_LICENSES", renderEngineThirdParty(res))
	if got := renderEngineNotice(res, repoNoticeText); got != repoNoticeText {
		t.Errorf("NOTICE of an engine without notices or elections = %q, want the repository NOTICE", got)
	}
	res.crates = append(res.crates, moduleNotice{Path: "x", Version: "1.0.0", Expression: "MIT", Texts: []legalText{{Rel: "NOTICE", Kind: kindNotice, Text: "Thanks.\n"}}})
	if got := renderEngineNotice(res, repoNoticeText); !strings.Contains(got, "A Plugin built with @example/pdk 1.2.0 includes third-party software;\n") || !strings.HasSuffix(got, "\nNOTICE:\n\nThanks.\n\n") {
		t.Errorf("NOTICE of an engine with a notice:\n%s", got)
	}
}

// TestAnalyzeEngineFindings: a package.json that makes an installation bring
// other packages, whatever field names them, and a toolchain whose libraries
// nobody reviewed.
func TestAnalyzeEngineFindings(t *testing.T) {
	const reviewed = "[toolchain]\nchannel = \"1.100.1\"\n"
	depends := func(names string) string {
		return "@example/pdk 1.2.0: package.json depends on " + names + ": the gate reads the crates of the engine and no npm package, so the package depends on none"
	}
	for name, tt := range map[string]struct {
		fields, toolchain string
		want              []string
	}{
		"none":              {`"devDependencies": {"a": "1"}, "bundleDependencies": false, "bundledDependencies": []`, reviewed, nil},
		"dependencies":      {`"dependencies": {"b": "1", "a": "1"}, "optionalDependencies": {"c": "1"}, "peerDependencies": {"a": "1"}`, reviewed, []string{depends("a, b, c")}},
		"bundled":           {`"bundleDependencies": ["a"]`, reviewed, []string{depends(`bundled ["a"]`)}},
		"bundled, all":      {`"bundledDependencies": true`, reviewed, []string{depends("bundled true")}},
		"another toolchain": {`"private": false`, "[toolchain]\r\nchannel = \"1.101.0\"\r\n", []string{"@example/pdk 1.2.0: Rust 1.101.0: links its standard library into the engine; review the licenses of what it links and add the version to rustLibraries (G2)"}},
	} {
		dir, md := engineTree(t, `{"name": "@example/pdk", "version": "1.2.0", `+tt.fields+`}`, tt.toolchain)
		res, err := analyzeEngine(md, dir, realPolicy(t, ecosystemCargo), readLegal, os.ReadFile)
		if err != nil || !slices.Equal(res.findings, tt.want) {
			t.Errorf("%s: findings %q, %v; want %q", name, res.findings, err, tt.want)
		}
	}
}

// TestAnalyzeEngineErrors: a package or a toolchain the gate cannot read is an
// error, never a pass.
func TestAnalyzeEngineErrors(t *testing.T) {
	const manifest = `{"name": "@example/pdk", "version": "1.2.0"}`
	for _, tt := range []struct{ manifest, toolchain, want string }{
		{"{", "", "parsing "},
		{`{"name": "@example/pdk"}`, "", "names no package and version"},
		{manifest, "[toolchain]\nchannel = \"stable\"\n", "pins no release of Rust"},
	} {
		dir, md := engineTree(t, tt.manifest, tt.toolchain)
		if _, err := analyzeEngine(md, dir, realPolicy(t, ecosystemCargo), readLegal, os.ReadFile); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("package.json %s, rust-toolchain.toml %q: %v, want an error containing %q", tt.manifest, tt.toolchain, err, tt.want)
		}
	}
	dir, md := engineTree(t, manifest, "")
	if _, err := analyzeEngine(md, t.TempDir(), realPolicy(t, ecosystemCargo), readLegal, os.ReadFile); err == nil || !strings.HasPrefix(err.Error(), "reading the manifest of the npm package: ") {
		t.Errorf("without a package.json: %v", err)
	}
	md.WorkspaceMembers = append(md.WorkspaceMembers, md.Packages[0].ID)
	md.Resolve.Root = nil
	if _, err := analyzeEngine(md, dir, realPolicy(t, ecosystemCargo), readLegal, os.ReadFile); err == nil || !strings.HasPrefix(err.Error(), "the cargo metadata output is of 2 crates: ") {
		t.Errorf("a whole workspace of crates: %v", err)
	}
}

// TestPinnedRust: the toolchain of the engine is that of the file which rustup
// reads where the engine is built, the closest at or above its crate, and a
// file above the workspace pins nothing for others who build it.
func TestPinnedRust(t *testing.T) {
	pin := func(version string) string { return "[toolchain]\nchannel = \"" + version + "\"\n" }
	for name, tt := range map[string]struct {
		files     map[string]string
		want, err string
	}{
		"beside the crate":    {map[string]string{"w/ts/engine/rust-toolchain.toml": pin("1.100.1"), "w/rust-toolchain.toml": pin("1.99.0")}, "1.100.1", ""},
		"between them":        {map[string]string{"w/ts/rust-toolchain.toml": pin("1.100.1"), "w/rust-toolchain.toml": pin("1.99.0")}, "1.100.1", ""},
		"at the root":         {map[string]string{"w/rust-toolchain.toml": pin("1.100.1")}, "1.100.1", ""},
		"above the workspace": {map[string]string{"rust-toolchain.toml": pin("1.100.1")}, "", "reading the toolchain of the engine: "},
		"a closest without a release": {
			map[string]string{"w/ts/engine/rust-toolchain.toml": "[toolchain]\n", "w/rust-toolchain.toml": pin("1.100.1")}, "", "/w/ts/engine/rust-toolchain.toml pins no release of Rust",
		},
	} {
		dir := t.TempDir()
		writeTree(t, dir, tt.files)
		workspace := filepath.Join(dir, "w")
		got, err := pinnedRust(filepath.Join(workspace, "ts", "engine"), filepath.ToSlash(workspace), os.ReadFile)
		if got != tt.want || (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: %q, %v; want %q, %q", name, got, err, tt.want, tt.err)
		}
	}
}

// nativeCrate is the output of cargo metadata for a PDK that ships one crate,
// native 2.0.0, whose manifest names links and whose dependencies are deps, by
// name and kind.
func nativeCrate(dir, links string, deps map[string]string) cargoMetadata {
	root, source := "path+file:///w#pdk@1.0.0", "registry+https://github.com/rust-lang/crates.io-index"
	native, mit := source+"#native@2.0.0", "MIT"
	node := cargoNode{ID: native}
	md := cargoMetadata{Version: 1, WorkspaceMembers: []string{root}, WorkspaceRoot: "/w", Packages: []cargoPackage{
		{Name: "pdk", Version: "1.0.0", ID: root},
		{Name: "native", Version: "2.0.0", ID: native, License: &mit, Source: &source, ManifestPath: filepath.Join(dir, "Cargo.toml"), Links: &links},
	}}
	nodes := []cargoNode{{ID: root, Deps: []cargoDep{{Pkg: native, DepKinds: []cargoDepKind{{}}}}}}
	for name, kind := range deps {
		id := source + "#" + name + "@1.0.0"
		md.Packages = append(md.Packages, cargoPackage{Name: name, Version: "1.0.0", ID: id, License: &mit, Source: &source, ManifestPath: filepath.Join(dir, "Cargo.toml")})
		nodes = append(nodes, cargoNode{ID: id})
		edge := cargoDepKind{Kind: &kind}
		if kind == "" {
			edge = cargoDepKind{}
		}
		node.Deps = append(node.Deps, cargoDep{Pkg: id, DepKinds: []cargoDepKind{edge}})
	}
	md.Resolve = &cargoResolve{Nodes: append(nodes, node)}
	return md
}

// TestNativeCrates: a shipped crate that builds or links native code needs a
// review of that very version, and one that only depends on a crate of the
// same name otherwise does not. The software a review names is gated and
// listed with the texts of the crate's directory and of licenses/.
func TestNativeCrates(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "vendored", "zlib"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vendored", "zlib", "LICENSE"), []byte(mitText), 0o600); err != nil {
		t.Fatal(err)
	}
	gate := func(md cargoMetadata, reviews map[string]nativeReview) cargoResult {
		t.Helper()
		a, err := cargoShipped(md)
		if err != nil {
			t.Fatal(err)
		}
		res := cargoResult{title: "pdk 1.0.0"}
		if err := res.addCrates(md, a, realPolicy(t, ecosystemCargo), reviews, readLegal, os.ReadFile); err != nil {
			t.Fatal(err)
		}
		return res
	}
	const unreviewed = "pdk 1.0.0: native 2.0.0: builds native code, which its license expression need not cover; review what it ships and add the version to nativeReviews (G2)"
	for name, tt := range map[string]struct {
		links string
		deps  map[string]string
		want  []string
	}{
		"cc":                 {"", map[string]string{"cc": "build"}, []string{unreviewed}},
		"cmake":              {"", map[string]string{"cmake": "build"}, []string{unreviewed}},
		"links":              {"z", nil, []string{unreviewed}},
		"no native code":     {"", map[string]string{"autocfg": "build"}, nil},
		"cc for tests":       {"", map[string]string{"cc": "dev"}, nil},
		"cc as a dependency": {"", map[string]string{"cc": ""}, nil},
	} {
		if res := gate(nativeCrate(dir, tt.links, tt.deps), map[string]nativeReview{"native@2.0.1": {}}); !slices.Equal(res.findings, tt.want) {
			t.Errorf("%s: findings %q, want %q", name, res.findings, tt.want)
		}
	}

	res := gate(nativeCrate(dir, "z", nil), map[string]nativeReview{"native@2.0.0": {texts: "rquickjs", bundled: []bundledSoftware{
		{name: "zlib", version: "1.3.1", license: "MIT", dir: "vendored/zlib", texts: "wasi-libc"},
		{name: "readline", version: "8.2", license: "GPL-3.0-or-later", source: "https://example.com/readline.tar.gz"},
	}}})
	if want := []string{"pdk 1.0.0: readline 8.2: license expression GPL-3.0-or-later does not resolve to the G2 list or the cargo addendum; not admitted: GPL-3.0-or-later (G2)"}; !slices.Equal(res.findings, want) {
		t.Errorf("findings %q, want %q", res.findings, want)
	}
	if want := []string{"native 2.0.0", "readline 8.2", "zlib 1.3.1"}; !slices.Equal(components(res.crates), want) {
		t.Fatalf("components %q, want %q", components(res.crates), want)
	}
	native, zlib := res.crates[0], res.crates[2]
	if len(native.Texts) != 1 || native.Texts[0].Rel != "LICENSE" || !strings.Contains(native.Texts[0].Text, "Mees Delzenne") {
		t.Errorf("the texts of a crate that ships none = %+v", native.Texts)
	}
	var rels []string
	for _, x := range zlib.Texts {
		rels = append(rels, x.Rel)
	}
	if want := []string{"LICENSE", "LICENSE-MIT", "libc-top-half/musl/COPYRIGHT"}; !slices.Equal(rels, want) || zlib.Source != "https://static.crates.io/crates/native/2.0.0/download (vendored/zlib/)" {
		t.Errorf("zlib: texts %q from %q, want %q", rels, zlib.Source, want)
	}

	a, err := cargoShipped(nativeCrate(dir, "z", nil))
	if err != nil {
		t.Fatal(err)
	}
	for name, review := range map[string]nativeReview{
		"licenses/ of the crate":        {texts: "absent"},
		"licenses/ of bundled software": {bundled: []bundledSoftware{{name: "a", license: "MIT", texts: "absent"}}},
		"directory of bundled software": {bundled: []bundledSoftware{{name: "a", license: "MIT", dir: "absent"}}},
		"licenses/ beside a directory":  {bundled: []bundledSoftware{{name: "a", license: "MIT", dir: "vendored/zlib", texts: "absent"}}},
	} {
		if err := new(cargoResult).addCrates(nativeCrate(dir, "z", nil), a, realPolicy(t, ecosystemCargo), map[string]nativeReview{"native@2.0.0": review}, readLegal, os.ReadFile); err == nil {
			t.Errorf("%s: missing legal texts are no error", name)
		}
	}
}

// TestOwnCrates: the Rust PDK built from its path is Ruralz's own, so the
// notices do not list it, but what it depends on ships; the crate a registry
// serves under its name is a third-party one.
func TestOwnCrates(t *testing.T) {
	root, own, dep := "path+file:///w#engine@0.0.0", "ruralz-pdk", "registry+x#dep@1.0.0"
	registry := "registry+https://github.com/rust-lang/crates.io-index"
	for _, tt := range []struct {
		source *string
		want   []string
	}{
		{nil, []string{"dep 1.0.0"}},
		{&registry, []string{"dep 1.0.0", "ruralz-pdk 1.0.0"}},
	} {
		a, err := cargoShipped(cargoMetadata{
			Version: 1, WorkspaceMembers: []string{root},
			Packages: []cargoPackage{{Name: "engine", Version: "0.0.0", ID: root}, {Name: "ruralz-pdk", Version: "1.0.0", ID: own, Source: tt.source}, {Name: "dep", Version: "1.0.0", ID: dep, Source: &registry}},
			Resolve:  &cargoResolve{Nodes: []cargoNode{{ID: root, Deps: []cargoDep{{Pkg: own}}}, {ID: own, Deps: []cargoDep{{Pkg: dep}}}, {ID: dep}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := names(a.shipped); !slices.Equal(got, tt.want) {
			t.Errorf("shipped = %q, want %q", got, tt.want)
		}
	}
}

// TestReviews: everything the reviews name passes G2 of its ecosystem with a
// source and license texts, the texts of a Go module are of its reviewed
// license, every directory of licenses/ is in use, and each of its texts is of
// a license that classify knows, or one of the named others.
func TestReviews(t *testing.T) {
	used := map[string]bool{}
	check := func(ecosystem, where string, b bundledSoftware) {
		t.Helper()
		if _, finding := checkPackage(realPolicy(t, ecosystem), spdxPackage{Name: b.name, Version: b.version, Declared: b.license}); finding != "" {
			t.Errorf("%s: %s: %s", where, b.name, finding)
		}
		if b.name == "" || b.version == "" || b.source == "" && b.dir == "" || b.texts == "" && b.dir == "" {
			t.Errorf("%s: %+v names no version, source or legal texts", where, b)
		}
		used[b.texts] = true
	}
	for crate, review := range nativeReviews() {
		used[review.texts] = true
		for _, b := range review.bundled {
			check(ecosystemCargo, crate, b)
		}
	}
	for _, toolchain := range []struct {
		ecosystem, name string
		libraries       map[string][]bundledSoftware
	}{
		{ecosystemCargo, "Rust ", rustLibraries()},
		{ecosystemNuGet, compilerPackage + " ", compilerLibraries()},
		{ecosystemNuGet, "WASI SDK ", wasiLibraries()},
	} {
		for version, libraries := range toolchain.libraries {
			for _, b := range libraries {
				check(toolchain.ecosystem, toolchain.name+version, b)
			}
		}
	}
	for module, dir := range moduleTexts() {
		used[dir] = true
		texts, err := reviewedTexts(dir)
		if err != nil || !slices.ContainsFunc(texts, func(x legalText) bool { return classify(x.Text) == licenseOverrides()[module] }) {
			t.Errorf("licenses/%s holds no text of the license of %s, %q: %v", dir, module, licenseOverrides()[module], err)
		}
	}
	// Texts that classify does not know, by what they begin with.
	others := map[string]string{
		"quickjs-ng/LICENSE-UNICODE":     "UNICODE LICENSE V3\n",
		"rust/LICENSE-UNICODE":           "UNICODE LICENSE V3\n",
		"dlmalloc-c/LICENSE":             "This is a version (aka dlmalloc) of malloc/free/realloc written by\nDoug Lea and released to the public domain, ",
		"dotnet/THIRD-PARTY-NOTICES.TXT": ".NET Runtime uses third-party libraries or other resources that may be\ndistributed under licenses different than the .NET Runtime software.\n",
	}
	entries, err := licenseTexts.ReadDir("licenses")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !used[e.Name()] {
			t.Errorf("licenses/%s belongs to no reviewed software", e.Name())
		}
		texts, err := reviewedTexts(e.Name())
		if err != nil || len(texts) == 0 {
			t.Errorf("licenses/%s: %d texts, %v", e.Name(), len(texts), err)
		}
		for _, x := range texts {
			name := e.Name() + "/" + x.Rel
			start, other := others[name]
			delete(others, name)
			if x.Kind != kindLicense || other && !strings.HasPrefix(x.Text, start) || !other && !slices.Contains(allowedLicenses(), classify(x.Text)) {
				t.Errorf("licenses/%s is a %s of %s", name, x.Kind, classify(x.Text))
			}
		}
	}
	for name := range others {
		t.Errorf("licenses/%s is missing", name)
	}
}

// TestRunMainEngine runs depgate -cargo -npm end to end: a pass writes the
// notices of the npm package or compares the committed ones, findings exit 1,
// and -npm needs the crates of an engine.
func TestRunMainEngine(t *testing.T) {
	root := noticeRoot(t)
	depgate := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := runMain(t.Context(), append([]string{"-C", root}, args...), strings.NewReader(fixture(t, "cargo-engine.json")), &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}
	const pass = "depgate: G2 passes over the 5 components of the engine @example/pdk 1.2.0 ships\n" //nolint:gosec // G101: a line of the report.
	dir := filepath.Join(t.TempDir(), "notices")
	if code, stdout, stderr := depgate("-cargo", "-", "-npm", npmPDK(), "-notices", dir); code != 0 || stdout != pass+"depgate: wrote THIRD_PARTY_LICENSES and NOTICE of @example/pdk 1.2.0 under "+dir+"\n" {
		t.Fatalf("-notices: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, stdout, stderr := depgate("-cargo", "-", "-npm", npmPDK(), "-check", dir); code != 0 || !strings.HasPrefix(stdout, pass) {
		t.Errorf("-check of what -notices wrote: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if err := os.Remove(filepath.Join(dir, noticeName)); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := depgate("-cargo", "-", "-npm", npmPDK(), "-check", dir); code != 1 || !strings.Contains(stderr, "/NOTICE is missing") {
		t.Errorf("-check without a NOTICE: exit %d, stderr %q", code, stderr)
	}
	bad, _ := engineTree(t, `{"name": "@example/pdk", "version": "1.2.0", "dependencies": {"a": "1"}}`, "")
	if code, stdout, stderr := depgate("-cargo", "-", "-npm", bad); code != 1 || stdout != "" || !strings.HasPrefix(stderr, "@example/pdk 1.2.0: package.json depends on a: ") {
		t.Errorf("a dependency: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if code, _, stderr := depgate("-cargo", "-", "-npm", t.TempDir()); code != 2 || !strings.HasPrefix(stderr, "depgate: reading the manifest of the npm package: ") {
		t.Errorf("no package: exit %d, stderr %q", code, stderr)
	}
	for _, args := range [][]string{{"-npm", npmPDK()}, {"-npm", npmPDK(), "-gomod", "sdk/go"}} {
		if code, _, stderr := depgate(args...); code != 2 || !strings.HasPrefix(stderr, "depgate: -npm names the package whose engine the crates of -cargo build; give -cargo with it") {
			t.Errorf("%q: exit %d, stderr %q", args, code, stderr)
		}
	}
}

// TestTypeScriptPDKNotices holds the notices committed in sdk/typescript,
// which the published npm package carries, to the package, the lock file of
// its engine and its toolchain without running cargo, which make supply-chain
// does: they name the version of package.json and list the crates of the lock
// file that the engine holds, what their reviews and the toolchain's add, and
// nothing else, each with the texts of licenses/.
func TestTypeScriptPDKNotices(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	dir := filepath.Join(root, "sdk", "typescript")
	read := func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // A file of the TypeScript PDK under test.
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	pkg, err := readNPMPackage(dir, os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	if names := pkg.brings(); len(names) > 0 {
		t.Errorf("sdk/typescript/package.json depends on %q", names)
	}
	locked := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^name = "([^"]+)"\nversion = "([^"]+)"$`).FindAllStringSubmatch(read("sdk/Cargo.lock"), -1) {
		locked[m[1]+"@"+m[2]] = true
	}
	want := map[string]string{}
	add := func(bundled []bundledSoftware) {
		for _, b := range bundled {
			want[b.name+" "+b.version] = b.texts
		}
	}
	for crate, review := range nativeReviews() {
		if !locked[crate] {
			t.Errorf("nativeReviews reviews %s, which sdk/Cargo.lock does not resolve", crate)
		}
		want[strings.Replace(crate, "@", " ", 1)] = review.texts
		add(review.bundled)
	}
	rust, err := pinnedRust(filepath.Join(dir, "engine"), filepath.Join(root, "sdk"), os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	if len(rustLibraries()[rust]) == 0 {
		t.Errorf("rustLibraries reviews no Rust %s, which sdk/typescript/engine pins", rust)
	}
	add(rustLibraries()[rust])

	third := read("sdk/typescript/" + thirdPartyName)
	if title := pkg.Name + " " + pkg.Version; !strings.HasPrefix(third, "THIRD_PARTY_LICENSES for "+title+"\n") {
		t.Errorf("sdk/typescript/THIRD_PARTY_LICENSES is not for %s: run make generate", title)
	}
	_, list, _ := strings.Cut(third, "\nComponents:\n")
	list, _, _ = strings.Cut(list, "\n\n")
	var got []string
	for line := range strings.SplitSeq(list, "\n") {
		component, _, _ := strings.Cut(strings.TrimSpace(line), ": ")
		got = append(got, component)
	}
	if wanted := slices.Sorted(maps.Keys(want)); !slices.Equal(got, wanted) {
		t.Errorf("sdk/typescript/THIRD_PARTY_LICENSES lists %q, want %q: run make generate", got, wanted)
	}
	for component, dir := range want {
		texts, err := reviewedTexts(dir)
		if err != nil {
			t.Fatal(err)
		}
		_, section, _ := strings.Cut(third, sectionRule+"\n"+component+"\n")
		section, _, _ = strings.Cut(section, sectionRule)
		for _, x := range texts {
			if !strings.Contains(section, x.Rel+":\n\n"+x.Text) {
				t.Errorf("sdk/typescript/THIRD_PARTY_LICENSES lacks %s of %s: run make generate", x.Rel, component)
			}
		}
	}
	if notice := read("sdk/typescript/" + noticeName); notice != read("NOTICE") {
		t.Error("sdk/typescript/NOTICE is not the repository NOTICE: run make generate")
	}
}
