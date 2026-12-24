// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package grpc

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// TestBinaryGrowth builds ruralzd and its probe, which adds the gRPC
// pass-through's libraries, for linux/amd64 with the release flags:
// ruralzd already links grpc-go for OTLP export, so the pass-through adds
// connect-go, about 0.3 MiB stripped.
func TestBinaryGrowth(t *testing.T) {
	const mib = 1 << 20
	root := filepath.Join("..", "..", "..")
	env := append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	size := func(pkg string) int64 {
		out := filepath.Join(t.TempDir(), "bin")
		cmd := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-ldflags", //nolint:gosec // G204: the go command building a package of this module.
			binaries.LDFlags(binaries.DefaultVersion, binaries.DefaultCommit, binaries.DefaultFlavor), "-o", out, pkg)
		cmd.Dir, cmd.Env = root, env
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", pkg, err, b)
		}
		fi, err := os.Stat(out)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	base, probe := size("./cmd/ruralzd"), size("./test/study/grpc/testdata/probe/ruralzd")
	t.Logf("ruralzd: %d bytes, %d with the pass-through: %+.2f MiB", base, probe, float64(probe-base)/mib)
	if probe-base > mib {
		t.Errorf("the pass-through grows ruralzd %.2f MiB, over its 1 MiB ceiling", float64(probe-base)/mib)
	}
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test=false", "./cmd/ruralzd")
	cmd.Dir, cmd.Env = root, env
	b, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(strings.Fields(string(b)), "google.golang.org/grpc") {
		t.Error("ruralzd no longer links grpc-go")
	}
}
