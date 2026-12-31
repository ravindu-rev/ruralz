// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The contents of the test Bundles' pinned files.
const (
	apiPB   = "a FileDescriptorSet"
	shopSDL = "type Query { shop: String }"
	docJSON = `{"ab":"{ shop }"}`
)

// digestOf returns the digest of content as a pin writes it.
func digestOf(content string) string { return revision.Sum([]byte(content)).String() }

// filePin returns the pin of the file at path that holds content.
func filePin(path, content string) string {
	return `{file: "` + path + `", digest: "` + digestOf(content) + `"}`
}

// imagePin returns the pin of an image.
func imagePin(ref string) string { return `{image: "` + ref + `"}` }

// grpcUpstream returns a grpc Upstream whose descriptors pin pins, on line 7.
func grpcUpstream(name, pin string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: " + name + "}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"" + name + ".internal:9090\"}]\n  grpc: {descriptors: " + pin + "}\n"
}

// graphqlRoute returns a Route whose supergraph pin pins, on line 7.
func graphqlRoute(name, pin string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: " + name + "}\nspec:\n  match: {path: {exact: /" + name + "}}\n  graphql:\n    supergraph: " + pin + "\n    subgraphs: [{name: shop, upstream: subgraph}]\n"
}

// subgraphUpstream is the graphql Upstream the Routes of graphqlRoute map to.
const subgraphUpstream = "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: subgraph}\nspec:\n  protocol: graphql\n  endpoints: [{address: \"subgraph.internal:80\"}]\n"

// graphqlPolicy returns a validation.graphql Policy whose trusted documents
// pin pins, on line 7.
func graphqlPolicy(name, pin string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: Policy\nmetadata: {name: " + name + "}\nspec:\n  type: validation.graphql\n  config:\n    trustedDocuments: " + pin + "\n"
}

// pinningBundle pins a file in every field that pins content.
func pinningBundle() map[string]string {
	return map[string]string{
		"ruralz.yaml": gatewayDoc,
		"u.yaml":      docs(grpcUpstream("cart", filePin("pb/cart.pb", apiPB)), subgraphUpstream),
		"r.yaml":      graphqlRoute("shop", filePin("graphql/shop.graphql", shopSDL)),
		"p.yaml":      graphqlPolicy("trusted", filePin("graphql/docs.txt", docJSON)),
		"pb/cart.pb":  apiPB, "graphql/shop.graphql": shopSDL, "graphql/docs.txt": docJSON,
	}
}

// hookLog is a set of hooks that record what they are called with. A content
// that starts with "bad " has the findings of badFindings.
type hookLog struct {
	mu   sync.Mutex
	seen []string
}

// badFindings are the findings of content that breaks its field's rules.
func badFindings() []hub.PinnedFinding {
	return []hub.PinnedFinding{{Code: "RZ-CFG-062", Message: "no Query type, at 1:5", Hint: "declare one"}, {Code: "RZ-CFG-062", Message: "no join spec, at 2:1"}}
}

// hooks returns a hook for each field, whose value is the field's name and
// the content.
func (l *hookLog) hooks() hub.PinnedHooks {
	out := hub.PinnedHooks{}
	for _, f := range hub.PinnedFields() {
		out[f] = func(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
			l.mu.Lock()
			l.seen = append(l.seen, f.String()+"="+string(data))
			l.mu.Unlock()
			if strings.HasPrefix(string(data), "bad ") {
				return "a value beside findings", badFindings(), ctx.Err()
			}
			return f.String() + "=" + string(data), nil, ctx.Err()
		}
	}
	return out
}

// calls returns what the hooks were called with, sorted.
func (l *hookLog) calls() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Sorted(slices.Values(l.seen))
}

// valuesOf returns the value of every pin of v's Bundle by resource, "-" for
// one without.
func valuesOf(v *hub.Validated) map[string]string {
	out := map[string]string{}
	for _, p := range v.Bundle.Pins() {
		value := "-"
		if got, ok := v.Bundle.PinnedValue(p.Field, p.Content); ok {
			value = fmt.Sprint(got)
		}
		out[string(p.Resource.Kind)+"/"+p.Resource.Name] = value
	}
	return out
}

// pinnedPaths returns the path and the content of each pinned file of v.
func pinnedPaths(v *hub.Validated) (out []string) {
	for _, f := range v.PinnedFiles {
		out = append(out, f.Path+"="+string(f.Data))
		if f.Digest != revision.Sum(f.Data) {
			out = append(out, "and "+f.Path+" is not its digest")
		}
	}
	return out
}

// countingFS counts the reads of each file.
type countingFS struct {
	fs.FS
	mu    sync.Mutex
	reads map[string]int
}

// countReads returns m counting its reads.
func countReads(m fs.FS) *countingFS { return &countingFS{FS: m, reads: map[string]int{}} }

// Open returns the file, whose first Read counts.
func (c *countingFS) Open(name string) (fs.File, error) {
	f, err := c.FS.Open(name)
	if d, ok := f.(fs.ReadDirFile); ok || err != nil {
		return d, err
	}
	return &countingFile{File: f, c: c, name: name}, nil
}

// Lstat describes the entry itself.
func (c *countingFS) Lstat(name string) (fs.FileInfo, error) { return fs.Lstat(c.FS, name) }

// ReadLink returns the target of a link.
func (c *countingFS) ReadLink(name string) (string, error) { return fs.ReadLink(c.FS, name) }

// countingFile is a file of a countingFS.
type countingFile struct {
	fs.File
	c    *countingFS
	name string
	read bool
}

// Read counts the file once.
func (f *countingFile) Read(b []byte) (int, error) {
	if !f.read {
		f.read = true
		f.c.mu.Lock()
		f.c.reads[f.name]++
		f.c.mu.Unlock()
	}
	return f.File.Read(b)
}

// TestPinnedFilesOfBundle covers pinned files of a source Bundle in every
// field: read, held against their pins and handed to the hook of the field,
// whose value the Bundle has afterwards; the run keeps the files for what
// travels beside the Revision.
func TestPinnedFilesOfBundle(t *testing.T) {
	var log hookLog
	p := newPipeline(t, Options{Pinned: log.hooks()})
	res := run(t, p, bundle(pinningBundle()), Request{})
	wantClean(t, "run", res.Diagnostics)
	if res.Validated == nil {
		t.Fatal("no Revision")
	}
	want := map[string]string{
		"Upstream/cart": "grpc.descriptors=" + apiPB, "Route/shop": "graphql.supergraph=" + shopSDL, "Policy/trusted": "trustedDocuments=" + docJSON,
	}
	if got := valuesOf(res.Validated); !maps.Equal(got, want) {
		t.Errorf("values %q, want %q", got, want)
	}
	if got := log.calls(); !slices.Equal(got, slices.Sorted(maps.Values(want))) {
		t.Errorf("the hooks saw %q", got)
	}
	files := pinnedPaths(res.Validated)
	if slices.Sort(files); !slices.Equal(files, []string{"graphql/docs.txt=" + docJSON, "graphql/shop.graphql=" + shopSDL, "pb/cart.pb=" + apiPB}) {
		t.Errorf("PinnedFiles = %q", files)
	}
	if !slices.IsSortedFunc(res.Validated.PinnedFiles, func(a, b hub.PinnedFile) int { return pinned.Compare(a.Digest, b.Digest) }) {
		t.Errorf("PinnedFiles %v are not in digest order", pinnedPaths(res.Validated))
	}
	if got := len(res.Looked); got != 3 || res.Looked[0].Path != "graphql/docs.txt" || res.Looked[0].Info == nil {
		t.Errorf("Looked = %+v", res.Looked)
	}
	content := string(res.Validated.Revision.Content)
	if strings.Contains(content, "FileDescriptorSet") || !strings.Contains(content, digestOf(apiPB)) {
		t.Errorf("the canonical bytes hold the content, or not its pin: %s", content)
	}
	travel, err := pinned.InContent(res.Validated.Revision.Content)
	if of := pinned.Of(res.Validated.Bundle); err != nil || !reflect.DeepEqual(travel, of) || len(of.Files) != 3 {
		t.Errorf("the pins of the content are %+v, %v, those of the Bundle %+v", travel, err, of)
	}

	bare := run(t, newPipeline(t, Options{}), bundle(pinningBundle()), Request{})
	wantClean(t, "without hooks", bare.Diagnostics)
	if got := valuesOf(bare.Validated); got["Route/shop"] != "-" || len(bare.Validated.PinnedFiles) != 3 {
		t.Errorf("without hooks: values %q, %d files", got, len(bare.Validated.PinnedFiles))
	}
}

// TestPinnedFileFindings covers what a load reports about a pinned file, at
// the pin's field of every resource that pins it.
func TestPinnedFileFindings(t *testing.T) {
	const at = "u.yaml:7:23 error "
	up := func(pin string) map[string]string {
		return map[string]string{"ruralz.yaml": gatewayDoc, "u.yaml": grpcUpstream("cart", pin)}
	}
	with := func(m map[string]string, file, content string) map[string]string {
		m[file] = content
		return m
	}
	every := pinningBundle()
	delete(every, "pb/cart.pb")
	delete(every, "graphql/shop.graphql")
	delete(every, "graphql/docs.txt")
	broken := pinningBundle()
	broken["graphql/shop.graphql"] = "bad SDL"
	broken["r.yaml"] = docs(graphqlRoute("one", filePin("graphql/shop.graphql", "bad SDL")), graphqlRoute("two", filePin("graphql/shop.graphql", "bad SDL")))
	const pointer = "version https://git-lfs.github.com/spec/v1\noid sha256:0\nsize 1\n"
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"missing in every field", every, []string{
			`p.yaml:7:23 error RZ-CFG-063 Policy/trusted spec.config.trustedDocuments: file "graphql/docs.txt" is not in the Bundle`,
			`r.yaml:7:17 error RZ-CFG-063 Route/shop spec.graphql.supergraph: file "graphql/shop.graphql" is not in the Bundle`,
			`u.yaml:7:23 error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file "pb/cart.pb" is not in the Bundle`,
		}},
		{"a file changed after its pin was written", with(up(filePin("cart.pb", apiPB)), "cart.pb", apiPB+" v2"), []string{
			at + `RZ-CFG-027 Upstream/cart spec.grpc.descriptors: file "cart.pb" has the digest ` + digestOf(apiPB+" v2") + ", not " + digestOf(apiPB) + " (changed content needs a new pin: set digest to that of the file)",
		}},
		{"a Git LFS pointer", with(up(filePin("cart.pb", apiPB)), "cart.pb", pointer), []string{
			at + `RZ-CFG-027 Upstream/cart spec.grpc.descriptors: file "cart.pb" is a Git LFS pointer, not the content with the digest ` + digestOf(apiPB) + " (fetch the content with git lfs pull, or commit the file without LFS)",
		}},
		{"no regular file", with(up(filePin("pb", apiPB)), "pb/cart.pb", apiPB), []string{
			at + `RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file "pb" is no regular file`,
		}},
		{"no path below the root", with(up(filePin("pb/../cart.pb", apiPB)), "cart.pb", apiPB), []string{
			`u.yaml:7:30 error RZ-CFG-005 Upstream/cart spec.grpc.descriptors.file: file "pb/../cart.pb" is not a path below the Bundle root: it holds a .. segment (write it relative to the Bundle root, with / separators and no empty, . or .. segment)`,
		}},
		{"a finding of the field's hook", broken, []string{
			"r.yaml:7:17 error RZ-CFG-062 Route/one spec.graphql.supergraph: no Query type, at 1:5 (declare one)",
			"r.yaml:7:17 error RZ-CFG-062 Route/one spec.graphql.supergraph: no join spec, at 2:1",
			"r.yaml:16:17 error RZ-CFG-062 Route/two spec.graphql.supergraph: no Query type, at 1:5 (declare one)",
			"r.yaml:16:17 error RZ-CFG-062 Route/two spec.graphql.supergraph: no join spec, at 2:1",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log hookLog
			res := run(t, newPipeline(t, Options{Pinned: log.hooks()}), bundle(tt.files), Request{})
			wantTexts(t, "run", res.Diagnostics, tt.want...)
			if res.Validated != nil || res.Stopped || res.Unanswered {
				t.Errorf("Validated %v, Stopped %v, Unanswered %v; want a run to the end without a Revision", res.Validated, res.Stopped, res.Unanswered)
			}
		})
	}
}

// TestPinnedFileShared covers content that several pins name: a file is read
// once and a content reaches the hook of a field once, whatever the paths
// and the resources; one digest is one file beside the Revision, under the
// first path in byte order, and each pin keeps its own finding.
func TestPinnedFileShared(t *testing.T) {
	files := map[string]string{
		"ruralz.yaml": gatewayDoc,
		"u.yaml": docs(
			grpcUpstream("a", filePin("z/api.pb", apiPB)), grpcUpstream("b", filePin("z/api.pb", apiPB)),
			grpcUpstream("c", filePin("a/api.pb", apiPB)),
		),
		"p.yaml":   graphqlPolicy("docs", filePin("z/api.pb", apiPB)),
		"z/api.pb": apiPB, "a/api.pb": apiPB,
	}
	var log hookLog
	p := newPipeline(t, Options{Pinned: log.hooks()})
	m := countReads(bundle(files))
	res, err := p.Run(t.Context(), Request{Source: loader.Source{FS: m, Path: "."}})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "run", res.Diagnostics)
	if m.reads["z/api.pb"] != 1 || m.reads["a/api.pb"] != 1 {
		t.Errorf("reads %v, want each pinned file once", m.reads)
	}
	if got := pinnedPaths(res.Validated); !slices.Equal(got, []string{"a/api.pb=" + apiPB}) {
		t.Errorf("PinnedFiles = %q, want one under a/api.pb", got)
	}
	if got := log.calls(); !slices.Equal(got, []string{"grpc.descriptors=" + apiPB, "trustedDocuments=" + apiPB}) {
		t.Errorf("the hooks saw %q, want the content once in each field", got)
	}

	files["u.yaml"] = docs(grpcUpstream("a", filePin("z/api.pb", apiPB)), grpcUpstream("b", filePin("z/api.pb", "another")))
	m = countReads(bundle(files))
	if res, err = p.Run(t.Context(), Request{Source: loader.Source{FS: m, Path: "."}}); err != nil {
		t.Fatal(err)
	}
	if got := codes(res.Diagnostics); !slices.Equal(got, []string{"RZ-CFG-027"}) || res.Diagnostics[0].Resource.Name != "b" || m.reads["z/api.pb"] != 1 {
		t.Errorf("one file under two pins: %q, reads %v; want RZ-CFG-027 at Upstream b", texts(res.Diagnostics), m.reads)
	}
}

// TestPinnedFilesBesideRenderedBundle covers a one-file Bundle, whose pinned
// files lie at their paths beside it, and one from standard input, which has
// none.
func TestPinnedFilesBesideRenderedBundle(t *testing.T) {
	p := newPipeline(t, Options{})
	files := map[string]string{"dist/out.yaml": docs(gatewayDoc, grpcUpstream("cart", filePin("pb/cart.pb", apiPB))), "dist/pb/cart.pb": apiPB}
	for _, tt := range []struct {
		name string
		src  loader.Source
		want []string
	}{
		{"beside the file", loader.Source{FS: bundle(files), Path: "dist/out.yaml"}, nil},
		{"standard input", loader.Source{FS: bundle(files), Path: "dist/out.yaml", Pinned: pinned.None("cannot be read: the Bundle came from standard input")}, []string{
			`dist/out.yaml:17:23 error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file "pb/cart.pb" cannot be read: the Bundle came from standard input (pin the content as an image instead)`,
		}},
	} {
		res, err := p.Run(t.Context(), Request{Source: tt.src})
		if err != nil {
			t.Fatal(err)
		}
		wantTexts(t, tt.name, res.Diagnostics, tt.want...)
	}
	delete(files, "dist/pb/cart.pb")
	res, err := p.Run(t.Context(), Request{Source: loader.Source{FS: bundle(files), Path: "dist/out.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	wantTexts(t, "missing", res.Diagnostics, `dist/out.yaml:17:23 error RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file "pb/cart.pb" is not beside out.yaml`)
	if len(res.Looked) != 1 || res.Looked[0].Path != "pb/cart.pb" || res.Looked[0].Info != nil {
		t.Errorf("Looked = %+v, want the missing file, which a watcher waits for", res.Looked)
	}
}

// TestPinnedSourceLimit covers the source limit, which every file a load
// reads shares: the first pinned file in path order that passes it is
// RZ-CFG-001 at its pin, once, and ends the run.
func TestPinnedSourceLimit(t *testing.T) {
	files := map[string]string{
		"ruralz.yaml": gatewayDoc,
		"u.yaml":      docs(grpcUpstream("a", filePin("b.pb", apiPB)), grpcUpstream("b", filePin("a.pb", shopSDL)), grpcUpstream("c", filePin("c.pb", docJSON))),
		"r.yaml":      routeDoc("dangling", "nowhere", ""),
		"a.pb":        shopSDL, "b.pb": apiPB, "c.pb": docJSON,
	}
	source := int64(len(files["ruralz.yaml"]) + len(files["u.yaml"]) + len(files["r.yaml"]))
	for _, tt := range []struct {
		name  string
		limit int64
		want  string
	}{
		{"every file fits", source + int64(len(shopSDL)+len(apiPB)+len(docJSON)), ""},
		{"the last one passes it", source + int64(len(shopSDL)+len(apiPB)+len(docJSON)) - 1, `u.yaml:23:23 error RZ-CFG-001 Upstream/c spec.grpc.descriptors: file "c.pb" takes the source text past the limit of %d bytes`},
		{"the second passes it", source + int64(len(shopSDL)+len(apiPB)) - 1, `u.yaml:7:23 error RZ-CFG-001 Upstream/a spec.grpc.descriptors: file "b.pb" takes the source text past the limit of %d bytes`},
		{"no room", source, `u.yaml:15:23 error RZ-CFG-001 Upstream/b spec.grpc.descriptors: file "a.pb" takes the source text past the limit of %d bytes`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, newPipeline(t, Options{Limits: loader.Limits{MaxSourceBytes: tt.limit}}), bundle(files), Request{})
			if tt.want == "" {
				if got := codes(res.Diagnostics); slices.Contains(got, CodeLimit) || !slices.Contains(got, "RZ-CFG-009") {
					t.Errorf("diagnostics %q, want the Bundle's own finding alone", texts(res.Diagnostics))
				}
				return
			}
			wantTexts(t, "run", res.Diagnostics, fmt.Sprintf(tt.want, tt.limit))
			if !res.Stopped {
				t.Error("the run went on past the limit")
			}
		})
	}
}

// TestPinnedContentSharesRevisionLimit covers stage L: the canonical bytes
// and the files they pin travel under one limit, so a Bundle whose
// Revision no Node could fetch is refused where it is built.
func TestPinnedContentSharesRevisionLimit(t *testing.T) {
	files := pinningBundle()
	res := run(t, newPipeline(t, Options{}), bundle(files), Request{})
	size := int64(len(res.Validated.Revision.Content) + len(apiPB) + len(shopSDL) + len(docJSON))
	for _, tt := range []struct {
		name  string
		limit int64
		want  []string
	}{
		{"at the limit", size, nil},
		{"past the limit", size - 1, []string{fmt.Sprintf(`- error RZ-CFG-001: the canonical encoding of the Bundle and the files it pins have %d bytes, which passes the limit of %d bytes`, size, size-1)}},
	} {
		p := newPipeline(t, Options{Limits: loader.Limits{MaxSourceBytes: tt.limit}})
		got := run(t, p, bundle(files), Request{})
		if used := int64(len(files["ruralz.yaml"])+len(files["u.yaml"])+len(files["r.yaml"])+len(files["p.yaml"])) + size - int64(len(res.Validated.Revision.Content)); used > tt.limit {
			t.Fatalf("the source text of %d bytes already passes %d", used, tt.limit)
		}
		wantTexts(t, tt.name, got.Diagnostics, tt.want...)
		if (got.Validated != nil) != (tt.want == nil) {
			t.Errorf("%s: Validated %v", tt.name, got.Validated)
		}
		if tt.want != nil {
			continue
		}
		again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: got.Validated.Revision.Content, Pinned: pinned.NewContents(got.Validated.PinnedFiles, "")})
		if err != nil {
			t.Fatal(err)
		}
		wantClean(t, "what one run accepts, the next does", again.Diagnostics)
	}
}

// fakeContents is a pinned.Source by digest text that counts reads and fails
// those errs names.
type fakeContents struct {
	data map[string]string
	errs map[string]error

	mu    sync.Mutex
	reads map[string]int
}

func (f *fakeContents) Key(_ string, d revision.Digest) string { return d.String() }

func (f *fakeContents) Read(ctx context.Context, _ string, d revision.Digest, limit int64) ([]byte, error) {
	f.mu.Lock()
	if f.reads == nil {
		f.reads = map[string]int{}
	}
	f.reads[d.String()]++
	f.mu.Unlock()
	if err := f.errs[d.String()]; err != nil {
		return nil, err
	}
	data, ok := f.data[d.String()]
	switch {
	case !ok:
		return nil, pinned.Unavailable("has no layer", "", nil)
	case int64(len(data)) > limit:
		return nil, pinned.ErrLimit
	}
	return []byte(data), ctx.Err()
}

// contentsOf returns the Source of contents, each under its own digest.
func contentsOf(contents ...string) *fakeContents {
	f := &fakeContents{data: map[string]string{}, errs: map[string]error{}}
	for _, c := range contents {
		f.data[digestOf(c)] = c
	}
	return f
}

// TestPinnedCanonical covers a Revision that re-enters the pipeline, whose
// pinned files come from wherever it came from: verified and handed to the
// hooks again, with the pin's position in the content; a place that did not
// answer is told from content that is not there.
func TestPinnedCanonical(t *testing.T) {
	src := run(t, newPipeline(t, Options{}), bundle(pinningBundle()), Request{})
	rev := src.Validated.Revision
	all := []string{apiPB, shopSDL, docJSON}
	outage := errors.New("connection refused")
	with := func(change func(f *fakeContents)) *fakeContents {
		f := contentsOf(all...)
		change(f)
		return f
	}
	tests := []struct {
		name       string
		src        pinned.Source
		want       []string
		unanswered bool
		values     bool
	}{
		{name: "at hand", src: contentsOf(all...), values: true},
		{name: "no place", want: []string{
			`RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file "pb/cart.pb" cannot be read: this run has no place to read it from (pin the content as an image instead)`,
			`RZ-CFG-063 Policy/trusted spec.config.trustedDocuments: file "graphql/docs.txt" cannot be read: this run has no place to read it from (pin the content as an image instead)`,
			`RZ-CFG-063 Route/shop spec.graphql.supergraph: file "graphql/shop.graphql" cannot be read: this run has no place to read it from (pin the content as an image instead)`,
		}},
		{name: "a comparison", src: pinned.Unread()},
		{name: "a pin without its content", src: contentsOf(apiPB, docJSON), want: []string{`RZ-CFG-063 Route/shop spec.graphql.supergraph: file "graphql/shop.graphql" has no layer`}},
		{name: "a tampered content", src: with(func(f *fakeContents) { f.data[digestOf(apiPB)] = "tampered" }), want: []string{
			`RZ-CFG-027 Upstream/cart spec.grpc.descriptors: file "pb/cart.pb" has the digest ` + digestOf("tampered") + ", not " + digestOf(apiPB) + " (changed content needs a new pin: set digest to that of the file)",
		}},
		{name: "no answer", src: with(func(f *fakeContents) { f.errs[digestOf(apiPB)] = outage }), unanswered: true, want: []string{
			`RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file "pb/cart.pb" is unavailable: connection refused`,
		}},
		{name: "no answer beside a lasting failure", src: with(func(f *fakeContents) {
			f.errs[digestOf(apiPB)] = outage
			f.errs[digestOf(shopSDL)] = errcode.Errorf(hub.CodePinnedDigest, "the answer hashes to another digest")
		}), want: []string{
			`RZ-CFG-063 Upstream/cart spec.grpc.descriptors: file "pb/cart.pb" is unavailable: connection refused`,
			`RZ-CFG-027 Route/shop spec.graphql.supergraph: file "graphql/shop.graphql": the answer hashes to another digest`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log hookLog
			p := newPipeline(t, Options{Pinned: log.hooks()})
			res, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: rev.Content, Digest: rev.Digest, Name: "c.json", Pinned: tt.src})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, d := range res.Diagnostics {
				if d.File != "c.json" || d.Line != 1 || d.Column == 0 {
					t.Errorf("%s is not located in the content", d.AppendText(nil))
				}
				_, text, _ := strings.Cut(string(d.AppendText(nil)), " error ")
				got = append(got, text)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("diagnostics\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			if res.Unanswered != tt.unanswered || (res.Validated != nil) != (tt.want == nil) {
				t.Errorf("Unanswered %v, Validated %v", res.Unanswered, res.Validated)
			}
			if res.Validated == nil {
				return
			}
			if len(res.Validated.PinnedFiles) > 0 != tt.values || (valuesOf(res.Validated)["Route/shop"] != "-") != tt.values || len(res.Looked) != 0 {
				t.Errorf("%d files, values %q, looked %v", len(res.Validated.PinnedFiles), valuesOf(res.Validated), res.Looked)
			}
			if tt.values && !reflect.DeepEqual(res.Validated.PinnedFiles, src.Validated.PinnedFiles) {
				t.Errorf("PinnedFiles %q, want those of the source run", pinnedPaths(res.Validated))
			}
		})
	}
}

// TestPinnedUnansweredPastTheCap: a Revision with more pins than a run
// reports findings still fails for its place alone.
func TestPinnedUnansweredPastTheCap(t *testing.T) {
	files := map[string]string{"ruralz.yaml": gatewayDoc}
	src := contentsOf()
	for i := range 5 {
		content := fmt.Sprintf("api %d", i)
		files[fmt.Sprintf("u%d.yaml", i)] = grpcUpstream(fmt.Sprintf("u%d", i), filePin(fmt.Sprintf("%d.pb", i), content))
		files[fmt.Sprintf("%d.pb", i)] = content
		src.errs[digestOf(content)] = errors.New("no answer")
	}
	rev := run(t, newPipeline(t, Options{}), bundle(files), Request{}).Validated.Revision
	res, err := newPipeline(t, Options{Limits: loader.Limits{MaxDiagnostics: 3}}).FromCanonical(t.Context(), CanonicalRequest{Content: rev.Content, Pinned: src})
	if err != nil {
		t.Fatal(err)
	}
	if got := codes(res.Diagnostics); len(got) != 4 || !slices.Contains(got, CodeLimit) || !res.Stopped || !res.Unanswered {
		t.Errorf("diagnostics %q, Stopped %v, Unanswered %v; want three RZ-CFG-063 and the cap, unanswered", got, res.Stopped, res.Unanswered)
	}
}

// TestPinnedCanonicalLimit covers the limit that the content of a Revision
// shares with the files it pins: one file past it is RZ-CFG-001 at its pin,
// the same one whatever the order in which they arrive.
func TestPinnedCanonicalLimit(t *testing.T) {
	files := map[string]string{"ruralz.yaml": gatewayDoc}
	src := contentsOf()
	var names []string
	for i := range 6 {
		content := strings.Repeat(fmt.Sprint(i), 4000)
		files[fmt.Sprintf("u%d.yaml", i)] = grpcUpstream(fmt.Sprintf("u%d", i), filePin(fmt.Sprintf("%d.pb", i), content))
		files[fmt.Sprintf("%d.pb", i)] = content
		src.data[digestOf(content)] = content
		names = append(names, digestOf(content)+" "+fmt.Sprintf("u%d", i))
	}
	slices.Sort(names)
	_, third, _ := strings.Cut(names[2], " ")
	rev := run(t, newPipeline(t, Options{}), bundle(files), Request{}).Validated.Revision
	for _, workers := range []int{1, 4} {
		limit := int64(len(rev.Content)) + 2*4000 + 3999
		p := newPipeline(t, Options{Workers: workers, Limits: loader.Limits{MaxSourceBytes: limit}})
		res, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: rev.Content, Pinned: src})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Diagnostics) != 1 || res.Diagnostics[0].Code != CodeLimit || res.Diagnostics[0].Resource.Name != third || !res.Stopped || res.Unanswered ||
			!strings.HasSuffix(res.Diagnostics[0].Message, fmt.Sprintf(" takes the content of the Revision past the limit of %d bytes", limit)) {
			t.Errorf("%d workers: %q, Stopped %v; want RZ-CFG-001 at Upstream %s", workers, texts(res.Diagnostics), res.Stopped, third)
		}
	}
	p := newPipeline(t, Options{Limits: loader.Limits{MaxSourceBytes: int64(len(rev.Content)) + 6*4000}})
	res, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: rev.Content, Pinned: src})
	if err != nil {
		t.Fatal(err)
	}
	wantClean(t, "at the limit", res.Diagnostics)
}

// TestPinnedHookFault: an error of a hook is a fault of the release, which
// ends the run, and so is the end of its context.
func TestPinnedHookFault(t *testing.T) {
	fault := errors.New("a fault")
	hooks := hub.PinnedHooks{hub.PinnedDescriptors: func(context.Context, []byte) (any, []hub.PinnedFinding, error) { return nil, nil, fault }}
	p := newPipeline(t, Options{Pinned: hooks, PinnedImages: &fakeImages{data: map[string]string{imageOf("api"): apiPB}}})
	if _, err := p.Run(t.Context(), Request{Source: loader.Source{FS: bundle(pinningBundle()), Path: "."}}); !errors.Is(err, fault) {
		t.Errorf("Run = %v, want the hook's fault", err)
	}
	files := map[string]string{"ruralz.yaml": gatewayDoc, "u.yaml": grpcUpstream("cart", imagePin(imageOf("api")))}
	if _, err := p.Run(t.Context(), Request{Source: loader.Source{FS: bundle(files), Path: "."}, Online: true}); !errors.Is(err, fault) {
		t.Errorf("Run online = %v, want the hook's fault", err)
	}
}

// imageOf returns a reference to an image named name.
func imageOf(name string) string {
	return "ghcr.io/acme/" + name + ":1@" + digestOf(name)
}

// fakeImages is a hub.PinnedImages by reference that counts its fetches.
type fakeImages struct {
	data map[string]string
	errs map[string]error

	mu      sync.Mutex
	fetches []string
}

func (f *fakeImages) Fetch(ctx context.Context, image string, limit int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches = append(f.fetches, image)
	if err := f.errs[image]; err != nil {
		return nil, err
	}
	if n := len(f.data[image]); int64(n) > limit {
		return nil, errcode.Errorf(hub.CodePinnedLimit, "the layer holds %d bytes", n)
	}
	return []byte(f.data[image]), ctx.Err()
}

// valueOracle is a precedence.MethodOracle that reads what the hook made of
// the descriptors: every method of the service they name is unary.
type valueOracle struct{}

func (valueOracle) Unary(b *hub.Bundle, d *v1alpha1.PinnedContent, service, _ string) (unary, known bool) {
	v, ok := b.PinnedValue(hub.PinnedDescriptors, d)
	return ok && v == "grpc.descriptors="+service, ok
}

// grpcCall returns a Route to the grpc Upstream cart whose Policy schema
// needs the body, which only a unary method has.
func grpcCall() string {
	return docs("apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: cart}\nspec:\n  match: {grpc: {service: shop.Cart}}\n  upstreams: [{name: cart}]\n  policies: [{name: schema}]\n",
		policyDoc("schema", "validation.json-schema", "  config:\n    schema: {type: object}\n"))
}

// TestPinnedValueReachesStageI: the rules of stage I read what the hook made
// of a file, and for an image they run again at the online stage.
func TestPinnedValueReachesStageI(t *testing.T) {
	ref := imageOf("cart")
	const stream = `r.yaml:7:14 error RZ-CFG-064 Route/cart spec.policies[name=schema]: Policy "schema" (validation.json-schema) needs onRequestBody, which a gRPC stream never has: the grpc.descriptors of Upstream "cart" do not prove every matched method unary`
	for _, tt := range []struct {
		name, content string
		image, online bool
		want          []string
	}{
		{name: "a file that proves the method unary", content: "shop.Cart"},
		{name: "a file that does not", content: "shop.Other", want: []string{stream}},
		{name: "an image offline", content: "shop.Other", image: true},
		{name: "an image that proves it, online", content: "shop.Cart", image: true, online: true},
		{name: "an image that does not, online", content: "shop.Other", image: true, online: true, want: []string{stream}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var log hookLog
			images := &fakeImages{data: map[string]string{ref: tt.content}}
			p := newPipeline(t, Options{Pinned: log.hooks(), PinnedImages: images, GRPCMethods: valueOracle{}})
			files := map[string]string{"ruralz.yaml": gatewayDoc, "r.yaml": grpcCall(), "u.yaml": grpcUpstream("cart", filePin("cart.pb", tt.content)), "cart.pb": tt.content}
			if tt.image {
				files["u.yaml"] = grpcUpstream("cart", imagePin(ref))
			}
			res := run(t, p, bundle(files), Request{Online: tt.online})
			wantTexts(t, "run", res.Diagnostics, tt.want...)
			if tt.image && res.Validated == nil {
				t.Error("the online stage took the Revision away")
			}
			if tt.image && tt.online != (len(images.fetches) == 1) {
				t.Errorf("fetches %q", images.fetches)
			}
		})
	}
}

// TestPinnedImages covers the online stage's half for pinned images: each is
// fetched once, whatever its tag and however many resources pin it, reaches
// the hook of each field and leaves its size; a failure is reported at every
// pin, with its own code or as a registry that did not answer.
func TestPinnedImages(t *testing.T) {
	api := imageOf("api")
	untagged, graph := strings.Replace(api, ":1@", "@", 1), strings.Replace(imageOf("graph"), ":1@", "@", 1)
	retagged := strings.Replace(api, ":1@", ":2@", 1)
	files := map[string]string{
		"ruralz.yaml": gatewayDoc,
		"u.yaml":      docs(grpcUpstream("a", imagePin(api)), grpcUpstream("b", imagePin(retagged)), subgraphUpstream),
		"p.yaml":      graphqlPolicy("docs", imagePin(untagged)),
		"r.yaml":      graphqlRoute("shop", imagePin(imageOf("graph"))),
	}
	outage := errors.New("connection refused")
	refused := errcode.Errorf(hub.CodePinnedContent, "no valid signature of a trusted key")
	every := func(err error) map[string]error {
		return map[string]error{api: err, retagged: err, untagged: err, imageOf("graph"): err}
	}
	at := func(messages ...string) (out []string) {
		where := []string{"p.yaml:7:23 error %s Policy/docs spec.config.trustedDocuments: ", "r.yaml:7:17 error %s Route/shop spec.graphql.supergraph: ", "u.yaml:7:23 error %s Upstream/a spec.grpc.descriptors: ", "u.yaml:15:23 error %s Upstream/b spec.grpc.descriptors: "}
		for i, m := range messages {
			code, text, _ := strings.Cut(m, " ")
			out = append(out, fmt.Sprintf(where[i], code)+text)
		}
		return out
	}
	tests := []struct {
		name       string
		images     *fakeImages
		want       []string
		unanswered bool
	}{
		{name: "fetched", images: &fakeImages{data: map[string]string{api: apiPB, imageOf("graph"): shopSDL}}},
		{name: "a registry that does not answer", images: &fakeImages{errs: every(outage)}, unanswered: true, want: at(
			"RZ-CFG-063 image "+untagged+" is unavailable: connection refused", "RZ-CFG-063 image "+imageOf("graph")+" is unavailable: connection refused",
			"RZ-CFG-063 image "+api+" is unavailable: connection refused", "RZ-CFG-063 image "+retagged+" is unavailable: connection refused",
		)},
		{name: "a refused signature beside an outage", images: &fakeImages{data: map[string]string{}, errs: map[string]error{api: refused, imageOf("graph"): outage}}, want: at(
			"RZ-CFG-063 image "+untagged+": no valid signature of a trusted key", "RZ-CFG-063 image "+imageOf("graph")+" is unavailable: connection refused",
			"RZ-CFG-063 image "+api+": no valid signature of a trusted key", "RZ-CFG-063 image "+retagged+": no valid signature of a trusted key",
		)},
		{name: "another digest", images: &fakeImages{data: map[string]string{imageOf("graph"): shopSDL}, errs: map[string]error{api: errcode.Errorf(hub.CodePinnedDigest, "the layer hashes to another digest")}}, want: []string{
			"p.yaml:7:23 error RZ-CFG-027 Policy/docs spec.config.trustedDocuments: image " + untagged + ": the layer hashes to another digest",
			"u.yaml:7:23 error RZ-CFG-027 Upstream/a spec.grpc.descriptors: image " + api + ": the layer hashes to another digest",
			"u.yaml:15:23 error RZ-CFG-027 Upstream/b spec.grpc.descriptors: image " + retagged + ": the layer hashes to another digest",
		}},
		{name: "content that breaks its field's rules", images: &fakeImages{data: map[string]string{api: apiPB, imageOf("graph"): "bad SDL"}}, want: []string{
			"r.yaml:7:17 error RZ-CFG-062 Route/shop spec.graphql.supergraph: no Query type, at 1:5 (declare one)",
			"r.yaml:7:17 error RZ-CFG-062 Route/shop spec.graphql.supergraph: no join spec, at 2:1",
		}},
		{name: "no registry access", want: at(
			"RZ-CFG-063 image "+untagged+" cannot be fetched: this run has no registry access", "RZ-CFG-063 image "+imageOf("graph")+" cannot be fetched: this run has no registry access",
			"RZ-CFG-063 image "+api+" cannot be fetched: this run has no registry access", "RZ-CFG-063 image "+retagged+" cannot be fetched: this run has no registry access",
		)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var log hookLog
			o := Options{Pinned: log.hooks()}
			if tt.images != nil {
				o.PinnedImages = tt.images
			}
			p := newPipeline(t, o)
			res := run(t, p, bundle(files), Request{Online: true})
			wantTexts(t, "run", res.Diagnostics, tt.want...)
			if res.Validated == nil || res.Unanswered != tt.unanswered || len(res.Validated.PinnedFiles) != 0 {
				t.Fatalf("Validated %v, Unanswered %v", res.Validated, res.Unanswered)
			}
			if tt.images != nil && len(tt.images.fetches) != 2 {
				t.Errorf("fetches %q, want each image once", tt.images.fetches)
			}
			if want := map[string]int64{untagged: int64(len(apiPB)), graph: int64(len(shopSDL))}; tt.want == nil && !maps.Equal(res.Validated.ImageBytes, want) {
				t.Errorf("the sizes of the images are %v, want %v", res.Validated.ImageBytes, want)
			}
			values := valuesOf(res.Validated)
			if tt.want == nil && (values["Upstream/b"] != "grpc.descriptors="+apiPB || values["Policy/docs"] != "trustedDocuments="+apiPB || values["Route/shop"] != "graphql.supergraph="+shopSDL || len(log.calls()) != 3) {
				t.Errorf("values %q, the hooks saw %q", values, log.calls())
			}
			offline := run(t, p, bundle(files), Request{})
			wantClean(t, "offline", offline.Diagnostics)
			if got := valuesOf(offline.Validated)["Route/shop"]; got != "-" {
				t.Errorf("an offline run has the value %q of an image", got)
			}
		})
	}
	v := run(t, newPipeline(t, Options{}), bundle(files), Request{}).Validated
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := newPipeline(t, Options{}).FetchPinned(ctx, v, &fakeImages{}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("FetchPinned(canceled) = %v", err)
	}
}

// TestPinnedImagesLimit covers the source limit, which the canonical bytes, the
// pinned files and the pinned images of a Revision share: the image that passes
// it is RZ-CFG-001 at each of its pins, the same one whatever the order in which
// they arrive, and asking again finds no other answer. The Bundle then has the
// value of no image, and nothing is said of what the others hold.
func TestPinnedImagesLimit(t *testing.T) {
	const size = 4000
	file := strings.Repeat("f", size)
	files := map[string]string{"ruralz.yaml": gatewayDoc, "f.yaml": grpcUpstream("a-file", filePin("f.pb", file)), "f.pb": file}
	data := map[string]string{}
	for i := range 6 {
		name := fmt.Sprintf("u%d", i)
		files[name+".yaml"] = docs(grpcUpstream(name, imagePin(imageOf(name))), grpcUpstream(name+"-b", imagePin(imageOf(name))))
		data[imageOf(name)] = strings.Repeat(fmt.Sprint(i), size)
	}
	data[imageOf("u1")] = "bad" + data[imageOf("u1")][3:]
	used := int64(len(run(t, newPipeline(t, Options{}), bundle(files), Request{}).Validated.Revision.Content)) + size
	outage, refused := errors.New("connection refused"), errcode.Errorf(hub.CodePinnedContent, "no valid signature of a trusted key")
	for _, tt := range []struct {
		name string
		// left is what the content and the file leave of the limit.
		left int64
		errs map[string]error
		want []string
	}{
		{name: "at the limit", left: 6 * size, want: []string{"u1 RZ-CFG-062", "u1-b RZ-CFG-062"}},
		{name: "one byte past it", left: 6*size - 1, want: []string{"u5 RZ-CFG-001", "u5-b RZ-CFG-001"}},
		{name: "before the last image", left: 3*size - 1, errs: map[string]error{imageOf("u4"): refused}, want: []string{"u2 RZ-CFG-001", "u2-b RZ-CFG-001"}},
		{name: "nothing left", want: []string{"u0 RZ-CFG-001", "u0-b RZ-CFG-001"}},
		{
			name: "beside a registry that does not answer", left: 3*size - 1, errs: map[string]error{imageOf("u0"): outage},
			want: []string{"u0 RZ-CFG-063", "u0-b RZ-CFG-063", "u3 RZ-CFG-001", "u3-b RZ-CFG-001"},
		},
	} {
		for _, workers := range []int{1, 4} {
			t.Run(fmt.Sprintf("%s, %d workers", tt.name, workers), func(t *testing.T) {
				hooks := hub.PinnedHooks{hub.PinnedDescriptors: func(_ context.Context, data []byte) (any, []hub.PinnedFinding, error) {
					if strings.HasPrefix(string(data), "bad") {
						return nil, []hub.PinnedFinding{{Code: "RZ-CFG-062", Message: "the content breaks a rule"}}, nil
					}
					return len(data), nil, nil
				}}
				limit := used + tt.left
				p := newPipeline(t, Options{
					Workers: workers, Pinned: hooks, PinnedImages: &fakeImages{data: data, errs: tt.errs}, Limits: loader.Limits{MaxSourceBytes: limit},
				})
				res := run(t, p, bundle(files), Request{Online: true})
				var got []string
				for _, d := range res.Diagnostics {
					got = append(got, d.Resource.Name+" "+d.Code)
					if d.Code == CodeLimit && !strings.HasSuffix(d.Message, fmt.Sprintf(" takes the content of the Revision past the limit of %d bytes", limit)) {
						t.Errorf("%s: %s", d.Resource.Name, d.Message)
					}
				}
				if !slices.Equal(got, tt.want) || res.Unanswered || res.Validated == nil {
					t.Fatalf("diagnostics %q, Unanswered %t; want %q\n%s", got, res.Unanswered, tt.want, strings.Join(texts(res.Diagnostics), "\n"))
				}
				limited := slices.Contains(codes(res.Diagnostics), CodeLimit)
				for name, value := range valuesOf(res.Validated) {
					if held := value != "-"; held != (name == "Upstream/a-file" || (!limited && !strings.HasPrefix(name, "Upstream/u1"))) {
						t.Errorf("%s has the value %q", name, value)
					}
				}
			})
		}
	}
}

// TestPinnedFilesOfFailedResource: the pins of a resource that a stage
// before H refused are not read, as no stage runs on it.
func TestPinnedFilesOfFailedResource(t *testing.T) {
	files := map[string]string{"ruralz.yaml": gatewayDoc, "u.yaml": strings.Replace(grpcUpstream("cart", filePin("cart.pb", apiPB)), "protocol: grpc", "protocol: carrier-pigeon", 1)}
	res := run(t, newPipeline(t, Options{}), bundle(files), Request{})
	if got := codes(res.Diagnostics); slices.Contains(got, hub.CodePinnedContent) || len(got) == 0 || len(res.Looked) != 0 {
		t.Errorf("diagnostics %q, looked for %v; want stage F's finding alone", texts(res.Diagnostics), res.Looked)
	}
}

// TestPinnedRunEach: every Environment's run reads what its overlay pins, and
// a finding names it.
func TestPinnedRunEach(t *testing.T) {
	files := map[string]string{
		"ruralz.yaml": gatewayDoc, "u.yaml": grpcUpstream("cart", filePin("cart.pb", apiPB)), "cart.pb": apiPB,
		"overlays/prod/u.yaml": "apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: cart}\nspec:\n  grpc: {descriptors: " + filePin("prod.pb", apiPB) + "}\n",
	}
	envs := bundle(map[string]string{"envs.yaml": "apiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: staging}\nspec: {}\n---\napiVersion: ruralz/v1alpha1\nkind: Environment\nmetadata: {name: prod}\nspec: {}\n"})
	res, err := newPipeline(t, Options{}).RunEach(t.Context(), EachRequest{Source: loader.Source{FS: bundle(files), Path: "."}, Environments: loader.Source{FS: envs, Path: "envs.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Runs) != 2 {
		t.Fatalf("%d runs, shared %q", len(res.Runs), texts(res.Shared))
	}
	wantClean(t, "staging", res.Runs[0].Diagnostics)
	if got := pinnedPaths(res.Runs[0].Validated); !slices.Equal(got, []string{"cart.pb=" + apiPB}) {
		t.Errorf("staging pins %q", got)
	}
	if ds := res.Runs[1].Diagnostics; len(ds) != 1 || ds[0].Code != hub.CodePinnedContent || ds[0].Environment != "prod" || !strings.Contains(ds[0].Message, `"prod.pb"`) {
		t.Errorf("prod: %q, want RZ-CFG-063 for the prod.pb of the overlay", texts(ds))
	}
}

// TestPinnedContentIsReadOnceWhileInUse: a run whose Bundle pins the content of
// a Bundle in use gets what the hook made of it then, for a file and for an
// image, and calls the hook for new content alone. Once no Bundle has it, and
// for content with findings, the hook is called again.
func TestPinnedContentIsReadOnceWhileInUse(t *testing.T) {
	const sdl, next = "type Query { shop: String }", "type Query { shop: Int }"
	var log hookLog
	hooks := hub.PinnedHooks{hub.PinnedSupergraph: func(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
		if _, fs, err := log.hooks()[hub.PinnedSupergraph](ctx, data); fs != nil || err != nil {
			return nil, fs, err
		}
		return &data, nil, nil
	}}
	images := &fakeImages{data: map[string]string{imageOf("graph"): sdl}}
	p := newPipeline(t, Options{Pinned: hooks, PinnedImages: images})
	load := func(pin, content, extra string) *hub.Validated {
		t.Helper()
		files := map[string]string{"ruralz.yaml": gatewayDoc, "u.yaml": subgraphUpstream, "r.yaml": graphqlRoute("shop", pin) + extra, "shop.graphql": content}
		return run(t, p, bundle(files), Request{Online: true}).Validated
	}
	value := func(v *hub.Validated) any {
		t.Helper()
		pin := v.Bundle.Pins()[0]
		got, ok := v.Bundle.PinnedValue(pin.Field, pin.Content)
		if !ok {
			t.Fatal("a Bundle has no value for its supergraph")
		}
		return got
	}
	saw := func(when string, want int) {
		t.Helper()
		if got := log.calls(); len(got) != want {
			t.Errorf("%s: the hook saw %q, want %d contents", when, got, want)
		}
	}
	file, image := filePin("shop.graphql", sdl), imagePin(imageOf("graph"))
	first := load(file, sdl, "")
	saw("the first run", 1)
	if load(filePin("shop.graphql", "bad SDL"), "bad SDL", "") != nil {
		t.Error("a supergraph with findings made a Revision")
	}
	saw("a run with findings", 2)
	load(filePin("shop.graphql", "bad SDL"), "bad SDL", "")
	saw("another run with them", 3)
	second := load(file, sdl, "  timeout: 7s\n")
	saw("another field", 3)
	if first.Revision.Digest == second.Revision.Digest || value(first) != value(second) {
		t.Errorf("Revisions %s and %s have the values %p and %p, want one value", first.Revision.Digest, second.Revision.Digest, value(first), value(second))
	}
	third := load(filePin("shop.graphql", next), next, "")
	saw("other content", 4)
	if value(third) == value(second) {
		t.Error("other content has the old value")
	}
	runtime.KeepAlive(first)
	runtime.KeepAlive(second)

	online := load(image, "", "")
	saw("an image", 5)
	again := load(image, "", "  timeout: 7s\n")
	saw("the image again", 5)
	if value(online) != value(again) || len(images.fetches) != 2 {
		t.Errorf("the image was fetched %d times, and the values are one: %t", len(images.fetches), value(online) == value(again))
	}
	runtime.KeepAlive(online)
	runtime.KeepAlive(again)

	runtime.GC()
	load(file, sdl, "")
	saw("once no Bundle has it", 6)
}
