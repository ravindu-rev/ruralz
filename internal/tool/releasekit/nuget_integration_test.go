// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// TestContentHashIsNuGets: the content hash of a package is the one that NuGet
// writes into a lock file, with the signature of nuget.org and without one, so a
// release knows its own package again once nuget.org has signed it. The packages
// are those that scripts/install-tools.sh pins, and the hashes those of the lock
// file with which ruralz plugin init pins the same ones.
func TestContentHashIsNuGets(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	files, err := filepath.Glob(filepath.Join(root, "bin", "nuget-packages", "*.nupkg"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		pluginbuild.Check(t, fmt.Errorf("%w: make pdk-dotnet has not installed the packages", pluginbuild.ErrNoToolchain))
	}
	got, signed := map[string]string{}, 0
	for _, file := range files {
		data, err := os.ReadFile(file) //nolint:gosec // G304: a package that scripts/install-tools.sh checked against its pin.
		if err != nil {
			t.Fatal(err)
		}
		if unsigned, err := unsignedNuGet(data); err == nil && len(unsigned) < len(data) {
			signed++
		}
		if got[strings.TrimSuffix(filepath.Base(file), ".nupkg")], err = contentHash(data); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}

	var lock struct {
		Dependencies map[string]map[string]struct{ Resolved, ContentHash string }
	}
	data, err := os.ReadFile(filepath.Join(root, "internal", "cli", "plugin", "scaffold", "csharp", "packages.lock.json.tmpl")) //nolint:gosec // G304: a file of the repository.
	if err == nil {
		err = json.Unmarshal(data, &lock)
	}
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{}
	for _, packages := range lock.Dependencies {
		for id, p := range packages {
			if id != csharpPDKPackage {
				want[strings.ToLower(id)+"."+p.Resolved] = p.ContentHash
			}
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("the packages have the content hashes %q, the lock file %q", got, want)
	}
	if signed == 0 || signed == len(files) {
		t.Errorf("%d of %d packages have a signature, want one with and one without", signed, len(files))
	}
}
