// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pluginbuild builds Plugin guests with the PDK toolchains for the
// suites that run them (docs/engineering/03-testing-and-quality-strategy.md
// "Conformance suites" and "Integration tests"): a Go PDK guest with
// TinyGo, and a filter of the proxy-wasm ABI in Go with the Go toolchain,
// each as a WASI reactor; the cdylibs of a Cargo workspace, guests of the
// Rust PDK or filters of the proxy-wasm ABI, with cargo for a wasm32 target,
// offline and from the workspace's Cargo.lock; TypeScript PDK projects as
// ruralz plugin build builds them, with the PDK, the esbuild and the
// TypeScript of a checkout's sdk/typescript; and C# PDK projects as it builds
// them too, with the .NET SDK on PATH and the packages below a checkout's
// sdk/dotnet, which no feed adds to. A toolchain that is missing is
// ErrNoToolchain, on which a suite skips unless EnvToolchains is "required", as
// in CI.
package pluginbuild

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"text/template"

	"github.com/ravindu-rev/ruralz/internal/cli/plugin/csharp"
	"github.com/ravindu-rev/ruralz/internal/cli/plugin/typescript"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// EnvToolchains makes a missing PDK toolchain fail the suites that build
// guests instead of skipping them: CI sets it to "required".
const EnvToolchains = "RURALZ_TEST_PDK_TOOLCHAINS"

// ErrNoToolchain reports a missing toolchain: a program that is not on PATH or
// does not run on this platform, crates that cargo has not fetched, or a PDK
// that a make target has not built.
var ErrNoToolchain = errors.New("pluginbuild: no PDK toolchain")

// Required reports whether EnvToolchains is "required".
func Required() bool { return os.Getenv(EnvToolchains) == "required" }

// Check fails tb with err, except that it skips tb on ErrNoToolchain while
// the toolchains are not Required. A nil err passes.
func Check(tb testing.TB, err error) {
	tb.Helper()
	switch {
	case err == nil:
	case errors.Is(err, ErrNoToolchain) && !Required():
		tb.Skip(err)
	case errors.Is(err, ErrNoToolchain):
		tb.Fatalf("%v, and %s is required", err, EnvToolchains)
	default:
		tb.Fatal(err)
	}
}

// TinyGo builds the Go guest module in dir into the file out with the
// tinygo on PATH, as a WASI reactor without debug information.
func TinyGo(ctx context.Context, dir, out string) error {
	return buildGo(ctx, "tinygo", dir, out, nil, "-target=wasip1", "-no-debug")
}

// Go builds the module in dir, a filter of the proxy-wasm ABI, into the file
// out with the go on PATH, as a WASI reactor.
func Go(ctx context.Context, dir, out string) error {
	return buildGo(ctx, "go", dir, out, []string{"GOOS=wasip1", "GOARCH=wasm"})
}

// buildGo builds the Go module in dir into the file out with the compiler of
// this name on PATH, as a library, with flags and env added. The module builds
// alone: a go.work file would override its replace directives.
func buildGo(ctx context.Context, compiler, dir, out string, env []string, flags ...string) error {
	path, err := exec.LookPath(compiler)
	if err != nil {
		return fmt.Errorf("%w: %s is not on PATH", ErrNoToolchain, compiler)
	}
	args := append([]string{"build", "-buildmode=c-shared", "-o", out}, flags...)
	cmd := exec.CommandContext(ctx, path, append(args, ".")...) //nolint:gosec // G204: the toolchain of the run on a guest the caller names.
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GOWORK=off"), env...)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s build %s: %w\n%s", compiler, dir, err, bytes.TrimSpace(b))
	}
	return nil
}

// Cargo builds the Cargo workspace in dir in release mode for target, with
// the cargo on PATH, offline and from its Cargo.lock, into targetDir, and
// returns the module of each crate named, by crate name. rustup takes the
// toolchain from the workspace's rust-toolchain.toml, as cargo runs in dir.
func Cargo(ctx context.Context, dir, target, targetDir string, crates ...string) (map[string][]byte, error) {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		return nil, fmt.Errorf("%w: cargo is not on PATH", ErrNoToolchain)
	}
	cmd := exec.CommandContext(ctx, cargo, "build", "--release", "--offline", "--locked", "--target", target) //nolint:gosec // G204: the pinned toolchain on a workspace the caller names.
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+targetDir)
	if b, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("cargo build --target %s in %s: %w\n%s", target, dir, err, bytes.TrimSpace(b))
	}
	out := make(map[string][]byte, len(crates))
	for _, c := range crates {
		bin, err := os.ReadFile(ArtifactPath(targetDir, target, c))
		if err != nil {
			return nil, err
		}
		out[c] = bin
	}
	return out, nil
}

// CargoFetched reports whether Cargo can build the workspace in dir for target, where
// the workspace has crates of crates.io: the toolchain with the target is installed, and
// cargo has fetched the crates that its Cargo.lock names. It is ErrNoToolchain otherwise.
func CargoFetched(ctx context.Context, dir, target string) error {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		return fmt.Errorf("%w: cargo is not on PATH", ErrNoToolchain)
	}
	cmd := exec.CommandContext(ctx, cargo, "fetch", "--offline", "--locked", "--target", target) //nolint:gosec // G204: the pinned toolchain on a workspace the caller names.
	cmd.Dir = dir
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: cargo fetch --locked has not run in %s: %w\n%s", ErrNoToolchain, dir, err, bytes.TrimSpace(b))
	}
	return nil
}

// ArtifactPath is where cargo writes crate's release module for target
// under targetDir: the crate name with hyphens as underscores.
func ArtifactPath(targetDir, target, crate string) string {
	return filepath.Join(targetDir, target, "release", strings.ReplaceAll(crate, "-", "_")+".wasm")
}

// TypeScriptPDK checks the toolchain of TypeScript Plugins: each program is on
// PATH, and dir, a checkout's sdk/typescript, holds the PDK that make
// pdk-typescript builds, with the packages it is tested with.
func TypeScriptPDK(dir string, programs ...string) error {
	for _, name := range programs {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("%w: %s is not on PATH", ErrNoToolchain, name)
		}
	}
	for _, built := range []string{"dist/engine.wasm", "dist/index.js", "node_modules/esbuild", "node_modules/typescript"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(built))); err != nil {
			return fmt.Errorf("%w: make pdk-typescript has not built the TypeScript PDK: %w", ErrNoToolchain, err)
		}
	}
	return nil
}

// TypeScriptGuest is a TypeScript Plugin project to build: a directory of the
// projects', and the Capabilities the Plugin declares.
type TypeScriptGuest struct {
	Name         string
	Capabilities []v1alpha1.Capability
}

// TypeScript builds guests, projects under dir, as ruralz plugin build builds
// a project, and returns the module of each by name. pdk is the checkout's
// sdk/typescript, as TypeScriptPDK checks it. The projects are built in a copy
// of dir in work, an empty directory, whose node_modules leads to the packages
// of pdk: nothing is installed.
func TypeScript(ctx context.Context, pdk, dir, work string, guests ...TypeScriptGuest) (map[string][]byte, error) {
	if err := TypeScriptPDK(pdk, "node"); err != nil {
		return nil, err
	}
	pdk, err := filepath.Abs(pdk)
	if err != nil {
		return nil, err
	}
	if err := os.CopyFS(work, os.DirFS(dir)); err != nil {
		return nil, err
	}
	for name, at := range map[string]string{
		typescript.PDK: pdk,
		"esbuild":      filepath.Join(pdk, "node_modules", "esbuild"),
		"typescript":   filepath.Join(pdk, "node_modules", "typescript"),
	} {
		link := filepath.Join(work, "node_modules", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
			return nil, err
		}
		if err := os.Symlink(at, link); err != nil {
			return nil, err
		}
	}
	out := make(map[string][]byte, len(guests))
	for _, g := range guests {
		var log bytes.Buffer
		built, err := typescript.Build(ctx, typescript.Project{Dir: filepath.Join(work, g.Name), Capabilities: g.Capabilities, Stderr: &log})
		if err != nil {
			return nil, fmt.Errorf("the TypeScript project %s: %w\n%s", g.Name, err, bytes.TrimSpace(log.Bytes()))
		}
		out[g.Name] = built.Module
	}
	return out, nil
}

// CSharpPDK checks the toolchain of C# Plugins: their compiler runs on this
// platform, dotnet is on PATH, and root, a checkout, holds the PDK and the WASI
// SDK as make pdk-dotnet leaves them; the process may name another WASI SDK. It
// returns the variables of the environment in which the .NET SDK builds with
// them: what it writes stays below the checkout, and it reaches no feed.
func CSharpPDK(root string) (map[string]string, error) {
	if err := csharp.CheckPlatform(runtime.GOOS, runtime.GOARCH); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoToolchain, err)
	}
	if _, err := exec.LookPath("dotnet"); err != nil {
		return nil, fmt.Errorf("%w: dotnet is not on PATH", ErrNoToolchain)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	built := filepath.Join(root, "sdk", "dotnet", "bin")
	packages := filepath.Join(built, "packages")
	if _, err := os.Stat(filepath.Join(packages, strings.ToLower(csharp.PDK), csharp.Version)); err != nil {
		return nil, fmt.Errorf("%w: make pdk-dotnet has not built the C# PDK: %w", ErrNoToolchain, err)
	}
	// A port that nothing listens on is the proxy of every request.
	const nowhere = "http://127.0.0.1:9"
	env := map[string]string{
		"NUGET_PACKAGES": packages,
		"NuGetAudit":     "false",
		"http_proxy":     nowhere,
		"https_proxy":    nowhere,
	}
	if os.Getenv("DOTNET_CLI_HOME") == "" {
		env["DOTNET_CLI_HOME"] = filepath.Join(built, "home")
	}
	wasi := filepath.Join(root, "bin", "dotnet-wasi-sdk")
	switch _, err := os.Stat(wasi); {
	case err == nil:
		env["WASI_SDK_PATH"] = wasi
	case os.Getenv("WASI_SDK_PATH") == "":
		return nil, fmt.Errorf("%w: make pdk-dotnet has not installed the WASI SDK: %w", ErrNoToolchain, err)
	}
	return env, nil
}

// CSharpGuest is a C# Plugin to build: its name, the directory of its sources,
// Name where it is empty, and the Capabilities the Plugin declares.
type CSharpGuest struct {
	Name, Dir    string
	Capabilities []v1alpha1.Capability
}

// CSharp builds guests, whose directories are under dir, as ruralz plugin build
// builds a project, and returns the module of each by name. root is the checkout,
// as CSharpPDK checks it. The projects are built in work, an empty directory:
// each is the guest's directory and the files with which ruralz plugin init pins
// the .NET SDK and every package.
func CSharp(ctx context.Context, root, dir, work string, guests ...CSharpGuest) (map[string][]byte, error) {
	vars, err := CSharpPDK(root)
	if err != nil {
		return nil, err
	}
	environ := os.Environ()
	for name, value := range vars {
		environ = append(environ, name+"="+value)
	}
	out := make(map[string][]byte, len(guests))
	for _, g := range guests {
		project := filepath.Join(work, g.Name)
		if err := os.CopyFS(project, os.DirFS(filepath.Join(dir, cmp.Or(g.Dir, g.Name)))); err != nil {
			return nil, err
		}
		if err := pinCSharp(root, project, g.Name); err != nil {
			return nil, err
		}
		var log bytes.Buffer
		module, err := csharp.Build(ctx, csharp.Project{
			Dir: project, Capabilities: g.Capabilities, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Environ: environ, Stderr: &log,
		})
		if err != nil {
			return nil, fmt.Errorf("the C# project %s: %w\n%s", g.Name, err, bytes.TrimSpace(log.Bytes()))
		}
		out[g.Name] = module
	}
	return out, nil
}

// pinCSharp writes the files of the scaffold of root that pin what the C#
// project in dir builds with: all but its source and what only the CLI reads.
func pinCSharp(root, dir, name string) error {
	scaffold := filepath.Join(root, "internal", "cli", "plugin", "scaffold", "csharp")
	data := map[string]string{
		"Name": name, "CSharpPDKVersion": csharp.Version, "CSharpPDKContentHash": csharp.ContentHash, "DotNetSDKVersion": csharp.SDKVersion,
	}
	for from, to := range map[string]string{
		"global.json.tmpl": "global.json", "nuget.config.tmpl": "nuget.config",
		"packages.lock.json.tmpl": "packages.lock.json", "project.csproj.tmpl": name + ".csproj",
	} {
		t, err := template.New(from).Option("missingkey=error").ParseFiles(filepath.Join(scaffold, from))
		if err != nil {
			return err
		}
		var text bytes.Buffer
		if err := t.Execute(&text, data); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, to), text.Bytes(), 0o600); err != nil {
			return err
		}
	}
	return nil
}
