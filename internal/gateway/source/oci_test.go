// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/internal/signing/signingtest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/ociregistry"
)

// Tests of the OCI source (docs/architecture/03-data-plane.md "Sources,
// Last-Known-Good and Drain"; docs/operations/01-deployment-topologies.md
// "T1 and T2"): pulls, refusals, the sequence mark, the poll waits and the
// boot's admin port.

// fakeCanonical records the content the source re-enters and returns an
// empty result.
type fakeCanonical struct {
	mu   sync.Mutex
	reqs []pipeline.CanonicalRequest
}

func (f *fakeCanonical) FromCanonical(_ context.Context, req pipeline.CanonicalRequest) (*pipeline.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	return &pipeline.Result{}, nil
}

func (f *fakeCanonical) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

// fakeMarks returns a fixed mark.
type fakeMarks struct {
	mu  sync.Mutex
	m   lkg.Mark
	ok  bool
	err error
}

func (f *fakeMarks) Mark() (lkg.Mark, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m, f.ok, f.err
}

func (f *fakeMarks) set(m lkg.Mark, ok bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m, f.ok, f.err = m, ok, err
}

// fakeDegraded records SetDegraded calls.
type fakeDegraded struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeDegraded) SetDegraded(r catalog.Reason, source string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state := "off"
	if on {
		state = "on"
	}
	f.calls = append(f.calls, r.String()+" "+source+" "+state)
}

func (f *fakeDegraded) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// fixedSource draws v every time.
type fixedSource uint64

func (s fixedSource) Uint64() uint64 { return uint64(s) }

// ociRig is a registry holding OCI Revisions and an OCI source of one of
// its tags.
type ociRig struct {
	t      *testing.T
	repo   *signing.Repository
	key    *signingtest.Key
	pipe   *fakeCanonical
	marks  *fakeMarks
	status *fakeDegraded
}

func newOCIRig(t *testing.T) *ociRig {
	t.Helper()
	s := ociregistry.Start(t, ociregistry.Options{})
	repo, err := signing.NewRepository(signing.Reference{Registry: s.Host(), Repository: "acme/config"}, signing.RegistryOptions{RootCAs: s.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	return &ociRig{t: t, repo: repo, key: signingtest.NewKey(t), pipe: &fakeCanonical{}, marks: &fakeMarks{}, status: &fakeDegraded{}}
}

// push pushes content as an OCI Revision tagged tag, with a layer for each of
// files, and returns its manifest.
func (r *ociRig) push(tag string, content []byte, files ...string) signing.Descriptor {
	r.t.Helper()
	ctx := r.t.Context()
	cfg, err := r.repo.PushBlob(ctx, signing.MediaTypeEmpty, []byte("{}"))
	if err != nil {
		r.t.Fatal(err)
	}
	layer, err := r.repo.PushBlob(ctx, signing.MediaTypeCanonical, content)
	if err != nil {
		r.t.Fatal(err)
	}
	desc := func(d signing.Descriptor, mt string) map[string]any {
		return map[string]any{"mediaType": mt, "digest": d.Digest.String(), "size": d.Size}
	}
	layers := []any{desc(layer, signing.MediaTypeCanonical)}
	for _, f := range files {
		d, err := r.repo.PushBlob(ctx, signing.MediaTypePinned, []byte(f))
		if err != nil {
			r.t.Fatal(err)
		}
		layers = append(layers, desc(d, signing.MediaTypePinned))
	}
	m, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": signing.MediaTypeImageManifest, "artifactType": signing.ArtifactTypeRevision,
		"config": desc(cfg, signing.MediaTypeEmpty), "layers": layers,
		"annotations": map[string]string{"org.opencontainers.image.created": "2026-12-18T00:00:00Z"},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	md, err := r.repo.PushManifest(ctx, signing.MediaTypeImageManifest, m, tag)
	if err != nil {
		r.t.Fatal(err)
	}
	return md
}

// sign pushes the rig key's signature of md binding env and seq.
func (r *ociRig) sign(md signing.Descriptor, env string, seq uint64) {
	r.t.Helper()
	st, err := signing.SignatureStatement(md.Digest, signing.RevisionAnnotations(env, seq))
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := signing.PushSignature(r.t.Context(), r.repo, md, r.key.Sign(r.t, st, nil), time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)); err != nil {
		r.t.Fatal(err)
	}
}

// verifier trusts the rig key.
func (r *ociRig) verifier() *signing.SigstoreVerifier {
	r.t.Helper()
	pk, err := signing.ParsePublicKey(r.key.PublicKeyPEM(r.t))
	if err != nil {
		r.t.Fatal(err)
	}
	v, err := signing.NewSigstoreVerifier(signing.Policy{Keys: []*signing.PublicKey{pk}})
	if err != nil {
		r.t.Fatal(err)
	}
	return v
}

// source returns an OCI source of ref, verified by the rig key unless
// off.
func (r *ociRig) source(ref signing.Reference, off bool) *OCI {
	r.t.Helper()
	ref.Registry, ref.Repository = r.repo.Reference().Registry, r.repo.Reference().Repository
	cfg := OCIConfig{
		Reference: ref, Repository: r.repo, Environment: "prod", Marks: r.marks, Pipeline: r.pipe,
		Status: r.status, Rand: fixedSource(0), Interval: time.Minute,
	}
	if !off {
		cfg.Verifier = r.verifier()
	}
	o, err := NewOCI(cfg)
	if err != nil {
		r.t.Fatal(err)
	}
	return o
}

// canonical is canonical-looking content whose Gateway holds admin.port.
func canonical(port int, n int) []byte {
	b, _ := json.Marshal(map[string]any{
		"format": "ruralz.canonical.v1", "n": n,
		"resources": []any{map[string]any{"kind": "Gateway", "spec": map[string]any{"admin": map[string]any{"port": port}}}},
	})
	return b
}

func TestOCIPullsASignedTag(t *testing.T) {
	r := newOCIRig(t)
	content := canonical(9911, 1)
	md := r.push("prod", content)
	r.sign(md, "prod", 1)
	o := r.source(signing.Reference{Tag: "prod"}, false)
	ld := o.Load(t.Context())
	if ld.Err != nil || ld.Result == nil || ld.Trigger != TriggerBoot || !ld.Verified {
		t.Fatalf("Load = %+v", ld)
	}
	if ld.Mark == nil || *ld.Mark != (lkg.Mark{Environment: "prod", Sequence: 1, Manifest: md.Digest}) {
		t.Fatalf("Mark = %+v, want prod 1 %s", ld.Mark, md.Digest.Short())
	}
	if r.pipe.calls() != 1 || string(r.pipe.reqs[0].Content) != string(content) || r.pipe.reqs[0].Digest != revision.Sum(content) {
		t.Fatalf("FromCanonical requests = %+v", r.pipe.reqs)
	}
	if r.pipe.reqs[0].Name != "oci://"+r.repo.Reference().Registry+"/acme/config:prod" {
		t.Errorf("Name = %q", r.pipe.reqs[0].Name)
	}

	// The tag still names the manifest delivered: nothing to deliver.
	if ld, ok := o.poll(t.Context(), TriggerNone, false); ok {
		t.Fatalf("poll of an unmoved tag delivered %+v", ld)
	}
	// A Reload delivers it again.
	if ld, ok := o.poll(t.Context(), TriggerReload, true); !ok || ld.Result == nil {
		t.Fatalf("forced poll = %+v, %v", ld, ok)
	}
	// The tag moves to a newer Revision.
	next := r.push("prod", canonical(9911, 2))
	r.sign(next, "prod", 2)
	r.marks.set(lkg.Mark{Environment: "prod", Sequence: 1, Manifest: md.Digest}, true, nil)
	ld, ok := o.poll(t.Context(), TriggerNone, false)
	if !ok || ld.Mark == nil || ld.Mark.Sequence != 2 || ld.Mark.Manifest != next.Digest {
		t.Fatalf("poll after the tag moved = %+v, %v", ld, ok)
	}
}

// TestOCIPinnedFiles: a Revision that pins a file re-enters the pipeline with
// the artifact's layers as the place of its pinned files, which reports a pin
// without its layer, RZ-CFG-063; an artifact with a layer that nothing pins
// has another layout, RZ-CFG-027, and never reaches the pipeline.
func TestOCIPinnedFiles(t *testing.T) {
	const api = "a FileDescriptorSet"
	d := revision.Sum([]byte(api))
	content := []byte(`{"format":"ruralz.canonical.v1","resources":[{"kind":"Upstream","metadata":{"name":"cart"},"spec":{"grpc":{"descriptors":{"digest":"` + d.String() + `","file":"cart.pb"}}}}]}`)

	r := newOCIRig(t)
	r.sign(r.push("prod", content, api), "prod", 1)
	if ld := r.source(signing.Reference{Tag: "prod"}, false).Load(t.Context()); ld.Err != nil || ld.Result.HasErrors() || r.pipe.calls() != 1 {
		t.Fatalf("Load = %+v", ld)
	}
	if data, err := r.pipe.reqs[0].Pinned.Read(t.Context(), "cart.pb", d, 1<<10); err != nil || string(data) != api {
		t.Errorf("the pinned file is %q, %v; want the layer", data, err)
	}

	r = newOCIRig(t)
	r.sign(r.push("prod", content), "prod", 1)
	if ld := r.source(signing.Reference{Tag: "prod"}, false).Load(t.Context()); ld.Err != nil || r.pipe.calls() != 1 {
		t.Fatalf("Load without the layer = %+v", ld)
	}
	if _, err := r.pipe.reqs[0].Pinned.Read(t.Context(), "cart.pb", d, 1<<10); err == nil || err.Error() != "RZ-CFG-063: has no layer in the OCI Revision" {
		t.Errorf("a pin without its layer = %v, want RZ-CFG-063", err)
	}

	r = newOCIRig(t)
	r.sign(r.push("prod", content, api, "unpinned"), "prod", 1)
	ld := r.source(signing.Reference{Tag: "prod"}, false).Load(t.Context())
	if ld.Err != nil || !ld.Result.HasErrors() || ld.Result.Diagnostics[0].Code != "RZ-CFG-027" || r.pipe.calls() != 0 {
		t.Errorf("Load with a layer that nothing pins = %+v, want a rejected result with RZ-CFG-027", ld)
	}
}

func TestOCIRefusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(r *ociRig, md signing.Descriptor)
		code  string
	}{
		{name: "unsigned", setup: func(*ociRig, signing.Descriptor) {}, code: "RZ-CFG-033"},
		{name: "signed for another Environment", setup: func(r *ociRig, md signing.Descriptor) { r.sign(md, "staging", 9) }, code: "RZ-CFG-033"},
		{
			name: "below the mark", code: "RZ-CFG-033",
			setup: func(r *ociRig, md signing.Descriptor) {
				r.sign(md, "prod", 3)
				r.marks.set(lkg.Mark{Environment: "prod", Sequence: 4, Manifest: revision.Sum([]byte("newer"))}, true, nil)
			},
		},
		{
			name: "at the mark on another manifest", code: "RZ-CFG-033",
			setup: func(r *ociRig, md signing.Descriptor) {
				r.sign(md, "prod", 4)
				r.marks.set(lkg.Mark{Environment: "prod", Sequence: 4, Manifest: revision.Sum([]byte("raced"))}, true, nil)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newOCIRig(t)
			md := r.push("prod", canonical(9901, 1))
			tt.setup(r, md)
			o := r.source(signing.Reference{Tag: "prod"}, false)
			ld := o.Load(t.Context())
			if ld.Err != nil || ld.Result == nil || !ld.Result.HasErrors() || ld.Result.Diagnostics[0].Code != tt.code {
				t.Fatalf("Load = %+v, want a rejected result with %s", ld, tt.code)
			}
			if r.pipe.calls() != 0 {
				t.Fatal("refused content reached the pipeline")
			}
			// Not pulled again until the tag moves.
			if ld, ok := o.poll(t.Context(), TriggerNone, false); ok {
				t.Fatalf("poll of a refused manifest delivered %+v", ld)
			}
		})
	}
}

func TestOCIWithoutVerification(t *testing.T) {
	r := newOCIRig(t)
	r.push("prod", canonical(9901, 1))
	r.marks.set(lkg.Mark{}, false, lkg.ErrMarkInvalid)
	ld := r.source(signing.Reference{Tag: "prod"}, true).Load(t.Context())
	if ld.Err != nil || ld.Result == nil || ld.Mark != nil || r.pipe.calls() != 1 {
		t.Fatalf("Load with the trust policy off = %+v", ld)
	}
	if got := r.status.got(); len(got) != 0 {
		t.Errorf("SetDegraded calls = %v; the mark is not read without verification", got)
	}
}

func TestOCISequenceMarkRefusesPulls(t *testing.T) {
	r := newOCIRig(t)
	md := r.push("prod", canonical(9901, 1))
	r.sign(md, "prod", 1)
	o := r.source(signing.Reference{Tag: "prod"}, false)
	for _, tt := range []struct {
		name string
		m    lkg.Mark
		ok   bool
		err  error
	}{
		{name: "invalid", err: lkg.ErrMarkInvalid},
		{name: "another Environment", m: lkg.Mark{Environment: "staging", Sequence: 1, Manifest: md.Digest}, ok: true},
	} {
		r.marks.set(tt.m, tt.ok, tt.err)
		ld := o.Load(t.Context())
		if !ld.Unavailable() || !errors.Is(ld.Err, ErrMarkRefused) {
			t.Fatalf("%s: Load = %+v, want an unavailable source refused by the mark", tt.name, ld)
		}
	}
	r.marks.set(lkg.Mark{}, false, nil)
	if ld := o.Load(t.Context()); ld.Err != nil || ld.Result == nil {
		t.Fatalf("Load after the mark was repaired = %+v", ld)
	}
	want := []string{"oci_sequence_mark_invalid oci-source on", "oci_sequence_mark_invalid oci-source off"}
	if got := r.status.got(); !slices.Equal(got, want) {
		t.Fatalf("SetDegraded calls = %v, want %v", got, want)
	}
}

func TestOCIRegistryFailures(t *testing.T) {
	r := newOCIRig(t)
	o := r.source(signing.Reference{Tag: "missing"}, false)
	ld, ok := o.poll(t.Context(), TriggerNone, false)
	if !ok || !ld.Unavailable() || !errors.Is(ld.Err, signing.ErrNotFound) || ld.Trigger != TriggerReplaced {
		t.Fatalf("first failure = %+v, %v, want an unavailable source", ld, ok)
	}
	if ld, ok := o.poll(t.Context(), TriggerNone, false); ok {
		t.Fatalf("second failure of the streak delivered %+v", ld)
	}
	if ld, ok := o.poll(t.Context(), TriggerReload, true); !ok || !ld.Unavailable() {
		t.Fatalf("forced poll during the streak = %+v, %v", ld, ok)
	}
	// The tag appears: the streak ends.
	md := r.push("missing", canonical(9901, 1))
	r.sign(md, "prod", 1)
	if ld, ok := o.poll(t.Context(), TriggerNone, false); !ok || ld.Err != nil {
		t.Fatalf("poll once the tag exists = %+v, %v", ld, ok)
	}
	if o.failures != 0 {
		t.Errorf("failures = %d after a success", o.failures)
	}
}

func TestOCIPinnedDigest(t *testing.T) {
	r := newOCIRig(t)
	md := r.push("prod", canonical(9901, 1))
	r.sign(md, "prod", 1)
	o := r.source(signing.Reference{Digest: md.Digest}, false)
	if _, ok := o.nextWait(); !ok {
		t.Fatal("a pinned digest not yet delivered has no wait")
	}
	if ld := o.Load(t.Context()); ld.Err != nil || ld.Mark == nil || ld.Mark.Manifest != md.Digest {
		t.Fatalf("Load = %+v", ld)
	}
	if d, ok := o.nextWait(); ok {
		t.Fatalf("a delivered pinned digest waits %v, want no further poll", d)
	}
}

func TestOCIWaits(t *testing.T) {
	r := newOCIRig(t)
	const interval = time.Minute
	tests := []struct {
		name     string
		failures int
		rnd      uint64
		want     time.Duration
	}{
		{name: "least jitter", rnd: 0, want: interval / 2},
		{name: "middle jitter", rnd: 1 << 52, want: interval},
		{name: "first failure, most", failures: 1, rnd: ^uint64(0), want: interval},
		{name: "second failure, most", failures: 2, rnd: ^uint64(0), want: 2 * interval},
		{name: "fourth failure, most", failures: 4, rnd: ^uint64(0), want: 8 * interval},
		{name: "fifth failure, at the ceiling", failures: 5, rnd: ^uint64(0), want: 10 * interval},
		{name: "many failures, at the ceiling", failures: 40, rnd: ^uint64(0), want: 10 * interval},
		{name: "a failure, least", failures: 3, rnd: 0, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := NewOCI(OCIConfig{
				Reference: signing.Reference{Registry: "r.example", Repository: "x", Tag: "prod"}, Repository: r.repo,
				Pipeline: r.pipe, Rand: fixedSource(tt.rnd), Interval: interval,
			})
			if err != nil {
				t.Fatal(err)
			}
			o.failures = tt.failures
			got, ok := o.nextWait()
			// Float64 keeps 53 bits, so the most a draw gives is just
			// under 1: allow a nanosecond's rounding per interval.
			if !ok || got > tt.want || tt.want-got > 10*time.Nanosecond+tt.want>>50 {
				t.Fatalf("nextWait = %v, %v, want %v", got, ok, tt.want)
			}
		})
	}
}

func TestOCIAdminPortKeepsTheBootPull(t *testing.T) {
	r := newOCIRig(t)
	md := r.push("prod", canonical(9911, 1))
	r.sign(md, "prod", 1)
	o := r.source(signing.Reference{Tag: "prod"}, false)
	p, ok := o.AdminPort(t.Context())
	if !ok || p != 9911 {
		t.Fatalf("AdminPort = %d, %v, want 9911", p, ok)
	}
	if ld := o.Load(t.Context()); ld.Err != nil || ld.Mark == nil {
		t.Fatalf("Load after AdminPort = %+v", ld)
	}
	if r.pipe.calls() != 1 {
		t.Fatalf("FromCanonical ran %d times, want the boot pull reused", r.pipe.calls())
	}
}

func TestOCIRunDeliversOnReload(t *testing.T) {
	r := newOCIRig(t)
	md := r.push("prod", canonical(9901, 1))
	r.sign(md, "prod", 1)
	got := make(chan Load, 4)
	o := r.source(signing.Reference{Tag: "prod"}, false)
	o.cfg.Sink = func(ld Load) { got <- ld }
	if ld := o.Load(t.Context()); ld.Err != nil {
		t.Fatal(ld.Err)
	}
	done := make(chan error, 1)
	go func() { done <- o.Run(t.Context()) }()
	o.Reload()
	select {
	case ld := <-got:
		if ld.Trigger != TriggerReload || ld.Result == nil {
			t.Fatalf("delivered %+v", ld)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no Load after Reload")
	}
	o.Stop()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	if err := o.Run(t.Context()); err != nil {
		t.Fatalf("Run after Stop = %v", err)
	}
}

func TestNewOCIRefusals(t *testing.T) {
	r := newOCIRig(t)
	ref := signing.Reference{Registry: "r.example", Repository: "x", Tag: "prod"}
	for name, cfg := range map[string]OCIConfig{
		"no repository":            {Reference: ref, Pipeline: r.pipe},
		"no pipeline":              {Reference: ref, Repository: r.repo},
		"no tag and no digest":     {Reference: signing.Reference{Registry: "r.example", Repository: "x"}, Repository: r.repo, Pipeline: r.pipe},
		"a verifier without marks": {Reference: ref, Repository: r.repo, Pipeline: r.pipe, Verifier: r.verifier()},
		"a negative interval":      {Reference: ref, Repository: r.repo, Pipeline: r.pipe, Interval: -time.Second},
	} {
		if _, err := NewOCI(cfg); !errors.Is(err, ErrConfig) {
			t.Errorf("%s: NewOCI = %v, want ErrConfig", name, err)
		}
	}
}
