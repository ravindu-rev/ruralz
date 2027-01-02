// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// TestCompilerCopyOfThePackages: what the text of the copy says holds for the
// packages that scripts/install-tools.sh has installed: each is the pinned one,
// declares the license that the text gives it, has notices and names its source.
func TestCompilerCopyOfThePackages(t *testing.T) {
	packages := filepath.Join(repoRoot(), "bin", "nuget-packages")
	if _, err := os.Stat(packages); err != nil {
		pluginbuild.Check(t, fmt.Errorf("%w: make pdk-dotnet has not installed the packages", pluginbuild.ErrNoToolchain))
	}
	pins, compiler := scriptPackages(t)
	out := filepath.Join(t.TempDir(), "copy")
	tag, findings, err := runCompilerCopy(compilerCopyOptions{root: repoRoot(), packages: packages, out: out}, compilerReviews())
	if tag != compilerCopyTag(compiler) || len(findings) > 0 || err != nil {
		t.Fatalf("the release %q, findings %q, %v", tag, findings, err)
	}
	if got := filesBelow(t, out); len(got) != len(pins)+2 {
		t.Errorf("the copy holds %q, want the %d packages, the text and the checksums", got, len(pins))
	}
}
