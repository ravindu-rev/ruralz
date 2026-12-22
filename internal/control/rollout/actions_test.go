// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// history starts a world whose Cluster "eu" of n Nodes completed the
// changes "a", "b" and "c" one after the other, and returns their
// Revisions.
func history(t *testing.T, n int) (w *world, a, b, c controlstore.Digest) {
	t.Helper()
	w, a = servedWorld(t, n, nil)
	b = w.build("prod", commit("b"), "content b")
	w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	c = w.build("prod", commit("c"), "content c")
	w.until("complete", 2*time.Minute, w.is("eu", c, fleet.RolloutComplete))
	w.pass(30 * time.Second)
	return w, a, b, c
}

// TestRevertToTheReplacedRevision starts a Rollout of the Revision the last one replaced: it
// needs no approval and no promotion, and follows the Cluster's settings.
func TestRevertToTheReplacedRevision(t *testing.T) {
	w, _, b, c := history(t, 20)
	w.environment("prod", after("staging", true))
	w.cluster("eu", "prod", baked(10, time.Minute))
	r, err := w.e.StartRollout(t.Context(), "eu", b, operator("omar"))
	if err != nil {
		t.Fatal(err)
	}
	if r.State != fleet.RolloutPending || r.StartedBy != "omar" || r.Held != nil || r.Previous != c || r.Promotion != "" || r.Source.Ref != "b" {
		t.Errorf("the revert is %+v", r)
	}
	if e := w.entries(r.ID + " of Cluster eu: pending, revert started by omar"); len(e) != 1 || e[0].Actor.Name != "omar" || e[0].Role != "operator" || !slices.Equal(e[0].Digests, []string{b.String()}) {
		t.Errorf("the revert is audited as %+v", e)
	}
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	w.until("complete", 20*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	if w.running("eu", b) != 20 || w.promotedDigest("eu") != b {
		t.Errorf("%d of 20 Nodes run the target", w.running("eu", b))
	}
	w.pass(time.Minute)
	if n := len(w.promotions("prod")); n != 3 {
		t.Errorf("the revert changed the promotions: %d", n)
	}
}

// TestRefusedReverts answers each revert that may not start with its code
// and records nothing.
func TestRefusedReverts(t *testing.T) {
	tests := map[string]struct {
		cluster string
		// prepare returns the target.
		prepare func(w *world, a, b, c controlstore.Digest) controlstore.Digest
		code    string
		missing bool
	}{
		"an unknown Cluster": {
			cluster: "nowhere", missing: true,
			prepare: func(_ *world, _, b, _ controlstore.Digest) controlstore.Digest { return b },
		},
		"a Revision of another Environment": {
			code: CodeEnvironment,
			prepare: func(w *world, _, _, _ controlstore.Digest) controlstore.Digest {
				w.environment("dev", nil)
				return w.build("dev", commit("d"), "content of dev")
			},
		},
		"a Revision nobody recorded": {
			code: CodeNeverComplete,
			prepare: func(*world, controlstore.Digest, controlstore.Digest, controlstore.Digest) controlstore.Digest {
				return digest("x")
			},
		},
		"a Revision that rolled back": {
			code: CodeNeverComplete,
			prepare: func(w *world, _, _, _ controlstore.Digest) controlstore.Digest {
				d := w.build("prod", commit("d"), "content d")
				w.compiler.codes[d] = []string{"RZ-CFG-045"}
				w.all("eu", d, fault{nack: "RZ-CFG-045", claims: true})
				w.until("rolled back", 5*time.Minute, w.is("eu", d, fleet.RolloutRolledBack))
				return d
			},
		},
		"the Revision served": {
			code:    CodeTransition,
			prepare: func(_ *world, _, _, c controlstore.Digest) controlstore.Digest { return c },
		},
		"a tombstoned Revision": {
			code: CodeTombstoned,
			prepare: func(w *world, _, b, _ controlstore.Digest) controlstore.Digest {
				w.put(fleet.BucketTombstones, fleet.Key("prod", b.String()), fleet.Tombstone{Environment: "prod", Digest: b, At: w.now()})
				return b
			},
		},
		"another active Rollout": {
			code: CodeActive,
			prepare: func(w *world, a, b, _ controlstore.Digest) controlstore.Digest {
				if _, err := w.e.StartRollout(w.t.Context(), "eu", a, operator("omar")); codeOf(err) != CodeHeld {
					w.t.Fatal(err)
				}
				return b
			},
		},
		"a restore hold": {
			code: CodeTransition,
			prepare: func(w *world, _, b, _ controlstore.Digest) controlstore.Digest {
				w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
				return b
			},
		},
		"Nodes that serve too low a schema level": {
			code: CodeSkew,
			prepare: func(w *world, _, b, _ controlstore.Digest) controlstore.Digest {
				w.of("eu")[1].status.SchemaLevels = nil
				w.pass(10 * time.Second)
				return b
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			w, a, b, c := history(t, 3)
			d := test.prepare(w, a, b, c)
			before := len(w.rollouts("eu"))
			if test.cluster == "" {
				test.cluster = "eu"
			}
			r, err := w.e.StartRollout(t.Context(), test.cluster, d, operator("omar"))
			if errors.Is(err, access.ErrNotFound) != test.missing || codeOf(err) != test.code || r.ID != "" {
				t.Errorf("StartRollout = %+v, %v, want %s", r, err, test.code)
			}
			if n := len(w.rollouts("eu")); n != before {
				t.Errorf("%d Rollouts are recorded, want %d", n, before)
			}
		})
	}
}

// TestRollbackTargetsEnd refuses a Revision that is not among the last ten
// complete in the Cluster anymore.
func TestRollbackTargetsEnd(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	w.join("eu", 1)
	var all []controlstore.Digest
	for i := range fleet.TargetsKept + 1 {
		ref := fmt.Sprintf("c%d", i)
		d := w.build("prod", commit(ref), "content "+ref)
		w.until("complete", 2*time.Minute, w.is("eu", d, fleet.RolloutComplete))
		all = append(all, d)
	}
	if _, err := w.e.StartRollout(t.Context(), "eu", all[0], operator("omar")); codeOf(err) != CodeNeverComplete {
		t.Errorf("the eleventh Revision back starts a Rollout: %v", err)
	}
	r, err := w.e.StartRollout(t.Context(), "eu", all[1], operator("omar"))
	if codeOf(err) != CodeHeld || r.Held == nil {
		t.Errorf("the tenth Revision back gives %+v, %v, want a held Rollout", r, err)
	}
}

// TestHeldRevert holds the reverts that need another approver, for every
// reason there is, until one approves.
func TestHeldRevert(t *testing.T) {
	tests := map[string]struct {
		older  bool
		impact Impact
		want   []fleet.HeldReason
	}{
		"an older target":    {older: true, want: []fleet.HeldReason{fleet.HeldOlderTarget}},
		"security impact":    {impact: Impact{Classes: schemaidx.ImpactSecurity | schemaidx.ImpactRouting}, want: []fleet.HeldReason{fleet.HeldSecurityImpact}},
		"a Capability grant": {impact: Impact{CapabilityGrant: true}, want: []fleet.HeldReason{fleet.HeldCapabilityGrant}},
		"an unknown diff":    {impact: Impact{Unknown: true}, want: []fleet.HeldReason{fleet.HeldUnknownImpact}},
		"everything": {
			older: true, impact: Impact{Classes: schemaidx.ImpactSecurity, CapabilityGrant: true},
			want: []fleet.HeldReason{fleet.HeldOlderTarget, fleet.HeldSecurityImpact, fleet.HeldCapabilityGrant},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			w, a, b, c := history(t, 3)
			d := b
			if test.older {
				d = a
			}
			w.compiler.impacts[d] = test.impact
			r, err := w.e.StartRollout(t.Context(), "eu", d, operator("omar"))
			if codeOf(err) != CodeHeld || r.Held == nil || !slices.Equal(r.Held.Reasons, test.want) || r.Held.Needs != 1 {
				t.Fatalf("StartRollout = %+v, %v, want it held for %v", r, err, test.want)
			}
			w.pass(2 * time.Minute)
			if got := w.last("eu"); got.ID != r.ID || got.State != fleet.RolloutPending || w.running("eu", c) != 3 {
				t.Fatalf("the held revert is %+v", got)
			}
			if n := (*w.e.notes.Load())[r.ID]; n.Code != CodeHeld {
				t.Errorf("the revert waits for %+v", n)
			}
			for _, user := range []string{"omar", "alice", ""} {
				if _, err := w.e.ApproveRollout(t.Context(), r.ID, d, operator(user)); codeOf(err) != access.CodeDenied {
					t.Errorf("%q approves the revert: %v", user, err)
				}
			}
			if e := w.entries(r.ID + " of Cluster eu: approval refused"); len(e) != 3 || e[0].Result != audit.ResultFailure || e[0].Actor.Name != "omar" {
				t.Errorf("the refusals are audited as %+v", e)
			}
			if _, err := w.e.ApproveRollout(t.Context(), r.ID, c, operator("bob")); codeOf(err) != CodeTransition {
				t.Errorf("a revert to another Revision than the one shown is approved: %v", err)
			}
			got, err := w.e.ApproveRollout(t.Context(), r.ID, d, operator("bob"))
			if err != nil || !got.Held.Released() || got.Held.Approvals[0].User != "bob" {
				t.Fatalf("ApproveRollout = %+v, %v", got, err)
			}
			w.until("complete", 2*time.Minute, w.is("eu", d, fleet.RolloutComplete))
			if _, err := w.e.ApproveRollout(t.Context(), r.ID, d, operator("carol")); codeOf(err) != CodeTransition {
				t.Errorf("a complete Rollout is approved: %v", err)
			}
		})
	}
}

// TestHeldRevertNeedsEveryApproval counts each approver once.
func TestHeldRevertNeedsEveryApproval(t *testing.T) {
	w, a, _, c := history(t, 3)
	r, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar"))
	if codeOf(err) != CodeHeld {
		t.Fatal(err)
	}
	r.Held.Needs = 2
	w.put(fleet.BucketRollouts, fleet.Key("eu", r.ID), r)
	for range 2 {
		got, err := w.e.ApproveRollout(t.Context(), r.ID, a, operator("bob"))
		if err != nil || len(got.Held.Approvals) != 1 {
			t.Fatalf("ApproveRollout = %+v, %v", got.Held, err)
		}
	}
	w.pass(time.Minute)
	if w.running("eu", c) != 3 {
		t.Error("one approval of two released the revert")
	}
	if _, err := w.e.ApproveRollout(t.Context(), r.ID, a, operator("carol")); err != nil {
		t.Fatal(err)
	}
	w.until("complete", 2*time.Minute, w.is("eu", a, fleet.RolloutComplete))
}

// TestRejectedRevert discards a held revert, which frees its Cluster for
// the next promotion.
func TestRejectedRevert(t *testing.T) {
	w, a, _, _ := history(t, 3)
	r, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar"))
	if codeOf(err) != CodeHeld {
		t.Fatal(err)
	}
	d := w.build("prod", commit("d"), "content d")
	w.pass(time.Minute)
	if p := w.newest("prod"); !strings.HasPrefix(p.Reason, "RZ-CP-009") {
		t.Errorf("the promotion waits for %q", p.Reason)
	}
	if err := w.e.RejectRollout(t.Context(), r.ID, d, "", operator("bob")); codeOf(err) != CodeTransition {
		t.Errorf("a revert to another Revision is rejected: %v", err)
	}
	if err := w.e.RejectRollout(t.Context(), r.ID, a, "not needed", operator("bob")); err != nil {
		t.Fatal(err)
	}
	if e := w.entries(r.ID + " of Cluster eu: rejected by bob, not needed"); len(e) != 1 {
		t.Errorf("the rejection is audited %d times", len(e))
	}
	if err := w.e.RejectRollout(t.Context(), r.ID, a, "", operator("bob")); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("a discarded revert is rejected again: %v", err)
	}
	w.until("complete", 2*time.Minute, w.is("eu", d, fleet.RolloutComplete))
	if err := w.e.RejectRollout(t.Context(), w.last("eu").ID, d, "", operator("bob")); codeOf(err) != CodeTransition {
		t.Errorf("a complete Rollout is rejected: %v", err)
	}
}

// TestHeldRevertOfARevokedKey discards a held revert once its target holds a
// revoked API key hash.
func TestHeldRevertOfARevokedKey(t *testing.T) {
	w, a, _, c := history(t, 3)
	r, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar"))
	if codeOf(err) != CodeHeld {
		t.Fatal(err)
	}
	w.put(fleet.BucketTombstones, fleet.Key("prod", a.String()), fleet.Tombstone{Environment: "prod", Digest: a, At: w.now()})
	w.pass(10 * time.Second)
	if got := w.last("eu"); got.Digest != c {
		t.Errorf("the revert to a tombstoned Revision is %+v", got)
	}
	if e := w.entries(r.ID + " of Cluster eu: discarded"); len(e) != 1 {
		t.Errorf("the discarded revert is audited %d times", len(e))
	}
}

// TestRevertComparesOnce tells the diff of a revert outside the engine's
// turn, and starts nothing when it cannot be compiled.
func TestRevertComparesOnce(t *testing.T) {
	w, _, b, _ := history(t, 3)
	w.compiler.calls, w.compiler.broken = 0, true
	if _, err := w.e.StartRollout(t.Context(), "eu", b, operator("omar")); err == nil || len(w.rollouts("eu")) != 3 {
		t.Errorf("a revert starts without its diff: %v", err)
	}
	w.compiler.broken = false
	if _, err := w.e.StartRollout(t.Context(), "eu", b, operator("omar")); err != nil {
		t.Fatal(err)
	}
	if w.compiler.calls != 2 {
		t.Errorf("the compiler was asked %d times, want once per revert", w.compiler.calls)
	}
}

// TestOperatorsOfARollout pauses, resumes and rolls back a Rollout under
// way, each audited with the operator.
func TestOperatorsOfARollout(t *testing.T) {
	w, a := servedWorld(t, 20, baked(10, time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	id := w.last("eu").ID
	if _, err := w.e.PauseRollout(t.Context(), "none", operator("omar")); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("a Rollout that does not exist is paused: %v", err)
	}
	r, err := w.e.PauseRollout(t.Context(), id, operator("omar"))
	if err != nil || r.State != fleet.RolloutPaused || r.PausedBy != "omar" {
		t.Fatalf("PauseRollout = %+v, %v", r, err)
	}
	w.pass(10 * time.Minute)
	if got := w.last("eu"); got.State != fleet.RolloutPaused || w.running("eu", b) != 2 {
		t.Fatalf("the paused Rollout is %+v", got)
	}
	if r, err = w.e.ResumeRollout(t.Context(), id, operator("rita")); err != nil || r.State != fleet.RolloutCanary {
		t.Fatalf("ResumeRollout = %+v, %v", r, err)
	}
	if _, err := w.e.ResumeRollout(t.Context(), id, operator("rita")); codeOf(err) != CodeTransition {
		t.Errorf("a Rollout that is not paused is resumed: %v", err)
	}
	w.until("progressing", 5*time.Minute, w.is("eu", b, fleet.RolloutProgressing))
	for range 2 {
		if r, err = w.e.RollbackRollout(t.Context(), id, operator("omar")); err != nil || r.Revert == nil || r.Revert.By != "omar" {
			t.Fatalf("RollbackRollout = %+v, %v", r, err)
		}
	}
	w.until("rolled back", 5*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
	if w.running("eu", a) != 20 {
		t.Errorf("%d of 20 Nodes returned", w.running("eu", a))
	}
	for _, want := range []string{"canary to paused by omar", "paused to canary by rita", "reverting, rolled back by omar"} {
		if e := w.entries(id + " of Cluster eu: " + want); len(e) != 1 || e[0].Actor.Kind != "user" {
			t.Errorf("the audit log holds %q as %+v", want, e)
		}
	}
	for what, act := range map[string]func() error{
		"paused":      func() error { _, err := w.e.PauseRollout(t.Context(), id, operator("omar")); return err },
		"resumed":     func() error { _, err := w.e.ResumeRollout(t.Context(), id, operator("omar")); return err },
		"rolled back": func() error { _, err := w.e.RollbackRollout(t.Context(), id, operator("omar")); return err },
	} {
		if err := act(); codeOf(err) != CodeTransition {
			t.Errorf("a Rollout that ended is %s: %v", what, err)
		}
	}
}

// TestOperatorsInTheRestoreHold lets an operator pause a restored Rollout
// and nothing that delivers.
func TestOperatorsInTheRestoreHold(t *testing.T) {
	w, _ := servedWorld(t, 20, baked(10, time.Hour))
	b := w.build("prod", commit("b"), "content b")
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
	id := w.last("eu").ID
	if r, err := w.e.PauseRollout(t.Context(), id, operator("omar")); err != nil || r.State != fleet.RolloutPaused {
		t.Fatalf("PauseRollout in the hold = %+v, %v", r, err)
	}
	node := w.of("eu")[0].status.NodeID
	for what, act := range map[string]func() error{
		"resumed":      func() error { _, err := w.e.ResumeRollout(t.Context(), id, operator("omar")); return err },
		"rolled back":  func() error { _, err := w.e.RollbackRollout(t.Context(), id, operator("omar")); return err },
		"re-delivered": func() error { return w.e.RedeliverNode(t.Context(), node, operator("omar")) },
	} {
		if err := act(); codeOf(err) != CodeTransition || !strings.Contains(err.Error(), "restore hold") {
			t.Errorf("in the restore hold something is %s: %v", what, err)
		}
	}
	w.pass(5 * time.Second)
	if n := (*w.e.notes.Load())[id]; !strings.Contains(n.Waiting, "restore hold") {
		t.Errorf("the Rollout waits for %+v", n)
	}
}

// TestOperatorsOfANode quarantines a Node until the Cluster's next
// assignment, and ends the quarantine with a re-delivery.
func TestOperatorsOfANode(t *testing.T) {
	w, a := servedWorld(t, 5, nil)
	node := w.of("eu")[2]
	id := node.status.NodeID
	for range 2 {
		if err := w.e.QuarantineNode(t.Context(), id, "disk replaced", operator("omar")); err != nil {
			t.Fatal(err)
		}
	}
	q := w.quarantined("eu")[id]
	if q.Reason != fleet.QuarantineOperator || q.By != "omar" || q.Detail != "disk replaced" || q.Seq != 1 {
		t.Errorf("the quarantine is %+v", q)
	}
	if e := w.entries("Node " + id + " of Cluster eu: operator, disk replaced"); len(e) != 1 || e[0].Action != audit.ActionNodeQuarantined || e[0].Actor.Name != "omar" {
		t.Errorf("the quarantine is audited as %+v", e)
	}
	acked := node.status.Acked
	if err := w.e.RedeliverNode(t.Context(), id, operator("omar")); err != nil {
		t.Fatal(err)
	}
	if e := w.entries("Node " + id + " of Cluster eu: re-delivery ordered by omar"); len(e) != 1 || e[0].Action != audit.ActionNodeRedelivered {
		t.Errorf("the re-delivery is audited as %+v", e)
	}
	if len(w.quarantined("eu")) != 0 {
		t.Error("the re-delivery left the quarantine")
	}
	sent := node.redelivered
	w.pass(10 * time.Second)
	if node.redelivered == sent || node.status.Acked != acked || node.status.ActiveDigest != a {
		t.Errorf("the Node acted on no re-delivery: %+v", node.status)
	}
	w.pass(2 * time.Minute)
	w.view(func(v controlstore.View) {
		if _, ok := v.Record(fleet.BucketRedeliveries, fleet.Key("eu", id)); ok {
			t.Error("the re-delivery the Node acknowledged is still recorded")
		}
	})

	// A quarantined Node takes no part in the next Rollout but receives it.
	if err := w.e.QuarantineNode(t.Context(), id, "", operator("omar")); err != nil {
		t.Fatal(err)
	}
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(time.Minute)
	if w.running("eu", b) != 5 || len(w.quarantined("eu")) != 0 {
		t.Errorf("%d of 5 Nodes run the next Revision, %v quarantined", w.running("eu", b), w.quarantined("eu"))
	}
}

// TestRefusedNodeActions refuses what is asked of a Node that is not there,
// was revoked, or has nothing to deliver.
func TestRefusedNodeActions(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	id := w.join("eu", 1)[0].status.NodeID
	w.pass(10 * time.Second)
	act := map[string]func(string) error{
		"re-delivery": func(id string) error { return w.e.RedeliverNode(t.Context(), id, operator("omar")) },
		"quarantine":  func(id string) error { return w.e.QuarantineNode(t.Context(), id, "", operator("omar")) },
	}
	for what, do := range act {
		if err := do("nowhere"); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("the %s of an unknown Node: %v", what, err)
		}
		if err := do(id); codeOf(err) != CodeTransition {
			t.Errorf("the %s in a Cluster without a Revision: %v", what, err)
		}
	}
	w.put(fleet.BucketNodes, id, fleet.Node{ID: id, Cluster: "eu", RevokedAt: w.now()})
	for what, do := range act {
		if err := do(id); codeOf(err) != CodeTransition || !strings.Contains(err.Error(), "revoked") {
			t.Errorf("the %s of a revoked Node: %v", what, err)
		}
	}
}

// TestActionsNeedTheLeader refuses every action with RZ-CP-004 on a replica
// that does not lead.
func TestActionsNeedTheLeader(t *testing.T) {
	w, a := servedWorld(t, 1, nil)
	w.term.End()
	w.term.End() // Ending a term twice does nothing.
	id, by := w.last("eu").ID, operator("omar")
	node := w.of("eu")[0].status.NodeID
	for what, act := range map[string]func() error{
		"start":     func() error { _, err := w.e.StartRollout(t.Context(), "eu", a, by); return err },
		"pause":     func() error { _, err := w.e.PauseRollout(t.Context(), id, by); return err },
		"approve":   func() error { _, err := w.e.ApproveRollout(t.Context(), id, a, by); return err },
		"reject":    func() error { return w.e.RejectRollout(t.Context(), id, a, "", by) },
		"promotion": func() error { _, err := w.e.RetryPromotion(t.Context(), id, by); return err },
		"node":      func() error { return w.e.RedeliverNode(t.Context(), node, by) },
		"drift":     func() error { _, err := w.e.Drift(t.Context()); return err },
	} {
		if err := act(); !errors.Is(err, controlstore.ErrNoLeader) || codeOf(err) != "RZ-CP-004" {
			t.Errorf("%s without leadership: %v", what, err)
		}
	}
	before := len(w.rollouts("eu"))
	w.build("prod", commit("b"), "content b")
	w.term.Pass(t.Context())
	if len(w.rollouts("eu")) != before {
		t.Error("a pass of a term that ended works")
	}
	w.term = nil
}

// TestRedeliveredNodeHasItsTimeAgain judges a Node that an operator had its
// assignment sent to again by the time since then, not since it was first
// sent it.
func TestRedeliveredNodeHasItsTimeAgain(t *testing.T) {
	for name, f := range map[string]fault{
		"it never answered":  {silent: true},
		"it lost its stream": {gone: true},
		"it answered NACKs":  {nack: "RZ-CFG-028"},
		// The stream reports that NACK until the Node answers again.
		"it claimed a failure": {nack: "RZ-CFG-009", claims: true},
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := servedWorld(t, 60, baked(5, 40*time.Minute))
			b := w.build("prod", commit("b"), "content b")
			w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
			r := w.last("eu")
			ids := make([]string, 0, 60)
			for _, n := range w.of("eu") {
				ids = append(ids, n.status.NodeID)
			}
			// One Node of the canary fails, which its Rollout bears.
			id := fleet.Order(r.ID, ids)[0]
			var bad *simNode
			for _, n := range w.of("eu") {
				if n.status.NodeID == id {
					bad = n
				}
			}
			bad.on[b] = f
			w.until("quarantined", 10*time.Minute, func() bool { return len(w.quarantined("eu")) == 1 })
			w.until("connected", time.Minute, func() bool { return bad.up })
			w.pass(10 * time.Minute)
			bad.on[b] = fault{delay: 50 * time.Second}
			if err := w.e.RedeliverNode(t.Context(), id, operator("omar")); err != nil {
				t.Fatal(err)
			}
			w.pass(2 * time.Minute)
			if q := w.quarantined("eu"); len(q) != 0 || bad.status.ActiveDigest != b || w.last("eu").State != fleet.RolloutCanary {
				t.Errorf("the re-delivered Node runs %s, quarantined %v, and the Rollout is %s", bad.status.ActiveDigest, q, w.last("eu").State)
			}
			w.until("complete", 2*time.Hour, w.is("eu", b, fleet.RolloutComplete))
		})
	}
}
