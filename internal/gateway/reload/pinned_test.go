// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of the content a Revision pins by digest: where a Revision without
// its files finds them, and what a place that does not answer makes of a load.

// pinnedImage is the image that every Revision of pinning pins.
const pinnedImage = "registry.example/acme/api@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// pinning returns a pipeline run that accepted the Revision of content, which
// pins pinnedImage and one file that holds "file of " and content.
func pinning(content string) *pipeline.Result {
	res := result(content)
	data := []byte("file of " + content)
	d := revision.Sum(data)
	upstream := func(name string, c v1alpha1.PinnedContent) *hub.Resource {
		return &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindUpstream, Name: name}, Object: &v1alpha1.Upstream{Spec: v1alpha1.UpstreamSpec{GRPC: &v1alpha1.UpstreamGRPC{Descriptors: &c}}}}
	}
	res.Validated.Bundle = hub.NewBundle(append(res.Validated.Bundle.Resources(),
		upstream("cart", v1alpha1.PinnedContent{Image: pinnedImage}), upstream("shop", v1alpha1.PinnedContent{File: "shop.pb", Digest: d.String()})))
	res.Validated.PinnedFiles = []hub.PinnedFile{{Digest: d, Path: "shop.pb", Data: data}}
	return res
}

// TestCanonicalContentFindsItsPinnedFiles: a Revision that comes without the
// files it pins, Last-Known-Good, a holder's candidate, a newer one and a
// delivery of Ruralz Control, re-enters the pipeline with the Node's own
// place for them; without one the pipeline has none.
func TestCanonicalContentFindsItsPinnedFiles(t *testing.T) {
	// asked returns the place of the last request, which was for content.
	asked := func(t *testing.T, r *rig, content string) pinned.Source {
		t.Helper()
		reqs := r.canon.requests()
		if len(reqs) == 0 || string(reqs[len(reqs)-1].Content) != content {
			t.Fatalf("pipeline requests %v, want the last for %s", reqs, content)
		}
		return reqs[len(reqs)-1].Pinned
	}
	t.Run("Last-Known-Good", func(t *testing.T) {
		f := &fakeCache{}
		r := newRig(t, withSource(unavailable()), withCache(f))
		r.writeLKG("L")
		r.start()
		r.booted()
		if got := asked(t, r, "L"); got != pinned.Source(f) {
			t.Errorf("Last-Known-Good looks for pinned files in %v", got)
		}
	})
	t.Run("a handover", func(t *testing.T) {
		f := &fakeCache{}
		r := newRig(t, withSuccessorBoot(), withCache(f))
		r.held.Store(false)
		r.writeLKG("H")
		r.start()
		r.booted()
		if got := asked(t, r, "H"); got != pinned.Source(f) {
			t.Errorf("the candidate looks for pinned files in %v", got)
		}
		r.writeLKG("H2")
		if err := r.l.Reload(t.Context(), rev("H2").Digest); err != nil {
			t.Fatal(err)
		}
		if got := asked(t, r, "H2"); got != pinned.Source(f) {
			t.Errorf("the newer candidate looks for pinned files in %v", got)
		}
	})
	t.Run("a delivery", func(t *testing.T) {
		f := &fakeCache{}
		r, _ := controlRig(t, withCache(f))
		if got := asked(t, r, "A"); got != pinned.Source(f) {
			t.Errorf("a delivery looks for pinned files in %v", got)
		}
	})
	t.Run("a Node without a place", func(t *testing.T) {
		r := newRig(t, withSource(unavailable()))
		r.writeLKG("L")
		r.canon.results = map[string]*pipeline.Result{"L": pinning("L")}
		r.start()
		r.booted()
		if got := asked(t, r, "L"); got != nil {
			t.Errorf("Last-Known-Good looks for pinned files in %v", got)
		}
		if r.active() != rev("L").Digest || r.owes() {
			t.Errorf("active %s, owing %t; want L and nothing to keep", r.active().Short(), r.owes())
		}
	})
}

// TestPinnedFileTheRelayDoesNotAnswerFor: a pinned file whose place did not
// answer rejects a delivery with the transient class, so that Ruralz Control
// delivers it again, and one that its place does not have with the
// deterministic one.
func TestPinnedFileTheRelayDoesNotAnswerFor(t *testing.T) {
	for _, unanswered := range []bool{true, false} {
		r, _ := controlRig(t, withCache(&fakeCache{}))
		failed := failedResult(diag.List{finding("RZ-CFG-063", 1, "file \"shop.pb\" is unavailable")})
		failed.Unanswered = unanswered
		r.canon.mu.Lock()
		r.canon.results = map[string]*pipeline.Result{"B": failed}
		r.canon.mu.Unlock()
		ld, out := delivery(t, "B", rolloutTwo, "k1")
		r.l.Offer(ld)
		want := source.Outcome{Code: "RZ-CFG-063", Transient: unanswered, Detail: "ruralz.yaml:1:1 error RZ-CFG-063: file \"shop.pb\" is unavailable"}
		if o := out.next(); o != want {
			t.Errorf("unanswered %t: outcome %+v, want %+v", unanswered, o, want)
		}
		r.idle()
		if r.active() != rev("A").Digest {
			t.Errorf("unanswered %t: active %s, want A kept", unanswered, r.active().Short())
		}
		r.stop()
	}
}

// TestPinnedImageOutageIsRetried: a load whose pinned image the registry does
// not answer for is retried in file mode until it activates.
func TestPinnedImageOutageIsRetried(t *testing.T) {
	r := newRig(t, withCache(&fakeCache{}))
	r.start()
	r.booted()
	unavailable := finding("RZ-CFG-063", 7, "image "+pinnedImage+" is unavailable: connection refused")
	r.comp.script(rev("B").Digest,
		func(context.Context, compile.Input) (Compiled, diag.List, error) {
			return nil, diag.List{unavailable}, compile.ErrPinnedUnavailable
		},
		func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
			return r.comp.make(in), nil, nil
		},
	)
	r.l.Offer(load(pinning("B")))
	waitFor(t, "the rejection", func() bool { return r.metrics.rejections("RZ-CFG-063") == 1 })
	r.idle()
	if r.active() != rev("A").Digest {
		t.Fatalf("active %s, want A kept", r.active().Short())
	}
	r.armed(RetryMin)
	r.clk.Advance(RetryMin)
	r.waitActive("B")
}
