// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// deniedFS refuses to open one file, as a file without read permission.
type deniedFS struct {
	fstest.MapFS
	name string
}

// Open refuses the file.
func (d deniedFS) Open(name string) (fs.File, error) {
	if name == d.name {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return d.MapFS.Open(name)
}

// describe is the message of a read of file from p, "" for one that returned
// want.
func describe(t *testing.T, p *PinnedFiles, file string, limit int64, want string) string {
	t.Helper()
	data, err := p.Read(t.Context(), file, revision.Digest{}, limit)
	if err != nil {
		if code, coded := errcode.CodeOf(err); coded && code != "RZ-CFG-063" {
			t.Errorf("the code of %q is %s, want RZ-CFG-063", err, code)
		}
		return pinned.Describe(file, err)
	}
	if string(data) != want {
		t.Errorf("Read(%q) = %q, want %q", file, data, want)
	}
	return ""
}

// TestPinnedFilesOfDirectory covers what a Bundle directory holds at the path
// of a pinned file: a regular file at any path below the root, one that is
// ignored or lies in a dot directory included, and nothing that a Git tree
// would hold without content, which .ruralzignore hides from discovery alone.
func TestPinnedFilesOfDirectory(t *testing.T) {
	m := mapFS(map[string]string{
		RootFile: gateway, IgnoreFile: "graphql/\nlink.pb\nlinked\nsocket\nvendor/\n",
		"api.pb": "api", "graphql/docs.json": "{}", ".gen/a/b.pb": "gen", "empty.pb": "",
		"vendor/.git": "gitdir: ../.git/modules/vendor\n", "vendor/api.pb": "api",
		"denied.pb": "x",
	})
	symlink(m, "link.pb", "api.pb")
	symlink(m, "linked", "graphql")
	m["socket"] = &fstest.MapFile{Mode: fs.ModeSocket | 0o600}
	r := load(t, newLoader(t, Options{}), deniedFS{MapFS: m, name: "denied.pb"})
	wantClean(t, "the Bundle", r.Diagnostics)
	for _, tt := range []struct {
		file, content string
		limit         int64
		want          string
	}{
		{file: "api.pb", content: "api", limit: 3},
		{file: "graphql/docs.json", content: "{}", limit: 64},
		{file: ".gen/a/b.pb", content: "gen", limit: 64},
		{file: "empty.pb", limit: 0},
		{file: "api.pb", limit: 2, want: "api.pb: pinned: the content passes the limit"},
		{file: "missing.pb", limit: 64, want: "missing.pb is not in the Bundle"},
		{file: "graphql/missing.json", limit: 64, want: "graphql/missing.json is not in the Bundle"},
		{file: "missing/api.pb", limit: 64, want: "missing/api.pb is not in the Bundle"},
		{file: "api.pb/x", limit: 64, want: "api.pb/x is not in the Bundle"},
		{file: "graphql", limit: 64, want: "graphql is no regular file"},
		{file: "socket", limit: 64, want: "socket is no regular file"},
		{file: "link.pb", limit: 64, want: "link.pb is a symbolic link: a Bundle holds only regular files and directories"},
		{file: "linked/docs.json", limit: 64, want: `linked/docs.json lies below "linked", a symbolic link: a Bundle holds only regular files and directories`},
		{file: "vendor/api.pb", limit: 64, want: `vendor/api.pb lies in "vendor", a Git submodule: a Bundle holds only regular files and directories`},
		{file: "denied.pb", limit: 64, want: "denied.pb cannot be read: open denied.pb: permission denied"},
	} {
		if got := describe(t, r.Pinned(), tt.file, tt.limit, tt.content); got != tt.want {
			t.Errorf("Read(%q, %d): %q, want %q", tt.file, tt.limit, got, tt.want)
		}
	}
}

// TestPinnedFilesBesideOneFile covers a one-file Bundle, such as a rendered
// one: a pinned file is at its path under the directory of that file.
func TestPinnedFilesBesideOneFile(t *testing.T) {
	m := mapFS(map[string]string{
		"dist/rendered.yaml": gateway, "dist/graphql/docs.json": "{}", "api.pb": "api", "dist/sub/x": "x",
		"dist/vendor/.git": "gitdir: x\n", "dist/vendor/api.pb": "vendored",
	})
	symlink(m, "dist/link.pb", "../api.pb")
	symlink(m, "dist/linked", "graphql")
	symlink(m, "dist/broken.pb", "nowhere")
	r, err := newLoader(t, Options{}).Load(t.Context(), Request{Source: Source{FS: m, Path: "dist/rendered.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "the Bundle", r.Diagnostics)
	for _, tt := range []struct{ file, content, want string }{
		{file: "graphql/docs.json", content: "{}"},
		{file: "link.pb", content: "api"},
		{file: "linked/docs.json", content: "{}"},
		{file: "vendor/api.pb", content: "vendored"},
		{file: "api.pb", want: "api.pb is not beside rendered.yaml"},
		{file: "broken.pb", want: "broken.pb is not beside rendered.yaml"},
		{file: "sub", want: "sub is no regular file"},
	} {
		if got := describe(t, r.Pinned(), tt.file, 64, tt.content); got != tt.want {
			t.Errorf("Read(%q): %q, want %q", tt.file, got, tt.want)
		}
	}
}

// TestPinnedFilesNoFiles covers a Bundle without files of its own, such as
// one from standard input: whatever lies beside it is not the Bundle's.
func TestPinnedFilesNoFiles(t *testing.T) {
	m := mapFS(map[string]string{"-": gateway, "api.pb": "api"})
	r, err := newLoader(t, Options{}).Load(t.Context(), Request{Source: Source{FS: m, Path: "-", Pinned: pinned.None("cannot be read: the Bundle came from standard input")}})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Pinned()
	_, err = p.Read(t.Context(), "api.pb", revision.Digest{}, 64)
	if got := pinned.Describe("api.pb", err); got != "api.pb cannot be read: the Bundle came from standard input" || pinned.HintOf(err) != pinned.ImageHint {
		t.Errorf("Read: %q, hint %q", got, pinned.HintOf(err))
	}
	if got := p.Looked(); len(got) != 0 {
		t.Errorf("Looked = %+v, want none: there is no place to watch", got)
	}
}

// TestPinnedFilesElsewhere covers a Bundle whose pinned files are not beside
// its own: every read goes to the source's Pinned, and there is no file to
// watch.
func TestPinnedFilesElsewhere(t *testing.T) {
	d := revision.Sum([]byte("api"))
	src := Source{FS: mapFS(map[string]string{RootFile: gateway, "api.pb": "beside"}), Path: ".", Pinned: pinned.NewContents([]hub.PinnedFile{{Digest: d, Path: "api.pb", Data: []byte("api")}}, "has no layer")}
	r, err := newLoader(t, Options{}).Load(t.Context(), Request{Source: src})
	if err != nil {
		t.Fatal(err)
	}
	p := r.Pinned()
	if data, err := p.Read(t.Context(), "api.pb", d, 64); err != nil || string(data) != "api" {
		t.Errorf("Read = %q, %v", data, err)
	}
	if _, err := p.Read(t.Context(), "api.pb", d, 2); !errors.Is(err, pinned.ErrLimit) {
		t.Errorf("a read past its limit: %v, want ErrLimit", err)
	}
	if _, err := p.Read(t.Context(), "other.pb", revision.Digest{}, 64); err == nil || pinned.Describe("other.pb", err) != "other.pb has no layer" {
		t.Errorf("a file the source lacks: %v", err)
	}
	if p.Key("a", d) != p.Key("b", d) {
		t.Error("two paths of one digest have two keys, want the source's one")
	}
	if got := p.Looked(); len(got) != 0 {
		t.Errorf("Looked = %+v, want none", got)
	}
}

// pinning is a document of an overlay or of the base that sets the pin at
// one site; pin is the YAML flow mapping of the pin.
func pinning(kind, name, pin string) string {
	const head = "apiVersion: ruralz/v1alpha1\nkind: "
	switch kind {
	case "Upstream":
		return head + "Upstream\nmetadata:\n  name: " + name + "\nspec:\n  grpc:\n    descriptors: " + pin + "\n"
	case "Route":
		return head + "Route\nmetadata:\n  name: " + name + "\nspec:\n  graphql:\n    supergraph: " + pin + "\n"
	default:
		return head + "Policy\nmetadata:\n  name: " + name + "\nspec:\n  type: validation.graphql\n  config:\n    trustedDocuments: " + pin + "\n"
	}
}

// writtenPins returns the pins of paths as "path digest at file:line:column of
// Kind/name", the digest by the label it is the sum of.
func writtenPins(paths []PinnedPath, labels ...string) (out []string) {
	digests := map[revision.Digest]string{}
	for _, l := range labels {
		digests[revision.Sum([]byte(l))] = l
	}
	for _, p := range paths {
		for _, pin := range p.Pins {
			d := pin.Diagnostic(diag.SeverityWarning, hub.PinnedFinding{Code: hub.CodePinnedDigest, Message: digests[pin.Digest]})
			out = append(out, p.Path+" <- "+string(d.AppendText(nil)))
		}
	}
	return out
}

// TestPinnedPaths covers the files that a source tree needs for every
// Environment, with every pin of each: those that the base or an overlay
// writes, whatever overlay a render selects, and none that only a render
// knows. An overlay sets the members of a pin that it writes and leaves the
// others as the base has them.
func TestPinnedPaths(t *testing.T) {
	pin := func(file, label string) string {
		return `{file: "` + file + `", digest: "` + revision.Sum([]byte(label)).String() + `"}`
	}
	digest := func(label string) string { return `{digest: "` + revision.Sum([]byte(label)).String() + `"}` }
	patched := func(action, doc string) string {
		return strings.Replace(doc, "\nspec:", "\n  annotations: {ruralz.io/patch: "+action+"}\nspec:", 1)
	}
	m := mapFS(map[string]string{
		RootFile: gateway,
		"a.yaml": docs(
			pinning("Upstream", "cart", pin("pb/cart.pb", "a")),
			pinning("Route", "shop", pin("schema/shop.graphql", "a")),
			pinning("Policy", "docs", pin("docs.json", "a")),
			pinning("Upstream", "same", pin("pb/cart.pb", "b")),
			pinning("Upstream", "image", `{image: "registry.example/pb@sha256:0"}`),
			pinning("Upstream", "both", strings.Replace(pin("pb/both.pb", "a"), "{", `{image: "registry.example/pb@sha256:0", `, 1)),
			pinning("Upstream", "variable", pin("pb/${NAME}.pb", "a")),
			pinning("Upstream", "default", pin("${NAME:-pb/default.pb}", "a")),
			pinning("Upstream", "variable-digest", `{file: pb/digest.pb, digest: "${DIGEST}"}`),
			pinning("Upstream", "escape", pin("pb/$${NAME}.pb", "a")),
			pinning("Upstream", "outside", pin("../out.pb", "a")),
			pinning("Upstream", "typed", strings.Replace(pin("7", "a"), `"7"`, "7", 1)),
			pinning("Upstream", "no-digest", "{file: pb/half.pb}"),
			pinning("Upstream", "bad-digest", "{file: pb/half.pb, digest: x}"),
			pinning("Upstream", "null", "null"),
			pinning("Upstream", "scalar", "text"),
			// The field of another kind pins nothing.
			strings.Replace(pinning("Upstream", "route", pin("pb/route.pb", "a")), "kind: Upstream", "kind: Route", 1),
		),
		"overlays/prod/a.yaml": pinning("Upstream", "cart", "{file: pb/prod.pb}"),
		"overlays/prod/b.yaml": docs(
			pinning("Policy", "docs", digest("c")),
			pinning("Upstream", "added", pin("pb/added.pb", "a")),
			pinning("Upstream", "image", strings.Replace(pin("pb/image.pb", "a"), "{", "{image: null, ", 1)),
			pinning("Upstream", "both", "{file: pb/both-prod.pb}"),
			pinning("Upstream", "same", `{image: "registry.example/pb@sha256:0", file: null, digest: null}`),
			pinning("Upstream", "scalar", digest("a")),
		),
		"overlays/replaced/a.yaml": docs(
			patched("replace", pinning("Upstream", "cart", "{file: pb/replaced.pb}")),
			patched("replace", pinning("Upstream", "same", pin("pb/replaced.pb", "a"))),
			patched("delete", pinning("Route", "shop", pin("schema/deleted.graphql", "a"))),
		),
		"overlays/staging/a.yaml": pinning("Route", "shop", pin("schema/staging.graphql", "d")),
		"overlays/broken/a.yaml":  "kind: [\n",
		"overlays/broken/b.yaml":  "kind: Upstream\nspec: {grpc: {descriptors: " + pin("pb/unnamed.pb", "a") + "}}\n",
	})
	parsed, err := newLoader(t, Options{}).Parse(t.Context(), Source{FS: m, Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	got, err := parsed.PinnedPaths(t.Context())
	const upstream, route, policy = " spec.grpc.descriptors: ", " spec.graphql.supergraph: ", " spec.config.trustedDocuments: "
	want := []string{
		"docs.json <- a.yaml:24:23 warning RZ-CFG-027 Policy/docs" + policy + "a",
		"docs.json <- overlays/prod/b.yaml:8:23 warning RZ-CFG-027 Policy/docs" + policy + "c",
		"pb/${NAME}.pb <- a.yaml:80:18 warning RZ-CFG-027 Upstream/escape" + upstream + "a",
		"pb/added.pb <- overlays/prod/b.yaml:16:18 warning RZ-CFG-027 Upstream/added" + upstream + "a",
		"pb/cart.pb <- a.yaml:7:18 warning RZ-CFG-027 Upstream/cart" + upstream + "a",
		"pb/cart.pb <- a.yaml:32:18 warning RZ-CFG-027 Upstream/same" + upstream + "b",
		"pb/image.pb <- overlays/prod/b.yaml:24:18 warning RZ-CFG-027 Upstream/image" + upstream + "a",
		"pb/prod.pb <- overlays/prod/a.yaml:7:18 warning RZ-CFG-027 Upstream/cart" + upstream + "a",
		"pb/replaced.pb <- overlays/replaced/a.yaml:17:18 warning RZ-CFG-027 Upstream/same" + upstream + "a",
		"schema/shop.graphql <- a.yaml:15:17 warning RZ-CFG-027 Route/shop" + route + "a",
		"schema/staging.graphql <- overlays/staging/a.yaml:7:17 warning RZ-CFG-027 Route/shop" + route + "d",
	}
	if g := writtenPins(got, "a", "b", "c", "d"); err != nil || !slices.Equal(g, want) {
		t.Errorf("PinnedPaths, %v:\n%s\nwant\n%s", err, strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := parsed.PinnedPaths(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("PinnedPaths of a canceled run: %v, want context.Canceled", err)
	}

	one, err := newLoader(t, Options{}).Parse(t.Context(), Source{FS: mapFS(map[string]string{"dist/r.yaml": docs(gateway, pinning("Upstream", "cart", pin("pb/cart.pb", "a")))}), Path: "dist/r.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := one.PinnedPaths(t.Context()); err != nil || len(got) != 1 || got[0].Path != "pb/cart.pb" || len(got[0].Pins) != 1 {
		t.Errorf("PinnedPaths of a one-file Bundle = %+v, %v", got, err)
	}
	none := load(t, newLoader(t, Options{}), mapFS(minimal()))
	wantClean(t, "a Bundle without pins", none.Diagnostics)
	empty, err := newLoader(t, Options{}).Parse(t.Context(), Source{FS: mapFS(minimal()), Path: "."})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := empty.PinnedPaths(t.Context()); err != nil || len(got) != 0 {
		t.Errorf("PinnedPaths of a Bundle without pins = %+v, %v", got, err)
	}
}

// TestPinnedFilesOnDisk covers Bundles of the operating system: a link
// inside a Bundle directory is not followed, one beside a one-file Bundle is,
// as Kubernetes mounts files.
func TestPinnedFilesOnDisk(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	writeTree(t, dir, map[string]string{RootFile: gateway, "graphql/docs.json": "{}"})
	writeTree(t, outside, map[string]string{"api.pb": "api"})
	of := func(path string) *PinnedFiles {
		t.Helper()
		r, err := newLoader(t, Options{}).Load(t.Context(), Request{Source: Source{Path: path}})
		if err != nil {
			t.Fatal(err)
		}
		return r.Pinned()
	}
	root, one := of(dir), of(filepath.Join(dir, RootFile))
	for _, p := range []*PinnedFiles{root, one} {
		if got := describe(t, p, "graphql/docs.json", 64, "{}"); got != "" {
			t.Errorf("a file of the Bundle: %q", got)
		}
	}
	if got := describe(t, root, "missing.pb", 64, ""); got != "missing.pb is not in the Bundle" {
		t.Errorf("a missing file: %q", got)
	}
	if got := describe(t, one, "missing.pb", 64, ""); got != "missing.pb is not beside "+RootFile {
		t.Errorf("a file missing beside the one file: %q", got)
	}
	symlinkOrSkip(t, filepath.Join(outside, "api.pb"), filepath.Join(dir, "api.pb"))
	if got := describe(t, root, "api.pb", 64, ""); got != "api.pb is a symbolic link: a Bundle holds only regular files and directories" {
		t.Errorf("a link in the directory: %q", got)
	}
	if got := describe(t, one, "api.pb", 64, "api"); got != "" {
		t.Errorf("a link beside the one file: %q", got)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Read(t.Context(), "graphql/docs.json", revision.Digest{}, 64); !errors.Is(err, ErrSource) {
		t.Errorf("a Bundle that went away: %v, want ErrSource in it", err)
	}
}

// TestPinnedFilesLooked covers what a watcher compares: every file a load
// looked for with what it found, and Look, which finds the same without
// reading and tells a change, a new file and a removed one.
func TestPinnedFilesLooked(t *testing.T) {
	m := mapFS(map[string]string{RootFile: gateway, "b.pb": "b", "a.pb": "a", "dir/x": "x"})
	src := Source{FS: m, Path: "."}
	p := load(t, newLoader(t, Options{}), m).Pinned()
	for _, f := range []string{"b.pb", "missing.pb", "a.pb", "dir", "a.pb"} {
		_, _ = p.Read(t.Context(), f, revision.Digest{}, 64)
	}
	paths := func(ls []Looked) (out []string) {
		for _, l := range ls {
			out = append(out, l.Path)
		}
		return out
	}
	looked := p.Looked()
	names := []string{"a.pb", "b.pb", "dir", "missing.pb"}
	if !slices.Equal(paths(looked), names) {
		t.Fatalf("Looked = %q, want %q", paths(looked), names)
	}
	if looked[0].Info == nil || looked[0].Info.Size() != 1 || looked[0].Err != nil {
		t.Errorf("a file found: %+v", looked[0])
	}
	if looked[2].Info == nil || !looked[2].Info.IsDir() || looked[2].Err == nil {
		t.Errorf("a directory in its place: %+v", looked[2])
	}
	if looked[3].Info != nil || looked[3].Err == nil {
		t.Errorf("a file not found: %+v", looked[3])
	}
	again := Look(src, names)
	for i, l := range again {
		if (l.Info == nil) != (looked[i].Info == nil) || (l.Err == nil) != (looked[i].Err == nil) || (l.Info != nil && l.Info.Size() != looked[i].Info.Size()) {
			t.Errorf("Look found %+v, the load %+v", l, looked[i])
		}
	}
	m["a.pb"] = &fstest.MapFile{Data: []byte("longer"), Mode: 0o644, ModTime: time.Unix(5, 0)}
	m["missing.pb"] = &fstest.MapFile{Data: []byte("new"), Mode: 0o644}
	delete(m, "b.pb")
	again = Look(src, names)
	if again[0].Info.Size() != 6 || again[1].Info != nil || again[3].Info == nil {
		t.Errorf("Look after the change: %+v", again)
	}
	if got := Look(src, nil); got != nil {
		t.Errorf("Look for nothing = %+v", got)
	}
	gone := Look(Source{FS: fstest.MapFS{}, Path: "gone"}, names[:1])
	if len(gone) != 1 || gone[0].Info != nil || !errors.Is(gone[0].Err, ErrSource) {
		t.Errorf("Look in a source that is not there = %+v", gone)
	}
}

// TestSourceBytes covers what a load leaves of the source limit to the
// pinned files: every file it read counts, overlays it did not select and
// .ruralzignore files included.
func TestSourceBytes(t *testing.T) {
	const ignore, overlay = "drafts/\n", "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  timeout: 9s\n"
	m := mapFS(map[string]string{
		RootFile: gateway, "u.yaml": upstream("orders"), "overlays/prod/u.yaml": overlay,
		IgnoreFile: ignore, "drafts/a.yaml": "not read", "api.pb": "not configuration",
	})
	r := load(t, newLoader(t, Options{}), m)
	if want := int64(len(gateway) + len(upstream("orders")) + len(overlay) + len(ignore)); r.SourceBytes() != want {
		t.Errorf("SourceBytes of a directory = %d, want %d", r.SourceBytes(), want)
	}
	one, err := newLoader(t, Options{}).Load(t.Context(), Request{Source: Source{FS: m, Path: RootFile}})
	if err != nil {
		t.Fatal(err)
	}
	if one.SourceBytes() != int64(len(gateway)) {
		t.Errorf("SourceBytes of one file = %d, want %d", one.SourceBytes(), len(gateway))
	}
}

// TestPinnedFilesCanceled: a canceled load reads no pinned file.
func TestPinnedFilesCanceled(t *testing.T) {
	p := load(t, newLoader(t, Options{}), mapFS(map[string]string{RootFile: gateway, "a.pb": "a"})).Pinned()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := p.Read(ctx, "a.pb", revision.Digest{}, 64); !errors.Is(err, context.Canceled) {
		t.Errorf("Read = %v, want context.Canceled", err)
	}
	if len(p.Looked()) != 0 {
		t.Error("a canceled read looked for the file")
	}
}

// TestPinUnmet: the finding of a pin that no run rendered says that the file
// does not meet it, and never the digest of the file.
func TestPinUnmet(t *testing.T) {
	for data, want := range map[string]hub.PinnedFinding{
		"TOKEN=canary": {Code: "RZ-CFG-027", Message: `file ".env" does not hash to its pin`},
		"version https://git-lfs.github.com/spec/v1\noid sha256:0\nsize 1\n": {
			Code: "RZ-CFG-027", Message: `file ".env" is a Git LFS pointer, not the content of its pin`, Hint: "fetch the content with git lfs pull, or commit the file without LFS",
		},
	} {
		if got := PinUnmet(".env", []byte(data)); got != want {
			t.Errorf("PinUnmet(%q) = %+v, want %+v", data, got, want)
		}
	}
}

// TestPinMismatch: the finding names both digests, and of a Git LFS pointer
// the one of the pin alone, with how to get the content.
func TestPinMismatch(t *testing.T) {
	want := revision.Sum([]byte("wanted"))
	for data, message := range map[string]string{
		"type Query": `file "a b.graphql" has the digest ` + revision.Sum([]byte("type Query")).String() + ", not " + want.String(),
		"version https://git-lfs.github.com/spec/v1\noid sha256:0\nsize 1\n": `file "a b.graphql" is a Git LFS pointer, not the content with the digest ` + want.String(),
	} {
		f := PinMismatch("a b.graphql", []byte(data), revision.Sum([]byte(data)), want)
		if f.Code != "RZ-CFG-027" || f.Message != message || f.Hint == "" || strings.Contains(f.Message, "LFS") != strings.Contains(f.Hint, "git lfs pull") {
			t.Errorf("PinMismatch(%q) = %+v, want %q", data, f, message)
		}
	}
}
