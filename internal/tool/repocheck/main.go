// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Command repocheck runs the repository checks no linter covers, which the
// unit tests run on the repository through TestRepositoryIsClean
// (docs/engineering/02-repository-layout-and-conventions.md, "Ruralz-specific
// checks"):
//
//   - cmd/ holds wiring only: one main.go per binary with only func main;
//   - no file imports "C";
//   - every RZ-<AREA>-<NNN> string literal is registered in internal/errcode;
//   - pkg/ and api/schema import only the standard library and pkg/;
//   - proto, Rust, TypeScript and C# files carry the license header;
//   - every PDK directory under sdk/ carries the LICENSE, NOTICE and
//     THIRD_PARTY_LICENSES of its published package;
//   - the no-license-check scan (ADR-0002, SM-1) finds no denylisted
//     identifier, string or hostname outside the reviewed allowlist;
//   - metric and span names come from internal/telemetry/catalog: no Go
//     string literal outside it (test files and testdata aside) is a metric
//     name or starts with a span prefix, no span starts with a literal name,
//     and the catalog itself follows the foundation pack grammar;
//   - docs/architecture/10-observability.md lists every catalog family with
//     the same type, histogram set, unit and labels, and every degraded
//     reason (the code gate), and every ruralz_* name and degraded reason
//     under docs/architecture/ is in its catalog (the doc gate);
//   - the page that stands in for Ruralz Console in internal/console/dist
//     is the committed placeholder, never a build of the application;
//   - every goroutine of a binary starts with a function that recovers a
//     panic, mostly through internal/goroutine, outside the reviewed list
//     goroutine.allow.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	root := flag.String("root", ".", "repository root")
	allow := flag.String("allowlist", filepath.FromSlash("internal/tool/repocheck/nolicensecheck.allow"),
		"no-license-check allowlist, relative to -root")
	goroutines := flag.String("goroutines", "internal/tool/repocheck/goroutine.allow",
		"functions whose goroutines recover no panic, relative to -root")
	flag.Parse()
	findings, err := run(*root, *allow, *goroutines, linkedCatalog())
	if err != nil {
		fmt.Fprintln(os.Stderr, "repocheck:", err)
		os.Exit(2)
	}
	for _, f := range findings {
		fmt.Fprintln(os.Stderr, f)
	}
	if len(findings) > 0 {
		fmt.Fprintf(os.Stderr, "repocheck: %d finding(s)\n", len(findings))
		os.Exit(1)
	}
}
