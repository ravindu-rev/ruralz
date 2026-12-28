// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"maps"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
)

// TestSeedArchives: every Bundle of the golden corpus comes back from the archive
// that a target is seeded with byte for byte, binary content and a file without a
// last newline included, so a Bundle builds what it builds in the corpus.
func TestSeedArchives(t *testing.T) {
	same := func(a, b corpus.File) bool { return a.Name == b.Name && slices.Equal(a.Data, b.Data) }
	bundles := append([]seedBundle{{name: "lines", files: []corpus.File{
		{Name: "a.yaml", Data: []byte("x: 1\n")},
		{Name: "empty.json"},
		{Name: "no-newline.json", Data: []byte(`{"a":1}`)},
		{Name: "marker.txt", Data: []byte("text\n-- b.yaml --\nmore\n")},
		{Name: "protos/api.binpb", Data: []byte{0, 0xff, '\r', '\n', 7}},
	}}}, seeds(t)...)
	for _, s := range bundles {
		if got := filesOf(archiveOf(s.name, s.files)); !slices.EqualFunc(got, s.files, same) {
			t.Errorf("%s: the archive gives back other files", s.name)
		}
	}
}

// TestWithDocuments: a Bundle whose documents moved to other files keeps what its
// resources pin where it was, and hides from the loader that alone: a document that
// takes a name the old ignore file covers is read.
func TestWithDocuments(t *testing.T) {
	const old = "# Pinned content is no configuration.\n/raw/*.json\n*-9.yaml\n"
	m := memBundle{}.withFiles(map[string][]byte{
		"ruralz.yaml": []byte("a\n"), "routes.yaml": []byte("b\n"), ignoreFile: []byte(old),
		"raw/trusted [1]!.json": []byte("{}"), "raw/shop.graphql": []byte("type Query"), "raw/deep/" + ignoreFile: []byte("*\n"),
	})
	src := []sourceFile{{path: "ruralz.yaml"}, {path: "routes.yaml"}}
	got := m.withDocuments(t, src, map[string][]byte{"ruralz.yaml": []byte("c\n"), "p0/x-9.yaml": []byte("d\n")}).files()
	want := map[string]string{
		"ruralz.yaml": "c\n", "p0/x-9.yaml": "d\n", "raw/trusted [1]!.json": "{}", "raw/shop.graphql": "type Query",
		ignoreFile: "/raw/trusted\\ \\[1\\]\\!.json\n",
	}
	if !maps.EqualFunc(got, want, func(b []byte, s string) bool { return string(b) == s }) {
		t.Errorf("files %q, want %q", got, want)
	}
	plain := memBundle{}.withFiles(map[string][]byte{"ruralz.yaml": []byte("a\n")})
	if got := plain.withDocuments(t, src[:1], map[string][]byte{"ruralz.yaml": []byte("c\n")}).files(); len(got) != 1 {
		t.Errorf("a Bundle that pins nothing got the files %q", got)
	}
}
