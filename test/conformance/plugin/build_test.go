// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// EnvToolchains is the setting that makes a missing PDK toolchain fail the
// suite instead of skipping its PDK: CI sets it to required
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites").
const EnvToolchains = "RURALZ_TEST_PDK_TOOLCHAINS"

// guestNames are the guests every PDK builds.
func guestNames() []string { return []string{"full", "headers", "scaffold"} }

// rustTargets are the wasm32 targets the Rust PDK builds for.
func rustTargets() []string { return []string{"wasm32-unknown-unknown", "wasm32v1-none"} }

// flavor is one PDK build: a PDK on a target, with the guests it built
// or why it could not build them.
type flavor struct {
	// Name is the subtest name: go, or rust/<target>.
	Name string
	// WASI reports a guest whose runtime imports WASI: a TinyGo one.
	WASI   bool
	guests map[string][]byte
	skip   string
	err    error
}

// flavors are the PDK builds TestMain made, once per test binary.
var flavors []*flavor

// TestMain builds every PDK's guests into a temporary directory, runs the
// tests and removes the directory.
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "ruralz-pdk-guests-")
	if err != nil {
		flavors = []*flavor{{Name: "build", err: err}}
		os.Exit(m.Run())
	}
	flavors = buildFlavors(context.Background(), tmp)
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

// buildFlavors builds the Go PDK's guests and the Rust PDK's for each
// target under dir.
func buildFlavors(ctx context.Context, dir string) []*flavor {
	out := []*flavor{buildGo(ctx, filepath.Join(dir, "go"))}
	for _, t := range rustTargets() {
		out = append(out, buildRust(ctx, filepath.Join(dir, "rust"), t))
	}
	return out
}

// buildGo builds the Go PDK's guests with TinyGo as WASI reactors.
func buildGo(ctx context.Context, dir string) *flavor {
	f := &flavor{Name: "go", WASI: true, guests: map[string][]byte{}}
	tinygo, err := exec.LookPath("tinygo")
	if err != nil {
		f.skip = "tinygo is not on PATH"
		return f
	}
	for _, g := range guestNames() {
		out := filepath.Join(dir, g+".wasm")
		cmd := exec.CommandContext(ctx, tinygo, "build", "-target=wasip1", "-buildmode=c-shared", "-no-debug", "-o", out, ".") //nolint:gosec // G204: the pinned toolchain on a fixed guest.
		cmd.Dir = filepath.Join("testdata", "go", g)
		// Each guest is a module of its own, which a replace directive
		// points at sdk/go; a go.work file would override it.
		cmd.Env = append(os.Environ(), "GOWORK=off")
		if b, err := cmd.CombinedOutput(); err != nil {
			f.err = fmt.Errorf("tinygo build %s: %w\n%s", g, err, bytes.TrimSpace(b))
			return f
		}
		bin, err := os.ReadFile(out) //nolint:gosec // G304: the guest just built.
		if err != nil {
			f.err = err
			return f
		}
		f.guests[g] = bin
	}
	return f
}

// buildRust builds the Rust PDK's guests for target with cargo, offline,
// as the PDK needs no crate, and from the committed Cargo.lock.
func buildRust(ctx context.Context, dir, target string) *flavor {
	f := &flavor{Name: "rust/" + target, guests: map[string][]byte{}}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		f.skip = "cargo is not on PATH"
		return f
	}
	cmd := exec.CommandContext(ctx, cargo, "build", "--release", "--offline", "--locked", "--target", target) //nolint:gosec // G204: the pinned toolchain on the guest workspace.
	// rustup takes the toolchain from the working directory's
	// rust-toolchain.toml.
	cmd.Dir = filepath.Join("testdata", "rust")
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+dir)
	if b, err := cmd.CombinedOutput(); err != nil {
		f.err = fmt.Errorf("cargo build --target %s: %w\n%s", target, err, bytes.TrimSpace(b))
		return f
	}
	for _, g := range guestNames() {
		bin, err := os.ReadFile(filepath.Join(dir, target, "release", g+".wasm")) //nolint:gosec // G304: the guest just built.
		if err != nil {
			f.err = err
			return f
		}
		f.guests[g] = bin
	}
	return f
}

// eachFlavor runs fn as a subtest per PDK build. A PDK whose toolchain is
// missing skips, or fails when EnvToolchains is required; a build failure
// fails.
func eachFlavor(t *testing.T, fn func(t *testing.T, f *flavor)) {
	t.Helper()
	for _, f := range flavors {
		t.Run(f.Name, func(t *testing.T) {
			switch {
			case f.err != nil:
				t.Fatal(f.err)
			case f.skip != "" && os.Getenv(EnvToolchains) == "required":
				t.Fatalf("%s, and %s is required", f.skip, EnvToolchains)
			case f.skip != "":
				t.Skip(f.skip)
			}
			fn(t, f)
		})
	}
}
