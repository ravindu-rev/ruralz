// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package plugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// guestNames are the guests every PDK builds.
func guestNames() []string { return []string{"full", "headers", "scaffold"} }

// rustTargets are the wasm32 targets the Rust PDK builds for.
func rustTargets() []string { return []string{"wasm32-unknown-unknown", "wasm32v1-none"} }

// root is this checkout.
func root() string { return filepath.Join("..", "..", "..") }

// typeScriptPDK is the TypeScript PDK of this checkout.
func typeScriptPDK() string { return filepath.Join(root(), "sdk", "typescript") }

// flavor is one PDK build: a PDK on a target, with the guests it built
// or why it could not build them.
type flavor struct {
	// Name is the subtest name: go, rust/<target>, typescript or csharp.
	Name string
	// WASI reports a guest whose runtime imports WASI: a TinyGo one.
	WASI   bool
	guests map[string][]byte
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

// buildFlavors builds the Go PDK's guests, the Rust PDK's for each target, the
// TypeScript PDK's and the C# PDK's under dir.
func buildFlavors(ctx context.Context, dir string) []*flavor {
	out := []*flavor{buildGo(ctx, filepath.Join(dir, "go"))}
	for _, t := range rustTargets() {
		f := &flavor{Name: "rust/" + t}
		f.guests, f.err = pluginbuild.Cargo(ctx, filepath.Join("testdata", "rust"), t, filepath.Join(dir, "rust"), guestNames()...)
		out = append(out, f)
	}
	return append(out, buildTypeScript(ctx, filepath.Join(dir, "typescript")), buildCSharp(ctx, filepath.Join(dir, "csharp")))
}

// buildTypeScript builds the TypeScript PDK's guests, each with the
// Capabilities it calls Host Functions of: a build leaves any other one out
// of the module.
func buildTypeScript(ctx context.Context, dir string) *flavor {
	f := &flavor{Name: "typescript"}
	f.guests, f.err = pluginbuild.TypeScript(ctx, typeScriptPDK(), filepath.Join("testdata", "typescript"), dir,
		pluginbuild.TypeScriptGuest{Name: "full", Capabilities: allCapabilities()},
		pluginbuild.TypeScriptGuest{Name: "headers", Capabilities: []v1alpha1.Capability{v1alpha1.CapabilityRequestHeadersRead}},
		pluginbuild.TypeScriptGuest{Name: "scaffold"})
	return f
}

// buildCSharp builds the C# PDK's guests, each with the Capabilities its Plugin
// declares: those of the Host Functions it calls, and any by which .NET's own
// library gets the clock, random bytes and the log of the host. Beside the guests
// of every PDK are those of the PDK's own tests (csharp_test.go).
func buildCSharp(ctx context.Context, dir string) *flavor {
	f := &flavor{Name: "csharp"}
	f.guests, f.err = pluginbuild.CSharp(ctx, root(), filepath.Join("testdata", "csharp"), dir, csharpGuests()...)
	return f
}

// buildGo builds the Go PDK's guests with TinyGo.
func buildGo(ctx context.Context, dir string) *flavor {
	f := &flavor{Name: "go", WASI: true, guests: map[string][]byte{}}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		f.err = err
		return f
	}
	for _, g := range guestNames() {
		out := filepath.Join(dir, g+".wasm")
		if f.err = pluginbuild.TinyGo(ctx, filepath.Join("testdata", "go", g), out); f.err != nil {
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

// eachFlavor runs fn as a subtest per PDK build. A PDK whose toolchain is
// missing skips, or fails when the toolchains are required
// (pluginbuild.EnvToolchains); a build failure fails.
func eachFlavor(t *testing.T, fn func(t *testing.T, f *flavor)) {
	t.Helper()
	for _, f := range flavors {
		t.Run(f.Name, func(t *testing.T) {
			pluginbuild.Check(t, f.err)
			fn(t, f)
		})
	}
}
