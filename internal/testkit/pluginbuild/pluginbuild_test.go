// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginbuild

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestArtifactPath names a crate's module as cargo writes it.
func TestArtifactPath(t *testing.T) {
	got := ArtifactPath("t", "wasm32v1-none", "header-rewrite")
	if want := filepath.Join("t", "wasm32v1-none", "release", "header_rewrite.wasm"); got != want {
		t.Errorf("ArtifactPath = %q, want %q", got, want)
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
