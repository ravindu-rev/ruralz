// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// tree returns the files under root by their slash-separated path.
func tree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	if err := fs.WalkDir(os.DirFS(root), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		out[path], err = fs.ReadFile(os.DirFS(root), path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestGrafanaCopies holds the chart's copy of the Grafana pack to
// deploy/grafana, file for file and byte for byte: make generate copies a
// new or changed file and drops a removed one. Every file lies where the
// chart's template looks for it, so none is copied and then not shipped.
func TestGrafanaCopies(t *testing.T) {
	const from, to = "../../deploy/grafana", "../../deploy/helm/files/grafana"
	want, got := tree(t, from), tree(t, to)
	if len(want) == 0 {
		t.Fatalf("%s holds no file", from)
	}
	for _, path := range slices.Sorted(maps.Keys(want)) {
		switch b, ok := got[path]; {
		case !ok:
			t.Errorf("%s lacks %s of %s; run make generate", to, path, from)
		case !bytes.Equal(b, want[path]):
			t.Errorf("%s/%s differs from %s; run make generate", to, path, from)
		}
		dir, name := filepath.Split(filepath.FromSlash(path))
		if (dir != "dashboards"+string(filepath.Separator) || !strings.HasSuffix(name, ".json")) &&
			(dir != "rules"+string(filepath.Separator) || !strings.HasSuffix(name, ".rules.yaml")) {
			t.Errorf("%s is neither dashboards/*.json nor rules/*.rules.yaml, which the chart ships", path)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[path]; !ok {
			t.Errorf("%s holds %s, which %s does not; run make generate", to, path, from)
		}
	}
}
