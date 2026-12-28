// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pluginbuild builds Plugin guests with the PDK toolchains for the
// suites that run them (docs/engineering/03-testing-and-quality-strategy.md
// "Conformance suites" and "Integration tests"): a Go PDK guest with
// TinyGo, as a WASI reactor; the cdylibs of a Rust PDK Cargo workspace with
// cargo for a wasm32 target, offline and from the workspace's Cargo.lock;
// and TypeScript PDK projects as ruralz plugin build builds them, with the
// PDK, the esbuild and the TypeScript of a checkout's sdk/typescript. A
// toolchain that is missing is ErrNoToolchain, on which a suite skips unless
// EnvToolchains is "required", as in CI.
package pluginbuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/plugin/typescript"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// EnvToolchains makes a missing PDK toolchain fail the suites that build
// guests instead of skipping them: CI sets it to "required".
const EnvToolchains = "RURALZ_TEST_PDK_TOOLCHAINS"

// ErrNoToolchain reports a missing toolchain: a program that is not on PATH,
// or a TypeScript PDK that is not built.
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
// tinygo on PATH, as a WASI reactor without debug information. The module
// builds alone: a go.work file would override its replace directives.
func TinyGo(ctx context.Context, dir, out string) error {
	tinygo, err := exec.LookPath("tinygo")
	if err != nil {
		return fmt.Errorf("%w: tinygo is not on PATH", ErrNoToolchain)
	}
	cmd := exec.CommandContext(ctx, tinygo, "build", "-target=wasip1", "-buildmode=c-shared", "-no-debug", "-o", out, ".") //nolint:gosec // G204: the pinned toolchain on a guest the caller names.
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tinygo build %s: %w\n%s", dir, err, bytes.TrimSpace(b))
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
