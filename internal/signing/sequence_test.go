// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// Tests of the sequence lookup of ruralz bundle push --oci
// (docs/reference/01-cli-and-api-surface.md "Bundle verbs in detail").

// verified returns a signature that verified, carrying annotations.
func verified(signer string, annotations map[string]string) Signature {
	return Signature{Signer: signer, Annotations: annotations}
}

// TestBindings: one binding per Environment at its highest sequence, by
// Environment name, and none for a signature without both annotations in
// their forms.
func TestBindings(t *testing.T) {
	got := Bindings([]Signature{
		verified("a", RevisionAnnotations("staging", 4)),
		verified("b", RevisionAnnotations("prod", 7)),
		verified("c", RevisionAnnotations("staging", 9)),
		verified("d", RevisionAnnotations("prod", 2)),
		verified("e", nil),
		verified("f", map[string]string{AnnotationEnvironment: "dev"}),
		verified("g", map[string]string{AnnotationSequence: "3"}),
		verified("h", map[string]string{AnnotationEnvironment: "", AnnotationSequence: "3"}),
		verified("i", map[string]string{AnnotationEnvironment: "dev", AnnotationSequence: "03"}),
	})
	want := []Binding{{Environment: "prod", Sequence: 7, Signer: "b"}, {Environment: "staging", Sequence: 9, Signer: "c"}}
	if !slices.Equal(got, want) {
		t.Errorf("Bindings = %+v, want %+v", got, want)
	}
	if got := Bindings(nil); len(got) != 0 {
		t.Errorf("Bindings(nil) = %+v, want none", got)
	}
}

// TestNextSequence: a push signs one more than the highest sequence a
// valid signature names for its Environment on the repository's tags.
func TestNextSequence(t *testing.T) {
	ctx := t.Context()
	k, other := signingtest.NewKey(t), signingtest.NewKey(t)
	v := trustKeys(t, k)
	content := func(n int) []byte { return fmt.Appendf(nil, `{"format":"ruralz.canonical.v1","n":%d}`, n) }
	tests := []struct {
		name string
		opts ociregistry.Options
		seed func(t *testing.T, s *ociregistry.Server, r *Repository)
		want uint64
	}{
		{name: "a repository without a tag", want: 1},
		{
			name: "a repository the registry does not hold", want: 1,
			seed: func(_ *testing.T, s *ociregistry.Server, _ *Repository) {
				s.Intercept(func(w http.ResponseWriter, req *http.Request) bool {
					if !strings.HasSuffix(req.URL.Path, "/tags/list") {
						return false
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry"}]}`))
					return true
				})
			},
		},
		{
			name: "tags without a signature", want: 1,
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				pushRevision(ctx, t, r, "one", content(1), nil)
				pushRevision(ctx, t, r, "two", content(2), nil)
			},
		},
		{
			name: "the highest of several manifests", want: 13,
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				for i, seq := range []uint64{3, 12, 7} {
					signRevision(ctx, t, r, k, pushRevision(ctx, t, r, fmt.Sprintf("v%d", i), content(i), nil), "prod", seq)
				}
			},
		},
		{
			name: "the highest signature of one manifest", want: 6,
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				md := pushRevision(ctx, t, r, "prod", content(1), nil)
				for _, seq := range []uint64{5, 2} {
					signRevision(ctx, t, r, k, md, "prod", seq)
				}
			},
		},
		{
			name: "another Environment's sequence", want: 3,
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "staging", content(1), nil), "staging", 40)
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "prod", content(2), nil), "prod", 2)
			},
		},
		{
			name: "a signature the policy does not verify", want: 3,
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				signRevision(ctx, t, r, other, pushRevision(ctx, t, r, "forged", content(1), nil), "prod", 99)
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "prod", content(2), nil), "prod", 2)
			},
		},
		{
			name: "a manifest no tag names", want: 2,
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "", content(1), nil), "prod", 50)
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "prod", content(2), nil), "prod", 1)
			},
		},
		{
			name: "a registry without the referrers API", want: 9, opts: ociregistry.Options{NoReferrersAPI: true},
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "prod", content(1), nil), "prod", 8)
			},
		},
		{
			name: "tags over several pages", want: 21, opts: ociregistry.Options{TagPageSize: 3},
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				for i := range 20 {
					signRevision(ctx, t, r, k, pushRevision(ctx, t, r, fmt.Sprintf("v%02d", i), content(i), nil), "prod", uint64(i)+1)
				}
			},
		},
		{
			name: "a tag deleted after it was listed", want: 5,
			seed: func(t *testing.T, s *ociregistry.Server, r *Repository) {
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "gone", content(1), nil), "prod", 30)
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "prod", content(2), nil), "prod", 4)
				s.Intercept(func(w http.ResponseWriter, req *http.Request) bool {
					if !strings.HasSuffix(req.URL.Path, "/manifests/gone") {
						return false
					}
					w.WriteHeader(http.StatusNotFound)
					return true
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			s := ociregistry.Start(t, tt.opts)
			r := newRepo(t, s, nil)
			if tt.seed != nil {
				tt.seed(t, s, r)
			}
			got, err := NextSequence(ctx, r, v, "prod")
			if err != nil || got != tt.want {
				t.Fatalf("NextSequence = %d, %v, want %d", got, err, tt.want)
			}
		})
	}
}

// TestNextSequenceReadsAManifestOnce: tags that name one manifest cost one
// signature check, and a tag that names an index costs none.
func TestNextSequenceReadsAManifestOnce(t *testing.T) {
	ctx := t.Context()
	k := signingtest.NewKey(t)
	s := ociregistry.Start(t, ociregistry.Options{})
	r := newRepo(t, s, nil)
	md := pushRevision(ctx, t, r, "prod", []byte(`{"format":"ruralz.canonical.v1"}`), nil)
	signRevision(ctx, t, r, k, md, "prod", 6)
	for i := range 10 {
		s.Tag("acme/config", fmt.Sprintf("alias-%d", i), md.Digest.String())
	}
	if _, err := s.PutManifest("acme/config", "index", ociregistry.MediaTypeImageIndex, []byte(`{"schemaVersion":2,"mediaType":"`+ociregistry.MediaTypeImageIndex+`","manifests":[]}`)); err != nil {
		t.Fatal(err)
	}
	before := len(s.Requests())
	if got, err := NextSequence(ctx, r, trustKeys(t, k), "prod"); err != nil || got != 7 {
		t.Fatalf("NextSequence = %d, %v, want 7", got, err)
	}
	listed := 0
	for _, req := range s.Requests()[before:] {
		if strings.Contains(req.Path, "/referrers/") {
			listed++
		}
	}
	if listed != 1 {
		t.Errorf("the lookup listed referrers %d times, want once", listed)
	}
}

// TestNextSequenceFailures: a lookup that cannot read every tag's
// signatures names no sequence.
func TestNextSequenceFailures(t *testing.T) {
	ctx := t.Context()
	k := signingtest.NewKey(t)
	v := trustKeys(t, k)
	unavailable := func(match string) func(w http.ResponseWriter, req *http.Request) bool {
		return func(w http.ResponseWriter, req *http.Request) bool {
			if !strings.Contains(req.URL.Path, match) {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
	}
	tests := []struct {
		name string
		v    *SigstoreVerifier
		seed func(t *testing.T, s *ociregistry.Server, r *Repository)
		want error
	}{
		{
			name: "the tag list", want: ErrUnavailable,
			seed: func(_ *testing.T, s *ociregistry.Server, _ *Repository) { s.Intercept(unavailable("/tags/list")) },
		},
		{
			name: "one tag", want: ErrUnavailable,
			seed: func(_ *testing.T, s *ociregistry.Server, _ *Repository) {
				s.Intercept(unavailable("/manifests/staging"))
			},
		},
		{
			name: "one manifest's signatures", want: ErrUnavailable,
			seed: func(_ *testing.T, s *ociregistry.Server, _ *Repository) { s.Intercept(unavailable("/referrers/")) },
		},
		{
			name: "more tags than the limit", want: ErrTooLarge,
			seed: func(t *testing.T, s *ociregistry.Server, r *Repository) {
				md := pushRevision(ctx, t, r, "many", []byte(`{"format":"ruralz.canonical.v1","n":3}`), nil)
				for i := range MaxSequenceTags {
					s.Tag("acme/config", fmt.Sprintf("t%05d", i), md.Digest.String())
				}
			},
		},
		{
			name: "the highest sequence there is", want: ErrSequenceExhausted,
			seed: func(t *testing.T, _ *ociregistry.Server, r *Repository) {
				signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "last", []byte(`{"format":"ruralz.canonical.v1","n":4}`), nil), "prod", math.MaxUint64)
			},
		},
		{
			name: "a policy of mode off", want: ErrPolicy,
			v: func() *SigstoreVerifier {
				off, err := NewSigstoreVerifier(Policy{Mode: ModeOff})
				if err != nil {
					t.Fatal(err)
				}
				return off
			}(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			s := ociregistry.Start(t, ociregistry.Options{})
			r := newRepo(t, s, nil)
			signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "prod", []byte(`{"format":"ruralz.canonical.v1","n":1}`), nil), "prod", 1)
			signRevision(ctx, t, r, k, pushRevision(ctx, t, r, "staging", []byte(`{"format":"ruralz.canonical.v1","n":2}`), nil), "staging", 1)
			if tt.seed != nil {
				tt.seed(t, s, r)
			}
			verifier := tt.v
			if verifier == nil {
				verifier = v
			}
			if got, err := NextSequence(ctx, r, verifier, "prod"); !errors.Is(err, tt.want) || got != 0 {
				t.Fatalf("NextSequence = %d, %v, want 0 and %v", got, err, tt.want)
			}
		})
	}
}
