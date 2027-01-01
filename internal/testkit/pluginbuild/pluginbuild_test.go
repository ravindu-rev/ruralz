// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginbuild

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
)

// TestArtifactPath names a crate's module as cargo writes it.
func TestArtifactPath(t *testing.T) {
	got := ArtifactPath("t", "wasm32v1-none", "header-rewrite")
	if want := filepath.Join("t", "wasm32v1-none", "release", "header_rewrite.wasm"); got != want {
		t.Errorf("ArtifactPath = %q, want %q", got, want)
	}
}

// TestCargoFetched: a workspace builds when cargo resolves it offline from its lock file,
// which it is asked in the workspace; no cargo, and crates that it has not fetched, are a
// missing toolchain with what cargo says of it.
func TestCargoFetched(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	if err := CargoFetched(t.Context(), dir, "wasm32-wasip1"); !errors.Is(err, ErrNoToolchain) || !strings.HasSuffix(err.Error(), ": cargo is not on PATH") {
		t.Errorf("without cargo: %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in of cargo is a shell script")
	}
	cargo := filepath.Join(bin, "cargo")
	if err := os.WriteFile(cargo, []byte("#!/bin/sh\nif [ \"$*\" != \"fetch --offline --locked --target wasm32-wasip1\" ]; then echo \"cargo $*\"; exit 2; fi\nif [ ! -e fetched ]; then echo 'no matching package'; exit 101; fi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cargo, 0o700); err != nil { //nolint:gosec // G302: the stand-in must be executable.
		t.Fatal(err)
	}
	if err := CargoFetched(t.Context(), dir, "wasm32-wasip1"); !errors.Is(err, ErrNoToolchain) || !strings.HasSuffix(err.Error(), "\nno matching package") || !strings.Contains(err.Error(), dir) {
		t.Errorf("without the crates: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fetched"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CargoFetched(t.Context(), dir, "wasm32-wasip1"); err != nil {
		t.Errorf("with the crates: %v", err)
	}
}

// TestCheck skips on a missing toolchain unless required, when it fails;
// another error fails.
func TestCheck(t *testing.T) {
	missing := fmt.Errorf("%w: tinygo", ErrNoToolchain)
	for _, tc := range []struct {
		name               string
		required           string
		err                error
		wantSkip, wantFail bool
	}{
		{name: "nil passes"},
		{name: "missing skips", err: missing, wantSkip: true},
		{name: "missing and required fails", required: "required", err: missing, wantFail: true},
		{name: "a build failure fails", err: errors.New("cargo build: exit status 101"), wantFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvToolchains, tc.required)
			r := &recorder{}
			func() {
				defer func() { _ = recover() }()
				Check(r, tc.err)
			}()
			if r.skipped != tc.wantSkip || r.failed != tc.wantFail {
				t.Errorf("Check(%v) skipped %v failed %v, want %v %v", tc.err, r.skipped, r.failed, tc.wantSkip, tc.wantFail)
			}
		})
	}
}

// TestTypeScriptPDK: a program that is not on PATH and a PDK of which make
// pdk-typescript has not built every part are a missing toolchain, which names
// what is missing.
func TestTypeScriptPDK(t *testing.T) {
	dir := t.TempDir()
	for _, built := range []string{"dist/engine.wasm", "dist/index.js", "node_modules/esbuild/package.json", "node_modules/typescript/package.json"} {
		if err := TypeScriptPDK(dir); !errors.Is(err, ErrNoToolchain) || !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "make pdk-typescript has not built the TypeScript PDK") {
			t.Errorf("without %s: %v", built, err)
		}
		file := filepath.Join(dir, filepath.FromSlash(built))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := TypeScriptPDK(dir); err != nil {
		t.Errorf("a built PDK: %v", err)
	}
	if err := TypeScriptPDK(dir, "ruralz-absent-program"); !errors.Is(err, ErrNoToolchain) || !strings.HasSuffix(err.Error(), ": ruralz-absent-program is not on PATH") {
		t.Errorf("without a program: %v", err)
	}
}

// TestCSharpPDK: a platform that the compiler does not run on, a dotnet that is
// not on PATH and a checkout in which make pdk-dotnet has not left the PDK or the
// WASI SDK are a missing toolchain, which names what is missing. A build writes
// below the checkout alone and has no feed to reach.
func TestCSharpPDK(t *testing.T) {
	root, path, other := t.TempDir(), t.TempDir(), t.TempDir()
	for _, name := range []string{"PATH", "DOTNET_CLI_HOME", "WASI_SDK_PATH"} {
		t.Setenv(name, "")
	}
	missing := func(want string) {
		t.Helper()
		if env, err := CSharpPDK(root); !errors.Is(err, ErrNoToolchain) || !strings.Contains(err.Error(), want) {
			t.Errorf("CSharpPDK = %v, %v, want a missing toolchain: %s", env, err, want)
		}
	}
	if err := csharp.CheckPlatform(runtime.GOOS, runtime.GOARCH); err != nil {
		missing(err.Error())
		return
	}
	missing("dotnet is not on PATH")
	program := "dotnet"
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	if err := os.WriteFile(filepath.Join(path, program), nil, 0o700); err != nil { //nolint:gosec // G306: a program.
		t.Fatal(err)
	}
	t.Setenv("PATH", path)
	missing("make pdk-dotnet has not built the C# PDK")
	built := filepath.Join(root, "sdk", "dotnet", "bin")
	if err := os.MkdirAll(filepath.Join(built, "packages", "ruralz.pdk", csharp.Version), 0o750); err != nil {
		t.Fatal(err)
	}
	missing("make pdk-dotnet has not installed the WASI SDK")

	want := func(vars map[string]string) {
		t.Helper()
		env, err := CSharpPDK(root)
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range vars {
			if env[name] != value {
				t.Errorf("%s = %q, want %q", name, env[name], value)
			}
		}
	}
	const nowhere = "http://127.0.0.1:9"
	// The process's own WASI SDK and home stay where the checkout has none.
	t.Setenv("WASI_SDK_PATH", other)
	t.Setenv("DOTNET_CLI_HOME", other)
	want(map[string]string{
		"NUGET_PACKAGES": filepath.Join(built, "packages"), "NuGetAudit": "false", "http_proxy": nowhere, "https_proxy": nowhere,
		"WASI_SDK_PATH": "", "DOTNET_CLI_HOME": "",
	})
	wasi := filepath.Join(root, "bin", "dotnet-wasi-sdk")
	if err := os.MkdirAll(wasi, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOTNET_CLI_HOME", "")
	want(map[string]string{"WASI_SDK_PATH": wasi, "DOTNET_CLI_HOME": filepath.Join(built, "home")})
}

// recorder is a testing.TB that records a skip or failure and stops the
// caller as testing does.
type recorder struct {
	testing.TB
	skipped, failed bool
}

func (*recorder) Helper() {}

func (r *recorder) Skip(...any) {
	r.skipped = true
	panic("skip")
}

func (r *recorder) Fatal(...any) {
	r.failed = true
	panic("fatal")
}

func (r *recorder) Fatalf(string, ...any) {
	r.failed = true
	panic("fatal")
}
