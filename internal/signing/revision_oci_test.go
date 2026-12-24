// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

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

func TestRevisionLayer(t *testing.T) {
	cfg := Descriptor{MediaType: MediaTypeEmpty, Digest: revision.Sum([]byte(EmptyConfig)), Size: 2}
	content := []byte(`{"format":"ruralz.canonical.v1"}`)
	layer := Descriptor{MediaType: MediaTypeCanonical, Digest: revision.Sum(content), Size: int64(len(content))}
	tests := []struct {
		name string
		edit func(*referrerManifest)
		raw  []byte // replaces the manifest when set
		want string // "" accepts
	}{
		{name: "an OCI Revision"},
		{name: "not JSON", raw: []byte("not json"), want: "not JSON"},
		{name: "an index", edit: func(m *referrerManifest) { m.MediaType = "application/vnd.oci.image.index.v1+json" }, want: "want an OCI image manifest"},
		{name: "schema version 1", edit: func(m *referrerManifest) { m.SchemaVersion = 1 }, want: "schema version 1"},
		{name: "another artifact type", edit: func(m *referrerManifest) { m.ArtifactType = "application/vnd.ruralz.plugin.v1" }, want: `artifact type "application/vnd.ruralz.plugin.v1"`},
		{name: "no artifact type", edit: func(m *referrerManifest) { m.ArtifactType = "" }, want: `artifact type ""`},
		{name: "a config", edit: func(m *referrerManifest) { m.Config.MediaType = "application/vnd.oci.image.config.v1+json" }, want: "want the OCI empty config"},
		{name: "two layers", edit: func(m *referrerManifest) { m.Layers = append(m.Layers, m.Layers[0]) }, want: "2 layers, want one"},
		{name: "no layer", edit: func(m *referrerManifest) { m.Layers = nil }, want: "0 layers, want one"},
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
			got, err := RevisionLayer(raw)
			if tt.want == "" {
				if err != nil || got.Digest != layer.Digest || got.Size != layer.Size || got.MediaType != MediaTypeCanonical {
					t.Fatalf("RevisionLayer = %+v, %v, want the layer", got, err)
				}
				return
			}
			code, _ := errcode.CodeOf(err)
			if !errors.Is(err, ErrLayout) || code != CodeRevision || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("RevisionLayer = %v, want RZ-CFG-027 ErrLayout containing %q", err, tt.want)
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
