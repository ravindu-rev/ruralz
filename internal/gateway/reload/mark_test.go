// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
)

// TestSequenceMarkFollowsActivation checks the OCI sequence mark
// (docs/architecture/03-data-plane.md "Last-Known-Good files"): written to
// lkg/sequence.json after the candidate of the Revision whose signature
// bound it, once that Revision activates; a Revision that fails
// activation, or a load without a mark, leaves it.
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
