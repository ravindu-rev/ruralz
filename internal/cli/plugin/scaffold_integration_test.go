// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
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
// needs no edit once the PDK is published. A missing toolchain skips,
// unless RURALZ_TEST_PDK_TOOLCHAINS is required.
func TestScaffoldsPassUnchanged(t *testing.T) {
	for _, tc := range []struct {
		language, tool string
		serve          func(t *testing.T, dir string)
	}{
		{language: LanguageGo, tool: "tinygo", serve: serveGoPDK},
		{language: LanguageRust, tool: "cargo", serve: serveRustPDK},
	} {
		t.Run(tc.language, func(t *testing.T) {
			if _, err := exec.LookPath(tc.tool); err != nil {
				pluginbuild.Check(t, pluginbuild.ErrNoToolchain)
			}
			dir := t.TempDir()
			tc.serve(t, dir)
			t.Chdir(dir)
			if r := execute(t, Options{}, nil, "plugin", "init", "hello", "--language", tc.language); r.code != command.ExitOK {
				t.Fatalf("init = %d %q", r.code, r.stderr)
			}
			if r := execute(t, Options{}, nil, "plugin", "test", "hello"); r.code != command.ExitOK || !strings.HasSuffix(r.stdout, "1/1 cases passed\n") {
				t.Fatalf("the scaffold's test = %d\n%s%s", r.code, r.stdout, r.stderr)
			}
			reg := ociregistry.Start(t, ociregistry.Options{})
			o := Options{Registry: signing.RegistryOptions{RootCAs: reg.RootCAs()}}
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

// serveGoPDK packages the Go PDK as the release does and makes the package
// the only module the Go command, and so TinyGo, can fetch: a module proxy
// of files, with an empty module cache. The checksum database is off, as
// go.sum must hold every checksum the build needs.
func serveGoPDK(t *testing.T, _ string) {
	t.Helper()
	packages := filepath.ToSlash(packagePDKs(t, ""))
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
	packages := packagePDKs(t, filepath.Join(target, "package", crate))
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

// packagePDKs runs the release's packaging and audit of the PDKs on this
// checkout, as it is, and returns the directory of the packages: the Go
// PDK's module proxy tree go/ and, when given, the audited crate file.
func packagePDKs(t *testing.T, crate string) string {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	head, err := exec.CommandContext(t.Context(), "git", "-C", root, "rev-parse", "HEAD").Output() //nolint:gosec // G204: git on this checkout.
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	out := filepath.Join(t.TempDir(), "pdk")
	args := []string{"run", "./internal/tool/releasekit", "pdk-package", "-version", "0.0.0-dev", "-commit", strings.TrimSpace(string(head)), "-out", out}
	if crate != "" {
		args = append(args, "-crate", crate)
	}
	pack := exec.CommandContext(t.Context(), "go", args...) //nolint:gosec // G204: this checkout's own tool.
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
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
