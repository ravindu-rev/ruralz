// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// Tests of OCI Revisions (docs/architecture/08-security-and-identity.md
// "Signed Revisions and Plugin artifacts"): the layout a Node accepts and
// the pull that checks the signature before it reads any content.

// revisionManifest returns an OCI Revision's manifest of layer, edited by
// edit when set.
func revisionManifest(t *testing.T, cfg, layer Descriptor, edit func(*referrerManifest)) []byte {
	t.Helper()
	m := referrerManifest{
		SchemaVersion: 2, MediaType: MediaTypeImageManifest, ArtifactType: ArtifactTypeRevision,
		Config: jsonDescriptor(cfg), Layers: []ociDescriptor{jsonDescriptor(layer)},
		Annotations: map[string]string{"org.opencontainers.image.created": "2026-12-18T00:00:00Z"},
	}
	if edit != nil {
		edit(&m)
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// pushRevision pushes content as an OCI Revision tagged tag, its manifest
// edited by edit, and returns the manifest's descriptor.
func pushRevision(ctx context.Context, t *testing.T, r *Repository, tag string, content []byte, edit func(*referrerManifest)) Descriptor {
	t.Helper()
	cfg, err := r.PushBlob(ctx, MediaTypeEmpty, []byte(EmptyConfig))
	if err != nil {
		t.Fatal(err)
	}
	layer, err := r.PushBlob(ctx, MediaTypeCanonical, content)
	if err != nil {
		t.Fatal(err)
	}
	md, err := r.PushManifest(ctx, MediaTypeImageManifest, revisionManifest(t, cfg, layer, edit), tag)
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// signRevision pushes k's signature of md binding env and seq.
func signRevision(ctx context.Context, t *testing.T, r *Repository, k *signingtest.Key, md Descriptor, env string, seq uint64) {
	t.Helper()
	b := k.Sign(t, mustStatement(t, md.Digest, RevisionAnnotations(env, seq)), nil)
	if _, err := PushSignature(ctx, r, md, b, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
}

// pinnedLayer returns the layer of the file at path that holds content.
func pinnedLayer(path, content string) ociDescriptor {
	return ociDescriptor{MediaType: MediaTypePinned, Digest: revision.Sum([]byte(content)).String(), Size: int64(len(content)), Annotations: map[string]string{AnnotationTitle: path}}
}

// inOrder returns layers in the order of their digests.
func inOrder(layers ...ociDescriptor) []ociDescriptor {
	return slices.SortedFunc(slices.Values(layers), func(a, b ociDescriptor) int { return strings.Compare(a.Digest, b.Digest) })
}

func TestRevisionLayers(t *testing.T) {
	cfg := Descriptor{MediaType: MediaTypeEmpty, Digest: revision.Sum([]byte(EmptyConfig)), Size: 2}
	content := []byte(`{"format":"ruralz.canonical.v1"}`)
	layer := Descriptor{MediaType: MediaTypeCanonical, Digest: revision.Sum(content), Size: int64(len(content))}
	files := inOrder(pinnedLayer("a.pb", "a"), pinnedLayer("b.pb", "b"), pinnedLayer("empty", ""))
	with := func(add ...ociDescriptor) func(*referrerManifest) {
		return func(m *referrerManifest) { m.Layers = append(m.Layers, add...) }
	}
	changed := func(edit func(*ociDescriptor)) []ociDescriptor {
		out := slices.Clone(files)
		edit(&out[1])
		return out
	}
	tests := []struct {
		name  string
		edit  func(*referrerManifest)
		raw   []byte // replaces the manifest when set
		files []ociDescriptor
		want  string // "" accepts
	}{
		{name: "an OCI Revision"},
		{name: "pinned files", edit: with(files...), files: files},
		{name: "a file without a title", edit: with(ociDescriptor{MediaType: MediaTypePinned, Digest: files[0].Digest, Size: 1}), files: []ociDescriptor{{MediaType: MediaTypePinned, Digest: files[0].Digest, Size: 1}}},
		{name: "files out of order", edit: with(files[1], files[0]), want: "layer 2, " + files[0].Digest + ", does not follow " + files[1].Digest},
		{name: "a file twice", edit: with(files[0], files[0]), want: "in the order of the digests"},
		{name: "a second canonical layer", edit: with(jsonDescriptor(layer)), want: `layer 1 media type "` + MediaTypeCanonical + `", want ` + MediaTypePinned},
		{name: "a file of another media type", edit: with(changed(func(d *ociDescriptor) { d.MediaType = "application/json" })...), want: `layer 2 media type "application/json"`},
		{name: "a file digest of another algorithm", edit: with(changed(func(d *ociDescriptor) { d.Digest = "sha512:00" })...), want: "layer 2 digest"},
		{name: "a file of negative size", edit: with(changed(func(d *ociDescriptor) { d.Size = -1 })...), want: "layer 2 size -1"},
		{name: "a file before the content", edit: func(m *referrerManifest) { m.Layers = append(slices.Clone(files[:1]), m.Layers...) }, want: `layer media type "` + MediaTypePinned + `"`},
		{name: "not JSON", raw: []byte("not json"), want: "not JSON"},
		{name: "an index", edit: func(m *referrerManifest) { m.MediaType = "application/vnd.oci.image.index.v1+json" }, want: "want an OCI image manifest"},
		{name: "schema version 1", edit: func(m *referrerManifest) { m.SchemaVersion = 1 }, want: "schema version 1"},
		{name: "another artifact type", edit: func(m *referrerManifest) { m.ArtifactType = "application/vnd.ruralz.plugin.v1" }, want: `artifact type "application/vnd.ruralz.plugin.v1"`},
		{name: "no artifact type", edit: func(m *referrerManifest) { m.ArtifactType = "" }, want: `artifact type ""`},
		{name: "a config", edit: func(m *referrerManifest) { m.Config.MediaType = "application/vnd.oci.image.config.v1+json" }, want: "want the OCI empty config"},
		{name: "no layer", edit: func(m *referrerManifest) { m.Layers = nil }, want: "no layer"},
		{name: "another layer media type", edit: func(m *referrerManifest) { m.Layers[0].MediaType = "application/json" }, want: `layer media type "application/json"`},
		{name: "a layer digest of another algorithm", edit: func(m *referrerManifest) { m.Layers[0].Digest = "sha512:00" }, want: "layer digest"},
		{name: "an empty layer", edit: func(m *referrerManifest) { m.Layers[0].Size = 0 }, want: "layer size 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := tt.raw
			if raw == nil {
				raw = revisionManifest(t, cfg, layer, tt.edit)
			}
			got, pins, err := RevisionLayers(raw)
			if tt.want == "" {
				if err != nil || got.Digest != layer.Digest || got.Size != layer.Size || got.MediaType != MediaTypeCanonical {
					t.Fatalf("RevisionLayers = %+v, %v, want the layer", got, err)
				}
				if len(pins) != len(tt.files) {
					t.Fatalf("RevisionLayers has the files %+v, want %+v", pins, tt.files)
				}
				for i, f := range pins {
					if want := tt.files[i]; f.Digest.String() != want.Digest || f.Size != want.Size || f.Title != want.Annotations[AnnotationTitle] || f.MediaType != MediaTypePinned {
						t.Errorf("file %d = %+v, want %+v", i, f, want)
					}
				}
				return
			}
			code, _ := errcode.CodeOf(err)
			if !errors.Is(err, ErrLayout) || code != CodeRevision || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("RevisionLayers = %v, want RZ-CFG-027 ErrLayout containing %q", err, tt.want)
			}
		})
	}
}

func TestPullRevision(t *testing.T) {
	ctx := t.Context()
	s := ociregistry.Start(t, ociregistry.Options{})
	r := newRepo(t, s, nil)
	k := signingtest.NewKey(t)
	v := trustKeys(t, k)
	content := []byte(`{"format":"ruralz.canonical.v1","resources":[]}`)
	signed := pushRevision(ctx, t, r, "prod", content, nil)
	signRevision(ctx, t, r, k, signed, "prod", 3)

	t.Run("signed and bound", func(t *testing.T) {
		p, err := PullRevision(ctx, r, signed, PullOptions{Verifier: v, Environment: "prod"})
		if err != nil {
			t.Fatal(err)
		}
		if string(p.Content) != string(content) || p.Revision != revision.Sum(content) || p.Manifest.Digest != signed.Digest {
			t.Fatalf("PulledRevision = %+v", p)
		}
		if p.Binding == nil || p.Binding.Sequence != 3 || p.Binding.Environment != "prod" {
			t.Fatalf("Binding = %+v", p.Binding)
		}
	})
	t.Run("at the mark on the same manifest", func(t *testing.T) {
		p, err := PullRevision(ctx, r, signed, PullOptions{Verifier: v, Environment: "prod", Mark: Mark{Sequence: 3, Manifest: signed.Digest}})
		if err != nil || p.Binding.Sequence != 3 {
			t.Fatalf("PullRevision = %+v, %v", p, err)
		}
	})
	t.Run("without a verifier", func(t *testing.T) {
		p, err := PullRevision(ctx, r, signed, PullOptions{})
		if err != nil || p.Binding != nil || string(p.Content) != string(content) {
			t.Fatalf("PullRevision = %+v, %v", p, err)
		}
	})
	t.Run("whatever Environment it is signed for", func(t *testing.T) {
		p, err := PullRevision(ctx, r, signed, PullOptions{Verifier: v, AnyEnvironment: true})
		if err != nil || p.Binding != nil || string(p.Content) != string(content) {
			t.Fatalf("PullRevision = %+v, %v", p, err)
		}
		if b := Bindings(p.Signatures); len(b) != 1 || b[0].Environment != "prod" || b[0].Sequence != 3 {
			t.Fatalf("the signatures bind %+v, want prod at 3", b)
		}
	})
	refusals := []struct {
		name string
		m    func(t *testing.T) Descriptor
		o    PullOptions
		code string
		is   error
	}{
		{
			name: "unsigned", code: CodeSignature, is: ErrUnsigned, o: PullOptions{Verifier: v, Environment: "prod"},
			m: func(t *testing.T) Descriptor {
				return pushRevision(ctx, t, r, "unsigned", []byte(`{"format":"ruralz.canonical.v1","n":2}`), nil)
			},
		},
		{
			name: "unsigned, whatever the Environment", code: CodeSignature, is: ErrUnsigned, o: PullOptions{Verifier: v, AnyEnvironment: true},
			m: func(t *testing.T) Descriptor {
				return pushRevision(ctx, t, r, "unsigned", []byte(`{"format":"ruralz.canonical.v1","n":2}`), nil)
			},
		},
		{
			name: "under another key", code: CodeSignature, is: ErrUnsigned, o: PullOptions{Verifier: trustKeys(t, signingtest.NewKey(t)), Environment: "prod"},
			m: func(*testing.T) Descriptor { return signed },
		},
		{
			name: "another Environment", code: CodeSignature, is: ErrEnvironment, o: PullOptions{Verifier: v, Environment: "staging"},
			m: func(*testing.T) Descriptor { return signed },
		},
		{
			name: "below the mark", code: CodeSignature, is: ErrSequence,
			o: PullOptions{Verifier: v, Environment: "prod", Mark: Mark{Sequence: 4, Manifest: revision.Sum([]byte("newer"))}},
			m: func(*testing.T) Descriptor { return signed },
		},
		{
			name: "at the mark on another manifest", code: CodeSignature, is: ErrSequence,
			o: PullOptions{Verifier: v, Environment: "prod", Mark: Mark{Sequence: 3, Manifest: revision.Sum([]byte("raced"))}},
			m: func(*testing.T) Descriptor { return signed },
		},
		{
			name: "another layout", code: CodeRevision, is: ErrLayout, o: PullOptions{Verifier: v, Environment: "prod"},
			m: func(t *testing.T) Descriptor {
				return pushRevision(ctx, t, r, "plugin", []byte("wasm"), func(m *referrerManifest) { m.ArtifactType = "application/vnd.ruralz.plugin.v1" })
			},
		},
		{
			name: "content past its limit", code: CodeRevision, is: ErrTooLarge,
			o: PullOptions{Verifier: v, Environment: "prod", MaxContentBytes: int64(len(content)) - 1},
			m: func(*testing.T) Descriptor { return signed },
		},
	}
	for _, tt := range refusals {
		t.Run(tt.name, func(t *testing.T) {
			p, err := PullRevision(ctx, r, tt.m(t), tt.o)
			code, _ := errcode.CodeOf(err)
			if !errors.Is(err, tt.is) || code != tt.code {
				t.Fatalf("PullRevision = %+v, %v, want %s %v", p, err, tt.code, tt.is)
			}
		})
	}
	t.Run("a manifest the registry does not hold", func(t *testing.T) {
		_, err := PullRevision(ctx, r, Descriptor{Digest: revision.Sum([]byte("gone"))}, PullOptions{Verifier: v, Environment: "prod"})
		if code, ok := errcode.CodeOf(err); !errors.Is(err, ErrNotFound) || ok {
			t.Fatalf("PullRevision = %v (code %q), want ErrNotFound without a code", err, code)
		}
	})
}

// pinning returns the canonical content of Upstreams that pin files, each a
// path and what it holds.
func pinning(files ...[2]string) []byte {
	var rs []string
	for i, f := range files {
		rs = append(rs, `{"kind":"Upstream","metadata":{"name":"u`+string(rune('a'+i))+`"},"spec":{"grpc":{"descriptors":{"digest":"`+revision.Sum([]byte(f[1])).String()+`","file":"`+f[0]+`"}}}}`)
	}
	return []byte(`{"format":"ruralz.canonical.v1","resources":[` + strings.Join(rs, ",") + `]}`)
}

// blobGets returns the digests of the blobs that s served, sorted.
func blobGets(s *ociregistry.Server) []string {
	var out []string
	for _, r := range s.Requests() {
		if _, digest, ok := strings.Cut(r.Path, "/blobs/"); ok && r.Method == http.MethodGet {
			out = append(out, digest)
		}
	}
	slices.Sort(out)
	return out
}

// TestPullRevisionFiles covers the files a Revision pins, which travel as
// further layers under the one signature: each is fetched once, by the digest
// that is its pin, and only when the content pins it; a pin without its layer
// is left to the pipeline, which reports it at the pin.
func TestPullRevisionFiles(t *testing.T) {
	ctx := t.Context()
	k := signingtest.NewKey(t)
	v := trustKeys(t, k)
	files := [][2]string{{"z/api.pb", "api"}, {"a/api.pb", "api"}, {"docs.json", "{}"}, {"empty.pb", ""}, {"b.pb", "b"}, {"c.pb", "c"}, {"d.pb", "d"}}
	content := pinning(files...)
	layers := inOrder(pinnedLayer("a/api.pb", "api"), pinnedLayer("docs.json", "{}"), pinnedLayer("empty.pb", ""), pinnedLayer("b.pb", "b"), pinnedLayer("c.pb", "c"), pinnedLayer("d.pb", "d"))
	total := int64(len(content) + len("api") + len("{}") + 3)
	push := func(t *testing.T, r *Repository, content []byte, layers []ociDescriptor) Descriptor {
		t.Helper()
		for _, f := range files {
			if _, err := r.PushBlob(ctx, MediaTypePinned, []byte(f[1])); err != nil {
				t.Fatal(err)
			}
		}
		m := pushRevision(ctx, t, r, "prod", content, func(m *referrerManifest) { m.Layers = append(m.Layers, layers...) })
		signRevision(ctx, t, r, k, m, "prod", 1)
		return m
	}
	start := func(t *testing.T) (*ociregistry.Server, *Repository) {
		s := ociregistry.Start(t, ociregistry.Options{})
		return s, newRepo(t, s, nil)
	}
	opts := PullOptions{Verifier: v, Environment: "prod", MaxContentBytes: total}

	t.Run("beside the content", func(t *testing.T) {
		s, r := start(t)
		p, err := PullRevision(ctx, r, push(t, r, content, layers), opts)
		if err != nil {
			t.Fatal(err)
		}
		var got, want []string
		for _, f := range p.Files {
			got = append(got, f.Digest.String()+" "+f.Path+" "+string(f.Data))
		}
		held := map[string]string{"a/api.pb": "api", "docs.json": "{}", "empty.pb": "", "b.pb": "b", "c.pb": "c", "d.pb": "d"}
		for _, l := range layers {
			path := l.Annotations[AnnotationTitle]
			want = append(want, l.Digest+" "+path+" "+held[path])
		}
		if !slices.Equal(got, want) || string(p.Content) != string(content) {
			t.Errorf("Files = %q, want %q", got, want)
		}
		digests := []string{revision.Sum(content).String()}
		for _, l := range layers {
			digests = append(digests, l.Digest)
		}
		gets := slices.DeleteFunc(blobGets(s), func(d string) bool { return !slices.Contains(digests, d) })
		if slices.Sort(digests); !slices.Equal(gets, digests) {
			t.Errorf("fetched the layers %q, want each once: %q", gets, digests)
		}
		data, err := p.Pinned().Read(ctx, "z/api.pb", revision.Sum([]byte("api")), 64)
		if string(data) != "api" || err != nil {
			t.Errorf("Pinned().Read = %q, %v", data, err)
		}
	})
	t.Run("a pin without its layer", func(t *testing.T) {
		_, r := start(t)
		p, err := PullRevision(ctx, r, push(t, r, content, layers[1:]), opts)
		if err != nil || len(p.Files) != len(layers)-1 {
			t.Fatalf("PullRevision = %+v, %v", p, err)
		}
		_, err = p.Pinned().Read(ctx, "f", mustDigest(t, layers[0].Digest), 64)
		if got := pinned.Describe("f", err); !hasCode(err, hub.CodePinnedContent) || got != "f has no layer in the OCI Revision" {
			t.Errorf("Pinned().Read = %v", err)
		}
	})
	outage := func(digest string) func(w http.ResponseWriter, r *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/blobs/"+digest) || r.Method != http.MethodGet {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
	}
	for _, tt := range []struct {
		name    string
		content []byte
		layers  []ociDescriptor
		limit   int64
		tamper  bool
		outage  bool
		verify  *SigstoreVerifier
		is      error
		code    string
		text    string
	}{
		{name: "a layer that nothing pins", content: pinning(files[2:]...), layers: layers, is: ErrLayout, code: CodeRevision, text: "is no file that the Revision pins"},
		{name: "a layer beside content without pins", content: []byte(`{"format":"ruralz.canonical.v1","resources":[]}`), layers: layers[:1], is: ErrLayout, code: CodeRevision, text: "layer 1, " + layers[0].Digest},
		{name: "a tampered layer", content: content, layers: layers, tamper: true, is: ErrMismatch, code: CodeRevision, text: `pinned file "docs.json"`},
		{name: "past the limit together", content: content, layers: layers, limit: total - 1, is: ErrTooLarge, code: CodeRevision, text: "the Revision and the files it pins hold more than"},
		{name: "a registry that stops answering", content: content, layers: layers, outage: true, is: ErrUnavailable, text: `pinned file "docs.json"`},
		{name: "under another key", content: content, layers: layers, verify: trustKeys(t, signingtest.NewKey(t)), is: ErrUnsigned, code: CodeSignature},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, r := start(t)
			m := push(t, r, tt.content, tt.layers)
			o := opts
			if tt.limit > 0 {
				o.MaxContentBytes = tt.limit
			}
			if tt.verify != nil {
				o.Verifier = tt.verify
			}
			docs := revision.Sum([]byte("{}")).String()
			if tt.tamper {
				s.Tamper(docs, []byte("[]"))
			}
			if tt.outage {
				s.Intercept(outage(docs))
			}
			p, err := PullRevision(ctx, r, m, o)
			code, coded := errcode.CodeOf(err)
			if p != nil || !errors.Is(err, tt.is) || code != tt.code || coded != (tt.code != "") || !strings.Contains(err.Error(), tt.text) {
				t.Fatalf("PullRevision = %+v, %v, want %s %v %q", p, err, tt.code, tt.is, tt.text)
			}
			if tt.limit > 0 || tt.verify != nil {
				for _, d := range blobGets(s) {
					if d == revision.Sum(tt.content).String() || d == docs {
						t.Errorf("the layer %s was fetched", d)
					}
				}
			}
		})
	}
}
