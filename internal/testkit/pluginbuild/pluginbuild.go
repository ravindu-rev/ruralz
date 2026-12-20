// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pluginbuild builds Plugin guests with the PDK toolchains for the
// suites that run them (docs/engineering/03-testing-and-quality-strategy.md
// "Conformance suites" and "Integration tests"): a Go PDK guest with
// TinyGo, as a WASI reactor, and the cdylibs of a Rust PDK Cargo workspace
// with cargo for a wasm32 target, offline and from the workspace's
// Cargo.lock. A toolchain missing from PATH is ErrNoToolchain, on which a
// suite skips unless EnvToolchains is "required", as in CI.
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
)

// EnvToolchains makes a missing PDK toolchain fail the suites that build
// guests instead of skipping them: CI sets it to "required".
const EnvToolchains = "RURALZ_TEST_PDK_TOOLCHAINS"

// ErrNoToolchain reports a toolchain missing from PATH.
var ErrNoToolchain = errors.New("pluginbuild: toolchain not on PATH")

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
		return fmt.Errorf("%w: tinygo", ErrNoToolchain)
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
		return nil, fmt.Errorf("%w: cargo", ErrNoToolchain)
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
