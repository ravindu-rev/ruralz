// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package graphql

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// withoutEngine writes into dir an overlay of the go command that leaves of
// internal/graphql/planner, the one package that imports the engine
// (docs/adr/0012-graphql-engine-graphql-go-tools.md), its API alone, and returns
// its path. The study measures what the engine adds to a binary that lacks it.
func withoutEngine(t *testing.T, dir string) string {
	t.Helper()
	planner := filepath.Join("..", "..", "..", "internal", "graphql", "planner")
	data, err := json.Marshal(map[string]map[string]string{"Replace": apiOnly(t, planner, dir)})
	if err != nil {
		t.Fatal(err)
	}
	overlay := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlay, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return overlay
}

// buildFor builds pkg for linux/amd64 with the release flags and an overlay
// into dir and returns the stripped binary's size.
func buildFor(t *testing.T, pkg, overlay, dir string) int64 {
	t.Helper()
	out := filepath.Join(dir, strings.ReplaceAll(strings.Trim(pkg, "./"), "/", "-"))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-overlay", overlay, "-trimpath", "-ldflags", //nolint:gosec // G204: the go command building a package of this module.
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

// deps returns the packages pkg links for linux/amd64 with an overlay.
func deps(t *testing.T, pkg, overlay string) []string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "list", "-overlay", overlay, "-deps", "-test=false", pkg) //nolint:gosec // G204: the go command listing a package of this module.
	cmd.Dir = filepath.Join("..", "..", "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %s: %v", pkg, err)
	}
	return strings.Fields(string(b))
}

// TestBinaryGrowth builds each binary without the engine and its probe, which
// adds the graphql-go-tools packages that the binary links, for linux/amd64 with
// the release flags, and holds the stripped growth under the ceilings
// ADR-0012 states, measured on v2.38.0: about 12.6 MiB for ruralzd serving
// GraphQL, 12.0 MiB for the CLI planning a supergraph and 8.4 MiB for the
// CLI validating documents without planning. Planning links the resolver,
// the subscription client over coder/websocket, the gRPC data source over
// connect-go and protocompile, and testify, which a non-test file of
// graphql_datasource imports; validation alone adds none of them, and
// neither links gorilla/websocket.
func TestBinaryGrowth(t *testing.T) {
	const mib = 1 << 20
	dir := t.TempDir()
	overlay := withoutEngine(t, dir)
	for _, tc := range []struct {
		binary, probe string
		ceiling       int64
	}{
		{binary: "./cmd/ruralzd", probe: "./test/study/graphql/testdata/probe/ruralzd", ceiling: 16 * mib},
		{binary: "./cmd/ruralz", probe: "./test/study/graphql/testdata/probe/ruralz", ceiling: 16 * mib},
		{binary: "./cmd/ruralz-control", probe: "./test/study/graphql/testdata/probe/ruralz-control", ceiling: 30 * mib},
		{binary: "./cmd/ruralz", probe: "./test/study/graphql/testdata/probe/ruralz-validate", ceiling: 11 * mib},
	} {
		base, probe := buildFor(t, tc.binary, overlay, dir), buildFor(t, tc.probe, overlay, dir)
		t.Logf("%s: %d bytes, %d with the engine: %+.1f MiB", tc.binary, base, probe, float64(probe-base)/mib)
		if probe-base > tc.ceiling {
			t.Errorf("%s grows %.1f MiB with the engine, over its %d MiB ceiling", tc.binary, float64(probe-base)/mib, tc.ceiling/mib)
		}
	}
	for _, binary := range []string{"./cmd/ruralzd", "./cmd/ruralz", "./cmd/ruralz-control"} {
		if i := slices.IndexFunc(deps(t, binary, overlay), func(p string) bool { return strings.HasPrefix(p, "github.com/wundergraph/") }); i >= 0 {
			t.Errorf("%s links the engine without internal/graphql/planner", binary)
		}
	}
	planning := deps(t, "./test/study/graphql/testdata/probe/ruralz", overlay)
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
	own, validation := deps(t, "./cmd/ruralz", overlay), deps(t, "./test/study/graphql/testdata/probe/ruralz-validate", overlay)
	for _, p := range append(planning, validation...) {
		if strings.HasPrefix(p, "github.com/gorilla/websocket") {
			t.Errorf("the engine links %s", p)
		}
	}
	for _, p := range validation {
		if slices.Contains(own, p) {
			continue // The CLI links it for a use of its own.
		}
		if strings.Contains(p, "/pkg/engine/") || strings.HasPrefix(p, "github.com/stretchr/testify") || strings.HasPrefix(p, "github.com/coder/websocket") {
			t.Errorf("validation alone adds %s", p)
		}
	}
}
