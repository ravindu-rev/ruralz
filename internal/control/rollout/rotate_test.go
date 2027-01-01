// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// nextKey creates the next online key, later than the one before.
func (w *world) nextKey() signed.OnlineKey {
	w.t.Helper()
	w.clk.Advance(time.Second)
	k, err := w.custody.Rotate(w.t.Context(), nil)
	if err != nil {
		w.t.Fatal(err)
	}
	return k
}

// onlineKeys returns the held online keys and the active one's ID.
func (w *world) onlineKeys() ([]signed.OnlineKey, string) {
	w.t.Helper()
	held, active, err := w.custody.OnlineKeys()
	if err != nil {
		w.t.Fatal(err)
	}
	return held, active
}

// signers returns how many committed signatures each online key made:
// those of Revision records, and of the assignments and promotions the
// Clusters are served.
func (w *world) signers() map[string]int {
	w.t.Helper()
	out := map[string]int{}
	w.view(func(v controlstore.View) {
		v.Records(fleet.BucketRevisionSignatures, "", func(r controlstore.Record) bool {
			out[keyOf(r.Value)]++
			return true
		})
		for _, c := range v.Clusters() {
			for _, a := range v.Assignments(c) {
				out[keyOf(a.Signed)]++
			}
			if p, ok := v.Promotion(c); ok {
				out[keyOf(p.Signed)]++
			}
		}
	})
	return out
}

// TestPlannedRotation switches to a new online key once every connected
// Node accepted the anchor set that adds it, signs again everything the old
// key signed without changing what any Node runs, and retires the old key
// once nothing needs it, in the middle of a Rollout.
func TestPlannedRotation(t *testing.T) {
	w, _ := servedWorld(t, 60, baked(10, 5*time.Minute))
	w.environment("dev", nil)
	w.cluster("lab", "dev", nil)
	w.join("lab", 3)
	for i := range 25 {
		// More Revisions than one pass signs again.
		w.build("dev", commit(fmt.Sprintf("d%d", i)), fmt.Sprintf("dev %d", i))
	}
	b := w.build("prod", commit("b"), "content b")
	w.until("canary acknowledged", time.Minute, func() bool { return w.last("eu").Digest == b && !w.last("eu").WindowAt.IsZero() })
	before := w.last("eu")
	runs := map[string]controlstore.Digest{}
	for _, n := range w.of("eu") {
		runs[n.status.NodeID] = n.status.ActiveDigest
	}
	held, old := w.onlineKeys()
	slow := w.of("lab")[1]
	slow.stale = true
	next := w.nextKey()
	w.anchor(false, held[0], next)
	w.pass(time.Minute)
	if _, active := w.onlineKeys(); active != old || w.signers()[next.KeyID] != 0 {
		t.Fatal("the new key signs before every connected Node verifies its signatures")
	}

	// The slow Node accepts the anchor set, and the switch begins.
	slow.stale = false
	needed := true
	w.options = nil
	w.e.o.Signs = func(id string) bool { return needed && id == old }
	w.until("signed again", time.Minute, func() bool {
		_, active := w.onlineKeys()
		return active == next.KeyID && w.signers()[old] == 0
	})
	for _, n := range w.of("eu") {
		if n.status.ActiveDigest != runs[n.status.NodeID] {
			t.Fatalf("Node %s runs another Revision after the rotation", n.status.NodeID)
		}
	}
	r := w.last("eu")
	if r.ID != before.ID || r.State != fleet.RolloutCanary || r.Plan != before.Plan || r.FirstSeq != before.FirstSeq || r.Seq <= before.Seq || !r.WindowAt.Equal(before.WindowAt) {
		t.Errorf("the rotation changed the Rollout from %+v to %+v", before, r)
	}
	w.pass(time.Minute)
	for _, n := range w.nodes {
		if st := n.status; !st.ActiveDigest.IsZero() && (st.ActiveSigningKeyID != next.KeyID || st.LKGSigningKeyID == old && st.LKGDigest == st.ActiveDigest) {
			t.Errorf("Node %s reports the keys %q and %q", st.NodeID, st.ActiveSigningKeyID, st.LKGSigningKeyID)
		}
	}

	// The canary Nodes keep a Last-Known-Good the old key signed until the
	// Rollout completed, and so does the key.
	if held, _ := w.onlineKeys(); len(held) != 2 {
		t.Fatal("the old key retired while a Node keeps a Revision it signed")
	}
	w.until("complete", 20*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(time.Minute)
	if held, _ := w.onlineKeys(); len(held) != 2 {
		t.Fatal("the old key retired while a revocation entry names it")
	}
	needed = false
	w.pass(10 * time.Second)
	if held, active := w.onlineKeys(); len(held) != 1 || active != next.KeyID {
		t.Errorf("%d keys are held, %s active", len(held), active)
	}
	for _, want := range []string{
		"online key " + next.KeyID + ": active", "Revision records signed again by online key " + next.KeyID, "online key " + old + ": retired",
	} {
		e := w.entries(want)
		if len(e) == 0 || (!strings.Contains(want, "signed again") && len(e) != 1) || e[0].Action != audit.ActionTrustPolicyChanged || e[0].Actor.Kind != audit.ActorSystem {
			t.Errorf("the audit log holds %q as %+v", want, e)
		}
	}
	if e := w.entries("Cluster eu: its assignments signed again by the new online key"); len(e) != 1 || e[0].Action != audit.ActionRolloutChanged {
		t.Errorf("the re-signed assignments are audited as %+v", e)
	}
	if n := len(w.quarantined()); n != 0 {
		t.Errorf("%d Nodes are quarantined after the rotation", n)
	}
}

// TestRotationWaitsForMissingNodes switches keys no sooner than every
// enrolled Node is connected or the reconnect grace passed.
func TestRotationWaitsForMissingNodes(t *testing.T) {
	w, _ := servedWorld(t, 5, nil)
	w.pass(5 * time.Minute)
	w.elect()
	w.of("eu")[0].drop(time.Time{})
	held, old := w.onlineKeys()
	next := w.nextKey()
	w.anchor(false, held[0], next)
	w.pass(ReconnectGrace - 10*time.Second)
	if _, active := w.onlineKeys(); active != old {
		t.Fatal("the new key signs while an enrolled Node may be on its way to another replica")
	}
	w.pass(20 * time.Second)
	if _, active := w.onlineKeys(); active != next.KeyID {
		t.Error("the new key does not sign once the reconnect grace passed")
	}
}

// TestRotationWaitsForTheDisturbedCluster waits for the missing Nodes of a
// Cluster whose regional relay was lost, and not for those that another Cluster
// misses for long.
func TestRotationWaitsForTheDisturbedCluster(t *testing.T) {
	for cluster, waits := range map[string]bool{"eu": true, "us": false} {
		t.Run(cluster, func(t *testing.T) {
			w, _ := servedWorld(t, 5, nil)
			w.of("eu")[0].drop(time.Time{})
			w.pass(ReconnectGrace + time.Minute)
			w.live.disturbCluster(cluster, w.now())
			held, old := w.onlineKeys()
			next := w.nextKey()
			w.anchor(false, held[0], next)
			w.pass(time.Minute)
			if _, active := w.onlineKeys(); (active == old) != waits {
				t.Errorf("key %s signs after a disturbance in %s, the new one is %s", active, cluster, next.KeyID)
			}
			w.pass(ReconnectGrace)
			if _, active := w.onlineKeys(); active != next.KeyID {
				t.Error("the new key does not sign once the reconnect grace passed")
			}
		})
	}
}

// TestRotationWithoutNodes completes where no Node ever enrolled.
func TestRotationWithoutNodes(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.build("prod", commit("a"), "content a")
	held, old := w.onlineKeys()
	next := w.nextKey()
	w.anchor(false, held[0], next)
	w.pass(30 * time.Second)
	if held, active := w.onlineKeys(); len(held) != 1 || active != next.KeyID || w.signers()[old] != 0 {
		t.Errorf("%d keys are held, %s active, the old one signed %d records", len(held), active, w.signers()[old])
	}
}

// TestRotationWaitsForTheRestoreHold changes no key during a restore hold.
func TestRotationWaitsForTheRestoreHold(t *testing.T) {
	w, _ := servedWorld(t, 3, nil)
	w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
	held, old := w.onlineKeys()
	next := w.nextKey()
	w.anchor(false, held[0], next)
	w.pass(time.Minute)
	if _, active := w.onlineKeys(); active != old || w.signers()[next.KeyID] != 0 {
		t.Error("a key changed in the restore hold")
	}
}

// TestSignatureOfAForgottenRevision deletes the signature record of a
// Revision that is not recorded anymore instead of signing it again.
func TestSignatureOfAForgottenRevision(t *testing.T) {
	w, _ := servedWorld(t, 2, nil)
	key := fleet.Key("prod", digest("gone").String())
	w.put(fleet.BucketRevisionSignatures, key, signed.Envelope{KeyID: "sha256:" + strings.Repeat("0", 64)})
	w.pass(10 * time.Second)
	w.view(func(v controlstore.View) {
		if _, ok := v.Record(fleet.BucketRevisionSignatures, key); ok {
			t.Error("the signature of a Revision that is gone stays")
		}
	})
}

// removal opens a new storeEpoch with a new key only, as after the active
// key leaked.
func (w *world) removal() signed.OnlineKey {
	w.t.Helper()
	next := w.nextKey()
	w.anchor(true, next)
	return next
}

// TestEmergencyRemoval signs everything again with the key left at once, at
// every stage of a Rollout, without waiting for any acknowledgment. The
// Rollout ends as it would have, and no Node runs another Revision for it.
func TestEmergencyRemoval(t *testing.T) {
	stages := map[string]struct {
		fault fault
		at    func(w *world, d controlstore.Digest) bool
		// act is what an operator does then.
		act  func(w *world, id string)
		want fleet.RolloutState
	}{
		"before the Rollout": {
			at:   func(*world, controlstore.Digest) bool { return true },
			want: fleet.RolloutComplete,
		},
		"canary": {
			at:   func(w *world, d controlstore.Digest) bool { return w.is("eu", d, fleet.RolloutCanary)() },
			want: fleet.RolloutComplete,
		},
		"canary acknowledged": {
			at: func(w *world, d controlstore.Digest) bool {
				r := w.last("eu")
				return r.Digest == d && !r.WindowAt.IsZero()
			},
			want: fleet.RolloutComplete,
		},
		"second batch": {
			at: func(w *world, d controlstore.Digest) bool {
				r := w.last("eu")
				return r.Digest == d && r.Dispatched == 2
			},
			want: fleet.RolloutComplete,
		},
		"final batch": {
			at: func(w *world, d controlstore.Digest) bool {
				r := w.last("eu")
				return r.Digest == d && r.Dispatched == 4
			},
			want: fleet.RolloutComplete,
		},
		"reverting": {
			fault: fault{errors: 500},
			at: func(w *world, d controlstore.Digest) bool {
				r := w.last("eu")
				return r.Digest == d && r.Revert != nil && r.Revert.Seq != 0 && r.State == fleet.RolloutCanary
			},
			want: fleet.RolloutRolledBack,
		},
		"paused": {
			at: func(w *world, d controlstore.Digest) bool {
				r := w.last("eu")
				return r.Digest == d && r.Dispatched == 2 && !r.WindowAt.IsZero()
			},
			act: func(w *world, id string) {
				if _, err := w.e.PauseRollout(w.t.Context(), id, operator("omar")); err != nil {
					w.t.Fatal(err)
				}
			},
			want: fleet.RolloutComplete,
		},
		"complete": {
			at:   func(w *world, d controlstore.Digest) bool { return w.is("eu", d, fleet.RolloutComplete)() },
			want: fleet.RolloutComplete,
		},
	}
	for name, stage := range stages {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, leader lost %t", name, lost), func(t *testing.T) {
				w, a := servedWorld(t, 40, baked(10, time.Minute))
				b := w.build("prod", commit("b"), "content b")
				w.all(b, stage.fault)
				w.until("at the stage", time.Hour, func() bool { return stage.at(w, b) })
				id := w.last("eu").ID
				if stage.act != nil {
					stage.act(w, id)
				}
				runs := map[string]controlstore.Digest{}
				for _, n := range w.of("eu") {
					runs[n.status.NodeID] = n.status.ActiveDigest
				}
				next := w.removal()
				if lost {
					w.elect()
				}
				w.tick()
				if by := w.signers(); len(by) != 1 || by[next.KeyID] == 0 {
					t.Fatalf("after one pass the signatures are of %v, want all of the key left", by)
				}
				if stage.act != nil {
					w.pass(2 * time.Minute)
					if r := w.last("eu"); r.State != fleet.RolloutPaused {
						t.Fatalf("the paused Rollout is %s", r.State)
					}
					for _, n := range w.of("eu") {
						if n.status.ActiveDigest != runs[n.status.NodeID] {
							t.Fatalf("Node %s of a paused Rollout runs another Revision", n.status.NodeID)
						}
					}
					if _, err := w.e.ResumeRollout(t.Context(), id, operator("omar")); err != nil {
						t.Fatal(err)
					}
				}
				w.until("ended", time.Hour, func() bool { return w.last("eu").Digest == b && w.last("eu").State.Terminal() })
				w.pass(time.Minute)
				d := b
				if stage.want != fleet.RolloutComplete {
					d = a
				}
				if r := w.last("eu"); r.State != stage.want || w.running("eu", d) != 40 || w.promotedDigest("eu") != d || len(w.quarantined()) != 0 {
					t.Errorf("the Rollout ended %s with %d Nodes on its Revision, %v quarantined\n%s", r.State, w.running("eu", d), w.quarantined(), w.describe())
				}
				if n := len(w.rollouts("eu")); n != 2 {
					t.Errorf("%d Rollouts ran, want 2", n)
				}
			})
		}
	}
}

// TestEmergencyRemovalOfAHeldRevert keeps a pending revert pending.
func TestEmergencyRemovalOfAHeldRevert(t *testing.T) {
	w, a, _, c := history(t, 3)
	r, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar"))
	if codeOf(err) != CodeHeld {
		t.Fatal(err)
	}
	next := w.removal()
	w.pass(time.Minute)
	if by := w.signers(); len(by) != 1 || by[next.KeyID] == 0 || w.running("eu", c) != 3 || w.last("eu").State != fleet.RolloutPending {
		t.Errorf("the signatures are of %v, %d Nodes run the Revision served, the revert is %s", by, w.running("eu", c), w.last("eu").State)
	}
	if _, err := w.e.ApproveRollout(t.Context(), r.ID, a, operator("bob")); err != nil {
		t.Fatal(err)
	}
	w.until("complete", time.Minute, w.is("eu", a, fleet.RolloutComplete))
}

// saved are the records a backup holds, by bucket and key.
type saved map[string]map[string][]byte

// buckets are those a restore brings back in these tests.
func buckets() []string {
	return []string{
		fleet.BucketEnvironments, fleet.BucketClusters, fleet.BucketBuilds, fleet.BucketPromotions, fleet.BucketRollouts, fleet.BucketRolloutAcks,
		fleet.BucketDeliveries, fleet.BucketQuarantine, fleet.BucketRedeliveries, fleet.BucketNodeCounts, fleet.BucketQualifications,
		fleet.BucketTampering, fleet.BucketNodes, fleet.BucketRevisionSignatures, fleet.BucketTombstones,
	}
}

// backup returns what committed state holds now.
func (w *world) backup() saved {
	w.t.Helper()
	out := saved{}
	w.view(func(v controlstore.View) {
		for _, b := range buckets() {
			out[b] = map[string][]byte{}
			v.Records(b, "", func(r controlstore.Record) bool {
				out[b][r.Key] = slices.Clone(r.Value)
				return true
			})
		}
	})
	return out
}

// restore starts the deployment over from a backup, as ruralz control
// restore leaves it: its records, a new online key in a new storeEpoch, no
// assignment, and the restore hold. Without a revocation list its Nodes'
// certificates are refused, so they enroll again under other node.ids,
// after which each connects; what they run stays.
func (w *world) restore(from saved, listed bool) {
	w.t.Helper()
	w.term.End()
	w.term = nil
	var ops []controlstore.Op
	w.view(func(v controlstore.View) {
		for _, b := range buckets() {
			v.Records(b, "", func(r controlstore.Record) bool {
				if _, kept := from[b][r.Key]; !kept {
					ops = append(ops, controlstore.Delete{Bucket: b, Key: r.Key})
				}
				return true
			})
			for _, key := range slices.Sorted(maps.Keys(from[b])) {
				ops = append(ops, controlstore.Put{Bucket: b, Key: key, Value: from[b][key]})
			}
		}
	})
	w.propose(nil, ops...)
	retired := w.set.StoreEpoch
	w.removal()
	w.clk.Advance(time.Minute)
	rec := backup.RestoreRecord{At: w.now(), Backup: "b", BackupIndex: 1, RetiredStoreEpoch: retired, StoreEpoch: w.set.StoreEpoch}
	if listed {
		env, err := signed.Sign(w.t.Context(), signed.KeySigner{Key: w.root}, signed.RevocationList{Index: 1, StoreEpoch: w.set.StoreEpoch})
		if err != nil {
			w.t.Fatal(err)
		}
		rec.RevocationList = &env
	}
	w.put(backup.BucketRecovery, backup.KeyRestore, rec)
	w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
	for _, n := range w.nodes {
		w.live.forget(n.status.NodeID)
		n.drop(time.Time{})
		if listed {
			continue
		}
		id := "again-" + n.status.NodeID
		w.put(fleet.BucketNodes, id, fleet.Node{
			ID: id, Cluster: n.status.Cluster, Environment: n.env, EnrolledAt: w.now().Add(time.Second), NotAfter: w.now().Add(365 * 24 * time.Hour),
		})
		n.status.NodeID = id
	}
	w.clk.Advance(2 * time.Second)
	for _, n := range w.nodes {
		n.status.ConnectedAt, n.status.Acked = time.Time{}, fleet.AssignmentRef{}
		n.connect(0)
	}
	w.disturb()
}

// confirm ends the restore hold.
func (w *world) confirm() {
	w.t.Helper()
	w.propose(nil, controlstore.Delete{Bucket: backup.BucketRecovery, Key: backup.KeyHold})
}

// TestRestoreServesWhatNodesRun adopts, once the restore hold is confirmed,
// the Revision a Cluster's Nodes report: nothing is delivered in the hold,
// and no active digest changes after it.
func TestRestoreServesWhatNodesRun(t *testing.T) {
	for _, listed := range []bool{false, true} {
		t.Run(fmt.Sprintf("revocation list %t", listed), func(t *testing.T) {
			// The backup is of before the Rollout of "b" that the Nodes run.
			w, a := servedWorld(t, 6, nil)
			b := w.build("prod", commit("b"), "content b")
			w.term.End()
			w.term = nil
			old := w.backup()
			w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
			w.pass(time.Minute)
			w.restore(old, listed)
			w.pass(20 * time.Minute)
			if r := w.last("eu"); r.Digest != a || len(w.rollouts("eu")) != 1 || w.running("eu", b) != 6 {
				t.Fatalf("something happened in the hold\n%s", w.describe())
			}
			w.view(func(v controlstore.View) {
				if len(v.Assignments("eu")) != 0 {
					t.Error("the hold assigned something")
				}
				if _, ok := v.Record(fleet.BucketNodeCounts, "eu"); ok {
					t.Error("the hold publishes a Node count")
				}
			})
			w.confirm()
			w.pass(time.Minute)
			r := w.last("eu")
			if r.Digest != b || r.State != fleet.RolloutComplete || r.Previous != a || r.Reason != "adopted: its Nodes ran it already" || r.NodeCount != 6 || r.Source.Ref != "b" {
				t.Errorf("the adopted Rollout is %+v", r)
			}
			if w.running("eu", b) != 6 || w.promotedDigest("eu") != b || len(w.quarantined()) != 0 {
				t.Errorf("%d of 6 Nodes run what they did, %s is promoted", w.running("eu", b), w.promotedDigest("eu"))
			}
			if p := w.newest(); p.Digest != b || p.State != fleet.PromotionComplete {
				t.Errorf("the head's promotion is %+v, want complete without a Rollout", p)
			}
			if e := w.entries("adopted as complete, 6 Nodes ran its Revision already"); len(e) != 1 {
				t.Errorf("the adoption is audited %d times", len(e))
			}
			// The deployment goes on from there.
			c := w.build("prod", commit("c"), "content c")
			w.until("complete", 2*time.Minute, w.is("eu", c, fleet.RolloutComplete))
			if r := w.last("eu"); r.Previous != b || w.running("eu", c) != 6 {
				t.Errorf("the next Rollout is %+v", r)
			}
		})
	}
}

// TestRestoreOfTheServedRevision signs the last complete Revision again when
// the Nodes run it, or when none reports any.
func TestRestoreOfTheServedRevision(t *testing.T) {
	for name, there := range map[string]bool{"Nodes run it": true, "no Node reports": false} {
		t.Run(name, func(t *testing.T) {
			w, a := servedWorld(t, 4, nil)
			w.restore(w.backup(), true)
			if !there {
				for _, n := range w.nodes {
					n.drop(time.Time{})
					w.live.forget(n.status.NodeID)
				}
			}
			w.confirm()
			w.pass(ReconnectGrace + time.Minute)
			if len(w.rollouts("eu")) != 1 || w.promotedDigest("eu") != a {
				t.Errorf("%s is promoted\n%s", w.promotedDigest("eu"), w.describe())
			}
			w.view(func(v controlstore.View) {
				if d, _, ok, err := fleet.DeliveryOf(v, "eu"); err != nil || !ok || d.Target != 1 {
					t.Errorf("the Cluster is served %+v, %t, %v", d, ok, err)
				}
			})
		})
	}
}

// TestRestoreOfAnUnknownRevision delivers nothing to Nodes whose Revision
// the restored deployment does not hold, until it is built again.
func TestRestoreOfAnUnknownRevision(t *testing.T) {
	w, _ := servedWorld(t, 4, nil)
	lost := digest("built after the backup")
	w.restore(w.backup(), true)
	for _, n := range w.nodes {
		n.status.ActiveDigest, n.status.LKGDigest = lost, lost
	}
	w.confirm()
	w.pass(ReconnectGrace + time.Minute)
	if w.running("eu", lost) != 4 || len(w.rollouts("eu")) != 1 {
		t.Fatalf("a Cluster of an unknown Revision was served something\n%s", w.describe())
	}
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", 2*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	if w.running("eu", b) != 4 {
		t.Errorf("%d of 4 Nodes run the change after the restore", w.running("eu", b))
	}
}

// TestRestoreWaitsForReconnectingNodes decides nothing for a Cluster while
// enrolled Nodes may still be on their way: the ones that are there first
// may not be most of it.
func TestRestoreWaitsForReconnectingNodes(t *testing.T) {
	w, a := servedWorld(t, 10, nil)
	old := w.backup()
	b := w.build("prod", commit("b"), "content b")
	late := map[*simNode]bool{}
	for i, n := range w.of("eu") {
		if n.on[b] = (fault{}); i < 3 {
			n.on[b] = fault{silent: true}
		} else {
			late[n] = true
		}
	}
	w.until("mostly on the change", 5*time.Minute, func() bool { return w.running("eu", b) == 7 })
	w.restore(old, true)
	for n := range late {
		n.drop(w.now().Add(3 * time.Minute))
	}
	w.confirm()
	w.pass(2 * time.Minute)
	w.view(func(v controlstore.View) {
		if len(v.Assignments("eu")) != 0 || len(w.rollouts("eu")) != 1 {
			t.Errorf("the Cluster was decided for with %d Nodes missing\n%s", len(late), w.describe())
		}
	})
	w.pass(2 * time.Minute)
	if r := w.last("eu"); r.Digest != b || r.Previous != a || r.NodeCount != 10 || w.promotedDigest("eu") != b {
		t.Errorf("the Cluster did not adopt what most of its Nodes run: %+v\n%s", r, w.describe())
	}
}

// TestAdoptedRolloutCountsEveryNode holds the first Rollout after a restore
// against every Node of the Cluster, also those that ran another Revision
// than the adopted one.
func TestAdoptedRolloutCountsEveryNode(t *testing.T) {
	w, _ := servedWorld(t, 10, baked(60, 2*time.Minute))
	old := w.backup()
	b := w.build("prod", commit("b"), "content b")
	w.until("a canary on six Nodes", time.Minute, func() bool { return w.running("eu", b) == 6 })
	w.restore(old, true)
	w.confirm()
	w.until("the adopted Revision on every Node", 10*time.Minute, func() bool { return w.is("eu", b, fleet.RolloutComplete)() && w.running("eu", b) == 10 })
	c := w.build("prod", commit("c"), "content c")
	w.until("canary", time.Minute, w.is("eu", c, fleet.RolloutCanary))
	back := w.now().Add(20 * time.Minute)
	for _, n := range w.of("eu")[4:] {
		n.drop(back)
	}
	w.until("paused", 10*time.Minute, w.is("eu", c, fleet.RolloutPaused))
	if r := w.last("eu"); !r.Short || !strings.Contains(r.Reason, "4 Nodes are connected, fewer than half of the 10 the Cluster had") {
		t.Errorf("the pause is %+v", r)
	}
	w.until("complete", time.Hour, w.is("eu", c, fleet.RolloutComplete))
	if n := w.running("eu", c); n != 10 {
		t.Errorf("%d of 10 Nodes run the change", n)
	}
}

// TestRestoredRollout continues a Rollout of the backup once the hold is
// confirmed, except one an operator paused in it: resuming or rolling that
// one back delivers.
func TestRestoredRollout(t *testing.T) {
	for _, test := range []struct {
		name string
		act  func(w *world, id string) error
		want fleet.RolloutState
	}{
		{"continues", nil, fleet.RolloutComplete},
		{"paused, then resumed", func(w *world, id string) error {
			_, err := w.e.ResumeRollout(w.t.Context(), id, operator("omar"))
			return err
		}, fleet.RolloutComplete},
		{"paused, then rolled back", func(w *world, id string) error {
			_, err := w.e.RollbackRollout(w.t.Context(), id, operator("omar"))
			return err
		}, fleet.RolloutRolledBack},
	} {
		for _, listed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, revocation list %t", test.name, listed), func(t *testing.T) {
				w, a := servedWorld(t, 40, baked(10, 10*time.Minute))
				b := w.build("prod", commit("b"), "content b")
				w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
				w.pass(time.Minute)
				w.restore(w.backup(), listed)
				id := w.last("eu").ID
				w.pass(10 * time.Second)
				if test.act != nil {
					if _, err := w.e.PauseRollout(t.Context(), id, operator("omar")); err != nil {
						t.Fatal(err)
					}
				}
				w.pass(time.Minute)
				w.confirm()
				if test.act != nil {
					w.pass(10 * time.Minute)
					w.view(func(v controlstore.View) {
						if n := len(v.Assignments("eu")); n != 0 || w.running("eu", b) != 4 || w.running("eu", a) != 36 {
							t.Errorf("confirming the hold assigned %d Revisions of a paused Rollout", n)
						}
					})
					if err := test.act(w, id); err != nil {
						t.Fatal(err)
					}
				}
				w.until("ended", 2*time.Hour, func() bool {
					r := w.last("eu")
					if r.State == fleet.RolloutPaused && r.PausedBy == "" {
						// The Nodes of the canary enrolled again under other
						// node.ids, so its gate has nobody to judge.
						if listed || !strings.Contains(r.Reason, "no Node of it is left to count") {
							t.Fatalf("the restored Rollout paused: %s", r.Reason)
						}
						if _, err := w.e.ResumeRollout(t.Context(), r.ID, operator("omar")); err != nil {
							t.Fatal(err)
						}
					}
					return r.State.Terminal()
				})
				w.pass(time.Minute)
				d := b
				if test.want == fleet.RolloutRolledBack {
					d = a
				}
				if r := w.last("eu"); r.ID != id || r.State != test.want || w.running("eu", d) != 40 || len(w.quarantined()) != 0 {
					t.Errorf("the restored Rollout is %s with %d Nodes on its Revision, %v quarantined\n%s", r.State, w.running("eu", d), w.quarantined(), w.describe())
				}
			})
		}
	}
}

// TestRestoredHeldRevert returns a pending revert of the backup to what the
// Nodes run now, not to what the backup says.
func TestRestoredHeldRevert(t *testing.T) {
	w, a, b, c := history(t, 3)
	if _, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar")); codeOf(err) != CodeHeld {
		t.Fatal(err)
	}
	w.restore(w.backup(), true)
	for _, n := range w.nodes {
		n.status.ActiveDigest, n.status.LKGDigest = b, b
	}
	w.confirm()
	w.pass(ReconnectGrace)
	rs := w.rollouts("eu")
	var held fleet.Rollout
	for _, r := range rs {
		if r.State == fleet.RolloutPending {
			held = r
		}
	}
	if held.Digest != a || held.Previous != b || held.Previous == c || w.running("eu", b) != 3 {
		t.Errorf("the revert is %+v\n%s", held, w.describe())
	}
	if _, err := w.e.ApproveRollout(t.Context(), held.ID, a, operator("bob")); err != nil {
		t.Fatal(err)
	}
	w.until("complete", 2*time.Minute, func() bool { return w.running("eu", a) == 3 && w.promotedDigest("eu") == a })
}

// TestRebuildFromGit starts on an empty Control Store with Nodes that run a
// Revision already: the same one built again is adopted without a Rollout,
// and another one rolls out.
func TestRebuildFromGit(t *testing.T) {
	for name, same := range map[string]bool{"the head is served": true, "the head differs": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.environment("prod", nil)
			w.cluster("eu", "prod", baked(25, time.Minute))
			w.join("eu", 8)
			d := w.build("prod", commit("a"), "content a")
			runs := d
			if !same {
				runs = digest("the Revision of before")
			}
			for _, n := range w.nodes {
				n.status.ActiveDigest, n.status.LKGDigest = runs, runs
			}
			if same {
				w.pass(time.Minute)
				if r := w.last("eu"); r.State != fleet.RolloutComplete || r.Reason != "adopted: its Nodes ran it already" || len(w.rollouts("eu")) != 1 || w.promotedDigest("eu") != d {
					t.Errorf("the Rollout is %+v", r)
				}
				if p := w.newest(); p.State != fleet.PromotionComplete {
					t.Errorf("the promotion is %+v", p)
				}
				return
			}
			w.until("canary", time.Minute, w.is("eu", d, fleet.RolloutCanary))
			w.until("complete", 20*time.Minute, w.is("eu", d, fleet.RolloutComplete))
			if w.running("eu", d) != 8 || len(w.rollouts("eu")) != 1 {
				t.Errorf("%d of 8 Nodes run the head", w.running("eu", d))
			}
		})
	}
}
