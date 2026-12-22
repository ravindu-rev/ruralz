// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// keys returns the keys of a bucket.
func (w *world) keys(bucket string) []string {
	w.t.Helper()
	var out []string
	w.view(func(v controlstore.View) {
		v.Records(bucket, "", func(r controlstore.Record) bool {
			out = append(out, r.Key)
			return true
		})
	})
	return out
}

// TestRolloutsAreRetained keeps the newest Rollouts of a Cluster with their
// bitmaps, and beyond them those of the rollback targets.
func TestRolloutsAreRetained(t *testing.T) {
	w, first := servedWorld(t, 2, nil)
	complete := []controlstore.Digest{first}
	for i := range 11 {
		d := w.build("prod", commit(fmt.Sprintf("good%d", i)), fmt.Sprintf("good %d", i))
		w.until("complete", time.Minute, w.is("eu", d, fleet.RolloutComplete))
		complete = append(complete, d)
	}
	var failed []controlstore.Digest
	for i := range RolloutsKept + 5 {
		d := w.build("prod", commit(fmt.Sprintf("bad%d", i)), fmt.Sprintf("bad %d", i))
		w.compiler.codes[d] = []string{"RZ-CFG-045"}
		w.all("eu", d, fault{nack: "RZ-CFG-045", claims: true})
		w.until("rolled back", time.Minute, w.is("eu", d, fleet.RolloutRolledBack))
		failed = append(failed, d)
	}
	w.pass(10 * time.Second)

	targets := complete[len(complete)-fleet.TargetsKept:]
	rs := w.rollouts("eu")
	if len(rs) != RolloutsKept+fleet.TargetsKept {
		t.Errorf("%d Rollouts are kept, want the newest %d and those of %d rollback targets", len(rs), RolloutsKept, fleet.TargetsKept)
	}
	for i, r := range rs {
		if i < RolloutsKept && r.Digest != failed[len(failed)-1-i] {
			t.Errorf("Rollout %d is of %s", i, r.Digest)
		}
		if i >= RolloutsKept && !slices.Contains(targets, r.Digest) {
			t.Errorf("the old Rollout %s of %s is no target's", r.ID, r.Digest)
		}
	}
	acks := w.keys(fleet.BucketRolloutAcks)
	for _, key := range acks {
		if !slices.ContainsFunc(rs, func(r fleet.Rollout) bool { return fleet.Key("eu", r.ID) == key }) {
			t.Errorf("the bitmap %s has no Rollout", key)
		}
	}
	if len(acks) != fleet.TargetsKept {
		t.Errorf("%d bitmaps are kept, want those of the %d Rollouts whose Nodes acknowledged them", len(acks), fleet.TargetsKept)
	}
	// The oldest target still is one.
	if _, err := w.e.StartRollout(t.Context(), "eu", targets[0], operator("omar")); codeOf(err) != CodeHeld {
		t.Errorf("a revert to the oldest target = %v, want RZ-CP-006", err)
	}
	if n := len(w.term.plans) + len(w.term.verdicts) + len(w.term.probes); n > 4 {
		t.Errorf("the term remembers %d plans, verdicts and probes", n)
	}
}

// TestPromotionsAreRetained keeps the newest promotions of an Environment
// and, however old, the last complete one.
func TestPromotionsAreRetained(t *testing.T) {
	w, a := servedWorld(t, 1, nil)
	approved := true
	w.environment("prod", &v1alpha1.Promotion{RequireApproval: &approved})
	for i := range PromotionsKept + 5 {
		w.build("prod", commit(fmt.Sprintf("c%d", i)), fmt.Sprintf("content %d", i))
		w.pass(5 * time.Second)
	}
	w.pass(10 * time.Second)
	ps := w.promotions("prod")
	if len(ps) != PromotionsKept+1 {
		t.Fatalf("%d promotions are kept, want the newest %d and the last complete one", len(ps), PromotionsKept)
	}
	if p := ps[0]; p.Digest != a || p.State != fleet.PromotionComplete {
		t.Errorf("the oldest promotion kept is %+v, want the last complete one", p)
	}
	if p := ps[len(ps)-1]; p.State != fleet.PromotionAwaitingApproval || p.Source.Ref != fmt.Sprintf("c%d", PromotionsKept+4) {
		t.Errorf("the newest promotion is %+v", p)
	}
}

// TestNothingIsDeletedInTheRestoreHold keeps every record of a backup until
// the hold is confirmed.
func TestNothingIsDeletedInTheRestoreHold(t *testing.T) {
	w, _ := servedWorld(t, 1, nil)
	w.pass(ReconnectGrace)
	w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
	for i := range PromotionsKept + 4 {
		w.build("prod", commit(fmt.Sprintf("b%d", i)), fmt.Sprintf("content %d", i))
		w.pass(5 * time.Second)
	}
	w.pass(time.Minute)
	if n := len(w.promotions("prod")); n != PromotionsKept+5 {
		t.Fatalf("%d promotions are recorded in the hold", n)
	}
	w.confirm()
	w.pass(time.Minute)
	if n := len(w.promotions("prod")); n > PromotionsKept+1 {
		t.Errorf("%d promotions are recorded after it", n)
	}
}
