// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

// Package plugins is the example Plugin integration suite
// (docs/engineering/03-testing-and-quality-strategy.md "Integration
// tests"; docs/architecture/05-wasm-plugin-system.md "SDK matrix"). It
// builds every example Plugin under examples/plugins, header-rewrite,
// hmac-auth and consumer-counter, with the Go PDK and TinyGo and with the
// Rust PDK and cargo for wasm32-unknown-unknown (internal/testkit/
// pluginbuild), pushes each as a signed Plugin artifact to an in-process
// OCI registry, and runs it on the controllable-clock ruralzd through the
// process harness (internal/testkit/topology), each Node trusting the
// registry's CA and holding a trust policy with the signing key. The
// Plugin and Policy resources are the YAML of each example's README, with
// the pushed image, so the documented resources are the ones that run.
// Filters of the proxy-wasm corpus
// (test/conformance/plugin/proxywasm/testdata/filters) run there too, as
// signed artifacts with Policies of their own.
//
// A language whose toolchain is missing skips unless
// RURALZ_TEST_PDK_TOOLCHAINS is required, as in CI; consumer-counter's
// cases skip without a State Store unless RURALZ_TEST_STATESTORE selects
// one; and every case skips when RURALZ_TEST_BIN_DIR names a release build,
// as hmac-auth's timestamps follow the controllable clock.
package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// Test-only package state that TestMain sets before any test runs: the
// ruralzd under test, the Revision digest of a rendered Bundle, the
// repository root, and each language's example modules.
var (
	bins   binaries.Set
	digest func([]byte) (string, error)
	root   string
	builds map[string]*build
)

// build is one language's example modules by example name, or why they
// could not be built.
type build struct {
	modules map[string][]byte
	err     error
}

// examples are the example Plugins, each a directory of examples/plugins.
func examples() []string { return []string{"header-rewrite", "hmac-auth", "consumer-counter"} }

// languages are the PDK languages each example is written in.
func languages() []string { return []string{"go", "rust"} }

// rustTarget is the wasm32 target the Rust examples build for.
const rustTarget = "wasm32-unknown-unknown"

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

// runMain builds the controllable-clock preview build of ruralzd, or takes
// the build RURALZ_TEST_BIN_DIR names, and the example modules, and runs the
// tests.
func runMain(m *testing.M) int {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "rz-plugins-")
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "plugins:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if root, err = binaries.RepoRoot("."); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "plugins:", err)
		return 1
	}
	bins, err = binaries.Build(ctx, root, filepath.Join(dir, "bin"), binaries.BuildOptions{
		TestClock: true, Preview: true, Commands: []string{binaries.Ruralzd},
	})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "plugins: building ruralzd:", err)
		return 1
	}
	if digest, err = revisionDigest(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "plugins:", err)
		return 1
	}
	builds = buildExamples(ctx, filepath.Join(dir, "examples"))
	return m.Run()
}

// buildExamples builds every example in each language under dir.
func buildExamples(ctx context.Context, dir string) map[string]*build {
	g := &build{modules: map[string][]byte{}}
	if g.err = os.MkdirAll(filepath.Join(dir, "go"), 0o750); g.err == nil {
		for _, e := range examples() {
			out := filepath.Join(dir, "go", e+".wasm")
			if g.err = pluginbuild.TinyGo(ctx, filepath.Join(root, "examples", "plugins", e, "go"), out); g.err != nil {
				break
			}
			if g.modules[e], g.err = os.ReadFile(out); g.err != nil { //nolint:gosec // G304: the module TinyGo just built.
				break
			}
		}
	}
	r := &build{}
	r.modules, r.err = pluginbuild.Cargo(ctx, filepath.Join(root, "examples", "plugins"), rustTarget, filepath.Join(dir, "cargo"), examples()...)
	return map[string]*build{"go": g, "rust": r}
}

// revisionDigest returns the Revision digest the configuration pipeline
// computes for a one-file Bundle, as a file-mode Node of the build under
// test loads it without ${VAR} values. A Bundle the pipeline rejects has no
// Revision: its test render is named by the SHA-256 of its bytes instead.
func revisionDigest() (func([]byte) (string, error), error) {
	celc, err := cel.New()
	if err != nil {
		return nil, err
	}
	serving := milestone.Released()
	if bins.Preview {
		serving = milestone.Preview()
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: celc,
		Serving: &serving, Now: time.Now,
	})
	if err != nil {
		return nil, err
	}
	return func(rendered []byte) (string, error) {
		res, err := p.Run(context.Background(), pipeline.Request{
			Source:    loader.Source{FS: fstest.MapFS{"ruralz.yaml": &fstest.MapFile{Data: rendered}}, Path: "ruralz.yaml"},
			Variables: subst.Map{},
		})
		if err != nil {
			return "", err
		}
		if res.Validated == nil {
			sum := sha256.Sum256(rendered)
			return "sha256:" + hex.EncodeToString(sum[:]), nil
		}
		return res.Validated.Revision.Digest.String(), nil
	}, nil
}
