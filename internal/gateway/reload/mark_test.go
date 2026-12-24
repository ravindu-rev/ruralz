// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
)

// signedLoad returns a load of content whose OCI signature bound sequence seq
// on the manifest named by manifest.
func signedLoad(content string, seq uint64, manifest string) source.Load {
	ld := load(result(content))
	ld.Verified = true
	ld.Mark = &lkg.Mark{Environment: "prod", Sequence: seq, Manifest: revision.Sum([]byte(manifest))}
	return ld
}

// TestSequenceMarkFollowsActivation checks the OCI sequence mark
// (docs/architecture/03-data-plane.md "Last-Known-Good files"): held once
// the Revision whose signature bound it activates and written to
// lkg/sequence.json before that Revision's candidate; a Revision that
// fails activation, or a load without a mark, leaves it.
func TestSequenceMarkFollowsActivation(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	if _, ok, err := r.store.Mark(); ok || err != nil {
		t.Fatalf("Mark() before any OCI load = %v, %v", ok, err)
	}

	b := load(result("B"))
	b.Verified = true
	b.Mark = &lkg.Mark{Environment: "prod", Sequence: 7, Manifest: revision.Sum([]byte("manifest B"))}
	r.l.Offer(b)
	r.waitActive("B")
	waitFor(t, "the mark of B", func() bool {
		m, ok, err := r.store.Mark()
		return err == nil && ok && m == *b.Mark
	})
	if cand, _, _ := r.store.Pointers(); cand != rev("B").Digest {
		t.Fatalf("candidate.json names %s, want B", cand.Short())
	}

	// A Revision that fails activation leaves the mark.
	failed := load(failedResult(diag.List{finding("RZ-CFG-005", 1, "rejected")}))
	failed.Mark = &lkg.Mark{Environment: "prod", Sequence: 8, Manifest: revision.Sum([]byte("manifest C"))}
	r.l.Offer(failed)
	// A directory load activates without a mark of its own.
	r.l.Offer(load(result("D")))
	r.waitActive("D")
	waitFor(t, "lkg/ naming D", func() bool {
		cand, last, _ := r.store.Pointers()
		return cand == rev("D").Digest && last == rev("D").Digest
	})
	if m, ok, err := r.store.Mark(); err != nil || !ok || m != *b.Mark {
		t.Fatalf("Mark() = %+v, %v, %v, want B's mark kept", m, ok, err)
	}
}

// TestStaleSequenceRefusedAtActivation checks the mark at activation: a
// load bound against an older mark, as a pull in flight while another
// Revision activated, is refused with RZ-CFG-033 below the mark the Node
// holds and at it on another manifest, and the active Revision keeps
// serving.
func TestStaleSequenceRefusedAtActivation(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	r.l.Offer(signedLoad("B", 7, "manifest B"))
	r.waitActive("B")
	if held, ok := r.store.Held(); !ok || held.Sequence != 7 {
		t.Fatalf("Held() = %+v, %v, want sequence 7", held, ok)
	}

	for i, ld := range []source.Load{signedLoad("C", 6, "manifest C"), signedLoad("C", 7, "manifest C")} {
		r.l.Offer(ld)
		waitFor(t, "the refusal", func() bool { return r.metrics.rejections("RZ-CFG-033") == i+1 })
		waitFor(t, "the loader to settle", r.settled)
		if r.active() != rev("B").Digest {
			t.Fatalf("load %d: active %s, want B", i, r.active().Short())
		}
	}
	recs := r.logs.find("revision rejected")
	if len(recs) != 2 {
		t.Fatalf("%d rejection records, want 2", len(recs))
	}
	for i, want := range []string{"is below the high-water mark 7", "equals the high-water mark the Node holds"} {
		if got := fmt.Sprint(recs[i].attrs["findings"]); !strings.Contains(got, want) {
			t.Errorf("rejection %d findings %s, want %q", i, got, want)
		}
	}
	r.l.Offer(signedLoad("D", 8, "manifest D"))
	r.waitActive("D")
	waitFor(t, "the mark of D", func() bool {
		m, ok, err := r.store.Mark()
		return err == nil && ok && m.Sequence == 8
	})
}

// TestRenderedActiveRevisionRaisesTheMark checks a re-push of the active
// Revision: its higher sequence becomes the mark, held and written,
// without an activation, so a sequence between the two is refused.
func TestRenderedActiveRevisionRaisesTheMark(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	r.l.Offer(signedLoad("B", 7, "manifest B"))
	r.waitActive("B")
	compiled := len(r.comp.calls())

	again := signedLoad("B", 9, "manifest B again")
	r.l.Offer(again)
	waitFor(t, "the mark of the re-push", func() bool {
		m, ok, err := r.store.Mark()
		return err == nil && ok && m == *again.Mark
	})
	waitFor(t, "the loader to settle", r.settled)
	if n := len(r.comp.calls()); n != compiled {
		t.Fatalf("compiled %d times after a re-push of the active Revision, want %d", n, compiled)
	}
	if held, _ := r.store.Held(); held != *again.Mark {
		t.Fatalf("Held() = %+v, want %+v", held, *again.Mark)
	}

	r.l.Offer(signedLoad("C", 8, "manifest C"))
	waitFor(t, "the refusal", func() bool { return r.metrics.rejections("RZ-CFG-033") == 1 })
	waitFor(t, "the loader to settle", r.settled)
	if r.active() != rev("B").Digest {
		t.Fatalf("active %s, want B", r.active().Short())
	}
}

// TestLoadOfTheActiveRevisionReplacesAnActivationInFlight checks that a
// load rendering the active Revision while another activates is not
// dropped: once the other swaps, the source's latest Revision activates
// again.
func TestLoadOfTheActiveRevisionReplacesAnActivationInFlight(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	r.comp.script(rev("B").Digest, func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		<-release
		return r.comp.make(in), nil, nil
	})
	r.start()
	r.booted()
	if r.active() != rev("A").Digest {
		t.Fatalf("active %s, want A", r.active().Short())
	}
	r.l.Offer(load(result("B")))
	waitFor(t, "B to compile", func() bool { return r.ev.has("compile:" + rev("B").Digest.Short()) })
	r.l.Offer(load(result("A")))
	close(release)
	waitFor(t, "A to activate again", func() bool {
		return r.metrics.activations() == 3 && r.active() == rev("A").Digest
	})
	waitFor(t, "the loader to settle", r.settled)
}

// TestMarkWrittenBeforeTheCandidate checks the write order: while
// sequence.json cannot be written, the candidate does not name the
// Revision the mark belongs to, and both are written once the mark can
// be, so a restart never finds a candidate above the mark on disk.
func TestMarkWrittenBeforeTheCandidate(t *testing.T) {
	r := newRig(t)
	r.start()
	r.booted()
	waitFor(t, "lkg/ naming A", func() bool {
		cand, last, _ := r.store.Pointers()
		return cand == rev("A").Digest && last == rev("A").Digest
	})
	// A non-empty directory where sequence.json goes fails the mark's
	// write.
	blocker := r.store.Path(lkg.SequenceFile)
	if err := os.MkdirAll(filepath.Join(blocker, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	b := signedLoad("B", 7, "manifest B")
	r.l.Offer(b)
	r.waitActive("B")
	waitFor(t, "lkg_write_failed", func() bool { return r.lkgStat.raised("lkg_write_failed") })
	r.idle()
	if cand, last, _ := r.store.Pointers(); cand != rev("A").Digest || last != rev("A").Digest {
		t.Fatalf("lkg/ names %s and %s while the mark cannot be written, want A", cand.Short(), last.Short())
	}
	if recs := r.logs.find("Last-Known-Good write failed"); len(recs) != 1 || !strings.Contains(fmt.Sprint(recs[0].attrs["error"]), lkg.SequenceFile) {
		t.Fatalf("records %+v, want one naming %s", recs, lkg.SequenceFile)
	}
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	r.armed(lkg.RetryDelay(1))
	r.clk.Advance(lkg.RetryDelay(1))
	waitFor(t, "the mark and the candidate", func() bool {
		m, ok, err := r.store.Mark()
		cand, last, _ := r.store.Pointers()
		return err == nil && ok && m == *b.Mark && cand == rev("B").Digest && last == rev("B").Digest &&
			!r.lkgStat.raised("lkg_write_failed")
	})
}
