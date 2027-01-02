// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// badCatalog is the catalog fixture of the testdata/bad repository: one
// family per catalog gate case, matched against
// testdata/bad/docs/architecture/10-observability.md.
func badCatalog() catalogView {
	cv := linkedCatalog()
	// The fixture's observability document has no Control plane table;
	// TestCodeGateControlFamilies covers that gate.
	cv.controlFamilies = nil
	route, status := catalog.Label{Name: "route"}, catalog.Label{Name: "status_class", Values: []string{"2xx"}}
	listener := catalog.Label{Name: "listener"}
	cv.families = []catalog.Family{
		{Name: "ruralz_fixture_requests_total", Kind: catalog.Counter, Unit: "{requests}", Labels: []catalog.Label{route, status}},
		// A counter without _total (check (d)); its OBS row matches.
		{Name: "ruralz_x_count", Kind: catalog.Counter, Unit: "{requests}"},
		{Name: "ruralz_fixture_latency_seconds", Kind: catalog.Histogram, Bounds: catalog.BoundsFast, Unit: "s", Labels: []catalog.Label{listener}},
		{Name: "ruralz_fixture_open_connections", Kind: catalog.Gauge, Unit: "{connections}", Labels: []catalog.Label{listener}},
		{Name: "ruralz_fixture_queue_items", Kind: catalog.Gauge, Unit: "{items}"},
		{Name: "ruralz_fixture_errors_total", Kind: catalog.Counter, Unit: "{errors}", Labels: []catalog.Label{{Name: "code", Code: true}}},
		{Name: "ruralz_fixture_missing_total", Kind: catalog.Counter, Unit: "{requests}"},
		// Multi-name rows: an ambiguous Type cell, a "<value> for <word>"
		// exception, an ambiguous Unit cell.
		{Name: "ruralz_fixture_a_items", Kind: catalog.Gauge, Unit: "{items}"},
		{Name: "ruralz_fixture_b_items", Kind: catalog.Gauge, Unit: "{items}"},
		{Name: "ruralz_fixture_c_total", Kind: catalog.Counter, Unit: "{items}"},
		{Name: "ruralz_fixture_d_items", Kind: catalog.Gauge, Unit: "{items}"},
		{Name: "ruralz_fixture_e_items", Kind: catalog.Gauge, Unit: "{items}"},
		{Name: "ruralz_fixture_h_total", Kind: catalog.Counter, Unit: "{items}"},
		{Name: "ruralz_fixture_f_items", Kind: catalog.Gauge, Unit: "{items}"},
		{Name: "ruralz_fixture_g_total", Kind: catalog.Counter, Unit: "{items}"},
		// Listed only in the AI metrics table.
		{Name: "ruralz_fixture_ai_total", Kind: catalog.Counter, Unit: "{requests}"},
	}
	cv.reasons = []string{"fixture_ok", "fixture_later", "fixture_missing", "fixture_elsewhere"}
	return cv
}

// TestBadRepo checks every testdata/bad case, including the telemetry name
// checks and catalog gates.
func TestBadRepo(t *testing.T) {
	findings, err := run(filepath.Join("testdata", "bad"), "allow.txt", "goroutine.allow", badCatalog())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		got = append(got, f.String())
	}
	want := []string{
		"cmd/app: cmd/<binary> holds only main.go",
		"cmd/app/main.go:3: cmd/ holds wiring only: move declarations",
		"cmd/app/main.go:7: cmd/ holds wiring only: only func main",
		`internal/a/a.go:3: import "C" is forbidden`,
		"internal/a/a.go:7: RZ-RT-" + "999 is not registered", // split so repocheck does not flag this file
		`internal/gate/gate.go:3: no-license-check: "licensekey"`,
		`internal/gate/gate.go:5: no-license-check: "revington.co"`,
		`pkg/p/p.go:6: public package imports "github.com/example/thirdparty"`,
		`pkg/p/p.go:7: public package imports "github.com/ravindu-rev/ruralz/internal/errcode"`,
		"console/app.ts:1: missing license header",
		// A generated file (gen.rs, Abi.g.cs) needs none.
		"sdk/rust/src/lib.rs:1: missing license header",
		"sdk/dotnet/src/Plugin.cs:1: missing license header",
		// The Go PDK, sdk/go, carries its legal files; sdk/doc is no package.
		"sdk/rust/LICENSE: differs from the repository LICENSE; run make generate",
		"sdk/rust/NOTICE: does not start with the repository NOTICE; run make generate",
		"sdk/rust/THIRD_PARTY_LICENSES: missing: the published PDK carries it; run make generate",
		"sdk/third/THIRD_PARTY_LICENSES: is not what depgate writes; run make generate",
		"sdk/typescript/LICENSE: missing: the published PDK carries it; run make generate",
		"sdk/dotnet/NOTICE: missing: the published PDK carries it; run make generate",
		// Checks (a) to (c); names_test.go and the catalog raise nothing.
		`internal/telemetry/names.go:5: metric name "ruralz_http_requests_total": use the internal/telemetry/catalog constant`,
		`internal/telemetry/names.go:7: span name "ruralz.filter.x"`,
		`internal/telemetry/names.go:9: span started with the literal name "custom"`,
		// Check (d).
		"internal/telemetry/catalog/catalog.go: counter ruralz_x_count must end in _total",
		// The code gate, against the "Ruralz Gateway metrics" and
		// "Degraded states" tables only.
		`docs/architecture/10-observability.md:9: ruralz_fixture_latency_seconds uses the fast bounds in the catalog, "histogram, request" here`,
		"docs/architecture/10-observability.md:10: label protocol of ruralz_fixture_open_connections is not in the catalog",
		`docs/architecture/10-observability.md:11: ruralz_fixture_queue_items has unit {items} (items) in the catalog, "entries" here`,
		`docs/architecture/10-observability.md:12: ruralz_fixture_errors_total is a counter in the catalog, "gauge" here`,
		"docs/architecture/10-observability.md: catalog family ruralz_fixture_missing_total is missing from the metrics catalog tables",
		`docs/architecture/10-observability.md:14: the Type cell "Gauge; Counter" gives neither one value per name nor a value with "<value> for <word>" exceptions`,
		`docs/architecture/10-observability.md:15: ruralz_fixture_d_items is a gauge in the catalog, "counter" here`,
		`docs/architecture/10-observability.md:16: the Unit cell "items, cycles, bytes" gives neither one value per name`,
		`docs/architecture/10-observability.md:22: catalog family ruralz_fixture_ai_total is listed under "AI metrics", not in the "Ruralz Gateway metrics" table`,
		"docs/architecture/10-observability.md:29: degraded reason fixture_later is registered in the catalog but tagged Planned (M2) here, while none is in progress",
		"docs/architecture/10-observability.md: degraded reason fixture_missing is missing from the degraded states table",
		"docs/architecture/10-observability.md: degraded reason fixture_elsewhere is missing from the degraded states table",
		// The doc gate.
		"docs/architecture/02-other.md:3: ruralz_bogus_total is not in the metrics catalog",
		"docs/architecture/02-other.md:5: degraded reason bogus_reason is not in the degraded states table",
		"docs/architecture/02-other.md:8: degraded reason fixture_unknown is not in the degraded states table",
		"internal/console/dist/index.html: not the placeholder page of Ruralz Console",
		// The goroutines of cmd/worker: not those of a test, nor of a package that no binary
		// links, nor those that goroutine.allow excuses.
		"internal/work/work.go:18: starts a goroutine that recovers no panic: start it with internal/goroutine",
		"internal/work/work.go:20: starts a goroutine that recovers no panic",
		"internal/work/work.go:21: passes on Go of a sync.WaitGroup",
		"goroutine.allow:3: Run.gone of internal/work/work.go starts no goroutine without a recover: remove the entry",
	}
	for _, w := range want {
		found := false
		for _, g := range got {
			if strings.HasPrefix(g, w) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing finding %q", w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d findings, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
}

// TestRepositoryIsClean runs every check, the telemetry catalog gates
// included, on the repository itself.
func TestRepositoryIsClean(t *testing.T) {
	findings, err := run(filepath.Join("..", "..", ".."), filepath.FromSlash("internal/tool/repocheck/nolicensecheck.allow"),
		"internal/tool/repocheck/goroutine.allow", linkedCatalog())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range findings {
		t.Error(f)
	}
}

// TestInstalledToolsAreNoPackages: a tool installed in bin/ with Go sources
// of its own, as TinyGo's release tree has, is another module, so ./... of
// the go command, vet and golangci-lint never enters it.
func TestInstalledToolsAreNoPackages(t *testing.T) {
	bin := filepath.Join("..", "..", "..", "bin")
	tools, err := os.ReadDir(bin)
	if errors.Is(err, fs.ErrNotExist) {
		t.Skip("no tools installed")
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range tools {
		if !d.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(bin, d.Name(), "go.mod")); err != nil {
			t.Errorf("bin/%s has no go.mod: %v; scripts/install-tools.sh writes one", d.Name(), err)
		}
	}
}

// TestPlaceholder: the page is the placeholder in the working tree or,
// under a local build of Ruralz Console, in what git would commit; a build
// that is staged, and a page that is gone, are findings.
func TestPlaceholder(t *testing.T) {
	page, err := os.ReadFile(filepath.Join("..", "..", "console", "dist", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if digestOf(page) != placeholderDigest {
		// Ruralz Console is built here: take the page that git holds.
		if page, err = staged(t.Context(), filepath.Join("..", "..", ".."), placeholderPage); err != nil {
			t.Fatal(err)
		}
	}
	const built = "<!doctype html><title>Ruralz Console</title>"
	for _, tc := range []struct {
		name          string
		staged, there string // Empty for none.
		findings      int
	}{
		{"the placeholder, outside git", "", string(page), 0},
		{"the placeholder, committed", string(page), string(page), 0},
		{"a local build over the placeholder", string(page), built, 0},
		{"a build that is staged", built, built, 1},
		{"a build outside git", "", built, 1},
		{"no page", "", "", 1},
		{"a page removed from the working tree", string(page), "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			file := filepath.Join(root, filepath.FromSlash(placeholderPage))
			if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
				t.Fatal(err)
			}
			write := func(content string) {
				if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.staged != "" {
				write(tc.staged)
				for _, args := range [][]string{{"init", "--quiet"}, {"add", "--force", placeholderPage}} {
					cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...) //nolint:gosec // Fixed arguments in a temporary repository.
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("git %v: %v %s", args, err, out)
					}
				}
			}
			if tc.there != "" {
				write(tc.there)
			} else if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			// The page is checked because the package that embeds it is there.
			r := &repo{root: root, files: []string{"internal/console/console.go"}}
			got, err := checkPlaceholder(r)
			if err != nil || len(got) != tc.findings {
				t.Errorf("checkPlaceholder = %v, %v, want %d finding(s)", got, err, tc.findings)
			}
			if got, err := checkPlaceholder(&repo{root: t.TempDir()}); err != nil || len(got) != 0 {
				t.Errorf("a tree without internal/console: %v, %v", got, err)
			}
		})
	}
}

func TestAllowlistFormat(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []string{
		"internal/ entitlement",             // no reason
		"internal/ entitlement #",           // empty reason
		"internal/ notaterm # reason",       // unknown term
		"internal/ entitlement extra # why", // too many fields
	} {
		p := filepath.Join(dir, "allow")
		if err := os.WriteFile(p, []byte(bad+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadAllowlist(p); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
	if a, err := loadAllowlist(filepath.Join(dir, "missing")); err != nil || a != nil {
		t.Errorf("missing allowlist: %v, %v", a, err)
	}
}

func TestNormalize(t *testing.T) {
	for _, s := range []string{"licenseKey", "license_key", "LICENSE-KEY", "license key"} {
		if !strings.Contains(normalize(s), "licensekey") {
			t.Errorf("normalize(%q) = %q", s, normalize(s))
		}
	}
}
