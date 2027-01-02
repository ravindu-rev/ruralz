// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package proxywasm

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// filters are the crates of the workspace testdata/filters, a filter each.
func filters() []string {
	return []string{"body", "callout", "counter", "headers", "probe", "roots", "timer", "token"}
}

// targets are the wasm32 targets that the SDK builds a crate for. They differ in how a
// filter starts, in the function with which it allocates memory for the host, and in the
// WASI functions it links.
func targets() []string { return []string{"wasm32-unknown-unknown", "wasm32-wasip1"} }

// build is every crate built for one target, or why none is.
type build struct {
	target  string
	modules map[string][]byte
	err     error
}

// builds are the builds of the crates, and greeting is the module of the filter in Go or
// why there is none: TestMain made them, once per test binary.
var (
	builds   []*build
	greeting struct {
		module []byte
		err    error
	}
)

// TestMain builds the filters into a temporary directory, runs the tests and removes the
// directory.
func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "ruralz-filters-")
	if err != nil {
		builds, greeting.err = []*build{{target: "build", err: err}}, err
		os.Exit(m.Run())
	}
	builds = buildFilters(context.Background(), tmp)
	greeting.module, greeting.err = buildGreeting(context.Background(), filepath.Join(tmp, "greeting.wasm"))
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

// buildGreeting builds the filter in Go into the file out and returns the module.
func buildGreeting(ctx context.Context, out string) ([]byte, error) {
	if err := pluginbuild.Go(ctx, filepath.Join("testdata", "go", "greeting"), out); err != nil {
		return nil, err
	}
	return os.ReadFile(out) //nolint:gosec // G304: the module the build just wrote.
}

// buildFilters builds the crates for each target under dir.
func buildFilters(ctx context.Context, dir string) []*build {
	var out []*build
	workspace := filepath.Join("testdata", "filters")
	for _, target := range targets() {
		b := &build{target: target}
		if b.err = pluginbuild.CargoFetched(ctx, workspace, target); b.err == nil {
			b.modules, b.err = pluginbuild.Cargo(ctx, workspace, target, dir, filters()...)
		}
		out = append(out, b)
	}
	return out
}

// eachBuild runs fn as a subtest per target of the crates. Without the toolchain, or what
// make filters fetches for it, it skips, or fails when the toolchains are required
// (pluginbuild.EnvToolchains); a build failure fails.
func eachBuild(t *testing.T, fn func(t *testing.T, b *build)) {
	t.Helper()
	for _, b := range builds {
		t.Run(b.target, func(t *testing.T) {
			pluginbuild.Check(t, b.err)
			fn(t, b)
		})
	}
}
