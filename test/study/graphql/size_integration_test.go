// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package graphql

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// buildFor builds pkg for linux/amd64 with the release flags into dir and
// returns the stripped binary's size.
func buildFor(t *testing.T, pkg, dir string) int64 {
	t.Helper()
	out := filepath.Join(dir, strings.ReplaceAll(strings.Trim(pkg, "./"), "/", "-"))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-ldflags", //nolint:gosec // G204: the go command building a package of this module.
		binaries.LDFlags(binaries.DefaultVersion, binaries.DefaultCommit, binaries.DefaultFlavor), "-o", out, pkg)
	cmd.Dir = filepath.Join("..", "..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, b)
	}
	fi, err := os.Stat(out)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// deps returns the packages pkg links for linux/amd64.
func deps(t *testing.T, pkg string) []string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test=false", pkg) //nolint:gosec // G204: the go command listing a package of this module.
	cmd.Dir = filepath.Join("..", "..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %s: %v", pkg, err)
	}
	return strings.Fields(string(b))
}

// TestBinaryGrowth builds each binary and its probe, which adds the
// graphql-go-tools packages the binary would link, for linux/amd64 with
// the release flags, and holds the stripped growth under the ceilings
// ADR-0012 states, measured on v2.38.0: about 12.6 MiB for ruralzd serving
// GraphQL, 12.0 MiB for the CLI planning a supergraph and 8.4 MiB for the
// CLI validating documents without planning. Planning links the resolver,
// the subscription client over coder/websocket, the gRPC data source over
// connect-go and protocompile, and testify, which a non-test file of
// graphql_datasource imports; validation alone links none of them, and
// neither links gorilla/websocket.
func TestBinaryGrowth(t *testing.T) {
	const mib = 1 << 20
	dir := t.TempDir()
	for _, tc := range []struct {
		binary, probe string
		ceiling       int64
	}{
		{binary: "./cmd/ruralzd", probe: "./test/study/graphql/testdata/probe/ruralzd", ceiling: 16 * mib},
		{binary: "./cmd/ruralz", probe: "./test/study/graphql/testdata/probe/ruralz", ceiling: 16 * mib},
		{binary: "./cmd/ruralz-control", probe: "./test/study/graphql/testdata/probe/ruralz-control", ceiling: 30 * mib},
		{binary: "./cmd/ruralz", probe: "./test/study/graphql/testdata/probe/ruralz-validate", ceiling: 11 * mib},
	} {
		base, probe := buildFor(t, tc.binary, dir), buildFor(t, tc.probe, dir)
		t.Logf("%s: %d bytes, %d with the engine: %+.1f MiB", tc.binary, base, probe, float64(probe-base)/mib)
		if probe-base > tc.ceiling {
			t.Errorf("%s grows %.1f MiB with the engine, over its %d MiB ceiling", tc.binary, float64(probe-base)/mib, tc.ceiling/mib)
		}
	}
	planning := deps(t, "./test/study/graphql/testdata/probe/ruralz")
	for _, want := range []string{
		"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve",
		"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/graphql_datasource/subscriptionclient",
		"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/datasource/grpc_datasource",
		"github.com/coder/websocket",
		"connectrpc.com/connect",
		"github.com/bufbuild/protocompile",
		"github.com/stretchr/testify/require",
	} {
		if !slices.Contains(planning, want) {
			t.Errorf("planning no longer links %s; the study's findings need a rerun", want)
		}
	}
	validation := deps(t, "./test/study/graphql/testdata/probe/ruralz-validate")
	for _, p := range append(planning, validation...) {
		if strings.HasPrefix(p, "github.com/gorilla/websocket") {
			t.Errorf("the engine links %s", p)
		}
	}
	for _, p := range validation {
		if strings.Contains(p, "/pkg/engine/") || strings.HasPrefix(p, "github.com/stretchr/testify") || strings.HasPrefix(p, "github.com/coder/websocket") {
			t.Errorf("validation alone links %s", p)
		}
	}
}
