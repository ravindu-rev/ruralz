// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sourcetree

import (
	"encoding/json"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
)

// text returns files from path and content pairs.
func text(pairs ...string) []File {
	var out []File
	for pair := range slices.Chunk(pairs, 2) {
		out = append(out, File{Path: pair[0], Data: []byte(pair[1])})
	}
	return out
}

// mustNew returns the tree of files.
func mustNew(t *testing.T, files []File) *Tree {
	t.Helper()
	tree, err := New(files)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// TestTree serves the files as a read-only file system.
func TestTree(t *testing.T) {
	tree := mustNew(t, text("ruralz.yaml", "a", "routes/orders.yaml", "bb", "overlays/prod/routes/orders.yaml", "ccc", "routes/a/b/c.yaml", ""))
	if err := fstest.TestFS(tree, "ruralz.yaml", "routes/orders.yaml", "overlays/prod/routes/orders.yaml", "routes/a/b/c.yaml"); err != nil {
		t.Error(err)
	}
	if b, err := fs.ReadFile(tree, "overlays/prod/routes/orders.yaml"); err != nil || string(b) != "ccc" {
		t.Errorf("ReadFile = %q, %v", b, err)
	}
	for name, want := range map[string]error{"routes/none.yaml": fs.ErrNotExist, "../x": fs.ErrInvalid} {
		if _, err := tree.Open(name); !errors.Is(err, want) {
			t.Errorf("Open(%q) = %v, want %v", name, err, want)
		}
	}
	if tree.Size() != 6 || len(tree.Files()) != 4 || tree.Files()[0].Path != "overlays/prod/routes/orders.yaml" {
		t.Errorf("Size %d, Files %v", tree.Size(), tree.Files())
	}
	empty := mustNew(t, nil)
	if es, err := fs.ReadDir(empty, "."); err != nil || len(es) != 0 {
		t.Errorf("the empty tree lists %v, %v", es, err)
	}
}

// TestTreeRefuses refuses paths that make no tree.
func TestTreeRefuses(t *testing.T) {
	for name, files := range map[string][]File{
		"an absolute path":            text("/ruralz.yaml", "a"),
		"a path above the root":       text("../ruralz.yaml", "a"),
		"an unclean path":             text("routes//a.yaml", "a"),
		"the root":                    text(".", "a"),
		"no path":                     text("", "a"),
		"a path that is not UTF-8":    text("a\xff.yaml", "a"),
		"a path with a NUL":           text("a\x00b", "a"),
		"a file twice":                text("a", "1", "b", "2", "a", "3"),
		"a file and a directory":      text("a", "1", "a/b", "2"),
		"a file below a file, sorted": text("a", "1", "a-", "2", "a/b", "3"),
	} {
		if _, err := New(files); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: New = %v, want ErrInvalid", name, err)
		}
	}
}

// TestEncode gives equal files one encoding whatever their order, keeps
// every byte of them, and reads it back.
func TestEncode(t *testing.T) {
	files := []File{{"b.bin", []byte{0xff, 0, 1}}, {"a.yaml", []byte("a: \"<&>\"\n\u2028\x01")}, {"é.yaml", nil}}
	b, err := mustNew(t, files).Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"files":[{"path":"a.yaml","text":"a: \"<&>\"\n` + "\u2028" + `\u0001"},{"base64":"/wAB","path":"b.bin"},{"path":"é.yaml","text":""}],"format":"ruralz.source.v1"}`
	if string(b) != want {
		t.Errorf("Encode = %s\nwant %s", b, want)
	}
	slices.Reverse(files)
	if again, err := mustNew(t, files).Encode(); err != nil || string(again) != want {
		t.Errorf("another order encodes to %s, %v", again, err)
	}
	tree, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := tree.Encode(); err != nil || string(again) != want {
		t.Errorf("the decoded tree encodes to %s, %v", again, err)
	}
	for name, doc := range map[string]string{
		"not JSON":              "x",
		"another format":        `{"files":[],"format":"ruralz.source.v2"}`,
		"an unknown member":     `{"files":[],"format":"ruralz.source.v1","x":1}`,
		"text and base64":       `{"files":[{"path":"a","text":"","base64":""}],"format":"ruralz.source.v1"}`,
		"neither":               `{"files":[{"path":"a"}],"format":"ruralz.source.v1"}`,
		"base64 that is none":   `{"files":[{"path":"a","base64":"*"}],"format":"ruralz.source.v1"}`,
		"an unknown file field": `{"files":[{"path":"a","text":"","mode":1}],"format":"ruralz.source.v1"}`,
		"a bad path":            `{"files":[{"path":"/a","text":""}],"format":"ruralz.source.v1"}`,
		"data after it":         `{"files":[],"format":"ruralz.source.v1"}{}`,
	} {
		if _, err := Decode([]byte(doc)); err == nil {
			t.Errorf("%s: Decode accepted it", name)
		}
	}
	// encoding/json reads and writes the same form.
	j, err := json.Marshal(files[2])
	if err != nil {
		t.Fatal(err)
	}
	var f File
	if err := json.Unmarshal(j, &f); err != nil || f.Path != files[2].Path || string(f.Data) != string(files[2].Data) {
		t.Errorf("a File through JSON %s = %+v, %v", j, f, err)
	}
}

// TestRecorder keeps the files a load of a Bundle reads, of every overlay,
// and nothing else its directory holds.
func TestRecorder(t *testing.T) {
	const doc = "apiVersion: ruralz/v1alpha1\nkind: %s\nmetadata: {name: %s}\n"
	resource := func(kind, name, spec string) string {
		return strings.NewReplacer("%s", kind).Replace(strings.Replace(doc, "name: %s", "name: "+name, 1)) + spec
	}
	files := text(
		"ruralz.yaml", resource("Gateway", "edge", "spec: {listeners: [{name: http, protocol: http, port: 8080}]}\n"),
		"upstreams/orders.yaml", resource("Upstream", "orders", "spec: {protocol: http, endpoints: [{address: \"orders:80\"}]}\n"),
		"overlays/prod/orders.yaml", resource("Upstream", "orders", "spec: {endpoints: [{address: \"orders.prod:80\"}]}\n"),
		"overlays/staging/orders.yaml", resource("Upstream", "orders", "spec: {endpoints: [{address: \"orders.staging:80\"}]}\n"),
		".ruralzignore", "draft.yaml\n",
		"draft.yaml", "not: read",
		"README.md", "not read",
		"tests/orders.txt", "not read",
	)
	r := Record(mustNew(t, files))
	l, err := loader.New(loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := l.Load(t.Context(), loader.Request{Source: loader.Source{FS: r, Path: "."}})
	if err != nil || res.Diagnostics.HasErrors() {
		t.Fatalf("Load: %v, %v", res.Diagnostics, err)
	}
	for _, tt := range []struct {
		name          string
		without, want []string
	}{
		{"every file", nil, []string{".ruralzignore", "overlays/prod/orders.yaml", "overlays/staging/orders.yaml", "ruralz.yaml", "upstreams/orders.yaml"}},
		{"less files it opened and one it did not", []string{"upstreams/orders.yaml", ".ruralzignore", "README.md"}, []string{"overlays/prod/orders.yaml", "overlays/staging/orders.yaml", "ruralz.yaml"}},
	} {
		tree, err := r.Tree(tt.without...)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		var got []string
		for _, f := range tree.Files() {
			got = append(got, f.Path)
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("%s: the recorder kept %q, want %q", tt.name, got, tt.want)
		}
	}
}
