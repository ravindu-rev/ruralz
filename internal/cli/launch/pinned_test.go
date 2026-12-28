// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// pinning returns testBundle with one grpc Upstream per file, in path order,
// whose descriptors pin the file with that content.
func pinning(files map[string]string) string {
	out := testBundle
	for i, file := range slices.Sorted(maps.Keys(files)) {
		name := "grpc-" + strconv.Itoa(i)
		out += "---\napiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: " + name + "}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"" + name + ":9090\"}]\n" +
			"  grpc: {descriptors: {file: " + strconv.Quote(file) + ", digest: \"" + revision.Sum([]byte(files[file])).String() + "\"}}\n"
	}
	return out
}

// beside returns the files in the directory of the test render but itself,
// by their slash-separated paths.
func beside(t *testing.T, ws *Workspace) map[string]string {
	t.Helper()
	root := filepath.Dir(ws.Config())
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == ws.Config() || p == root {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", p, fi.Mode().Perm(), want)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if entries, err := os.ReadDir(p); err != nil || len(entries) == 0 {
				t.Errorf("the empty directory %s stays: %v", rel, err)
			}
			return nil
		}
		data, err := os.ReadFile(p) //nolint:gosec // G122: the test's own temporary directory, which nothing else changes.
		out[filepath.ToSlash(rel)] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRenderPinnedFiles: the files that a test render pins stand beside it
// once it is swapped in, whatever their paths are, so that ruralzd builds it
// to its test digest; a later swap writes the ones that changed, leaves the
// others as they are and removes what is pinned no more, a file whose path a
// directory now has included.
func TestRenderPinnedFiles(t *testing.T) {
	ws := newTestWorkspace(t)
	dir := t.TempDir()
	r := NewRenderer(testPipeline(t), ws, Request{Source: dir, EphemeralPorts: true})
	step := func(name string, files map[string]string) {
		t.Helper()
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, dir, "ruralz.yaml", pinning(files))
		for file, content := range files {
			writeTestFile(t, dir, file, content)
		}
		before := beside(t, ws)
		rend := mustRender(t, r)
		if rend.TestDigest == rend.Revision {
			t.Errorf("%s: the test digest is the Revision's although the ports are rewritten", name)
		}
		if got := beside(t, ws); !maps.Equal(got, before) {
			t.Errorf("%s: a render alone changed the pinned files to %q", name, got)
		}
		swapped(t, r, ws, rend)
		if got := beside(t, ws); !maps.Equal(got, files) {
			t.Errorf("%s: %q stand beside the test render, want %q", name, got, files)
		}
		if got := digestOf(t, ws.Config()); got != rend.TestDigest {
			t.Errorf("%s: the swapped test render builds to %s, want %s", name, got, rend.TestDigest)
		}
	}
	info := func(file string) fs.FileInfo {
		t.Helper()
		fi, err := os.Stat(filepath.Join(filepath.Dir(ws.Config()), filepath.FromSlash(file)))
		if err != nil || !os.SameFile(fi, fi) {
			// Windows reads which file it is at the first comparison.
			t.Fatal(file, err)
		}
		return fi
	}

	// The paths of the workspace's own files are free for the pins.
	first := map[string]string{
		"pb/cart.pb": "cart", "pb/eu/stock.pb": "stock", "data/holder.pb": "{}", "secrets/0": "s", "admin-token": "t", ".bundle.yaml.next": "n", ".pins/cart.pb": "",
	}
	step("the first render", first)
	kept, changed := info("pb/cart.pb"), info("data/holder.pb")
	step("one changed, others gone", map[string]string{"pb/cart.pb": "cart", "data/holder.pb": "{ }", "secrets": "a file"})
	if !os.SameFile(kept, info("pb/cart.pb")) {
		t.Error("a pinned file that did not change was written again")
	}
	if os.SameFile(changed, info("data/holder.pb")) {
		t.Error("a pinned file that changed was written in place, where ruralzd may read half of it")
	}
	step("a directory where a file was, and a file where a directory was", map[string]string{"secrets/0": "s", "pb": "a file"})
	step("no pin", nil)
	if token, err := os.ReadFile(ws.TokenFile()); err != nil || len(token) < 22 {
		t.Errorf("the operator token is %q, %v", token, err)
	}
}

// TestRenderPinnedClash: a pin at the test render's own path, or below it,
// fails the render at the pin's field, whatever case it is written in, and
// nothing is staged.
func TestRenderPinnedClash(t *testing.T) {
	for _, file := range []string{"bundle.yaml", "Bundle.YAML/cart.pb"} {
		ws := newTestWorkspace(t)
		dir := t.TempDir()
		writeTestFile(t, dir, "ruralz.yaml", pinning(map[string]string{file: "cart"}))
		writeTestFile(t, dir, file, "cart")
		writeTestFile(t, dir, ".ruralzignore", "bundle.yaml\n")
		_, err := NewRenderer(testPipeline(t), ws, Request{Source: dir}).Render(t.Context())
		var f *Failure
		if !errors.As(err, &f) || len(f.Diagnostics) != 1 {
			t.Errorf("a pin of %s: Render = %v, want one finding", file, err)
			continue
		}
		line := strconv.Itoa(strings.Count(testBundle, "\n") + 8)
		want := "ruralz.yaml:" + line + ":23 error RZ-CFG-063 Upstream/grpc-0 spec.grpc.descriptors: file " + strconv.Quote(file) +
			" has no place beside the test render, whose name is bundle.yaml (pin the file at another path)"
		if got := string(f.Diagnostics[0].AppendText(nil)); got != want {
			t.Errorf("the finding is %q, want %q", got, want)
		}
		if _, err := os.Stat(ws.staged()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused render staged a file: %v", err)
		}
	}
}

// TestRendererLooked: a Renderer tells which pinned files its newest render
// looked for and what it found, whether the render was valid or not, but not
// after a source that it could not read.
func TestRendererLooked(t *testing.T) {
	dir := t.TempDir()
	src := writeTestFile(t, dir, "all.yaml", pinning(map[string]string{"pb/cart.pb": "cart", "pb/stock.pb": "stock"}))
	writeTestFile(t, dir, "pb/stock.pb", "stock")
	r := NewRenderer(testPipeline(t), newTestWorkspace(t), Request{Source: src})
	looked := func(want string) {
		t.Helper()
		files, ok := r.Looked()
		if !ok {
			t.Error("Looked reports that the render looked for no file")
		}
		var got []string
		for _, l := range files {
			state := "missing"
			if l.Info != nil {
				state = strconv.FormatInt(l.Info.Size(), 10)
			}
			got = append(got, l.Path+" "+state)
		}
		if s := strings.Join(got, ", "); s != want {
			t.Errorf("Looked = %s, want %s", s, want)
		}
	}
	if _, ok := r.Looked(); ok {
		t.Error("Looked before any render")
	}
	var f *Failure
	if _, err := r.Render(t.Context()); !errors.As(err, &f) {
		t.Fatalf("Render without a pinned file = %v, want a Failure", err)
	}
	looked("pb/cart.pb missing, pb/stock.pb 5")
	writeTestFile(t, dir, "pb/cart.pb", "cart")
	mustRender(t, r)
	looked("pb/cart.pb 4, pb/stock.pb 5")
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Render(t.Context()); !errors.Is(err, loader.ErrSource) {
		t.Fatalf("Render of a missing source = %v, want ErrSource", err)
	}
	if files, ok := r.Looked(); ok {
		t.Errorf("Looked after a source that cannot be read = %v", files)
	}
}
