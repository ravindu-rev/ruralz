// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/zip"
	"bytes"
	"embed"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
)

// The copy of the compiler of C# Plugins holds the NuGet packages that
// scripts/install-tools.sh pins, as the files of a release of this repository
// that is none of Ruralz. The script asks it for a package that the package's
// feed does not give (docs/engineering/02-repository-layout-and-conventions.md,
// "C# PDK toolchain").
const (
	// packagesScript pins the packages.
	packagesScript = "scripts/install-tools.sh"
	// compilerPackage is the compiler, whose version the copy has. The script
	// writes ids in lower case.
	compilerPackage = "microsoft.dotnet.ilcompiler.llvm"
	// compilerLicense is the license that each of the packages declares.
	compilerLicense = "MIT"
	// compilerNotices is the file in which each of them names the software of
	// others that it holds.
	compilerNotices = "THIRD-PARTY-NOTICES.TXT"
)

// compilerCopyTag is the tag of the release that holds the copy of the compiler
// of version. It names no release of Ruralz: parseReleaseTag does not read it.
func compilerCopyTag(version string) string { return "dotnet-compiler-" + version }

// packageFeed is a feed of NuGet packages.
type packageFeed struct {
	// Name and URL are the key and the value of the source in the nuget.config
	// of a project that ruralz plugin init makes.
	Name, URL string
}

// packageFeeds are the feeds by the names that packagesScript gives them.
func packageFeeds() map[string]packageFeed {
	return map[string]packageFeed{
		"experimental": {"dotnet-experimental", "https://pkgs.dev.azure.com/dnceng/public/_packaging/dotnet-experimental/nuget/v3/index.json"},
		"nuget.org":    {"nuget.org", "https://api.nuget.org/v3/index.json"},
	}
}

// heldSoftware is software of others that a package of the compiler holds.
type heldSoftware struct {
	// Name and Version name it, License names its license and Source is where
	// its source is.
	Name, Version, License, Source string
	// Texts are the files of its license below licenses/.
	Texts []string
}

// compilerReviews are the reviews of what each pinned package holds, by
// <id>@<version>: the software of others whose license text the package lacks,
// since its own notices have the texts of the rest. Another version of a package
// needs another review.
func compilerReviews() map[string][]heldSoftware {
	const compiler = "@10.0.0-rc.1.26357.1"
	// The part of the compiler that writes WebAssembly links LLVM, and with it
	// the regular expressions of LLVM's support library. Its zlib is the host's.
	llvm := []heldSoftware{{
		Name: "LLVM", Version: "18.1.3", License: "Apache-2.0 WITH LLVM-exception, with regular expressions under the licenses of Henry Spencer and of the University of California",
		Source: "https://github.com/llvm/llvm-project/tree/llvmorg-18.1.3", Texts: []string{"llvm/LICENSE.TXT", "llvm/COPYRIGHT.regex"},
	}}
	return map[string][]heldSoftware{
		compilerPackage + compiler:                          nil,
		"runtime.linux-arm64." + compilerPackage + compiler: llvm,
		"runtime.linux-x64." + compilerPackage + compiler:   llvm,
		"runtime.win-x64." + compilerPackage + compiler:     llvm,
		"runtime.wasi-wasm." + compilerPackage + compiler: {{
			Name: "ICU", Version: "68.2", License: "Unicode-DFS-2016, with parts under the licenses of others that its text lists",
			Source: "https://github.com/dotnet/icu/tree/5974b6862e988bf6cfac08b2a8721e13aa955574", Texts: []string{"icu/LICENSE"},
		}},
		"microsoft.net.illink.tasks@10.0.12": {{
			Name: "Mono.Cecil", Version: "0.11.5", License: "MIT",
			Source: "https://github.com/dotnet/dotnet/tree/95017c711e6afc1085133d440e42b4bd78155701/src/cecil", Texts: []string{"cecil/LICENSE.txt"},
		}},
	}
}

// compilerTexts are the license texts that the copy adds: that of .NET, and
// those that compilerReviews names.
//
//go:embed licenses
var compilerTexts embed.FS

// pinnedPackage is a package that packagesScript pins.
type pinnedPackage struct {
	// Feed is the name that the script gives its feed, ID its id in lower case.
	Feed, ID, Version, SHA256 string
}

// fileName is the name that a feed gives the file of the package.
func (p pinnedPackage) fileName() string { return p.ID + "." + p.Version + ".nupkg" }

// pinnedPackages reads the packages that the script of the repository at root
// pins, each in a line of its function nuget_packages.
func pinnedPackages(root string) ([]pinnedPackage, error) {
	script, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(packagesScript))) //nolint:gosec // G304: the script of the repository root given on the command line.
	if err != nil {
		return nil, err
	}
	_, list, opened := strings.Cut(string(script), "\n  cat <<'PACKAGES'\n")
	list, _, closed := strings.Cut(list, "\nPACKAGES\n")
	if !opened || !closed {
		return nil, fmt.Errorf("%s lists no packages", packagesScript)
	}
	entry := regexp.MustCompile(`^(\S+) ([a-z0-9.-]+) ([0-9][0-9A-Za-z.-]*) ([0-9a-f]{64})$`)
	var out []pinnedPackage
	for line := range strings.SplitSeq(list, "\n") {
		m := entry.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("%s lists %q, not a feed, an id, a version and a SHA-256", packagesScript, line)
		}
		if _, ok := packageFeeds()[m[1]]; !ok {
			return nil, fmt.Errorf("%s takes %s from %s, a feed that packageFeeds does not know", packagesScript, m[2], m[1])
		}
		out = append(out, pinnedPackage{Feed: m[1], ID: m[2], Version: m[3], SHA256: m[4]})
	}
	return out, nil
}

// compilerFile is a package of the copy.
type compilerFile struct {
	pinnedPackage
	// Repository and Commit are where Microsoft built it from.
	Repository, Commit string
	// Holds is its review.
	Holds []heldSoftware
	data  []byte
}

// readCompilerFile reads the file of a pinned package from the directory dir. A
// file that is not the pinned one, and a package of which the text of the copy
// would say something wrong, are findings.
func readCompilerFile(dir string, p pinnedPackage, reviews map[string][]heldSoftware) (compilerFile, []string, error) {
	f := compilerFile{pinnedPackage: p}
	var err error
	f.data, err = os.ReadFile(filepath.Join(dir, p.fileName())) //nolint:gosec // G304: a package that the repository's own script pins.
	if errors.Is(err, fs.ErrNotExist) {
		return f, []string{fmt.Sprintf("%s is not in %s: run %s nuget-packages", p.fileName(), filepath.ToSlash(dir), packagesScript)}, nil
	}
	if err != nil {
		return f, nil, err
	}
	if got := sha256Hex(f.data); got != p.SHA256 {
		return f, []string{fmt.Sprintf("%s has the SHA-256 %s, and %s pins %s", p.fileName(), got, packagesScript, p.SHA256)}, nil
	}
	spec, notices, err := readNuspec(f.data)
	if err != nil {
		return f, nil, fmt.Errorf("%s: %w", p.fileName(), err)
	}
	f.Repository, f.Commit = spec.Repository.URL, spec.Repository.Commit

	var a audit
	if !strings.EqualFold(spec.ID, p.ID) || spec.Version != p.Version {
		a.add("%s is %s %s", p.fileName(), spec.ID, spec.Version)
	}
	if spec.License != compilerLicense {
		a.add("%s is under the license %q, and the text of the copy says %s of every package", p.fileName(), spec.License, compilerLicense)
	}
	if !notices {
		a.add("%s has no %s, where the text of the copy says that its notices are", p.fileName(), compilerNotices)
	}
	if !strings.HasPrefix(f.Repository, "https://") || f.Commit == "" {
		a.add("%s names no commit of a repository as its source", p.fileName())
	}
	var ok bool
	if f.Holds, ok = reviews[p.ID+"@"+p.Version]; !ok {
		a.add("%s has no review: look which software of others it holds whose license text its %s lacks, and add the version to compilerReviews", p.fileName(), compilerNotices)
	}
	return f, a.findings, nil
}

// nuspec is what the copy reads of a package's manifest.
type nuspec struct {
	ID         string `xml:"metadata>id"`
	Version    string `xml:"metadata>version"`
	License    string `xml:"metadata>license"`
	Repository struct {
		URL    string `xml:"url,attr"`
		Commit string `xml:"commit,attr"`
	} `xml:"metadata>repository"`
}

// readNuspec reads the manifest of a package, the one .nuspec file at its root,
// and whether compilerNotices is beside it.
func readNuspec(data []byte) (spec nuspec, notices bool, err error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return spec, false, err
	}
	var manifest *zip.File
	for _, f := range zr.File {
		switch {
		case f.Name == compilerNotices:
			notices = true
		case path.Ext(f.Name) != ".nuspec" || strings.Contains(f.Name, "/"):
		case manifest != nil:
			return spec, false, fmt.Errorf("it has two manifests, %s and %s", manifest.Name, f.Name)
		default:
			manifest = f
		}
	}
	if manifest == nil {
		return spec, false, errors.New("it has no manifest")
	}
	r, err := manifest.Open()
	if err != nil {
		return spec, false, err
	}
	defer func() { _ = r.Close() }()
	text, err := io.ReadAll(r)
	if err != nil {
		return spec, false, fmt.Errorf("%s: %w", manifest.Name, err)
	}
	// NuGet writes the manifest with a byte order mark.
	if err := xml.Unmarshal(bytes.TrimPrefix(text, []byte("\uFEFF")), &spec); err != nil {
		return spec, false, fmt.Errorf("%s: %w", manifest.Name, err)
	}
	return spec, notices, nil
}

// compilerCopyOptions are the flags of `releasekit compiler-copy`.
type compilerCopyOptions struct {
	// root is the repository root.
	root string
	// packages is the directory into which packagesScript installs the
	// packages.
	packages string
	// out is the directory that receives the copy; absent or empty.
	out string
}

// runCompilerCopy writes the copy: the pinned packages, readmeMember, which says
// what they are, where they come from and under which licenses, and the checksums
// of these files. It returns the tag of the release that the copy is for, and the
// findings; with any, nothing is written.
func runCompilerCopy(o compilerCopyOptions, reviews map[string][]heldSoftware) (tag string, findings []string, err error) {
	pinned, err := pinnedPackages(o.root)
	if err != nil {
		return "", nil, err
	}
	at := slices.IndexFunc(pinned, func(p pinnedPackage) bool { return p.ID == compilerPackage })
	if at < 0 {
		return "", nil, fmt.Errorf("%s lists no %s", packagesScript, compilerPackage)
	}
	version := pinned[at].Version
	var files []compilerFile
	for _, p := range pinned {
		f, problems, err := readCompilerFile(o.packages, p, reviews)
		if err != nil {
			return "", nil, err
		}
		findings = append(findings, problems...)
		files = append(files, f)
	}
	if len(findings) > 0 {
		return "", findings, nil
	}
	text, err := compilerCopyText(version, files)
	if err != nil {
		return "", nil, err
	}

	if err := ensureEmptyDir(o.out); err != nil {
		return "", nil, err
	}
	content := map[string][]byte{readmeMember: []byte(text)}
	for _, f := range files {
		content[f.fileName()] = f.data
	}
	var sums strings.Builder
	for _, name := range slices.Sorted(maps.Keys(content)) {
		sums.WriteString(sha256Hex(content[name]) + "  " + name + "\n")
	}
	content[checksumsName] = []byte(sums.String())
	for _, name := range slices.Sorted(maps.Keys(content)) {
		if err := os.WriteFile(filepath.Join(o.out, name), content[name], 0o600); err != nil {
			return "", nil, err
		}
	}
	return compilerCopyTag(version), nil, nil
}

// compilerCopyText is the text of the copy of the compiler of version, in
// Markdown: the release that holds the copy shows it too.
func compilerCopyText(version string, files []compilerFile) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "# Copy of the C# compiler %s\n\n", version)
	fmt.Fprintf(&b, "This is no release of [Ruralz](%s). It is a copy of the NuGet packages with which the .NET SDK compiles a C# Plugin, for the day when a feed no longer has one of them. ", repoURL)
	fmt.Fprintf(&b, "Each package is the file of its feed, byte for byte, and `sha256sum --check %s` checks them all. ", checksumsName)
	fmt.Fprintf(&b, "[A copy of the compiler](%s) says how a Plugin project takes its packages from here.\n\n", csharp.CopyGuide)
	b.WriteString("| Package | Feed | Source |\n|---|---|---|\n")
	feeds := packageFeeds()
	var from []packageFeed
	for _, f := range files {
		feed := feeds[f.Feed]
		if !slices.Contains(from, feed) {
			from = append(from, feed)
		}
		fmt.Fprintf(&b, "| `%s` | %s | [%s at %.12s](%s/tree/%s) |\n", f.fileName(), feed.Name, strings.TrimPrefix(f.Repository, "https://github.com/"), f.Commit, f.Repository, f.Commit)
	}
	b.WriteString("\n")
	for _, feed := range from {
		fmt.Fprintf(&b, "- %s: <%s>\n", feed.Name, feed.URL)
	}

	b.WriteString("\n## Licenses\n\n")
	fmt.Fprintf(&b, "Microsoft publishes the packages under the %s license of .NET, and `%s` in each of them has the notices of the software of others that it holds. The texts that the packages lack are below:\n\n", compilerLicense, compilerNotices)
	texts := []heldSoftware{{Name: ".NET", License: compilerLicense, Texts: []string{"dotnet/LICENSE.TXT"}}}
	in := map[string][]string{}
	for _, f := range files {
		for _, s := range f.Holds {
			if in[s.Name] == nil {
				texts = append(texts, s)
			}
			in[s.Name] = append(in[s.Name], "`"+f.ID+"`")
		}
	}
	for _, s := range texts {
		where := "every package"
		if held := in[s.Name]; held != nil {
			where = joinAnd(held)
		}
		fmt.Fprintf(&b, "- %s: %s. It is in %s", strings.TrimSpace(s.Name+" "+s.Version), s.License, where)
		if s.Source != "" {
			fmt.Fprintf(&b, ", and its source is at <%s>", s.Source)
		}
		b.WriteString(".\n")
	}
	for _, s := range texts {
		for _, name := range s.Texts {
			text, err := compilerTexts.ReadFile("licenses/" + name)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&b, "\n<details>\n<summary>%s: %s</summary>\n\n```text\n%s\n```\n\n</details>\n", s.Name, path.Base(name), strings.Trim(string(text), "\n"))
		}
	}
	return b.String(), nil
}
