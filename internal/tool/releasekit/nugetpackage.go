// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"
)

// The members of the C# PDK's package that are no files of the repository.
const (
	nugetNuspec       = csharpPDKPackage + ".nuspec"
	nugetContentTypes = "[Content_Types].xml"
	nugetRelations    = "_rels/.rels"
	// nugetSignature is the member that nuget.org adds to every package, its
	// own signature.
	nugetSignature = ".signature.p7s"
)

// nugetVersionToken stands for the version in the nuspec of the repository.
const nugetVersionToken = "$version$"

// nugetBuilt maps each member that make pdk-dotnet compiles to its file below
// sdk/dotnet.
func nugetBuilt() map[string]string {
	const generators = csharpPDKPackage + ".Generators"
	out := func(project, file string) string { return "bin/out/" + project + "/Release/net10.0/" + file }
	return map[string]string{
		"lib/net10.0/" + csharpPDKPackage + ".dll":   out(csharpPDKPackage, csharpPDKPackage+".dll"),
		"lib/net10.0/" + csharpPDKPackage + ".xml":   out(csharpPDKPackage, csharpPDKPackage+".xml"),
		"analyzers/dotnet/cs/" + generators + ".dll": out(generators, generators+".dll"),
	}
}

// nugetKept lists the members that the package holds as sdk/dotnet does.
func nugetKept() []string {
	return append([]string{
		"README.md",
		"build/" + csharpPDKPackage + ".props",
		"build/" + csharpPDKPackage + ".targets",
		"build/pdk.c",
	}, pdkLegalFiles()...)
}

// nugetProperties is what the release reads of the Directory.Build.props of
// sdk/dotnet.
type nugetProperties struct {
	Versions []string `xml:"PropertyGroup>Version"`
	Packable []string `xml:"PropertyGroup>IsPackable"`
}

// csharpPDKVersion reads the version that the properties of sdk/dotnet declare.
func csharpPDKVersion(props []byte) (string, error) {
	var p nugetProperties
	if err := xml.Unmarshal(props, &p); err != nil {
		return "", fmt.Errorf("%s: %w", csharpPDKProperties, err)
	}
	if len(p.Versions) != 1 || p.Versions[0] == "" {
		return "", fmt.Errorf("%s declares the versions %q, not one", csharpPDKProperties, p.Versions)
	}
	return p.Versions[0], nil
}

// csharpPDKPrivate reports whether the properties keep the package from
// nuget.org: so they do while no release serves the language.
func csharpPDKPrivate(props []byte) bool {
	var p nugetProperties
	err := xml.Unmarshal(props, &p)
	return err == nil && slices.ContainsFunc(p.Packable, func(v string) bool { return strings.EqualFold(v, "false") })
}

// nugetMembers makes the members of the package: those that tree, the files
// of sdk/dotnet, holds, the nuspec with the version, the compiled ones of
// built, by member, and the two parts by which the format OPC describes them.
func nugetMembers(version string, tree repoTree, built map[string][]byte) ([]member, error) {
	var ms []member
	add := func(name string, data []byte) { ms = append(ms, member{Path: name, Mode: modeFile, Data: data}) }
	for _, name := range append(nugetKept(), nugetNuspec) {
		data, ok := tree[name]
		if !ok {
			return nil, fmt.Errorf("%s/%s is missing", csharpPDKDir, name)
		}
		if name == nugetNuspec {
			data = bytes.ReplaceAll(data, []byte(nugetVersionToken), []byte(version))
		}
		add(name, data)
	}
	for _, name := range slices.Sorted(maps.Keys(built)) {
		data := built[name]
		if path.Ext(name) == ".xml" {
			// The compiler writes the documentation with the line ends of its
			// system.
			data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		}
		add(name, data)
	}
	add(nugetContentTypes, nugetTypes(ms))
	add(nugetRelations, []byte(xml.Header+`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`+"\n"+
		`  <Relationship Type="http://schemas.microsoft.com/packaging/2010/07/manifest" Target="/`+nugetNuspec+`" Id="R0" />`+"\n"+
		`</Relationships>`+"\n"))
	sortMembers(ms)
	return ms, checkMembers(ms)
}

// nugetTypes describes the members ms for the format OPC: a type for each
// extension, and one for each member without.
func nugetTypes(ms []member) []byte {
	lines := []string{`  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml" />`}
	for _, m := range ms {
		if ext := strings.TrimPrefix(path.Ext(m.Path), "."); ext != "" {
			lines = append(lines, `  <Default Extension="`+ext+`" ContentType="application/octet" />`)
		} else {
			lines = append(lines, `  <Override PartName="/`+m.Path+`" ContentType="application/octet" />`)
		}
	}
	slices.Sort(lines)
	return []byte(xml.Header + `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` + "\n" +
		strings.Join(slices.Compact(lines), "\n") + "\n</Types>\n")
}

// The signatures of the records of a zip, and the bytes of each record without
// its names.
const (
	zipLocal        = 0x04034b50
	zipCentral      = 0x02014b50
	zipCentralBytes = 46
	zipEnd          = 0x06054b50
	zipEndBytes     = 22
)

// writeNuGet writes the members as a package: a zip that stores each of them
// uncompressed, in the order given, at the first date that a zip can hold. It
// writes the records itself, since ruralz plugin init pins the digest of the
// package, which the zip writer of another Go release could change.
func writeNuGet(ms []member) []byte {
	const (
		reader = 20 // 2.0, the version of the format that a reader needs.
		stored = 0
		day    = 1<<5 | 1 // 1980-01-01.
	)
	u16 := func(n int) uint16 { return uint16(n) } //nolint:gosec // G115: a dozen members with short names.
	u32 := func(n int) uint32 { return uint32(n) } //nolint:gosec // G115: a few hundred kilobytes.
	le := binary.LittleEndian
	var out, central []byte
	for _, m := range ms {
		// What both records of a member hold: the version, no flags, the
		// method, the time and the date, the digest, the sizes, and the lengths
		// of the name and of the extra field.
		var f []byte
		for _, v := range []uint16{reader, 0, stored, 0, day} {
			f = le.AppendUint16(f, v)
		}
		for _, v := range []uint32{crc32.ChecksumIEEE(m.Data), u32(len(m.Data)), u32(len(m.Data))} {
			f = le.AppendUint32(f, v)
		}
		f = le.AppendUint16(le.AppendUint16(f, u16(len(m.Path))), 0)

		central = le.AppendUint16(le.AppendUint32(central, zipCentral), reader)
		central = append(central, f...)
		// No comment, the first disk, no attributes.
		central = append(central, make([]byte, 10)...)
		central = append(le.AppendUint32(central, u32(len(out))), m.Path...)

		out = append(le.AppendUint32(out, zipLocal), f...)
		out = append(append(out, m.Path...), m.Data...)
	}
	at := u32(len(out))
	// The end: the first disk, the members on it and in all, the central
	// records and no comment.
	out = le.AppendUint32(le.AppendUint32(append(out, central...), zipEnd), 0)
	out = le.AppendUint16(le.AppendUint16(out, u16(len(ms))), u16(len(ms)))
	out = le.AppendUint32(le.AppendUint32(out, u32(len(central))), at)
	return le.AppendUint16(out, 0)
}

// unsignedNuGet returns a package as it was before nuget.org added its
// signature: without that member and its record, each later member and the
// central records so much nearer to the start. A package without a signature is
// returned as it is.
func unsignedNuGet(data []byte) ([]byte, error) {
	malformed := errors.New("the package is no zip as NuGet writes one")
	if len(data) < zipEndBytes {
		return nil, malformed
	}
	le := binary.LittleEndian
	end := slices.Clone(data[len(data)-zipEndBytes:])
	size, start := le.Uint32(end[12:]), le.Uint32(end[16:])
	if le.Uint32(end) != zipEnd || uint64(start)+uint64(size)+zipEndBytes != uint64(len(data)) {
		return nil, malformed
	}
	var records [][]byte
	var signature []byte
	for rest := data[start : uint64(start)+uint64(size)]; len(rest) > 0; {
		if len(rest) < zipCentralBytes || le.Uint32(rest) != zipCentral {
			return nil, malformed
		}
		name := zipCentralBytes + int(le.Uint16(rest[28:]))
		next := name + int(le.Uint16(rest[30:])) + int(le.Uint16(rest[32:]))
		if next > len(rest) {
			return nil, malformed
		}
		switch {
		case string(rest[zipCentralBytes:name]) != nugetSignature:
			records = append(records, slices.Clone(rest[:next]))
		case signature != nil:
			return nil, malformed
		default:
			signature = rest[:next]
			for _, n := range []uint16{zipCentralBytes, le.Uint16(rest[28:]), le.Uint16(rest[30:]), le.Uint16(rest[32:])} {
				size -= uint32(n)
			}
		}
		rest = rest[next:]
	}
	if signature == nil {
		return data, nil
	}
	// The signature's member ends where the next one starts, or the records do.
	from, to := le.Uint32(signature[42:]), start
	for _, r := range records {
		if at := le.Uint32(r[42:]); at > from {
			to = min(to, at)
		}
	}
	if from > to {
		return nil, malformed
	}
	out := slices.Concat(data[:from], data[to:start])
	for _, r := range records {
		if at := le.Uint32(r[42:]); at > from {
			le.PutUint32(r[42:], at-(to-from))
		}
		out = append(out, r...)
	}
	members := le.Uint16(end[10:]) - 1
	le.PutUint16(end[8:], members)
	le.PutUint16(end[10:], members)
	le.PutUint32(end[12:], size)
	le.PutUint32(end[16:], start-(to-from))
	return append(out, end...), nil
}

// contentHash is the digest by which a lock file of NuGet names a package: the
// SHA-512 of the package without the signature of nuget.org, in base64.
func contentHash(data []byte) (string, error) {
	unsigned, err := unsignedNuGet(data)
	if err != nil {
		return "", err
	}
	sum := sha512.Sum512(unsigned)
	return base64.StdEncoding.EncodeToString(sum[:]), nil
}

// nugetPackage is a package of the C# PDK.
type nugetPackage struct {
	// Version is the version that its nuspec declares.
	Version string
	// Files are its members by path, without the signature of nuget.org.
	Files map[string][]byte
	// ContentHash is the digest that lock files name it by.
	ContentHash string
}

// fileName is how a folder that NuGet reads as a feed names the package's file.
func (p nugetPackage) fileName() string { return csharpPDKPackage + "." + p.Version + ".nupkg" }

// readNuGetPackage reads a package of the C# PDK.
func readNuGetPackage(data []byte) (p nugetPackage, err error) {
	if p.ContentHash, err = contentHash(data); err != nil {
		return p, err
	}
	stored, err := readZip(data)
	if err != nil {
		return p, err
	}
	p.Files = map[string][]byte{}
	for _, m := range stored {
		if !m.Regular {
			return p, fmt.Errorf("member %s is no file", m.Path)
		}
		if _, twice := p.Files[m.Path]; twice {
			return p, fmt.Errorf("member %s appears twice", m.Path)
		}
		if m.Path != nugetSignature {
			p.Files[m.Path] = m.Data
		}
	}
	nuspec, ok := p.Files[nugetNuspec]
	if !ok {
		return p, fmt.Errorf("the package has no %s", nugetNuspec)
	}
	var s struct {
		ID      string `xml:"metadata>id"`
		Version string `xml:"metadata>version"`
	}
	if err := xml.Unmarshal(nuspec, &s); err != nil {
		return p, fmt.Errorf("%s: %w", nugetNuspec, err)
	}
	if s.ID != csharpPDKPackage || s.Version == "" {
		return p, fmt.Errorf("%s names the package %q at version %q, not a version of %s", nugetNuspec, s.ID, s.Version, csharpPDKPackage)
	}
	p.Version = s.Version
	return p, nil
}

// packNuGetOptions are the flags of `releasekit pack-nuget`.
type packNuGetOptions struct {
	// root is the repository root.
	root string
	// out is the directory that receives the package; absent or empty.
	out string
	// pinned is the content hash that `ruralz plugin init` writes into the lock
	// file of a project.
	pinned string
}

// runPackNuGet writes the package of the C# PDK from sdk/dotnet and the
// assemblies that make pdk-dotnet compiled there, into a folder that NuGet
// reads as a feed, and returns its path. A package that ruralz plugin init does
// not pin is a finding: no project that it makes could restore it.
func runPackNuGet(ctx context.Context, o packNuGetOptions, git gitRunner) (file string, findings []string, err error) {
	tree, err := readRepoTree(ctx, git, o.root, csharpPDKDir)
	if err != nil {
		return "", nil, err
	}
	version, err := csharpPDKVersion(tree[path.Base(csharpPDKProperties)])
	if err != nil {
		return "", nil, err
	}
	built := map[string][]byte{}
	for name, file := range nugetBuilt() {
		if built[name], err = os.ReadFile(filepath.Join(o.root, filepath.FromSlash(csharpPDKDir), filepath.FromSlash(file))); err != nil {
			return "", nil, fmt.Errorf("%w (run make pdk-dotnet)", err)
		}
	}
	ms, err := nugetMembers(version, tree, built)
	if err != nil {
		return "", nil, err
	}
	data := writeNuGet(ms)
	p, err := readNuGetPackage(data)
	if err != nil {
		return "", nil, err
	}
	if err := ensureEmptyDir(o.out); err != nil {
		return "", nil, err
	}
	file = filepath.Join(o.out, p.fileName())
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return "", nil, err
	}
	return file, pinnedProblem(p, o.pinned), nil
}

// pinnedProblem is the finding for a package that `ruralz plugin init` does not
// pin.
func pinnedProblem(p nugetPackage, pinned string) []string {
	if p.ContentHash == pinned {
		return nil
	}
	return []string{fmt.Sprintf("its content hash is %s, and ruralz plugin init pins %s: write it into ContentHash of internal/cli/plugin/csharp, and raise Version in %s if %s is published",
		p.ContentHash, cmp.Or(pinned, "none"), csharpPDKProperties, p.Version)}
}

// nugetProblems audits a package of the C# PDK, whose bytes are data: exactly
// the members that nugetMembers makes of sdk/dotnet and of the compiled ones,
// in the bytes that writeNuGet gives them; a version the pipeline publishes,
// the one that sdk/dotnet declares; the legal files of the package; the digest
// that ruralz plugin init pins; and assemblies that name no path of the machine
// which built them in the checkout at root, since a build elsewhere would then
// have other bytes.
func nugetProblems(data []byte, p nugetPackage, tree repoTree, repo repoFiles, root, pinned string) ([]string, error) {
	var a audit
	built := map[string][]byte{}
	for _, name := range slices.Sorted(maps.Keys(nugetBuilt())) {
		file := p.Files[name]
		built[name] = file
		for _, dir := range slices.Compact([]string{root, filepath.ToSlash(root)}) {
			if bytes.Contains(file, []byte(dir)) || bytes.Contains(file, utf16Bytes(dir)) {
				a.add("%s names a path of the machine that built it, below %s: another machine would build other bytes", name, dir)
			}
		}
	}
	version, err := csharpPDKVersion(tree[path.Base(csharpPDKProperties)])
	if err != nil {
		return nil, err
	}
	if version != p.Version {
		a.add("is of version %s, but %s declares %s", p.Version, csharpPDKProperties, version)
	}
	if _, ok := parseReleaseTag("v" + p.Version); !ok {
		a.add("version %q is not X.Y.Z, the only versions a PDK is published at", p.Version)
	}
	ms, err := nugetMembers(p.Version, tree, built)
	if err != nil {
		return nil, err
	}
	want := map[string][]byte{}
	for _, m := range ms {
		want[m.Path] = m.Data
	}
	for _, name := range slices.Sorted(maps.Keys(p.Files)) {
		switch expected, ok := want[name]; {
		case !ok:
			a.add("holds %s, which the package does not include", name)
		case !bytes.Equal(p.Files[name], expected):
			a.add("%s differs from what %s gives", name, csharpPDKDir)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if _, ok := p.Files[name]; !ok && !slices.Contains(pdkLegalFiles(), name) {
			a.add("lacks %s: run make pdk-dotnet", name)
		}
	}
	a.findings = append(a.findings, legalFileProblems(p.Files, repo, csharpPDKPackage+" "+p.Version)...)
	if len(a.findings) == 0 && !bytes.Equal(data, writeNuGet(ms)) {
		a.add("is not written as releasekit pack-nuget writes it, so a rebuild has other bytes")
	}
	if len(a.findings) == 0 {
		a.findings = pinnedProblem(p, pinned)
	}
	return a.findings, nil
}

// utf16Bytes is how an assembly holds the text of a string literal.
func utf16Bytes(text string) []byte {
	var out []byte
	for _, unit := range utf16.Encode([]rune(text)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return out
}

// packageNuGet reads the package that make pdk-dotnet wrote of the C# PDK and
// audits it: its bytes, what it holds and the findings. Without a package the
// bytes are nil, which is a finding for a release.
func packageNuGet(ctx context.Context, o pdkPackageOptions, git gitRunner, repo repoFiles) (data []byte, p nugetPackage, findings []string, err error) {
	if o.nuget == "" {
		if versionKind(o.version) == kindRelease {
			findings = []string{fmt.Sprintf("%s: the release %s has no package of it: build it with make pdk-dotnet", csharpPDKPackage, o.version)}
		}
		return nil, p, findings, nil
	}
	data, err = os.ReadFile(o.nuget)
	if err != nil {
		return nil, p, nil, fmt.Errorf("%w (run make pdk-dotnet first)", err)
	}
	p, err = readNuGetPackage(data)
	if err != nil {
		return nil, p, nil, fmt.Errorf("%s: %w", o.nuget, err)
	}
	tree, err := readRepoTree(ctx, git, o.root, csharpPDKDir)
	if err != nil {
		return nil, p, nil, err
	}
	root, err := realPath(o.root)
	if err != nil {
		return nil, p, nil, err
	}
	problems, err := nugetProblems(data, p, tree, repo, root, o.nugetPinned)
	if err != nil {
		return nil, p, nil, err
	}
	for _, f := range problems {
		findings = append(findings, csharpPDKPackage+": "+f)
	}
	return data, p, findings, nil
}
