// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// TestScaffoldsPassUnchanged: each PDK's ruralz plugin init scaffold
// builds with its real toolchain, passes ruralz plugin test unchanged
// (docs/engineering/03-testing-and-quality-strategy.md "Plugin SDK
// harness"), publishes signed with ruralz plugin push and reads back with
// ruralz plugin inspect. The toolchain resolves the scaffold's PDK pin from
// the package that a release of this checkout publishes, so a scaffold
// needs no edit once the PDK is published. A language that no release serves
// yet runs in a build that does. A missing toolchain skips, unless
// RURALZ_TEST_PDK_TOOLCHAINS is required.
func TestScaffoldsPassUnchanged(t *testing.T) {
	for _, tc := range []struct {
		language, tool string
		o              Options
		serve          func(t *testing.T, dir string)
	}{
		{language: LanguageGo, tool: "tinygo", serve: serveGoPDK},
		{language: LanguageRust, tool: "cargo", serve: serveRustPDK},
		{language: LanguageTypeScript, tool: "node", o: serving(3), serve: serveTypeScriptPDK},
		{language: LanguageCSharp, tool: "dotnet", o: serving(4), serve: serveCSharpPDK},
	} {
		t.Run(tc.language, func(t *testing.T) {
			if _, err := exec.LookPath(tc.tool); err != nil {
				pluginbuild.Check(t, pluginbuild.ErrNoToolchain)
			}
			dir := t.TempDir()
			tc.serve(t, dir)
			t.Chdir(dir)
			if r := execute(t, tc.o, nil, "plugin", "init", "hello", "--language", tc.language); r.code != command.ExitOK {
				t.Fatalf("init = %d %q", r.code, r.stderr)
			}
			if r := execute(t, tc.o, nil, "plugin", "test", "hello"); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
				t.Fatalf("the scaffold's test = %d\n%s%s", r.code, r.stdout, r.stderr)
			}
			reg := ociregistry.Start(t, ociregistry.Options{})
			o := tc.o
			o.Registry = signing.RegistryOptions{RootCAs: reg.RootCAs()}
			k := newSigningKey(t)
			ref := reg.Host() + "/acme/hello:0.1.0"
			r := execute(t, o, nil, "plugin", "push", ref, "hello", "--key", k.keyFile, "--trust-policy-file", k.trustFile)
			if r.code != command.ExitOK || !strings.HasPrefix(r.stdout, ref+"@sha256:") {
				t.Fatalf("push = %d %q %q", r.code, r.stdout, r.stderr)
			}
			r = execute(t, o, nil, "plugin", "inspect", ref, "--trust-policy-file", k.trustFile)
			if r.code != command.ExitOK || !strings.Contains(r.stdout, "phases        onRequestHeaders\n") || !strings.Contains(r.stdout, "  verified\n") {
				t.Errorf("inspect = %d\n%s%s", r.code, r.stdout, r.stderr)
			}
		})
	}
}

// TestProjectTakesTheCompilerFromTheCopy: a C# project whose feed has lost the
// compiler does not build, and the message names the guide to the copy. With the
// line that the guide has for its nuget.config, and the packages of the copy in
// the directory that the line names, it builds and passes its test
// (docs/architecture/05-wasm-plugin-system.md "A copy of the compiler"). No
// package is unpacked beforehand, and a directory stands in for nuget.org.
func TestProjectTakesTheCompilerFromTheCopy(t *testing.T) {
	if _, err := exec.LookPath("dotnet"); err != nil {
		pluginbuild.Check(t, pluginbuild.ErrNoToolchain)
	}
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	guide, err := os.ReadFile(filepath.Join(root, "docs", "architecture", "05-wasm-plugin-system.md")) //nolint:gosec // G304: a document of the repository.
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile("(?m)^ *(<add key=\"dotnet-experimental\" value=\"([^\"]+)\" />)$").FindStringSubmatch(string(guide))
	if line == nil {
		t.Fatal("the guide to the copy has no line for nuget.config")
	}
	dir := t.TempDir()
	serveCSharpPDK(t, dir)
	t.Setenv("NUGET_PACKAGES", filepath.Join(dir, "unpacked"))
	pinned := filepath.Join(root, "bin", "nuget-packages")
	collect := func(to string, files ...string) {
		t.Helper()
		if len(files) == 0 {
			t.Fatalf("no packages for %s", to)
		}
		for _, file := range files {
			b, err := os.ReadFile(file) //nolint:gosec // G304: a package of make pdk-dotnet.
			if err != nil {
				t.Fatal(err)
			}
			writeUnder(t, to, filepath.Base(file), b)
		}
	}
	matches := func(pattern string) []string {
		t.Helper()
		files, err := filepath.Glob(pattern)
		if err != nil {
			t.Fatal(err)
		}
		return files
	}
	nugetOrg, feed := filepath.Join(dir, "nuget.org"), filepath.Join(dir, "feed")
	collect(nugetOrg, append(matches(filepath.Join(pinned, "*.illink.*.nupkg")), filepath.Join(root, "sdk", "dotnet", "bin", "package", csharp.PDK+"."+csharp.Version+".nupkg"))...)
	if err := os.Mkdir(feed, 0o750); err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)
	o := serving(4)
	if r := execute(t, o, nil, "plugin", "init", "hello", "--language", LanguageCSharp); r.code != command.ExitOK {
		t.Fatalf("init = %d %q", r.code, r.stderr)
	}
	// source puts line in the place of the one that a new project has for the
	// source key.
	source := func(key, line string) {
		t.Helper()
		file := filepath.Join("hello", "nuget.config")
		b, err := os.ReadFile(file) //nolint:gosec // G304: a file of the test's project.
		if err != nil {
			t.Fatal(err)
		}
		of := regexp.MustCompile(`(?m)^ *<add key="` + regexp.QuoteMeta(key) + `" .*$`)
		if n := len(of.FindAll(b, -1)); n != 1 {
			t.Fatalf("nuget.config has %d lines of the source %s", n, key)
		}
		writeUnder(t, "hello", "nuget.config", of.ReplaceAllLiteral(b, []byte(line)))
	}
	source("nuget.org", `<add key="nuget.org" value="`+nugetOrg+`" />`)
	source("dotnet-experimental", `<add key="dotnet-experimental" value="`+feed+`" />`)
	r := execute(t, o, nil, "plugin", "build", "hello")
	if r.code != command.ExitNegative || !strings.Contains(r.stderr, "NU1101") || !strings.Contains(r.stderr, "take its packages from the copy: "+csharp.CopyGuide+"\n") {
		t.Fatalf("the build without the compiler = %d\n%s%s", r.code, r.stdout, r.stderr)
	}

	source("dotnet-experimental", line[1])
	collect(filepath.Join("hello", filepath.FromSlash(line[2])), matches(filepath.Join(pinned, "*.ilcompiler.llvm.*.nupkg"))...)
	if r := execute(t, o, nil, "plugin", "test", "hello"); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
		t.Errorf("the test with the packages of the copy = %d\n%s%s", r.code, r.stdout, r.stderr)
	}
}

// serveGoPDK packages the Go PDK as the release does and makes the package
// the only module the Go command, and so TinyGo, can fetch: a module proxy
// of files, with an empty module cache. The checksum database is off, as
// go.sum must hold every checksum the build needs.
func serveGoPDK(t *testing.T, _ string) {
	t.Helper()
	packages := filepath.ToSlash(packagePDKs(t))
	if !strings.HasPrefix(packages, "/") {
		packages = "/" + packages
	}
	t.Setenv("GOPROXY", "file://"+packages+"/go")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOMODCACHE", t.TempDir())
	t.Setenv("GOFLAGS", "-modcacherw") // t.TempDir removes the cache.
	t.Setenv("GOWORK", "off")
}

// serveRustPDK packages the ruralz-pdk crate as the release does and makes
// the package stand in for crates.io for every project below dir: cargo's
// directory source, which holds each crate unpacked beside its checksum.
func serveRustPDK(t *testing.T, dir string) {
	t.Helper()
	target, crate := t.TempDir(), "ruralz-pdk-"+RustPDKVersion+".crate"
	pack := exec.CommandContext(t.Context(), "cargo", "package", "--quiet", "--locked", "--offline", "--allow-dirty", "--no-verify", "--target-dir", target) //nolint:gosec // G204: the toolchain on PATH on this checkout's crate.
	pack.Dir = filepath.Join("..", "..", "..", "sdk", "rust")
	if out, err := pack.CombinedOutput(); err != nil {
		t.Fatalf("cargo package: %v\n%s", err, out)
	}
	packages := packagePDKs(t, "-crate", filepath.Join(target, "package", crate))
	f, err := os.Open(filepath.Join(packages, crate)) //nolint:gosec // G304: the crate file releasekit wrote into the test's directory.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	zr, err := gzip.NewReader(io.TeeReader(f, sum))
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "crates")
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsLocal(h.Name) {
			t.Fatalf("the crate holds %q", h.Name)
		}
		writeUnder(t, source, h.Name, data)
	}
	if _, err := io.Copy(io.Discard, io.TeeReader(f, sum)); err != nil {
		t.Fatal(err)
	}
	checksum, err := json.Marshal(map[string]any{"files": map[string]string{}, "package": hex.EncodeToString(sum.Sum(nil))})
	if err != nil {
		t.Fatal(err)
	}
	writeUnder(t, source, strings.TrimSuffix(crate, ".crate")+"/.cargo-checksum.json", checksum)
	writeUnder(t, dir, ".cargo/config.toml", fmt.Appendf(nil,
		"[source.crates-io]\nreplace-with = \"release\"\n\n[source.release]\ndirectory = %q\n", filepath.ToSlash(source)))
}

// serveTypeScriptPDK packs the TypeScript PDK that make pdk-typescript built
// as the release does, and makes a registry of its own the only one that npm
// can install from, with an empty cache: it holds the audited package and the
// esbuild and the TypeScript that the PDK is tested with.
func serveTypeScriptPDK(t *testing.T, _ string) {
	t.Helper()
	pdk := filepath.Join("..", "..", "..", "sdk", "typescript")
	pluginbuild.Check(t, pluginbuild.TypeScriptPDK(pdk, "npm"))
	npm, packed := t.TempDir(), t.TempDir()
	for name, value := range map[string]string{"cache": "cache", "userconfig": "user.npmrc", "globalconfig": "global.npmrc"} {
		t.Setenv("npm_config_"+name, filepath.Join(npm, value))
	}
	pack := exec.CommandContext(t.Context(), "npm", "pack", "--ignore-scripts", "--no-update-notifier", "--pack-destination", packed) //nolint:gosec // G204: the toolchain on PATH on this checkout's package.
	pack.Dir = pdk
	if out, err := pack.CombinedOutput(); err != nil {
		t.Fatalf("npm pack: %v\n%s", err, out)
	}
	file := "ruralz-pdk-" + TypeScriptPDKVersion + ".tgz"
	data, err := os.ReadFile(filepath.Join(packagePDKs(t, "-npm", filepath.Join(packed, file)), file))
	if err != nil {
		t.Fatal(err)
	}

	// What the registry serves by path: the document of each package, below
	// its name, and its file.
	held := map[string][]byte{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, ok := held[req.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}))
	url := "http://" + srv.Listener.Addr().String()
	// add holds one version of a package, whose file is data.
	add := func(manifest map[string]any, data []byte) {
		name, version := manifest["name"].(string), manifest["version"].(string)
		file, sum := "/files/"+name+".tgz", sha512.Sum512(data)
		manifest["dist"] = map[string]string{"tarball": url + file, "integrity": "sha512-" + base64.StdEncoding.EncodeToString(sum[:])}
		document, err := json.Marshal(map[string]any{"name": name, "dist-tags": map[string]string{"latest": version}, "versions": map[string]any{version: manifest}})
		if err != nil {
			t.Fatal(err)
		}
		held["/"+name], held[file] = document, data
	}
	manifest := func(data []byte) (m map[string]any) {
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	add(manifest(readTarGz(t, data)["package/package.json"]), data)
	// Each tool's program for a platform is a package of its own beside the
	// tool, which npm asks for by the name the tool gives it.
	var tools []string
	for _, tool := range []string{"esbuild", "typescript"} {
		dir, err := filepath.EvalSymlinks(filepath.Join(pdk, "node_modules", tool))
		if err != nil {
			t.Fatal(err)
		}
		platforms, err := filepath.Glob(filepath.Join(filepath.Dir(dir), "@"+tool, "*"))
		if err != nil || len(platforms) == 0 {
			t.Fatalf("%s has no program for this platform beside it (%v)", tool, err)
		}
		tools = append(append(tools, platforms...), dir)
	}
	for _, dir := range tools {
		data := npmPackage(t, dir)
		m := manifest(readTarGz(t, data)["package/package.json"])
		add(m, data)
		// npm asks for the program of every platform, and installs its own.
		others, _ := m["optionalDependencies"].(map[string]any)
		for name, version := range others {
			if held["/"+name] == nil {
				add(map[string]any{"name": name, "version": version, "os": []string{"none"}}, nil)
			}
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	t.Setenv("npm_config_registry", url+"/")
}

// serveCSharpPDK makes the packages that make pdk-dotnet left the only ones that
// the .NET SDK can build with, as no feed is in reach. The C# PDK among them is
// the audited package of a release.
func serveCSharpPDK(t *testing.T, _ string) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	env, err := pluginbuild.CSharpPDK(root)
	pluginbuild.Check(t, err)
	file := csharp.PDK + "." + csharp.Version + ".nupkg"
	audited, err := os.ReadFile(filepath.Join(packagePDKs(t, "-nuget", filepath.Join(root, "sdk", "dotnet", "bin", "package", file)), file)) //nolint:gosec // G304: a file this test made.
	if err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(filepath.Join(env["NUGET_PACKAGES"], strings.ToLower(csharp.PDK), csharp.Version, strings.ToLower(file)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored, audited) {
		t.Fatal("make pdk-dotnet restored another package than the one that it packed")
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
}

// npmPackage packs the installed npm package in dir again.
func npmPackage(t *testing.T, dir string) []byte {
	t.Helper()
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw := gzip.NewWriter(&out)
	tw := tar.NewWriter(zw)
	err = fs.WalkDir(os.DirFS(dir), ".", func(name string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == "node_modules":
			return fs.SkipDir
		case d.IsDir():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name))) //nolint:gosec // G304: a file of an installed package.
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: "package/" + name, Mode: int64(info.Mode().Perm()), Size: int64(len(data))}); err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	})
	if err := errors.Join(err, tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// readTarGz reads the files of a .tar.gz archive by name.
func readTarGz(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		if files[h.Name], err = io.ReadAll(tr); err != nil {
			t.Fatal(err)
		}
	}
}

// packagePDKs runs the release's packaging and audit of the PDKs on this
// checkout, as it is, and returns the directory of the packages: the Go
// PDK's module proxy tree go/ and the audited file that flags give it of
// another PDK, -crate, -npm or -nuget.
func packagePDKs(t *testing.T, flags ...string) string {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	head, err := exec.CommandContext(t.Context(), "git", "-C", root, "rev-parse", "HEAD").Output() //nolint:gosec // G204: git on this checkout.
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	out := filepath.Join(t.TempDir(), "pdk")
	args := []string{"run", "./internal/tool/releasekit", "pdk-package", "-version", "0.0.0-dev", "-commit", strings.TrimSpace(string(head)), "-out", out}
	pack := exec.CommandContext(t.Context(), "go", append(args, flags...)...) //nolint:gosec // G204: this checkout's own tool.
	pack.Dir = root
	if b, err := pack.CombinedOutput(); err != nil {
		t.Fatalf("releasekit pdk-package: %v\n%s", err, b)
	}
	return out
}

// writeUnder writes a file at a slash-separated path below dir.
func writeUnder(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil { //nolint:gosec // G703: below a folder of the test.
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil { //nolint:gosec // G703: below a folder of the test.
		t.Fatal(err)
	}
}
