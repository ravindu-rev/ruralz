// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestPackNuGet: the package holds what sdk/dotnet keeps in it, the nuspec with
// the version and the compiled assemblies, and nothing else of that directory.
// Its bytes depend on nothing but those: its members are stored in the order of
// their names and dated the first day a zip can hold, and a second run writes
// the same.
func TestPackNuGet(t *testing.T) {
	fx := newPDKFixture(t)
	want := nugetBytes(fx.nuget)
	sum := sha512.Sum512(want)
	pinned := base64.StdEncoding.EncodeToString(sum[:])
	for _, run := range []string{"first", "second"} {
		out := filepath.Join(t.TempDir(), "package")
		file, findings, err := runPackNuGet(t.Context(), packNuGetOptions{root: fx.dir, out: out, pinned: pinned}, runGit)
		if err != nil || len(findings) > 0 {
			t.Fatalf("%s run: findings %q, %v", run, findings, err)
		}
		if want := filepath.Join(out, "Ruralz.Pdk.1.0.0.nupkg"); file != want || !slices.Equal(filesBelow(t, out), []string{"Ruralz.Pdk.1.0.0.nupkg"}) {
			t.Errorf("%s run: wrote %s beside %q, want %s alone", run, file, filesBelow(t, out), want)
		}
		if !bytes.Equal(readBack(t, file), want) {
			t.Errorf("%s run: other bytes than the members give", run)
		}
	}
	zr, err := zip.NewReader(bytes.NewReader(want), int64(len(want)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
		if f.Method != zip.Store || !f.Modified.Equal(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)) || f.Flags != 0 || len(f.Extra) != 0 {
			t.Errorf("%s: method %d, %s, flags %d, extra %x", f.Name, f.Method, f.Modified, f.Flags, f.Extra)
		}
	}
	if want := []string{
		"LICENSE", "NOTICE", "README.md", "Ruralz.Pdk.nuspec", "THIRD_PARTY_LICENSES", "[Content_Types].xml", "_rels/.rels",
		"analyzers/dotnet/cs/Ruralz.Pdk.Generators.dll", "build/Ruralz.Pdk.props", "build/Ruralz.Pdk.targets", "build/pdk.c",
		"lib/net10.0/Ruralz.Pdk.dll", "lib/net10.0/Ruralz.Pdk.xml",
	}; !slices.Equal(names, want) {
		t.Errorf("members %q, want %q", names, want)
	}
}

// TestPackNuGetPinned: a package that ruralz plugin init does not pin is a
// finding with the digest to pin, and is written all the same, for the tests
// that build with it.
func TestPackNuGetPinned(t *testing.T) {
	fx := newPDKFixture(t)
	for pinned, want := range map[string]string{"": "none", "other": "other"} {
		out := t.TempDir()
		file, findings, err := runPackNuGet(t.Context(), packNuGetOptions{root: fx.dir, out: out, pinned: pinned}, runGit)
		if err != nil || len(findings) != 1 || !strings.HasPrefix(findings[0], "its content hash is "+hashOf(t, file)+", and ruralz plugin init pins "+want+": write it into ContentHash of internal/cli/plugin/csharp") {
			t.Errorf("pinned %q: findings %q, %v", pinned, findings, err)
		}
	}
}

// TestPackNuGetErrors: a file that is not there or not compiled, properties
// without a version and a filled output directory are errors.
func TestPackNuGetErrors(t *testing.T) {
	filled := t.TempDir()
	writeFile(t, filepath.Join(filled, "x"), "x")
	for name, c := range map[string]struct {
		change func(fx *pdkFixture, o *packNuGetOptions)
		want   string
	}{
		"not compiled": {func(fx *pdkFixture, _ *packNuGetOptions) {
			fx.remove("sdk/dotnet/bin/out/Ruralz.Pdk/Release/net10.0/Ruralz.Pdk.dll")
		}, "(run make pdk-dotnet)"},
		"no build file":    {func(fx *pdkFixture, _ *packNuGetOptions) { fx.remove("sdk/dotnet/build/pdk.c") }, "sdk/dotnet/build/pdk.c is missing"},
		"no nuspec":        {func(fx *pdkFixture, _ *packNuGetOptions) { fx.remove("sdk/dotnet/Ruralz.Pdk.nuspec") }, "sdk/dotnet/Ruralz.Pdk.nuspec is missing"},
		"no version":       {func(fx *pdkFixture, _ *packNuGetOptions) { fx.write(csharpPDKProperties, "<Project />") }, "sdk/dotnet/Directory.Build.props declares the versions [], not one"},
		"no nuspec of it":  {func(fx *pdkFixture, _ *packNuGetOptions) { fx.write("sdk/dotnet/Ruralz.Pdk.nuspec", "<package />") }, `Ruralz.Pdk.nuspec names the package "" at version ""`},
		"filled directory": {func(_ *pdkFixture, o *packNuGetOptions) { o.out = filled }, "is not empty"},
		"no repository":    {func(_ *pdkFixture, o *packNuGetOptions) { o.root = filled }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newPDKFixture(t)
			o := packNuGetOptions{root: fx.dir, out: filepath.Join(t.TempDir(), "package")}
			c.change(fx, &o)
			if file, findings, err := runPackNuGet(t.Context(), o, runGit); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("wrote %q with findings %q, err %v; want an error with %q", file, findings, err, c.want)
			}
			if _, err := os.Stat(o.out); o.out != filled && err == nil {
				t.Errorf("a refused run made %s", o.out)
			}
		})
	}
}

// TestPackNuGetCommand: the subcommand prints the file it wrote, exits 1 on the
// finding and needs its flag.
func TestPackNuGetCommand(t *testing.T) {
	fx := newPDKFixture(t)
	env := testEnv(nil, nil)
	env.csharpPDK = hashOf(t, fx.files().nuget)
	pack := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append([]string{"pack-nuget", "-C", fx.dir}, args...), &stdout, &stderr, env)
		return code, stdout.String(), stderr.String()
	}
	out := filepath.Join(t.TempDir(), "package")
	if code, stdout, stderr := pack("-out", out); code != 0 || stdout != "releasekit: wrote "+filepath.ToSlash(out)+"/Ruralz.Pdk.1.0.0.nupkg\n" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	env.csharpPDK = ""
	if code, _, stderr := pack("-out", t.TempDir()); code != 1 || !strings.Contains(stderr, "ruralz plugin init pins none: ") || !strings.Contains(stderr, "releasekit pack-nuget: 1 finding(s)") {
		t.Errorf("another digest: exit %d, stderr %q", code, stderr)
	}
	if code, _, stderr := pack(); code != 2 || !strings.Contains(stderr, "releasekit pack-nuget: -out is required") {
		t.Errorf("without -out: exit %d, stderr %q", code, stderr)
	}
}

// zipBytes writes members in the order given with the zip writer of Go, whose
// entries have an extra field and a data descriptor and are compressed, as
// those of most packages are.
func zipBytes(t *testing.T, ms ...member) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, m := range ms {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: m.Path, Method: zip.Deflate, Modified: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(m.Data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestContentHash: the content hash of a package is the SHA-512 of its bytes as
// they were before nuget.org signed it, wherever the signature lies among the
// members and whoever wrote the zip. So the package that nuget.org serves has
// the digest of the one that was uploaded.
func TestContentHash(t *testing.T) {
	a := member{Path: "Ruralz.Pdk.nuspec", Data: bytes.Repeat([]byte("nuspec "), 100)}
	b := member{Path: "lib/net10.0/Ruralz.Pdk.dll", Data: bytes.Repeat([]byte("library "), 300)}
	signature := member{Path: nugetSignature, Data: bytes.Repeat([]byte{0x30, 0x82}, 500)}
	for name, write := range map[string]func(ms ...member) []byte{
		"stored":     func(ms ...member) []byte { return writeNuGet(ms) },
		"compressed": func(ms ...member) []byte { return zipBytes(t, ms...) },
	} {
		plain := write(a, b)
		sum := sha512.Sum512(plain)
		want := base64.StdEncoding.EncodeToString(sum[:])
		for place, signed := range map[string][]byte{
			"unsigned": plain, "last": write(a, b, signature), "between": write(a, signature, b), "first": write(signature, a, b),
		} {
			if got, err := contentHash(signed); err != nil || got != want {
				t.Errorf("%s, signature %s: %s, %v; want %s", name, place, got, err, want)
			}
		}
	}
}

// TestContentHashRefusals: bytes that are no zip as NuGet writes one have no
// content hash: a digest of them could not be the one in a lock file.
func TestContentHashRefusals(t *testing.T) {
	a := member{Path: "a", Data: []byte("a")}
	signature := member{Path: nugetSignature, Data: []byte("signature")}
	good := writeNuGet([]member{a, signature})
	le := binary.LittleEndian
	end := len(good) - zipEndBytes
	start := int(le.Uint32(good[end+16:]))
	for name, change := range map[string]func(b []byte) []byte{
		"nothing":                          func([]byte) []byte { return nil },
		"cut short":                        func(b []byte) []byte { return b[:len(b)-1] },
		"a comment":                        func(b []byte) []byte { b[end+20] = 1; return append(b, '!') },
		"records elsewhere":                func(b []byte) []byte { b[end+16]++; return b },
		"no record":                        func(b []byte) []byte { b[start]++; return b },
		"a record that ends too far":       func(b []byte) []byte { b[start+30] = 255; return b },
		"half a record":                    func(b []byte) []byte { return resized(b, end, le.Uint32(b[end+12:])+1) },
		"two signatures":                   func([]byte) []byte { return writeNuGet([]member{signature, signature}) },
		"a signature that starts too late": func(b []byte) []byte { le.PutUint32(b[start+zipCentralBytes+1+42:], uint32(1<<30)); return b },
	} {
		if hash, err := contentHash(change(slices.Clone(good))); err == nil || err.Error() != "the package is no zip as NuGet writes one" {
			t.Errorf("%s: %q, %v", name, hash, err)
		}
	}
}

// resized states another size of the central records in a zip whose end lies at
// end, and moves their start so that they still end there.
func resized(b []byte, end int, size uint32) []byte {
	le := binary.LittleEndian
	start := le.Uint32(b[end+12:]) + le.Uint32(b[end+16:]) - size
	le.PutUint32(b[end+12:], size)
	le.PutUint32(b[end+16:], start)
	return b
}

// TestReadNuGetPackageRefusals: a package with a directory or with a member
// twice is none of the C# PDK.
func TestReadNuGetPackageRefusals(t *testing.T) {
	a := member{Path: "a", Data: []byte("a")}
	for want, ms := range map[string][]member{
		"member lib/ is no file": {a, {Path: "lib/"}},
		"member a appears twice": {a, a},
	} {
		if _, err := readNuGetPackage(writeNuGet(ms)); err == nil || err.Error() != want {
			t.Errorf("err %v, want %q", err, want)
		}
	}
}
