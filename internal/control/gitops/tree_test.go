// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// gatewayDoc is a Bundle's one file.
const gatewayDoc = "apiVersion: ruralz/v1alpha1\nkind: Gateway\nmetadata: {name: edge}\nspec: {listeners: [{name: http, protocol: http, port: 8080}]}\n"

// fetched returns a Repo that holds one commit c, and the commit's ID.
func fetched(t *testing.T, c gitserver.Commit) (*Repo, string) {
	t.Helper()
	s := gitserver.Start(t, gitserver.Options{})
	id := s.Create("shop").Commit(t, "main", c)
	r := NewRepo(t.TempDir(), config.Repository{URL: s.URL("shop"), Branch: "main", CAFile: s.CAFile(t)}, nil)
	if tip, err := r.Fetch(t.Context(), nil); err != nil || tip != id {
		t.Fatalf("Fetch = %s, %v, want %s", tip, err, id)
	}
	return r, id
}

// TestTree serves a directory of a commit as the file system a checkout of
// it would be, with links and submodules as entries nothing follows.
func TestTree(t *testing.T) {
	r, id := fetched(t, gitserver.Commit{
		Files:   gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc, "bundle/routes/a/b.yaml": "b", "README.md": "shop"}),
		Links:   map[string]string{"bundle/latest.yaml": "ruralz.yaml"},
		Modules: []string{"bundle/vendor"},
		Message: "all kinds of entries",
	})
	tree, err := r.Tree(id, "bundle")
	if err != nil {
		t.Fatal(err)
	}
	es, err := fs.ReadDir(tree, ".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range es {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %s %d", e.Name(), info.Mode(), info.Size()))
	}
	if want := fmt.Sprintf("latest.yaml Lrwxrwxrwx 0, routes dr-xr-xr-x 0, ruralz.yaml -r--r--r-- %d, vendor dr-xr-xr-x 0", len(gatewayDoc)); strings.Join(got, ", ") != want {
		t.Errorf("the directory lists %s\nwant %s", strings.Join(got, ", "), want)
	}
	if b, err := fs.ReadFile(tree, "routes/a/b.yaml"); err != nil || string(b) != "b" {
		t.Errorf("ReadFile = %q, %v", b, err)
	}
	for name, want := range map[string]error{"routes/none.yaml": fs.ErrNotExist, "ruralz.yaml/x": fs.ErrNotExist, "vendor/x": fs.ErrNotExist, "../README.md": fs.ErrInvalid} {
		if _, err := tree.Open(name); !errors.Is(err, want) {
			t.Errorf("Open(%q) = %v, want %v", name, err, want)
		}
	}
	if _, err := fs.ReadFile(tree, "latest.yaml"); err == nil {
		t.Error("a symbolic link was read")
	}
	for _, dir := range []string{"other", "bundle/none", "other/bundle"} {
		if tree, err := r.Tree(id, dir); err != nil || !tree.Empty() {
			t.Errorf("%s: the tree of a missing directory is not empty, %v", dir, err)
		}
	}
	for dir, want := range map[string]string{
		"README.md": "README.md is a file", "README.md/x": "README.md is a file", "bundle/latest.yaml": "bundle/latest.yaml is a symbolic link",
		"bundle/latest.yaml/x": "bundle/latest.yaml is a symbolic link", "bundle/vendor": "bundle/vendor is a Git submodule",
	} {
		_, err := r.Tree(id, dir)
		if l, ok := inPlace(err); !ok || !strings.HasPrefix(err.Error(), want) || l.FirstErrorCode() != "RZ-CFG-001" || l[0].File != strings.Split(want, " ")[0] {
			t.Errorf("Tree(%s) = %v, %v, want %s", dir, err, l, want)
		}
	}
	root, err := r.Tree(id, ".")
	if err != nil || root.Empty() {
		t.Fatalf("the root tree is empty, %v", err)
	}
	if b, err := fs.ReadFile(root, "bundle/ruralz.yaml"); err != nil || string(b) != gatewayDoc {
		t.Errorf("ReadFile = %q, %v", b, err)
	}
	if _, err := r.Tree(strings.Repeat("0", 39)+"1", "."); !errors.Is(err, errMissing) {
		t.Errorf("Tree of a commit that was not fetched = %v, want errMissing", err)
	}
	// Without entries a file system never holds, it is a conforming one.
	plain, id := fetched(t, gitserver.Commit{Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc, "bundle/routes/a/b.yaml": "b"}), Message: "files"})
	if tree, err = plain.Tree(id, "bundle"); err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(tree, "ruralz.yaml", "routes/a/b.yaml"); err != nil {
		t.Error(err)
	}
}

// TestTreeLoads runs the configuration loader over commits: what a Bundle
// may not hold gets the finding it gets on disk, at the path in the Bundle.
func TestTreeLoads(t *testing.T) {
	const pointer = "version https://git-lfs.github.com/spec/v1\noid sha256:0000\nsize 1\n"
	l, err := loader.New(loader.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name       string
		commit     gitserver.Commit
		code, text string
	}{
		{"a Bundle", gitserver.Commit{Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc})}, "", ""},
		{"no Bundle", gitserver.Commit{Files: gitserver.Text(map[string]string{"README.md": "shop"})}, "RZ-CFG-016", ""},
		{"an empty file", gitserver.Commit{Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc, "bundle/empty.yaml": ""})}, "", ""},
		{"a symbolic link", gitserver.Commit{
			Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc}), Links: map[string]string{"bundle/routes.yaml": "../routes.yaml"},
		}, "RZ-CFG-001", "routes.yaml"},
		{"a linked directory", gitserver.Commit{
			Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc}), Links: map[string]string{"bundle/routes": "../routes"},
		}, "RZ-CFG-001", "routes"},
		{"a submodule", gitserver.Commit{
			Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc}), Modules: []string{"bundle/vendor"},
		}, "RZ-CFG-001", "vendor"},
		{"a Git LFS pointer", gitserver.Commit{
			Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc, "bundle/routes/big.yaml": pointer}),
		}, "RZ-CFG-001", "routes/big.yaml"},
		{"a name that is not UTF-8", gitserver.Commit{
			Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc, "bundle/routes/caf\xe9.yaml": gatewayDoc}),
		}, "RZ-CFG-001", "routes/caf\uFFFD.yaml"},
		{"a file over the source limit", gitserver.Commit{
			Files: map[string][]byte{"bundle/ruralz.yaml": []byte(gatewayDoc), "bundle/big.yaml": bytes.Repeat([]byte("#"), int(loader.DefaultMaxSourceBytes)+1)},
		}, "RZ-CFG-001", "big.yaml 1 67108865"},
		{"an Environment", gitserver.Commit{
			Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc, "bundle/env.yaml": "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: prod}\nspec: {}\n"}),
		}, "RZ-CFG-017", "env.yaml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.commit.Message = tt.name
			r, id := fetched(t, tt.commit)
			tree, err := r.Tree(id, "bundle")
			if err != nil {
				t.Fatal(err)
			}
			res, err := l.Load(t.Context(), loader.Request{Source: loader.Source{FS: tree}})
			if err != nil {
				t.Fatal(err)
			}
			if tt.code == "" {
				if res.Diagnostics.HasErrors() {
					t.Errorf("Load: %v", res.Diagnostics)
				}
				return
			}
			for _, d := range res.Diagnostics {
				if d.Code == tt.code && strings.Contains(fmt.Sprint(d), tt.text) {
					return
				}
			}
			t.Errorf("Load reports %v, want %s about %q", res.Diagnostics, tt.code, tt.text)
		})
	}
}

// TestParseTree refuses bytes that are no tree object, and names that would
// lead out of a directory.
func TestParseTree(t *testing.T) {
	id := strings.Repeat("\x01", 20)
	if es, err := parseTree([]byte("100644 b\x00" + id + "40000 a\x00" + id)); err != nil || len(es) != 2 || es[0].name != "a" {
		t.Errorf("parseTree = %v, %v, want the entries by name", es, err)
	}
	for name, b := range map[string]string{
		"no mode":         "x",
		"a wrong mode":    "9 a\x00" + id,
		"no name":         "100644 \x00" + id,
		"a parent":        "40000 ..\x00" + id,
		"the directory":   "40000 .\x00" + id,
		"a path":          "100644 a/b\x00" + id,
		"a short ID":      "100644 a\x00" + id[1:],
		"an entry cut":    "100644 a\x00" + id + "100644",
		"no terminator":   "100644 a",
		"a negative mode": "-1 a\x00" + id,
	} {
		if es, err := parseTree([]byte(b)); err == nil {
			t.Errorf("%s: parseTree = %v, want an error", name, es)
		}
	}
}

// TestEdit returns a directory with an edit applied as the commit of the
// same edit holds it, links included, and leaves the repository as it is.
func TestEdit(t *testing.T) {
	r, id := fetched(t, gitserver.Commit{
		Files: gitserver.Text(map[string]string{"bundle/ruralz.yaml": gatewayDoc, "bundle/routes/a.yaml": "a", "bundle/old/b.yaml": "b", "README.md": "shop"}),
		Links: map[string]string{"bundle/latest.yaml": "ruralz.yaml"}, Message: "base",
	})
	list := func(tree *Tree) string {
		t.Helper()
		var out []string
		if err := fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if !d.Type().IsRegular() {
				out = append(out, p+" "+d.Type().String())
				return nil
			}
			b, err := fs.ReadFile(tree, p)
			info, infoErr := d.Info()
			if infoErr != nil || info.Size() != int64(len(b)) {
				t.Errorf("%s has %d bytes and a size of %v, %v", p, len(b), info, infoErr)
			}
			if len(b) > 9 {
				b = b[:9]
			}
			out = append(out, p+" "+string(b))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, ", ")
	}
	const base = "latest.yaml L---------, old/b.yaml b, routes/a.yaml a, ruralz.yaml apiVersio"
	for _, tt := range []struct {
		name  string
		files []EditedFile
		want  string
	}{
		{"no edit", nil, base},
		{"changes, a new directory and one left empty", []EditedFile{
			{Path: "routes/a.yaml", Data: []byte("a2")}, {Path: "new/deep/c.yaml", Data: []byte("c")}, {Path: "old/b.yaml", Delete: true},
		}, "latest.yaml L---------, new/deep/c.yaml c, routes/a.yaml a2, ruralz.yaml apiVersio"},
		{"every file deleted", []EditedFile{{Path: "routes/a.yaml", Delete: true}, {Path: "old/b.yaml", Delete: true}, {Path: "ruralz.yaml", Delete: true}}, "latest.yaml L---------"},
	} {
		tree, err := r.Edit(id, "bundle", tt.files)
		if err != nil {
			t.Errorf("%s: Edit = %v", tt.name, err)
			continue
		}
		if got := list(tree); got != tt.want {
			t.Errorf("%s: the tree holds %s\nwant %s", tt.name, got, tt.want)
		}
	}
	if tree, err := r.Tree(id, "bundle"); err != nil || list(tree) != base {
		t.Errorf("the commit holds %s, %v after the edits", list(tree), err)
	}
	other, err := r.Edit(id, "teams/new", []EditedFile{{Path: "ruralz.yaml", Data: []byte(gatewayDoc)}})
	if err != nil || list(other) != "ruralz.yaml apiVersio" {
		t.Errorf("an edit of a new directory = %v", err)
	}
	for name, f := range map[string]EditedFile{"a link": {Path: "latest.yaml", Data: []byte("x")}, "a path outside": {Path: "../x", Data: []byte("x")}} {
		if _, err := r.Edit(id, "bundle", []EditedFile{f}); codeOf(err) != CodeRequest {
			t.Errorf("%s: Edit = %v, want RZ-CP-025", name, err)
		}
	}
	if _, err := r.Edit(strings.Repeat("3", 40), "bundle", nil); !errors.Is(err, errMissing) {
		t.Errorf("Edit of an unknown commit = %v", err)
	}
}
