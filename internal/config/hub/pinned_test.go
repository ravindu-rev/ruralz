// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// filePin returns the pin of a file that holds content.
func filePin(path, content string) *v1alpha1.PinnedContent {
	return &v1alpha1.PinnedContent{File: path, Digest: revision.Sum([]byte(content)).String()}
}

// upstreamPinning returns an Upstream whose descriptors c pins.
func upstreamPinning(name string, c *v1alpha1.PinnedContent) *Resource {
	return &Resource{
		ID:     ID{Kind: v1alpha1.KindUpstream, Name: name},
		Object: &v1alpha1.Upstream{Spec: v1alpha1.UpstreamSpec{GRPC: &v1alpha1.UpstreamGRPC{Descriptors: c}}},
	}
}

// routePinning returns a Route whose supergraph c pins.
func routePinning(name string, c *v1alpha1.PinnedContent) *Resource {
	return &Resource{
		ID:     ID{Kind: v1alpha1.KindRoute, Name: name},
		Object: &v1alpha1.Route{Spec: v1alpha1.RouteSpec{GraphQL: &v1alpha1.RouteGraphQL{Supergraph: c}}},
	}
}

// policyPinning returns a Policy whose trusted documents c pins.
func policyPinning(name string, c *v1alpha1.PinnedContent) *Resource {
	return &Resource{
		ID:     ID{Kind: v1alpha1.KindPolicy, Name: name},
		Object: &v1alpha1.Policy{},
		Config: &v1alpha1.ValidationGraphQLConfig{TrustedDocuments: c},
	}
}

// TestPins covers every field that pins content, in canonical order of the
// resources, each at the path of its field, and resources that pin nothing.
func TestPins(t *testing.T) {
	sdl, docs, pb := filePin("graphql/super.graphql", "a"), filePin("graphql/docs.json", "b"), &v1alpha1.PinnedContent{Image: "ghcr.io/acme/api:1@sha256:" + strings.Repeat("ab", 32)}
	b := NewBundle([]*Resource{
		routePinning("shop", sdl), policyPinning("trusted", docs), upstreamPinning("orders", pb),
		upstreamPinning("plain", nil), routePinning("plain", nil), policyPinning("plain", nil),
		res(v1alpha1.KindRoute, "bare"), res(v1alpha1.KindUpstream, "bare"), res(v1alpha1.KindPolicy, "bare"), res(v1alpha1.KindGateway, "edge"),
	})
	pins := b.Pins()
	type row struct {
		id    ID
		field PinnedField
		path  string
		c     *v1alpha1.PinnedContent
	}
	var got []row
	for _, p := range pins {
		got = append(got, row{p.Resource.ID, p.Field, p.Path.String(), p.Content})
	}
	want := []row{
		{ID{Kind: v1alpha1.KindUpstream, Name: "orders"}, PinnedDescriptors, "spec.grpc.descriptors", pb},
		{ID{Kind: v1alpha1.KindPolicy, Name: "trusted"}, PinnedTrustedDocuments, "spec.config.trustedDocuments", docs},
		{ID{Kind: v1alpha1.KindRoute, Name: "shop"}, PinnedSupergraph, "spec.graphql.supergraph", sdl},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Pins() = %+v, want %+v", got, want)
	}
	if file, d, ok := pins[2].File(); file != "graphql/super.graphql" || d != revision.Sum([]byte("a")) || !ok || pins[2].Image() != "" {
		t.Errorf("a file pin: File() = %q, %s, %v, Image() = %q", file, d, ok, pins[2].Image())
	}
	if file, d, ok := pins[0].File(); file != "" || !d.IsZero() || ok || pins[0].Image() != pb.Image {
		t.Errorf("an image pin: File() = %q, %s, %v, Image() = %q", file, d, ok, pins[0].Image())
	}
	if _, _, ok := (Pin{Content: &v1alpha1.PinnedContent{File: "a", Digest: "sha256:short"}}).File(); ok {
		t.Error("File() took a digest that stage F refuses")
	}
}

// TestPinnedPaths: every path that pins a file, once and in path order, holds
// the content of its digest, so two paths of one content are two files, and an
// image is none.
func TestPinnedPaths(t *testing.T) {
	a, b := []byte("a"), []byte("b")
	v := &Validated{
		Bundle: NewBundle([]*Resource{
			upstreamPinning("orders", filePin("grpc/orders.pb", "b")), upstreamPinning("copy", filePin("copy/orders.pb", "b")),
			upstreamPinning("again", filePin("grpc/orders.pb", "b")), routePinning("shop", filePin("graphql/super.graphql", "a")),
			policyPinning("trusted", &v1alpha1.PinnedContent{Image: "ghcr.io/acme/docs@sha256:" + strings.Repeat("ab", 32)}),
		}),
		PinnedFiles: []PinnedFile{
			{Digest: revision.Sum(a), Path: "graphql/super.graphql", Data: a}, {Digest: revision.Sum(b), Path: "copy/orders.pb", Data: b},
		},
	}
	var got []string
	for _, f := range v.PinnedPaths() {
		if f.Digest != revision.Sum(f.Data) {
			t.Errorf("%s holds %q under %s", f.Path, f.Data, f.Digest)
		}
		got = append(got, f.Path+"="+string(f.Data))
	}
	if want := []string{"copy/orders.pb=b", "graphql/super.graphql=a", "grpc/orders.pb=b"}; !slices.Equal(got, want) {
		t.Errorf("PinnedPaths() = %q, want %q", got, want)
	}
	if got := (&Validated{Bundle: NewBundle(nil)}).PinnedPaths(); len(got) != 0 {
		t.Errorf("a Bundle that pins nothing has the paths %+v", got)
	}
}

// TestPinnedName: a file is named by its digest, wherever its paths are, and
// an image by its reference without the tag, whose registry may have a port.
func TestPinnedName(t *testing.T) {
	digest := "sha256:" + strings.Repeat("0f", 32)
	for _, tt := range []struct {
		name string
		c    *v1alpha1.PinnedContent
		want string
	}{
		{"nothing", nil, ""},
		{"a file", &v1alpha1.PinnedContent{File: "a/b.pb", Digest: digest}, digest},
		{"an image", &v1alpha1.PinnedContent{Image: "ghcr.io/acme/api@" + digest}, "ghcr.io/acme/api@" + digest},
		{"a tag", &v1alpha1.PinnedContent{Image: "ghcr.io/acme/api:1.2@" + digest}, "ghcr.io/acme/api@" + digest},
		{"a port", &v1alpha1.PinnedContent{Image: "registry.local:5000/api@" + digest}, "registry.local:5000/api@" + digest},
		{"a port and a tag", &v1alpha1.PinnedContent{Image: "registry.local:5000/acme/api:1@" + digest}, "registry.local:5000/acme/api@" + digest},
		{"no digest", &v1alpha1.PinnedContent{Image: "ghcr.io/acme/api:1"}, "ghcr.io/acme/api:1"},
	} {
		if got := PinnedName(tt.c); got != tt.want {
			t.Errorf("%s: PinnedName = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestPinnedValue: the values of pinned content belong to a field and a
// content, whichever resource pins it, and WithPinned leaves the Bundle it
// starts from as it was.
func TestPinnedValue(t *testing.T) {
	c, same, other := filePin("a.pb", "a"), filePin("copy/a.pb", "a"), filePin("b.pb", "b")
	b := NewBundle([]*Resource{upstreamPinning("orders", c)})
	one := b.WithPinned(map[PinnedKey]any{{Field: PinnedDescriptors, Name: PinnedName(c)}: "parsed"})
	two := one.WithPinned(map[PinnedKey]any{{Field: PinnedSupergraph, Name: PinnedName(other)}: "graph"})
	for _, tt := range []struct {
		name  string
		b     *Bundle
		field PinnedField
		c     *v1alpha1.PinnedContent
		want  any
	}{
		{"no value", b, PinnedDescriptors, c, nil},
		{"a value", one, PinnedDescriptors, c, "parsed"},
		{"the same content at another path", one, PinnedDescriptors, same, "parsed"},
		{"another field", one, PinnedSupergraph, c, nil},
		{"other content", one, PinnedDescriptors, other, nil},
		{"no pin", one, PinnedDescriptors, nil, nil},
		{"a value kept", two, PinnedDescriptors, c, "parsed"},
		{"a value added", two, PinnedSupergraph, other, "graph"},
		{"the start unchanged", one, PinnedSupergraph, other, nil},
	} {
		if got, ok := tt.b.PinnedValue(tt.field, tt.c); got != tt.want || ok != (tt.want != nil) {
			t.Errorf("%s: PinnedValue = %v, %v, want %v", tt.name, got, ok, tt.want)
		}
	}
	if r, ok := two.Get(ID{Kind: v1alpha1.KindUpstream, Name: "orders"}); !ok || r != b.Resources()[0] {
		t.Error("WithPinned lost the resources")
	}
	if at := (diag.Path{diag.Field("spec"), diag.Field("grpc"), diag.Field("descriptors")}); two.Pins()[0].Path.String() != at.String() {
		t.Errorf("the pins of the copy are at %s", two.Pins()[0].Path)
	}
}

// TestPinnedValuesLiveWithTheirBundles: a value is found as long as some Bundle
// has it, whatever became of the Bundle it was made for, and no longer.
func TestPinnedValuesLiveWithTheirBundles(t *testing.T) {
	c, other := filePin("a.pb", "a"), filePin("b.pb", "b")
	key, second := PinnedKey{Field: PinnedDescriptors, Name: PinnedName(c)}, PinnedKey{Field: PinnedSupergraph, Name: PinnedName(other)}
	type parsed struct{ text string }
	var values PinnedValues
	if v, ok := values.Get(key); v != nil || ok {
		t.Fatalf("Get before any Bundle = %v, %v", v, ok)
	}
	made := &parsed{"first"}
	first := values.Hold(NewBundle(nil), map[PinnedKey]any{key: made})
	if v, ok := values.Get(key); v != any(made) || !ok {
		t.Errorf("Get = %v, %v, want the value of the Bundle", v, ok)
	}
	if v, ok := values.Get(PinnedKey{Field: PinnedSupergraph, Name: key.Name}); ok {
		t.Errorf("Get of another field = %v", v)
	}
	// A run that read the content beside the first one ends after it.
	next := values.Hold(NewBundle([]*Resource{upstreamPinning("orders", c)}), map[PinnedKey]any{key: &parsed{"late"}, second: "graph"})
	if v, ok := next.PinnedValue(PinnedDescriptors, c); v != any(made) || !ok {
		t.Errorf("the value of a second Bundle = %v, %v, want that of the first", v, ok)
	}
	if v, ok := next.PinnedValue(PinnedSupergraph, other); v != "graph" || !ok {
		t.Errorf("the second value = %v, %v", v, ok)
	}
	// A Bundle made from another one has what that one has.
	next = next.With(upstreamPinning("orders", other))
	runtime.KeepAlive(first)
	runtime.GC()
	if v, ok := values.Get(key); v != any(made) || !ok {
		t.Errorf("Get without the first Bundle = %v, %v, want the value that the second has", v, ok)
	}
	runtime.KeepAlive(next)
	runtime.GC()
	if v, ok := values.Get(key); ok {
		t.Errorf("Get without a Bundle = %v", v)
	}
	last := values.Hold(NewBundle(nil), map[PinnedKey]any{key: made})
	if len(values.values) != 1 {
		t.Errorf("%d contents are remembered, want the one that a Bundle has", len(values.values))
	}
	runtime.KeepAlive(last)
}
