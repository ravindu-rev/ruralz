// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of the content a Revision pins by digest: where a Revision without
// its files finds them, what a place that does not answer makes of a load,
// and the artifact cache that holds everything before a file of lkg/ names
// the Revision.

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

// textOf writes pins as the images and the content of the files.
func textOf(p pinned.Pins) string {
	out := slices.Clone(p.Images)
	for _, f := range p.Files {
		out = append(out, f.Path+"="+string(f.Data))
	}
	return strings.Join(out, " ")
}

// fakePins is the Node's side of pinned content. Keep records what it is
// asked to keep and what candidate.json named then, and answers as keepFn
// says.
type fakePins struct {
	mu     sync.Mutex
	r      *rig
	kept   []string
	named  []revision.Digest
	keepFn func(ctx context.Context) error
}

func (*fakePins) Key(_ string, d revision.Digest) string { return d.String() }

func (*fakePins) Read(context.Context, string, revision.Digest, int64) ([]byte, error) {
	return nil, errors.New("the fake pipeline reads no file")
}

func (f *fakePins) Keep(ctx context.Context, pins pinned.Pins) error {
	cand, _, _ := f.r.store.Pointers()
	f.mu.Lock()
	f.kept = append(f.kept, textOf(pins))
	f.named = append(f.named, cand)
	fn := f.keepFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

// answer sets what Keep answers from now on.
func (f *fakePins) answer(fn func(ctx context.Context) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keepFn = fn
}

// calls returns what Keep was asked to keep.
func (f *fakePins) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.kept)
}

// withPins gives the rig's Node the side of pinned content f.
func withPins(f *fakePins) rigOption {
	return func(r *rig) { f.r, r.cfg.Pinned = r, f }
}

// owes reports whether the loader still holds pinned content to keep.
func (r *rig) owes() bool {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	return !r.l.pins.Empty()
}

// keptOf is what Keep is asked to keep for the Revision of pinning(content).
func keptOf(content string) string { return pinnedImage + " shop.pb=file of " + content }

// TestPinnedContentKeptBeforeTheCandidate: an activated Revision is written
// under lkg/ once the artifact cache holds everything it pins, the files with
// their content and the images, and not before, in file mode as in Control
// mode; the loader then lets go of the content. A Revision that pins nothing
// asks for nothing.
func TestPinnedContentKeptBeforeTheCandidate(t *testing.T) {
	check := func(t *testing.T, r *rig, f *fakePins, offer func(res *pipeline.Result, content string)) {
		t.Helper()
		offer(pinning("B"), "B")
		r.waitActive("B")
		waitFor(t, "the candidate B", func() bool { cand, _, _ := r.store.Pointers(); return cand == rev("B").Digest })
		r.idle()
		if got, want := f.calls(), []string{keptOf("B")}; !slices.Equal(got, want) {
			t.Fatalf("kept %q, want %q", got, want)
		}
		if f.named[0] != rev("A").Digest {
			t.Errorf("candidate.json named %s while the cache took what B pins, want A", f.named[0].Short())
		}
		if r.owes() {
			t.Error("the loader holds the pinned content after the cache took it")
		}
		offer(result("C"), "C")
		r.waitActive("C")
		waitFor(t, "the candidate C", func() bool { cand, _, _ := r.store.Pointers(); return cand == rev("C").Digest })
		if got := f.calls(); len(got) != 1 {
			t.Errorf("kept %q for a Revision that pins nothing", got[1:])
		}
	}
	t.Run("file mode", func(t *testing.T) {
		f := &fakePins{}
		r := newRig(t, withPins(f))
		r.start()
		r.booted()
		check(t, r, f, func(res *pipeline.Result, _ string) { r.l.Offer(load(res)) })
	})
	t.Run("Control mode", func(t *testing.T) {
		f := &fakePins{}
		r, _ := controlRig(t, withPins(f))
		check(t, r, f, func(res *pipeline.Result, content string) {
			r.canon.mu.Lock()
			r.canon.results = map[string]*pipeline.Result{content: res}
			r.canon.mu.Unlock()
			ld, out := delivery(t, content, rolloutTwo, "k1")
			r.l.Offer(ld)
			if o := out.next(); !o.Active {
				t.Fatalf("outcome %+v, want active", o)
			}
		})
	})
}

// TestPinnedContentThatCannotBeKept: a cache that does not take what the
// active Revision pins is a failed write of lkg/: the Revision serves, the
// files of lkg/ keep naming the one before it, lkg_write_failed is raised,
// and the write is tried again, with the content, until it succeeds. A
// newer Revision takes the place of the one that waits.
func TestPinnedContentThatCannotBeKept(t *testing.T) {
	f := &fakePins{}
	r := newRig(t, withPins(f))
	r.start()
	r.booted()
	f.answer(func(context.Context) error { return errors.New("no space left on device") })
	r.l.Offer(load(pinning("B")))
	r.waitActive("B")
	waitFor(t, "lkg_write_failed", func() bool { return r.lkgStat.raised("lkg_write_failed") })
	r.idle()
	named := func(content string) bool {
		cand, last, _ := r.store.Pointers()
		return cand == rev(content).Digest && last == rev(content).Digest
	}
	if !named("A") {
		t.Error("lkg/ names B while the cache lacks what it pins")
	}
	recs := r.logs.find("Last-Known-Good write failed")
	if len(recs) != 1 || !strings.Contains(recs[0].attrs["error"].(string), "what the Revision pins in the artifact cache: no space left") || recs[0].attrs["retry_in"] != "1s" {
		t.Fatalf("records %+v, want one with the cache's error and a retry in 1 s", recs)
	}
	r.armed(lkg.RetryDelay(1))
	r.clk.Advance(lkg.RetryDelay(1))
	waitFor(t, "the first retry", func() bool { return len(r.logs.find("Last-Known-Good write failed")) == 2 })
	r.idle()

	r.l.Offer(load(pinning("C")))
	r.waitActive("C")
	waitFor(t, "the write of C", func() bool { return len(r.logs.find("Last-Known-Good write failed")) == 3 })
	r.idle()
	f.answer(nil)
	r.armed(lkg.RetryDelay(3))
	r.clk.Advance(lkg.RetryDelay(3))
	waitFor(t, "lkg/ naming C", func() bool { return named("C") && !r.lkgStat.raised("lkg_write_failed") })
	r.idle()
	if got, want := f.calls(), []string{keptOf("B"), keptOf("B"), keptOf("C"), keptOf("C")}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
	if r.owes() {
		t.Error("the loader holds the pinned content after the cache took it")
	}
}

// TestPinnedContentKeptWithinTheDeadline: a registry that hangs while the
// cache takes a lost image again never holds the loader past one compile
// deadline, which starts with the write, so the watchdog's probe is
// answered; the write is tried again.
func TestPinnedContentKeptWithinTheDeadline(t *testing.T) {
	f := &fakePins{}
	r := newRig(t, withPins(f))
	r.start()
	r.booted()
	hung := make(chan struct{}, 1)
	f.answer(func(ctx context.Context) error {
		hung <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	r.comp.script(rev("B").Digest, func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		r.clk.Advance(CompileDeadline - time.Second)
		return r.comp.make(in), nil, nil
	})
	r.l.Offer(load(pinning("B")))
	<-hung
	r.armed(CompileDeadline)
	r.clk.Advance(CompileDeadline - time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	defer cancel()
	if err := r.l.Probe(ctx); err != nil {
		t.Errorf("Probe = %v while the cache takes the content within the deadline", err)
	}
	r.armed(time.Second)
	r.clk.Advance(time.Second)
	waitFor(t, "the failed write", func() bool {
		recs := r.logs.find("Last-Known-Good write failed")
		return len(recs) == 1 && strings.Contains(recs[0].attrs["error"].(string), "not within 1m0s")
	})
	if !r.lkgStat.raised("lkg_write_failed") {
		t.Error("lkg_write_failed is not raised")
	}
}

// TestStopWhileKeepingPinnedContent: a Drain ends the write of lkg/ quietly:
// it is no failure, and the lock and lkg/ pass to any successor.
func TestStopWhileKeepingPinnedContent(t *testing.T) {
	f := &fakePins{}
	r := newRig(t, withPins(f))
	r.start()
	r.booted()
	hung := make(chan struct{}, 1)
	f.answer(func(ctx context.Context) error {
		hung <- struct{}{}
		<-ctx.Done()
		return context.Cause(ctx)
	})
	r.l.Offer(load(pinning("B")))
	<-hung
	r.l.Stop()
	r.idle()
	if recs := r.logs.find("Last-Known-Good write failed"); len(recs) != 0 || r.lkgStat.raised("lkg_write_failed") {
		t.Errorf("records %+v after Stop, want none and no degraded reason", recs)
	}
	if cand, _, _ := r.store.Pointers(); cand != rev("A").Digest {
		t.Errorf("candidate.json names %s, want A", cand.Short())
	}
}

// TestSuccessorKeepsPinnedContentOnceItTookTheLock: a handover successor
// touches nothing before it holds the lock; then it makes the cache hold what
// its active Revision pins, although lkg/ names that Revision already, and
// lets go of the content.
func TestSuccessorKeepsPinnedContentOnceItTookTheLock(t *testing.T) {
	f := &fakePins{}
	r := newRig(t, withSuccessorBoot(), withPins(f))
	r.held.Store(false)
	r.writeLKG("H")
	r.canon.results = map[string]*pipeline.Result{"H": pinning("H")}
	r.start()
	r.booted()
	if r.active() != rev("H").Digest || len(f.calls()) != 0 || !r.owes() {
		t.Fatalf("active %s with %q kept, want H and nothing before the lock", r.active().Short(), f.calls())
	}
	if err := r.l.Bound().Listen(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.held.Store(true)
	r.l.TookLock()
	waitFor(t, "the cache to take the content", func() bool { return !r.owes() })
	if got, want := f.calls(), []string{keptOf("H")}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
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
		f := &fakePins{}
		r := newRig(t, withSource(unavailable()), withPins(f))
		r.writeLKG("L")
		r.start()
		r.booted()
		if got := asked(t, r, "L"); got != pinned.Source(f) {
			t.Errorf("Last-Known-Good looks for pinned files in %v", got)
		}
	})
	t.Run("a handover", func(t *testing.T) {
		f := &fakePins{}
		r := newRig(t, withSuccessorBoot(), withPins(f))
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
		f := &fakePins{}
		r, _ := controlRig(t, withPins(f))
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
		r, _ := controlRig(t, withPins(&fakePins{}))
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
	r := newRig(t, withPins(&fakePins{}))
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
