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
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
)

// Tests of the artifact cache that holds everything a restart needs of a
// Revision before a file of lkg/ names it: the Plugin and policy artifacts its
// snapshot runs, and the content it pins.

// Artifacts that the Revisions of the tests run.
const (
	pluginImage = "registry.example/acme/guest@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	policyRef   = "registry.example/acme/gate@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

// runs makes the snapshot of the Revision of content run the artifacts a.
func (r *rig) runs(content string, a compile.Artifacts) {
	r.comp.mu.Lock()
	defer r.comp.mu.Unlock()
	if r.comp.artifacts == nil {
		r.comp.artifacts = map[revision.Digest]compile.Artifacts{}
	}
	r.comp.artifacts[rev(content).Digest] = a
}

// needing returns a pipeline run that accepted the Revision of content, which
// needs one of everything: a pinned image, a pinned file, a Plugin and a
// policy artifact.
func (r *rig) needing(content string) *pipeline.Result {
	r.runs(content, compile.Artifacts{Plugins: []string{pluginImage}, Policies: []string{policyRef}})
	return pinning(content)
}

// keptOf is what the cache is asked to keep for the Revision of
// needing(content).
func keptOf(content string) string {
	return "image " + pinnedImage + " file shop.pb=file of " + content + " Plugin " + pluginImage + " policy " + policyRef
}

// fakeCache is the Node's artifact cache. Keep records what it is asked to
// keep and what candidate.json named then, and answers as keepFn says.
type fakeCache struct {
	mu     sync.Mutex
	r      *rig
	kept   []string
	named  []revision.Digest
	keepFn func(ctx context.Context) error
}

func (*fakeCache) Key(_ string, d revision.Digest) string { return d.String() }

func (*fakeCache) Read(context.Context, string, revision.Digest, int64) ([]byte, error) {
	return nil, errors.New("the fake pipeline reads no file")
}

func (f *fakeCache) Keep(ctx context.Context, pins pinned.Pins, plugins, policies []string) error {
	cand, _, _ := f.r.store.Pointers()
	var out []string
	for _, i := range pins.Images {
		out = append(out, "image "+i)
	}
	for _, p := range pins.Files {
		out = append(out, "file "+p.Path+"="+string(p.Data))
	}
	for _, p := range plugins {
		out = append(out, "Plugin "+p)
	}
	for _, p := range policies {
		out = append(out, "policy "+p)
	}
	f.mu.Lock()
	f.kept = append(f.kept, strings.Join(out, " "))
	f.named = append(f.named, cand)
	fn := f.keepFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

// answer sets what Keep answers from now on.
func (f *fakeCache) answer(fn func(ctx context.Context) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keepFn = fn
}

// calls returns what Keep was asked to keep.
func (f *fakeCache) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.kept)
}

// withCache gives the rig's Node the artifact cache f.
func withCache(f *fakeCache) rigOption {
	return func(r *rig) { f.r, r.cfg.Pinned, r.cfg.Cache = r, f, f }
}

// owes reports whether the loader still holds something for the cache to keep.
func (r *rig) owes() bool {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	return !r.l.needs.empty()
}

// names reports whether both files of lkg/ name the Revision of content.
func (r *rig) names(content string) bool {
	cand, last, _ := r.store.Pointers()
	return cand == rev(content).Digest && last == rev(content).Digest
}

// TestKeptBeforeTheCandidate: an activated Revision is written under lkg/ once
// the artifact cache holds everything a restart needs of it, the pinned files
// with their content, the pinned images, and the Plugin and policy artifacts
// its snapshot runs, and not before, in file mode as in Control mode; the
// loader then lets go of the content. A Revision that needs nothing asks for
// nothing.
func TestKeptBeforeTheCandidate(t *testing.T) {
	check := func(t *testing.T, r *rig, f *fakeCache, offer func(res *pipeline.Result, content string)) {
		t.Helper()
		offer(r.needing("B"), "B")
		r.waitActive("B")
		waitFor(t, "the candidate B", func() bool { cand, _, _ := r.store.Pointers(); return cand == rev("B").Digest })
		r.idle()
		if got, want := f.calls(), []string{keptOf("B")}; !slices.Equal(got, want) {
			t.Fatalf("kept %q, want %q", got, want)
		}
		if f.named[0] != rev("A").Digest {
			t.Errorf("candidate.json named %s while the cache took what B needs, want A", f.named[0].Short())
		}
		if r.owes() {
			t.Error("the loader holds the pinned content after the cache took it")
		}
		offer(result("C"), "C")
		r.waitActive("C")
		waitFor(t, "the candidate C", func() bool { cand, _, _ := r.store.Pointers(); return cand == rev("C").Digest })
		if got := f.calls(); len(got) != 1 {
			t.Errorf("kept %q for a Revision that needs nothing", got[1:])
		}
	}
	t.Run("file mode", func(t *testing.T) {
		f := &fakeCache{}
		r := newRig(t, withCache(f))
		r.start()
		r.booted()
		check(t, r, f, func(res *pipeline.Result, _ string) { r.l.Offer(load(res)) })
	})
	t.Run("Control mode", func(t *testing.T) {
		f := &fakeCache{}
		r, _ := controlRig(t, withCache(f))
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

// TestWhatCannotBeKeptHoldsLastKnownGoodBack: a cache that does not take one
// thing the active Revision needs, of any kind, is a failed write of lkg/. The
// Revision serves, lkg/ keeps naming the one before it, with which a restart
// starts, and lkg_write_failed is raised, until the cache takes it.
func TestWhatCannotBeKeptHoldsLastKnownGoodBack(t *testing.T) {
	image, file := pinning("B"), pinning("B")
	image.Validated.PinnedFiles = nil
	for _, tt := range []struct {
		name, kept string
		res        *pipeline.Result
		runs       compile.Artifacts
	}{
		{name: "a Plugin artifact", res: result("B"), runs: compile.Artifacts{Plugins: []string{pluginImage}}, kept: "Plugin " + pluginImage},
		{name: "a policy artifact", res: result("B"), runs: compile.Artifacts{Policies: []string{policyRef}}, kept: "policy " + policyRef},
		{name: "a pinned image", res: image, kept: "image " + pinnedImage},
		{name: "a pinned file", res: file, kept: "image " + pinnedImage + " file shop.pb=file of B"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeCache{}
			r := newRig(t, withCache(f))
			r.runs("B", tt.runs)
			r.start()
			r.booted()
			f.answer(func(context.Context) error { return errors.New("no space left on device") })
			r.l.Offer(load(tt.res))
			r.waitActive("B")
			waitFor(t, "lkg_write_failed", func() bool { return r.lkgStat.raised("lkg_write_failed") })
			r.idle()
			if !r.names("A") {
				t.Error("lkg/ names B while the cache lacks what it needs")
			}
			f.answer(nil)
			r.armed(lkg.RetryDelay(1))
			r.clk.Advance(lkg.RetryDelay(1))
			waitFor(t, "lkg/ naming B", func() bool { return r.names("B") && !r.lkgStat.raised("lkg_write_failed") })
			if got, want := f.calls(), []string{tt.kept, tt.kept}; !slices.Equal(got, want) {
				t.Errorf("kept %q, want %q", got, want)
			}
		})
	}
}

// TestKeepIsTriedAgain: a cache that does not take what the active Revision
// needs is asked again, with the content of the pinned files, after the delays
// of a failed write. A newer Revision takes the place of the one that waits.
func TestKeepIsTriedAgain(t *testing.T) {
	f := &fakeCache{}
	r := newRig(t, withCache(f))
	r.start()
	r.booted()
	f.answer(func(context.Context) error { return errors.New("no space left on device") })
	r.l.Offer(load(r.needing("B")))
	r.waitActive("B")
	waitFor(t, "lkg_write_failed", func() bool { return r.lkgStat.raised("lkg_write_failed") })
	r.idle()
	recs := r.logs.find("Last-Known-Good write failed")
	if len(recs) != 1 || !strings.Contains(recs[0].attrs["error"].(string), "what a restart needs in the artifact cache: no space left") || recs[0].attrs["retry_in"] != "1s" {
		t.Fatalf("records %+v, want one with the cache's error and a retry in 1 s", recs)
	}
	r.armed(lkg.RetryDelay(1))
	r.clk.Advance(lkg.RetryDelay(1))
	waitFor(t, "the first retry", func() bool { return len(r.logs.find("Last-Known-Good write failed")) == 2 })
	r.idle()

	r.l.Offer(load(r.needing("C")))
	r.waitActive("C")
	waitFor(t, "the write of C", func() bool { return len(r.logs.find("Last-Known-Good write failed")) == 3 })
	r.idle()
	f.answer(nil)
	r.armed(lkg.RetryDelay(3))
	r.clk.Advance(lkg.RetryDelay(3))
	waitFor(t, "lkg/ naming C", func() bool { return r.names("C") && !r.lkgStat.raised("lkg_write_failed") })
	r.idle()
	if got, want := f.calls(), []string{keptOf("B"), keptOf("B"), keptOf("C"), keptOf("C")}; !slices.Equal(got, want) {
		t.Errorf("kept %q, want %q", got, want)
	}
	if r.owes() {
		t.Error("the loader holds the pinned content after the cache took it")
	}
}

// TestKeptWithinTheDeadline: a registry that hangs while the cache takes a
// lost artifact again never holds the loader past one compile deadline, which
// starts with the write, so the watchdog's probe is answered; the write is
// tried again.
func TestKeptWithinTheDeadline(t *testing.T) {
	f := &fakeCache{}
	r := newRig(t, withCache(f))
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
	r.l.Offer(load(r.needing("B")))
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

// TestStopWhileKeeping: a Drain ends the write of lkg/ quietly: it is no
// failure, and the lock and lkg/ pass to any successor.
func TestStopWhileKeeping(t *testing.T) {
	f := &fakeCache{}
	r := newRig(t, withCache(f))
	r.start()
	r.booted()
	hung := make(chan struct{}, 1)
	f.answer(func(ctx context.Context) error {
		hung <- struct{}{}
		<-ctx.Done()
		return context.Cause(ctx)
	})
	r.l.Offer(load(r.needing("B")))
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

// TestSuccessorKeepsOnceItTookTheLock: a handover successor touches nothing
// before it holds the lock; then it makes the cache hold what its active
// Revision needs, although lkg/ names that Revision already, and lets go of
// the content.
func TestSuccessorKeepsOnceItTookTheLock(t *testing.T) {
	f := &fakeCache{}
	r := newRig(t, withSuccessorBoot(), withCache(f))
	r.held.Store(false)
	r.writeLKG("H")
	r.canon.results = map[string]*pipeline.Result{"H": r.needing("H")}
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

// TestNodeWithoutACache: a Node without an artifact cache keeps nothing, and
// lkg/ names each Revision it activates.
func TestNodeWithoutACache(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	r.l.Offer(load(r.needing("B")))
	r.waitActive("B")
	waitFor(t, "lkg/ naming B", func() bool { return r.names("B") })
	if r.owes() {
		t.Error("the loader holds something for a cache the Node does not have")
	}
}
