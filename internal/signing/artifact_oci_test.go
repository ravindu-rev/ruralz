// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// Test artifact kinds.
const (
	testArtifactType = "application/vnd.ruralz.test.artifact.v1"
	testCode         = "RZ-CFG-054"
)

// testLayer is one layer to push: its media type, title and bytes.
type testLayer struct {
	mediaType, title string
	data             []byte
}

// pushArtifact pushes an artifact of artifactType with layers and returns
// its manifest's descriptor.
func pushArtifact(ctx context.Context, t *testing.T, r *Repository, artifactType string, layers ...testLayer) Descriptor {
	t.Helper()
	cfg, err := r.PushBlob(ctx, MediaTypeEmpty, []byte(EmptyConfig))
	if err != nil {
		t.Fatal(err)
	}
	m := referrerManifest{SchemaVersion: 2, MediaType: MediaTypeImageManifest, ArtifactType: artifactType, Config: jsonDescriptor(cfg)}
	for _, l := range layers {
		d, err := r.PushBlob(ctx, l.mediaType, l.data)
		if err != nil {
			t.Fatal(err)
		}
		jd := jsonDescriptor(d)
		if l.title != "" {
			jd.Annotations = map[string]string{AnnotationTitle: l.title}
		}
		m.Layers = append(m.Layers, jd)
	}
	content, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	md, err := r.PushManifest(ctx, MediaTypeImageManifest, content, "")
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// signWith signs the manifest m with k and pushes the signature.
func signWith(ctx context.Context, t *testing.T, r *Repository, k *signingtest.Key, m Descriptor) {
	t.Helper()
	st, err := SignatureStatement(m.Digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PushSignature(ctx, r, m, k.Sign(t, st, nil), created); err != nil {
		t.Fatal(err)
	}
}

// TestPullArtifact covers a pull: the layers in manifest order with their
// titles, the verified signatures with their bundles, and the manifest's
// bytes.
func TestPullArtifact(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	r := newRepo(t, s, nil)
	ctx := t.Context()
	k := signingtest.NewKey(t)
	m := pushArtifact(ctx, t, r, testArtifactType,
		testLayer{"application/vnd.ruralz.policy.rego.v1", "a/b.rego", []byte("package a")},
		testLayer{"application/vnd.ruralz.policy.data.v1+json", "data.json", []byte(`{}`)})
	signWith(ctx, t, r, k, m)
	p, err := PullArtifact(ctx, r, Descriptor{Digest: m.Digest}, ArtifactOptions{ArtifactLayout: ArtifactLayout{ArtifactType: testArtifactType}, Code: testCode, Verifier: trustKeys(t, k)})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Layers) != 2 || p.Layers[0].Title != "a/b.rego" || string(p.Layers[0].Data) != "package a" || p.Layers[1].Title != "data.json" {
		t.Errorf("layers %+v", p.Layers)
	}
	if len(p.Signatures) != 1 || len(p.Signatures[0].Bundle) == 0 || p.Unverified != nil {
		t.Errorf("signatures %+v, unverified %v", p.Signatures, p.Unverified)
	}
	descs, err := ParseArtifact(p.Raw, ArtifactLayout{ArtifactType: testArtifactType})
	if err != nil || len(descs) != 2 || descs[0].Title != "a/b.rego" {
		t.Errorf("ParseArtifact(Raw) = %+v, %v", descs, err)
	}
	// The bundle the pull kept verifies again offline.
	if _, err := trustKeys(t, k).VerifyBundle(p.Signatures[0].Bundle, m.Digest); err != nil {
		t.Errorf("VerifyBundle of the kept bundle: %v", err)
	}
	// Without a Verifier nothing is checked.
	if p, err := PullArtifact(ctx, r, Descriptor{Digest: m.Digest}, ArtifactOptions{ArtifactLayout: ArtifactLayout{ArtifactType: testArtifactType}, Code: testCode}); err != nil || len(p.Signatures) != 0 {
		t.Errorf("PullArtifact without a Verifier = %+v, %v", p, err)
	}
}

// TestPullArtifactRefusals covers each refusal: deterministic ones carry
// the caller's code, a registry that cannot answer none.
func TestPullArtifactRefusals(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	r := newRepo(t, s, nil)
	ctx := t.Context()
	k := signingtest.NewKey(t)
	good := pushArtifact(ctx, t, r, testArtifactType, testLayer{"x/y", "t", []byte("layer bytes")})
	signWith(ctx, t, r, k, good)
	unsigned := pushArtifact(ctx, t, r, testArtifactType, testLayer{"x/y", "u", []byte("unsigned")})
	other := pushArtifact(ctx, t, r, "application/vnd.other", testLayer{"x/y", "o", []byte("other")})
	opts := ArtifactOptions{ArtifactLayout: ArtifactLayout{ArtifactType: testArtifactType}, Code: testCode, Verifier: trustKeys(t, k)}
	for _, tt := range []struct {
		name string
		m    Descriptor
		o    ArtifactOptions
		is   error
	}{
		{"unsigned", unsigned, opts, ErrUnsigned},
		{"another artifact type", other, opts, ErrArtifactLayout},
		{"over the size limit", good, ArtifactOptions{ArtifactLayout: ArtifactLayout{ArtifactType: testArtifactType}, Code: testCode, MaxBytes: 3}, ErrTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := PullArtifact(ctx, r, Descriptor{Digest: tt.m.Digest}, tt.o)
			if !errors.Is(err, tt.is) {
				t.Fatalf("PullArtifact = %v, want %v", err, tt.is)
			}
			if code, _ := errcode.CodeOf(err); code != testCode {
				t.Errorf("code %q, want %s", code, testCode)
			}
		})
	}
	// A layer whose bytes do not hash to its digest.
	descs, _ := ParseArtifact(mustManifest(ctx, t, r, good), ArtifactLayout{ArtifactType: testArtifactType})
	s.Tamper(descs[0].Digest.String(), []byte("tampered!!!"))
	if _, err := PullArtifact(ctx, r, Descriptor{Digest: good.Digest}, opts); !errors.Is(err, ErrMismatch) {
		t.Errorf("a tampered layer: %v, want ErrMismatch", err)
	} else if code, _ := errcode.CodeOf(err); code != testCode {
		t.Errorf("code %q", code)
	}
	// A manifest the registry does not hold is the registry's answer.
	missing := Descriptor{Digest: mustDigest(t, "sha256:"+strings.Repeat("f", 64))}
	if _, err := PullArtifact(ctx, r, missing, opts); err == nil {
		t.Error("a missing manifest pulled")
	} else if _, coded := errcode.CodeOf(err); coded {
		t.Errorf("a missing manifest is coded: %v", err)
	}
	// Under warn a signature that does not pass is reported, not refused.
	pk, err := ParsePublicKey(k.PublicKeyPEM(t))
	if err != nil {
		t.Fatal(err)
	}
	warn, err := NewSigstoreVerifier(Policy{Mode: ModeWarn, Keys: []*PublicKey{pk}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := PullArtifact(ctx, r, Descriptor{Digest: unsigned.Digest}, ArtifactOptions{ArtifactLayout: ArtifactLayout{ArtifactType: testArtifactType}, Code: testCode, Verifier: warn})
	if err != nil || !errors.Is(p.Unverified, ErrUnsigned) {
		t.Errorf("under warn: %+v, %v", p, err)
	}
	if _, err := PullArtifact(ctx, r, Descriptor{Digest: good.Digest}, ArtifactOptions{}); err == nil {
		t.Error("PullArtifact without a type and code succeeded")
	}
}

// mustManifest fetches the manifest of m.
func mustManifest(ctx context.Context, t *testing.T, r *Repository, m Descriptor) []byte {
	t.Helper()
	raw, err := r.FetchManifest(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestParseArtifact covers the layout rules.
func TestParseArtifact(t *testing.T) {
	layer := func(mt, digest string, size int64) map[string]any {
		return map[string]any{"mediaType": mt, "digest": digest, "size": size}
	}
	d := "sha256:" + strings.Repeat("a", 64)
	manifest := func(edit func(m map[string]any)) []byte {
		m := map[string]any{
			"schemaVersion": 2, "mediaType": MediaTypeImageManifest, "artifactType": testArtifactType,
			"config": map[string]any{"mediaType": MediaTypeEmpty, "digest": d, "size": 2},
			"layers": []any{layer("x/y", d, 3)},
		}
		edit(m)
		b, _ := json.Marshal(m)
		return b
	}
	if descs, err := ParseArtifact(manifest(func(map[string]any) {}), ArtifactLayout{ArtifactType: testArtifactType}); err != nil || len(descs) != 1 || descs[0].Title != "" {
		t.Fatalf("ParseArtifact = %+v, %v", descs, err)
	}
	for name, edit := range map[string]func(m map[string]any){
		"another type": func(m map[string]any) { m["artifactType"] = "x" },
		"a config": func(m map[string]any) {
			m["config"] = map[string]any{"mediaType": "application/json", "digest": d, "size": 2}
		},
		"no layer":        func(m map[string]any) { m["layers"] = []any{} },
		"no media type":   func(m map[string]any) { m["layers"] = []any{layer("", d, 3)} },
		"a bad digest":    func(m map[string]any) { m["layers"] = []any{layer("x/y", "sha256:xyz", 3)} },
		"a zero size":     func(m map[string]any) { m["layers"] = []any{layer("x/y", d, 0)} },
		"an index":        func(m map[string]any) { m["mediaType"] = "application/vnd.oci.image.index.v1+json" },
		"too many layers": func(m map[string]any) { m["layers"] = make([]any, maxArtifactLayers+1) },
	} {
		if _, err := ParseArtifact(manifest(edit), ArtifactLayout{ArtifactType: testArtifactType}); !errors.Is(err, ErrArtifactLayout) {
			t.Errorf("%s: ParseArtifact = %v, want ErrArtifactLayout", name, err)
		}
	}
	if _, err := ParseArtifact([]byte("{"), ArtifactLayout{ArtifactType: testArtifactType}); !errors.Is(err, ErrArtifactLayout) {
		t.Errorf("not JSON: %v", err)
	}

	// A kind with a config of its own and exactly one layer of one media
	// type, the Plugin artifact's shape.
	one := ArtifactLayout{ArtifactType: testArtifactType, ConfigMediaType: "x/config", LayerMediaType: "x/y", Layers: 1}
	withConfig := func(m map[string]any) { m["config"] = map[string]any{"mediaType": "x/config", "digest": d, "size": 5} }
	if descs, err := ParseArtifact(manifest(withConfig), one); err != nil || len(descs) != 1 {
		t.Fatalf("ParseArtifact(one layer over a config) = %+v, %v", descs, err)
	}
	for name, edit := range map[string]func(m map[string]any){
		"the empty config": func(map[string]any) {},
		"another config":   func(m map[string]any) { m["config"] = map[string]any{"mediaType": "x/other", "digest": d, "size": 5} },
		"a config bad digest": func(m map[string]any) {
			m["config"] = map[string]any{"mediaType": "x/config", "digest": "sha256:z", "size": 5}
		},
		"a config of size 0": func(m map[string]any) { m["config"] = map[string]any{"mediaType": "x/config", "digest": d, "size": 0} },
		"two layers":         func(m map[string]any) { withConfig(m); m["layers"] = []any{layer("x/y", d, 3), layer("x/y", d, 3)} },
		"another layer type": func(m map[string]any) { withConfig(m); m["layers"] = []any{layer("x/z", d, 3)} },
	} {
		if _, err := ParseArtifact(manifest(edit), one); !errors.Is(err, ErrArtifactLayout) {
			t.Errorf("%s: ParseArtifact = %v, want ErrArtifactLayout", name, err)
		}
	}
}

// TestPullArtifactCodes: layers past MaxBytes carry SizeCode and are
// refused before any layer is fetched, a signature that does not pass
// carries SignatureCode, and a layout of another kind Code.
func TestPullArtifactCodes(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	r := newRepo(t, s, nil)
	ctx := t.Context()
	m := pushArtifact(ctx, t, r, testArtifactType, testLayer{mediaType: "x/y", data: []byte("hello")})
	base := ArtifactOptions{ArtifactLayout: ArtifactLayout{ArtifactType: testArtifactType}, Code: "RZ-CFG-028", SignatureCode: "RZ-CFG-033", SizeCode: "RZ-CFG-048"}
	big := base
	big.MaxBytes = 3
	if _, err := PullArtifact(ctx, r, Descriptor{Digest: m.Digest}, big); !errors.Is(err, ErrTooLarge) || !hasCode(err, "RZ-CFG-048") {
		t.Errorf("past MaxBytes: %v, want RZ-CFG-048", err)
	}
	signed := base
	signed.Verifier = trustKeys(t, signingtest.NewKey(t))
	if _, err := PullArtifact(ctx, r, Descriptor{Digest: m.Digest}, signed); !errors.Is(err, ErrUnsigned) || !hasCode(err, "RZ-CFG-033") {
		t.Errorf("unsigned: %v, want RZ-CFG-033", err)
	}
	other := base
	other.LayerMediaType = "x/z"
	if _, err := PullArtifact(ctx, r, Descriptor{Digest: m.Digest}, other); !errors.Is(err, ErrArtifactLayout) || !hasCode(err, "RZ-CFG-028") {
		t.Errorf("another layout: %v, want RZ-CFG-028", err)
	}
}

// restate pushes the manifest of m again with sizes as the sizes that its
// layers state, and returns its descriptor.
func restate(ctx context.Context, t *testing.T, r *Repository, m Descriptor, sizes ...int64) Descriptor {
	t.Helper()
	var doc referrerManifest
	if err := json.Unmarshal(mustManifest(ctx, t, r, m), &doc); err != nil {
		t.Fatal(err)
	}
	for i, size := range sizes {
		doc.Layers[i].Size = size
	}
	content, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	md, err := r.PushManifest(ctx, MediaTypeImageManifest, content, "")
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// TestPullArtifactStatedSizes holds the sizes that an artifact's layers state
// against MaxBytes together, whatever they are: layers that hold as many bytes
// as the limit pass, and layers that state more are refused before any of them
// is fetched, also when the sum of their sizes passes the range of an int64.
func TestPullArtifactStatedSizes(t *testing.T) {
	s := ociregistry.Start(t, ociregistry.Options{})
	r := newRepo(t, s, nil)
	ctx := t.Context()
	good := pushArtifact(ctx, t, r, testArtifactType, testLayer{"x/y", "a", []byte("a")}, testLayer{"x/y", "b", []byte("bc")}, testLayer{"x/y", "c", []byte("def")})
	for _, tt := range []struct {
		name  string
		sizes []int64 // what the three layers state, nil for what they hold
		limit int64
		ok    bool
	}{
		{name: "as many bytes as the limit", limit: 6, ok: true},
		{name: "one byte more than the limit", limit: 5},
		{name: "one byte more than the limit of every artifact", sizes: []int64{1, 2, MaxArtifactBytes - 2}},
		{name: "the largest size after a layer that fits", sizes: []int64{1, math.MaxInt64, 3}},
		{name: "sizes whose sum in an int64 is 0", sizes: []int64{2, math.MaxInt64, math.MaxInt64}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := restate(ctx, t, r, good, tt.sizes...)
			before := len(s.Requests())
			p, err := PullArtifact(ctx, r, Descriptor{Digest: m.Digest}, ArtifactOptions{
				ArtifactLayout: ArtifactLayout{ArtifactType: testArtifactType}, Code: testCode, SizeCode: "RZ-CFG-048", MaxBytes: tt.limit,
			})
			if tt.ok {
				if err != nil || len(p.Layers) != 3 {
					t.Errorf("PullArtifact = %+v, %v, want the three layers", p, err)
				}
				return
			}
			if !errors.Is(err, ErrTooLarge) || !hasCode(err, "RZ-CFG-048") {
				t.Errorf("PullArtifact = %v, want ErrTooLarge as RZ-CFG-048", err)
			}
			for _, q := range s.Requests()[before:] {
				if strings.Contains(q.Path, "/blobs/") {
					t.Errorf("the pull asked for %s", q.Path)
				}
			}
		})
	}
}

// pushImage pushes an OCI image manifest without an artifact type over the
// config of an image, as common tools write one, and returns its descriptor.
func pushImage(ctx context.Context, t *testing.T, r *Repository, layers ...testLayer) Descriptor {
	t.Helper()
	cfg, err := r.PushBlob(ctx, "application/vnd.oci.image.config.v1+json", []byte(`{"architecture":"unknown"}`))
	if err != nil {
		t.Fatal(err)
	}
	m := referrerManifest{SchemaVersion: 2, MediaType: MediaTypeImageManifest, Config: jsonDescriptor(cfg)}
	for _, l := range layers {
		d, err := r.PushBlob(ctx, l.mediaType, l.data)
		if err != nil {
			t.Fatal(err)
		}
		m.Layers = append(m.Layers, jsonDescriptor(d))
	}
	content, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	md, err := r.PushManifest(ctx, MediaTypeImageManifest, content, "")
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// TestPullPinnedImage covers the image that a Bundle pins by digest: an OCI
// image manifest with exactly one layer, whatever its artifact type, config
// and media types, whose bytes are the content; bytes that do not hash to
// their digest are RZ-CFG-027 and every other failure of the image is
// RZ-CFG-063, while a registry that does not answer carries no code.
func TestPullPinnedImage(t *testing.T) {
	ctx := t.Context()
	k := signingtest.NewKey(t)
	sdl := testLayer{"text/plain", "", []byte("type Query { a: Int }")}
	down := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/blobs/") {
			return false
		}
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	artifact := func(t *testing.T, r *Repository) Descriptor {
		return pushArtifact(ctx, t, r, "application/vnd.acme.supergraph", sdl)
	}
	for _, tt := range []struct {
		name     string
		push     func(t *testing.T, r *Repository) Descriptor
		unsigned bool
		change   func(s *ociregistry.Server, m Descriptor)
		want     string
		code     string
		is       error
	}{
		{name: "an image", push: func(t *testing.T, r *Repository) Descriptor { return pushImage(ctx, t, r, sdl) }, want: string(sdl.data)},
		{name: "an artifact", push: artifact, want: string(sdl.data)},
		{name: "empty content", push: func(t *testing.T, r *Repository) Descriptor {
			return pushImage(ctx, t, r, testLayer{"x/y", "", nil})
		}},
		{name: "two layers", push: func(t *testing.T, r *Repository) Descriptor {
			return pushImage(ctx, t, r, sdl, testLayer{"x/y", "", []byte("more")})
		}, code: hub.CodePinnedContent, is: ErrArtifactLayout},
		{name: "no layer", push: func(t *testing.T, r *Repository) Descriptor { return pushImage(ctx, t, r) }, code: hub.CodePinnedContent, is: ErrArtifactLayout},
		{name: "an index", push: func(t *testing.T, r *Repository) Descriptor {
			const index = "application/vnd.oci.image.index.v1+json"
			d, err := r.PushManifest(ctx, index, []byte(`{"schemaVersion":2,"mediaType":"`+index+`","manifests":[]}`), "")
			if err != nil {
				t.Fatal(err)
			}
			return d
		}, code: hub.CodePinnedContent, is: ErrArtifactLayout},
		{name: "unsigned", push: artifact, unsigned: true, code: hub.CodePinnedContent, is: ErrUnsigned},
		{name: "a tampered layer", push: artifact, change: func(s *ociregistry.Server, _ Descriptor) {
			s.Tamper(revision.Sum(sdl.data).String(), []byte("type Query { b: Int }"))
		}, code: hub.CodePinnedDigest, is: ErrMismatch},
		{name: "a tampered manifest", push: artifact, change: func(s *ociregistry.Server, m Descriptor) {
			s.Tamper(m.Digest.String(), []byte(`{}`))
		}, code: hub.CodePinnedDigest, is: ErrMismatch},
		{name: "a registry that stops answering", push: artifact, change: func(s *ociregistry.Server, _ Descriptor) { s.Intercept(down) }, is: ErrUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := ociregistry.Start(t, ociregistry.Options{}) //nolint:contextcheck // the registry serves on the test's context.
			r := newRepo(t, s, nil)
			m := tt.push(t, r)
			if !tt.unsigned {
				signWith(ctx, t, r, k, m)
			}
			o := PinnedImageOptions(trustKeys(t, k), MaxArtifactBytes)
			if tt.change != nil {
				tt.change(s, m)
				if errors.Is(tt.is, ErrUnavailable) {
					o = PinnedImageOptions(nil, MaxArtifactBytes)
				}
			}
			p, err := PullArtifact(ctx, r, Descriptor{Digest: m.Digest}, o)
			if tt.is != nil {
				code, coded := errcode.CodeOf(err)
				if !errors.Is(err, tt.is) || code != tt.code || coded != (tt.code != "") {
					t.Fatalf("PullArtifact = %+v, %v, want %s %v", p, err, tt.code, tt.is)
				}
				return
			}
			if err != nil || len(p.Layers) != 1 || string(p.Layers[0].Data) != tt.want {
				t.Fatalf("PullArtifact = %+v, %v, want %q", p, err, tt.want)
			}
		})
	}
}

// TestPinnedImageLimit covers what the source limit leaves for a pinned image:
// one that fits is pulled, and more bytes are RZ-CFG-001 before any of them is
// fetched. With no room left only empty content passes. A larger source limit
// leaves the 64 MiB of every pull in force, RZ-CFG-063.
func TestPinnedImageLimit(t *testing.T) {
	ctx := t.Context()
	s := ociregistry.Start(t, ociregistry.Options{})
	r := newRepo(t, s, nil)
	five := pushImage(ctx, t, r, testLayer{"x/y", "", []byte("hello")})
	empty := pushImage(ctx, t, r, testLayer{"x/y", "", nil})
	// stated returns an image whose manifest states size bytes of content.
	stated := func(size int64) Descriptor {
		content, err := json.Marshal(referrerManifest{
			SchemaVersion: 2, MediaType: MediaTypeImageManifest, Config: ociDescriptor{MediaType: MediaTypeEmpty, Digest: revision.Sum([]byte("{}")).String(), Size: 2},
			Layers: []ociDescriptor{{MediaType: "x/y", Digest: revision.Sum([]byte("large")).String(), Size: size}},
		})
		if err != nil {
			t.Fatal(err)
		}
		d, err := r.PushManifest(ctx, MediaTypeImageManifest, content, "")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	var blobs atomic.Int32
	s.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			blobs.Add(1)
		}
		return false
	})
	for _, tt := range []struct {
		name  string
		image Descriptor
		limit int64
		want  string
		code  string
	}{
		{name: "as many bytes as are left", image: five, limit: 5, want: "hello"},
		{name: "one byte more", image: five, limit: 4, code: hub.CodePinnedLimit},
		{name: "nothing left", image: five, limit: 0, code: hub.CodePinnedLimit},
		{name: "less than nothing left", image: five, limit: -1, code: hub.CodePinnedLimit},
		{name: "empty content with nothing left", image: empty, limit: 0},
		{name: "more than a pull takes", image: stated(MaxArtifactBytes + 1), limit: MaxArtifactBytes, code: hub.CodePinnedLimit},
		{name: "more than a pull takes under a larger limit", image: stated(MaxArtifactBytes + 1), limit: MaxArtifactBytes + 1, code: hub.CodePinnedContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := blobs.Load()
			p, err := PullArtifact(ctx, r, Descriptor{Digest: tt.image.Digest}, PinnedImageOptions(nil, tt.limit))
			if tt.code != "" {
				if !errors.Is(err, ErrTooLarge) || !hasCode(err, tt.code) || blobs.Load() != before {
					t.Errorf("PullArtifact = %+v, %v after %d fetches of content, want %s before any", p, err, blobs.Load()-before, tt.code)
				}
				return
			}
			if err != nil || string(p.Layers[0].Data) != tt.want {
				t.Errorf("PullArtifact = %+v, %v, want %q", p, err, tt.want)
			}
		})
	}
}

// hasCode reports whether err carries code.
func hasCode(err error, code string) bool {
	c, ok := errcode.CodeOf(err)
	return ok && c == code
}
