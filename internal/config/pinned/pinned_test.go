// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pinned

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestPathReason covers the paths of pinned files: relative to the Bundle
// root, with / separators and no empty, . or .. segment.
func TestPathReason(t *testing.T) {
	for _, tt := range []struct{ file, want string }{
		{"api.binpb", ""},
		{"descriptors/orders/v1.binpb", ""},
		{"..data/api", ""},
		{"a.../b", ""},
		{"with space/ü.json", ""},
		{"", "it is empty"},
		{"/etc/passwd", "it is absolute"},
		{`dir\api.binpb`, "it holds a backslash"},
		{`C:\api.binpb`, "it holds a backslash"},
		{"a//b", "it holds an empty segment"},
		{"a/", "it holds an empty segment"},
		{"./a", "it holds a . segment"},
		{"a/./b", "it holds a . segment"},
		{"../a", "it holds a .. segment"},
		{"a/../../b", "it holds a .. segment"},
		{"a/..", "it holds a .. segment"},
	} {
		if got := PathReason(tt.file); got != tt.want {
			t.Errorf("PathReason(%q) = %q, want %q", tt.file, got, tt.want)
		}
	}
}

// TestPinnedFieldsAreComplete holds the fields that hub.PinnedFields knows
// against the types of the configuration API: a field that pins content and
// that they leave out would load without being read or verified.
func TestPinnedFieldsAreComplete(t *testing.T) {
	type root struct {
		kind v1alpha1.Kind
		at   string
		t    reflect.Type
	}
	roots := []root{
		{v1alpha1.KindGateway, "", reflect.TypeFor[v1alpha1.Gateway]()},
		{v1alpha1.KindRoute, "", reflect.TypeFor[v1alpha1.Route]()},
		{v1alpha1.KindUpstream, "", reflect.TypeFor[v1alpha1.Upstream]()},
		{v1alpha1.KindPolicy, "", reflect.TypeFor[v1alpha1.Policy]()},
		{v1alpha1.KindConsumer, "", reflect.TypeFor[v1alpha1.Consumer]()},
		{v1alpha1.KindPlugin, "", reflect.TypeFor[v1alpha1.Plugin]()},
		{v1alpha1.KindAIProvider, "", reflect.TypeFor[v1alpha1.AIProvider]()},
		{v1alpha1.KindAIModel, "", reflect.TypeFor[v1alpha1.AIModel]()},
	}
	for _, e := range registry.New().Entries() {
		if e.NewConfig != nil {
			roots = append(roots, root{v1alpha1.KindPolicy, "spec.config", reflect.TypeOf(e.NewConfig()).Elem()})
		}
	}
	var got, want []string
	for _, r := range roots {
		walkPins(r.t, r.at, map[reflect.Type]bool{}, func(path string) { got = append(got, string(r.kind)+" "+path) })
	}
	for _, f := range hub.PinnedFields() {
		kind, path := f.Site()
		want = append(want, string(kind)+" "+path.String())
		if !strings.HasSuffix(path.String(), "."+f.String()) {
			t.Errorf("the field at %s is named %q", path, f)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if len(got) == 0 || !slices.Equal(got, want) {
		t.Errorf("the API pins content at %q, hub.PinnedFields at %q", got, want)
	}
	if kind, path := hub.PinnedField(0).Site(); kind != "" || path != nil {
		t.Errorf("an unknown field has the site %s %s", kind, path)
	}
}

// walkPins calls found with the path of every field of t that pins content.
func walkPins(t reflect.Type, at string, above map[reflect.Type]bool, found func(path string)) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t == reflect.TypeFor[v1alpha1.PinnedContent]() {
		found(at)
		return
	}
	if t.Kind() != reflect.Struct || above[t] {
		return
	}
	above[t] = true
	defer delete(above, t)
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		next := at
		if name != "" {
			next = strings.TrimPrefix(at+"."+name, ".")
		}
		walkPins(f.Type, next, above, found)
	}
}

// sum returns the digest of content.
func sum(content string) revision.Digest { return revision.Sum([]byte(content)) }

// TestSources covers what each Source of this package answers: content by
// digest, a pin it lacks, content past the limit and a Source that reads
// nothing. What cannot change by asking again carries RZ-CFG-063.
func TestSources(t *testing.T) {
	contents := NewContents([]hub.PinnedFile{{Digest: sum("api"), Path: "api.pb", Data: []byte("api")}, {Digest: sum(""), Path: "empty"}}, "has no layer in the OCI Revision")
	for _, tt := range []struct {
		name  string
		src   Source
		d     revision.Digest
		limit int64
		want  string
		code  string
		err   error
	}{
		{name: "at hand", src: contents, d: sum("api"), limit: 3, want: "api"},
		{name: "empty", src: contents, d: sum(""), limit: 0, want: ""},
		{name: "past the limit", src: contents, d: sum("api"), limit: 2, err: ErrLimit},
		{name: "not there", src: contents, d: sum("other"), limit: 9, code: hub.CodePinnedContent},
		{name: "no files", src: None("cannot be read: the Bundle came from standard input"), d: sum("api"), limit: 9, code: hub.CodePinnedContent},
		{name: "unread", src: Unread(), d: sum("api"), limit: 9, err: ErrUnread},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data, err := tt.src.Read(t.Context(), "api.pb", tt.d, tt.limit)
			code, _ := errcode.CodeOf(err)
			if string(data) != tt.want || code != tt.code || (tt.err != nil && !errors.Is(err, tt.err)) || (tt.err == nil && tt.code == "" && err != nil) {
				t.Errorf("Read = %q, %v, want %q, code %q, %v", data, err, tt.want, tt.code, tt.err)
			}
			if a, b := tt.src.Key("a", tt.d), tt.src.Key("b", tt.d); a != b || a == tt.src.Key("a", sum("another")) {
				t.Errorf("Key names a digest %q at one path and %q at another", a, b)
			}
		})
	}
}

// TestDescribe covers the message about content that is not at hand, which
// never repeats the code the diagnostic carries, and its hint.
func TestDescribe(t *testing.T) {
	cause := errors.New("permission denied")
	for _, tt := range []struct {
		name, want, hint string
		err              error
	}{
		{"unavailable", `file "a" is a symbolic link`, "commit the file itself", Unavailable("is a symbolic link", "commit the file itself", nil)},
		{"with a cause", `file "a" cannot be read: permission denied`, "", Unavailable("cannot be read", "", cause)},
		{"no files", `file "a" cannot be read: the Bundle came from standard input`, ImageHint, readError(t, None("cannot be read: the Bundle came from standard input"))},
		{"another code", `file "a": the answer hashes to another digest`, "", errcode.Errorf(hub.CodePinnedDigest, "the answer hashes to another digest")},
		{"no code", `file "a": permission denied`, "", cause},
	} {
		if got, hint := Describe(`file "a"`, tt.err), HintOf(tt.err); got != tt.want || hint != tt.hint {
			t.Errorf("%s: Describe = %q, hint %q, want %q, %q", tt.name, got, hint, tt.want, tt.hint)
		}
	}
	if err := Unavailable("cannot be read", "", cause); !errors.Is(err, cause) {
		t.Errorf("Unavailable lost its cause: %v", err)
	}
}

// readError returns the error of a read from src.
func readError(t *testing.T, src Source) error {
	t.Helper()
	_, err := src.Read(context.Background(), "a", sum("a"), 1)
	return err
}

// content is canonical content that pins two files and an image: one file
// twice, at two paths and in two fields.
func content(kinds ...string) []byte {
	return []byte(`{"format":"ruralz.canonical.v1","resources":[` + strings.Join(kinds, ",") + `]}`)
}

const (
	image       = "ghcr.io/acme/graph:3@sha256:cfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcfcf"
	gatewayJSON = `{"kind":"Gateway","metadata":{"name":"edge"},"spec":{"listeners":[]}}`
)

// upstreamJSON, routeJSON and policyJSON are canonical resources that pin c.
func upstreamJSON(name, c string) string {
	return `{"kind":"Upstream","metadata":{"name":"` + name + `"},"spec":{"grpc":{"descriptors":` + c + `},"protocol":"grpc"}}`
}

func routeJSON(name, c string) string {
	return `{"kind":"Route","metadata":{"name":"` + name + `"},"spec":{"graphql":{"supergraph":` + c + `}}}`
}

func policyJSON(name, kind, c string) string {
	return `{"kind":"Policy","metadata":{"name":"` + name + `"},"spec":{"config":{"trustedDocuments":` + c + `},"type":"` + kind + `"}}`
}

// fileJSON is the pin of a file that holds data.
func fileJSON(path, data string) string {
	return `{"digest":"` + sum(data).String() + `","file":"` + path + `"}`
}

// TestInContent covers the pins read out of canonical content: each file
// once per digest, in digest order and at the first path in byte order, and
// each image once; values that only look like a pin are none.
func TestInContent(t *testing.T) {
	img := `{"image":"` + image + `"}`
	files := func(fs ...hub.PinnedFile) []hub.PinnedFile {
		slices.SortFunc(fs, func(a, b hub.PinnedFile) int { return strings.Compare(a.Digest.String(), b.Digest.String()) })
		return fs
	}
	for _, tt := range []struct {
		name    string
		content []byte
		want    Pins
	}{
		{"nothing pinned", content(gatewayJSON), Pins{}},
		{"every field", content(
			upstreamJSON("b", fileJSON("z.pb", "pb")), upstreamJSON("a", fileJSON("a/copy.pb", "pb")),
			policyJSON("docs", "validation.graphql", fileJSON("docs.json", "docs")),
			routeJSON("one", img), routeJSON("two", img), routeJSON("three", fileJSON("super.graphql", "sdl")),
		), Pins{
			Files:  files(hub.PinnedFile{Digest: sum("pb"), Path: "a/copy.pb"}, hub.PinnedFile{Digest: sum("docs"), Path: "docs.json"}, hub.PinnedFile{Digest: sum("sdl"), Path: "super.graphql"}),
			Images: []string{image},
		}},
		{"a member of that name in another place", content(
			policyJSON("p", "plugin", fileJSON("a", "a")), routeJSON("r", "null"),
			`{"kind":"Plugin","metadata":{"name":"g"},"spec":{"configSchema":{"properties":{"supergraph":{"type":"string"}}}}}`,
			`{"kind":"Route","metadata":{"name":"d","annotations":{"x":"\"descriptors\":{"}},"spec":{"grpc":{"descriptors":{"file":"a"}}}}`,
		), Pins{}},
	} {
		got, err := InContent(tt.content)
		if err != nil || !reflect.DeepEqual(got, tt.want) || got.Empty() != (len(tt.want.Files)+len(tt.want.Images) == 0) {
			t.Errorf("%s: InContent = %+v, %v, want %+v", tt.name, got, err, tt.want)
		}
	}
	for _, bad := range []string{
		`{"resources":[{"kind":"Upstream","spec":{"grpc":{"descriptors":{`,
		`{"resources":[{"kind":"Upstream","spec":{"grpc":{"descriptors":{"file":7}}}}]}`,
		`{"resources":[{"kind":"Policy","spec":{"type":"validation.graphql","config":{"trustedDocuments":{"digest":[]}}}}]}`,
	} {
		if got, err := InContent([]byte(bad)); err == nil {
			t.Errorf("InContent(%s) = %+v, want an error", bad, got)
		}
	}
}

// TestHolders names the resources that pin content, in their order in the
// canonical content, each with its own pin though others name the same content.
func TestHolders(t *testing.T) {
	img := `{"image":"` + image + `"}`
	got, err := Holders(content(
		gatewayJSON, upstreamJSON("a", fileJSON("a.pb", "pb")), upstreamJSON("b", fileJSON("copy.pb", "pb")), upstreamJSON("c", "null"),
		policyJSON("docs", "validation.graphql", img), policyJSON("other", "plugin", img), routeJSON("shop", img),
	))
	want := []Holder{
		{v1alpha1.KindUpstream, "a", v1alpha1.PinnedContent{File: "a.pb", Digest: sum("pb").String()}},
		{v1alpha1.KindUpstream, "b", v1alpha1.PinnedContent{File: "copy.pb", Digest: sum("pb").String()}},
		{v1alpha1.KindPolicy, "docs", v1alpha1.PinnedContent{Image: image}},
		{v1alpha1.KindRoute, "shop", v1alpha1.PinnedContent{Image: image}},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Holders = %+v, %v, want %+v", got, err, want)
	}
}

// TestOf covers the pins of a Bundle, which are those of its canonical
// content.
func TestOf(t *testing.T) {
	up := func(name string, c *v1alpha1.PinnedContent) *hub.Resource {
		return &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindUpstream, Name: name}, Object: &v1alpha1.Upstream{Spec: v1alpha1.UpstreamSpec{GRPC: &v1alpha1.UpstreamGRPC{Descriptors: c}}}}
	}
	b := hub.NewBundle([]*hub.Resource{
		up("a", &v1alpha1.PinnedContent{File: "z.pb", Digest: sum("pb").String()}), up("b", &v1alpha1.PinnedContent{File: "a.pb", Digest: sum("pb").String()}),
		up("c", &v1alpha1.PinnedContent{Image: image}), up("d", &v1alpha1.PinnedContent{Image: image}), up("e", nil),
		up("f", &v1alpha1.PinnedContent{File: "x", Digest: "sha256:short"}),
	})
	want := Pins{Files: []hub.PinnedFile{{Digest: sum("pb"), Path: "a.pb"}}, Images: []string{image}}
	if got := Of(b); !reflect.DeepEqual(got, want) {
		t.Errorf("Of = %+v, want %+v", got, want)
	}
	if got := Of(hub.NewBundle(nil)); !got.Empty() {
		t.Errorf("Of an empty Bundle = %+v", got)
	}
}

// TestCompare: digests order as their text does.
func TestCompare(t *testing.T) {
	ds := []revision.Digest{sum("a"), sum("b"), sum("c"), sum("d")}
	slices.SortFunc(ds, Compare)
	if !slices.IsSortedFunc(ds, func(a, b revision.Digest) int { return strings.Compare(a.String(), b.String()) }) {
		t.Errorf("Compare orders %v", ds)
	}
	if Compare(ds[0], ds[0]) != 0 {
		t.Error("a digest differs from itself")
	}
}
