// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// drifts returns the Drift the leader reports now.
func (w *world) drifts() []Drift {
	w.t.Helper()
	out, err := w.e.Drift(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// recorded reports whether a record exists.
func (w *world) recorded(bucket, key string) bool {
	w.t.Helper()
	found := false
	w.view(func(v controlstore.View) { _, found = v.Record(bucket, key) })
	return found
}

// TestLaggardIsRedelivered sends a Node that runs another Revision than its
// assigned one that assignment again, once, beyond one ACK timeout.
func TestLaggardIsRedelivered(t *testing.T) {
	w, a := servedWorld(t, 10, nil)
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	n := w.of("eu")[4]
	id := n.status.NodeID
	n.status.ActiveDigest = a // It fell back to its Last-Known-Good.
	from := w.now()
	w.pass(controlstream.AckTimeout - w.every)
	if d := w.drifts(); len(d) != 0 || n.status.ActiveDigest != a {
		t.Fatalf("within one ACK timeout the Drift is %+v", d)
	}
	w.until("mended", 2*controlstream.AckTimeout, func() bool {
		if d := w.drifts(); len(d) > 0 {
			want := Drift{
				Kind: DriftLaggard, Severity: SeverityWarning, Cluster: "eu", Environment: "prod", NodeID: id, Since: d[0].Since,
				Digest: a.String(), Expected: b.String(), Detail: "the Node runs another Revision than the assigned one",
			}
			if len(d) != 1 || d[0] != want || d[0].Since.Sub(from) > w.every {
				t.Errorf("the Drift is %+v, want %+v", d, want)
			}
		}
		return n.status.ActiveDigest == b
	})
	w.pass(2 * controlstream.AckTimeout)
	if d := w.drifts(); len(d) != 0 {
		t.Errorf("the mended Node still drifts: %+v", d)
	}
	e := w.entries("Node " + id + " of Cluster eu: it runs " + a.String() + " instead of the assigned " + b.String())
	if len(e) != 1 || e[0].Action != audit.ActionNodeRedelivered || e[0].Actor.Kind != audit.ActorSystem {
		t.Errorf("the re-delivery is audited as %+v", e)
	}
	if w.recorded(fleet.BucketRedeliveries, fleet.Key("eu", id)) || len(w.quarantined()) != 0 {
		t.Error("the re-delivery left something behind")
	}
}

// TestRedeliveryEndsWithItsSnapshot keeps the order of a re-delivery until
// the Node acknowledged the Snapshot it asks for. A replica that has not
// read the order yet reports the Node as one that has nothing left to
// acknowledge.
func TestRedeliveryEndsWithItsSnapshot(t *testing.T) {
	w, a := servedWorld(t, 5, nil)
	n := w.of("eu")[1]
	key := fleet.Key("eu", n.status.NodeID)
	n.unread, n.on[a] = true, fault{delay: 30 * time.Second}
	if err := w.e.RedeliverNode(t.Context(), n.status.NodeID, operator("omar")); err != nil {
		t.Fatal(err)
	}
	w.pass(5 * controlstream.AckTimeout)
	if !w.recorded(fleet.BucketRedeliveries, key) {
		t.Fatal("the order is gone before the Node was sent a Snapshot")
	}
	n.unread = false
	w.until("sent", time.Minute, func() bool { return n.status.Delivery == fleet.DeliverySent })
	w.pass(2 * w.every)
	if !w.recorded(fleet.BucketRedeliveries, key) {
		t.Error("the order is gone before the Node acknowledged its Snapshot")
	}
	w.until("acknowledged", time.Minute, func() bool { return n.status.Delivery == fleet.DeliverySettled })
	w.pass(2 * w.every)
	if w.recorded(fleet.BucketRedeliveries, key) {
		t.Error("the order outlives the acknowledgment of its Snapshot")
	}
}

// TestUntakenRedeliveryQuarantines holds back a Node that runs its Revision
// and does not take the Snapshot it was ordered, however it fails to: every
// new stream would send it that Snapshot again.
func TestUntakenRedeliveryQuarantines(t *testing.T) {
	for _, tt := range []struct {
		name     string
		fault    fault
		tampered bool
		reason   fleet.QuarantineReason
		detail   string
	}{
		{"it never answers", fault{silent: true}, false, fleet.QuarantineLagging, "it acknowledged neither the Snapshot that was ordered nor its retries"},
		{"it refuses for now", fault{nack: "RZ-CFG-028"}, false, fleet.QuarantineLagging, "it answered the Snapshot that was ordered with RZ-CFG-028"},
		{"it refuses for good", fault{nack: "RZ-CFG-028", claims: true}, false, fleet.QuarantineLagging, "it answered the Snapshot that was ordered with RZ-CFG-028"},
		{"it loses its stream", fault{gone: true}, false, fleet.QuarantineLagging, "it lost its stream each time it was sent the Snapshot that was ordered"},
		{"its configuration failed the re-hash", fault{gone: true}, true, fleet.QuarantineTampering, CodeTampered + ", and it lost its stream each time"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, a := servedWorld(t, 5, nil)
			n := w.of("eu")[1]
			id := n.status.NodeID
			n.on[a] = tt.fault
			if tt.tampered {
				n.tamper()
			} else if err := w.e.RedeliverNode(t.Context(), id, operator("omar")); err != nil {
				t.Fatal(err)
			}
			w.until("quarantined", 2*lostAfter, func() bool { return len(w.quarantined()) == 1 })
			if q := w.quarantined()[id]; q.Reason != tt.reason || !strings.Contains(q.Detail, tt.detail) {
				t.Errorf("the quarantine is %+v, want %s: %s", q, tt.reason, tt.detail)
			}
			if w.recorded(fleet.BucketRedeliveries, fleet.Key("eu", id)) {
				t.Error("a quarantined Node is still ordered a Snapshot")
			}
			w.until("connected", 5*time.Minute, func() bool { return n.up })
			at := n.status.ConnectedAt
			w.pass(3 * lostAfter)
			if !n.up || !n.status.ConnectedAt.Equal(at) || n.status.ActiveDigest != a {
				t.Errorf("the quarantined Node was sent something: %+v", n.status)
			}
			if d := w.drifts(); (len(d) == 1 && d[0].Kind == DriftTampering && d[0].Quarantined) != tt.tampered {
				t.Errorf("the Drift is %+v, tampered with: %t", d, tt.tampered)
			}
			// The Cluster's next assignment gives it another chance.
			b := w.build("prod", commit("b"), "content b")
			w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
			w.pass(time.Minute)
			if d := w.drifts(); w.running("eu", b) != 5 || len(w.quarantined()) != 0 || len(d) != 0 {
				t.Errorf("%d of 5 Nodes run the next Revision, and the Drift is %+v", w.running("eu", b), d)
			}
		})
	}
}

// TestMendedNodeIsNotTamperedWithAgain: once a Node acknowledged the
// Snapshot that answered its failed re-hash, a later order is no sign of it.
func TestMendedNodeIsNotTamperedWithAgain(t *testing.T) {
	w, _ := servedWorld(t, 5, nil)
	n := w.of("eu")[1]
	n.tamper()
	w.pass(5 * time.Minute)
	n.unread = true
	if err := w.e.RedeliverNode(t.Context(), n.status.NodeID, operator("omar")); err != nil {
		t.Fatal(err)
	}
	w.pass(time.Minute)
	if d := w.drifts(); len(d) != 0 {
		t.Errorf("the Drift of a mended Node that is sent a Snapshot again is %+v", d)
	}
}

// TestOrdersUnderSkewedClocks carries out a re-delivery although the clock
// of another replica, which timed what the order follows, is ahead of the
// leader's.
func TestOrdersUnderSkewedClocks(t *testing.T) {
	const skew = 3 * time.Second
	for _, tt := range []struct {
		name  string
		order func(t *testing.T, w *world, n *simNode)
		drift []DriftKind
	}{
		{"the last order was the last leader's", func(t *testing.T, w *world, n *simNode) {
			n.status.RedeliveredAt = w.now().Add(skew + w.every)
			w.pass(w.every)
			if err := w.e.RedeliverNode(t.Context(), n.status.NodeID, operator("omar")); err != nil {
				t.Fatal(err)
			}
		}, nil},
		{"the re-hash failed on another replica's stream", func(_ *testing.T, w *world, n *simNode) {
			n.tamper()
			n.status.RehashFailedAt = w.now().Add(skew + w.every)
		}, []DriftKind{DriftTampering}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, _ := servedWorld(t, 5, nil)
			n := w.of("eu")[1]
			n.unread = true
			tt.order(t, w, n)
			w.pass(5 * controlstream.AckTimeout)
			var kinds []DriftKind
			for _, d := range w.drifts() {
				kinds = append(kinds, d.Kind)
			}
			if !w.recorded(fleet.BucketRedeliveries, fleet.Key("eu", n.status.NodeID)) || !slices.Equal(kinds, tt.drift) {
				t.Fatalf("before the Node was sent a Snapshot the Drift is %v, want %v and the order kept", kinds, tt.drift)
			}
			n.unread = false
			w.pass(time.Minute)
			if d := w.drifts(); w.recorded(fleet.BucketRedeliveries, fleet.Key("eu", n.status.NodeID)) || len(d) != 0 || n.redelivered == 0 {
				t.Errorf("after the Snapshot the Drift is %+v, want none and no order", d)
			}
		})
	}
}

// TestStubbornLaggardIsQuarantined quarantines a Node that a Snapshot did
// not bring back, whatever it does instead.
func TestStubbornLaggardIsQuarantined(t *testing.T) {
	for name, f := range map[string]fault{
		"it never answers":         {silent: true},
		"it refuses":               {nack: "RZ-CFG-028"},
		"it loses its stream":      {gone: true},
		"it stays away for longer": {gone: true, away: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			w, a := servedWorld(t, 10, nil)
			b := w.build("prod", commit("b"), "content b")
			w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
			n := w.of("eu")[4]
			id := n.status.NodeID
			n.status.ActiveDigest, n.on[b] = a, f
			w.until("quarantined", 20*time.Minute, func() bool { return len(w.quarantined()) == 1 })
			q := w.quarantined()[id]
			if q.Reason != fleet.QuarantineLaggard || !strings.Contains(q.Detail, "instead of the assigned "+b.String()) {
				t.Errorf("the quarantine is %+v", q)
			}
			if w.recorded(fleet.BucketRedeliveries, fleet.Key("eu", id)) {
				t.Error("a quarantined Node is still ordered a Snapshot")
			}
			w.until("connected", 5*time.Minute, func() bool { return n.up })
			w.pass(3 * controlstream.AckTimeout)
			if d := w.drifts(); len(d) != 1 || d[0].Kind != DriftLaggard || !d[0].Quarantined || d[0].NodeID != id {
				t.Errorf("the Drift is %+v, want the quarantined laggard", d)
			}
			if r := w.last("eu"); r.Digest != b || r.State != fleet.RolloutComplete || w.running("eu", b) != 9 {
				t.Error("Drift of one Node changed the Rollout")
			}
			// An operator's re-delivery releases it once it is mended.
			delete(n.on, b)
			if err := w.e.RedeliverNode(t.Context(), id, operator("omar")); err != nil {
				t.Fatal(err)
			}
			w.pass(3 * controlstream.AckTimeout)
			if d := w.drifts(); len(d) != 0 || w.running("eu", b) != 10 || len(w.quarantined()) != 0 {
				t.Errorf("after the re-delivery the Drift is %+v", d)
			}
		})
	}
}

// TestLaggardThatRefuses is a Node that refuses what it is served once no
// Rollout looks at it any more, as one that joins with a binary that lacks a
// feature of the Revision: its assignment is delivered again once, and then
// the Node is quarantined, whether or not it says that the failure
// reproduces.
func TestLaggardThatRefuses(t *testing.T) {
	for name, f := range map[string]fault{
		"for good": {nack: "RZ-CFG-040", claims: true},
		"for now":  {nack: "RZ-CFG-028"},
	} {
		t.Run(name, func(t *testing.T) {
			w, a := servedWorld(t, 10, nil)
			n := w.join("eu", 1)[0]
			id := n.status.NodeID
			n.on[a] = f
			from := w.now()
			w.pass(controlstream.AckTimeout + 4*w.every)
			d := w.drifts()
			if len(d) != 1 || d[0].Kind != DriftLaggard || d[0].NodeID != id || d[0].Code != f.nack || d[0].Digest != "" || d[0].Expected != a.String() ||
				!strings.HasSuffix(d[0].Detail, "which it refused: "+f.nack+": simulated") {
				t.Fatalf("beyond one ACK timeout the Drift is %+v, want the laggard and its NACK", d)
			}
			w.until("quarantined", 20*time.Minute, func() bool { return len(w.quarantined()) == 1 })
			if took := w.now().Sub(from); took < lostAfter || took > lostAfter+2*controlstream.AckTimeout {
				t.Errorf("the Node was quarantined after %s, want %s after it was asked last", took, lostAfter)
			}
			want := "it runs no Revision instead of the assigned " + a.String() + ", which it answered with " + f.nack + ": simulated"
			if q := w.quarantined()[id]; q.Reason != fleet.QuarantineLaggard || q.Detail != want {
				t.Errorf("the quarantine is %+v, want the detail %q", q, want)
			}
			again := 0
			for _, e := range w.entries("Node " + id + " of Cluster eu: it runs") {
				if e.Action == audit.ActionNodeRedelivered {
					again++
				}
			}
			if (again == 1) != f.claims {
				t.Errorf("the assignment was ordered again %d times; its stream retries only one that may work later", again)
			}
		})
	}
}

// TestLaggardThatKeepsClaiming quarantines a Node that acknowledges every
// Snapshot and still runs something else. It is sent each assignment again
// once, however soon after the re-delivery of another one it lags.
func TestLaggardThatKeepsClaiming(t *testing.T) {
	for _, tt := range []struct {
		name   string
		before bool
	}{
		{"it had no re-delivery", false},
		{"it had one of the assignment before", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w, a := servedWorld(t, 5, nil)
			n := w.of("eu")[0]
			if tt.before {
				if err := w.e.RedeliverNode(t.Context(), n.status.NodeID, operator("omar")); err != nil {
					t.Fatal(err)
				}
				w.pass(30 * time.Second)
			}
			b := w.build("prod", commit("b"), "content b")
			w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
			if tt.before == n.status.RedeliveredAt.IsZero() {
				t.Fatalf("the Node acknowledged a re-delivery at %v", n.status.RedeliveredAt)
			}
			from := w.now()
			w.until("quarantined", 20*time.Minute, func() bool {
				n.status.ActiveDigest = a
				return len(w.quarantined()) == 1
			})
			if took := w.now().Sub(from); took < lostAfter+controlstream.AckTimeout || took > lostAfter+controlstream.AckTimeout+30*time.Second {
				t.Errorf("the Node was quarantined after %s, want %s after its re-delivery", took, lostAfter)
			}
			again := 0
			for _, e := range w.entries("Node " + n.status.NodeID + " of Cluster eu: it runs") {
				if e.Action == audit.ActionNodeRedelivered {
					again++
				}
			}
			if again != 1 {
				t.Errorf("the Node was sent its assignment again %d times, want once", again)
			}
		})
	}
}

// TestNoDriftInARollout calls no Node a laggard whose batch waits or that
// its Rollout still judges.
func TestNoDriftInARollout(t *testing.T) {
	w, _ := servedWorld(t, 40, baked(10, 5*time.Minute))
	b := w.build("prod", commit("b"), "content b")
	slow := w.of("eu")
	for _, n := range slow {
		n.on[b] = fault{delay: 55 * time.Second}
	}
	w.until("complete", time.Hour, func() bool {
		if d := w.drifts(); len(d) != 0 {
			t.Fatalf("the Rollout under way drifts: %+v", d)
		}
		return w.is("eu", b, fleet.RolloutComplete)()
	})
	// A Node its batch has not reached yet may drift from what it has.
	c := w.build("prod", commit("c"), "content c")
	w.until("canary", time.Minute, w.is("eu", c, fleet.RolloutCanary))
	var waiting *simNode
	w.pass(30 * time.Second)
	for _, n := range w.of("eu") {
		if n.status.ActiveDigest == b {
			waiting = n
		}
	}
	waiting.status.ActiveDigest, waiting.on[b] = digest("something else"), fault{}
	w.pass(controlstream.AckTimeout + 4*w.every)
	if r := w.last("eu"); waiting.status.ActiveDigest != b || r.State != fleet.RolloutCanary || r.Digest != c {
		t.Errorf("a Node outside the canary was not brought back to its own assignment: the Rollout is %s", r.State)
	}
}

// TestLastKnownGoodDrift reports a Node that runs the promoted Revision and
// keeps another as its Last-Known-Good, and only the next heartbeats mend
// it.
func TestLastKnownGoodDrift(t *testing.T) {
	w, a := servedWorld(t, 5, nil)
	w.pass(time.Minute)
	n := w.of("eu")[1]
	n.behind = true
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(controlstream.AckTimeout + 4*w.every)
	d := w.drifts()
	if len(d) != 1 || d[0].Kind != DriftLKG || d[0].NodeID != n.status.NodeID || d[0].Digest != a.String() || d[0].Expected != b.String() || d[0].Severity != SeverityWarning {
		t.Fatalf("the Drift is %+v", d)
	}
	if len(w.quarantined()) != 0 || w.recorded(fleet.BucketRedeliveries, fleet.Key("eu", n.status.NodeID)) {
		t.Error("the engine acts on a Last-Known-Good the next heartbeat promotes")
	}
	n.behind = false
	w.pass(controlstream.HeartbeatInterval + w.every)
	if d := w.drifts(); len(d) != 0 {
		t.Errorf("the Drift stays: %+v", d)
	}
}

// tamper makes a Node report a failed re-hash.
func (n *simNode) tamper() {
	n.status.RehashFailures++
	n.status.RehashFailedAt = n.w.now()
}

// TestTampering answers a failed re-hash with a Snapshot, and one that
// repeats within a day with a quarantine. No leader acts twice on one.
func TestTampering(t *testing.T) {
	w, _ := servedWorld(t, 5, nil)
	w.pass(5 * time.Minute)
	n := w.of("eu")[3]
	id := n.status.NodeID
	n.on[n.status.ActiveDigest] = fault{delay: 20 * time.Second}
	n.tamper()
	at := n.status.RehashFailedAt
	w.pass(2 * w.every)
	d := w.drifts()
	if len(d) != 1 || d[0].Kind != DriftTampering || d[0].Severity != SeverityCritical || d[0].Code != "RZ-CFG-027" || !d[0].Since.Equal(at) || d[0].NodeID != id {
		t.Fatalf("the Drift is %+v", d)
	}
	e := w.entries("Node " + id + " of Cluster eu: its configuration failed the re-hash, RZ-CFG-027")
	if len(e) != 1 || e[0].Action != audit.ActionNodeRedelivered {
		t.Fatalf("the mismatch is audited as %+v", e)
	}
	w.elect()
	w.pass(5 * time.Minute)
	if d := w.drifts(); len(d) != 0 || n.redelivered == 0 {
		t.Errorf("after the Snapshot the Drift is %+v", d)
	}
	if e := w.entries("its configuration failed the re-hash"); len(e) != 1 {
		t.Errorf("one mismatch was acted on %d times", len(e))
	}

	w.pass(time.Hour)
	n.tamper()
	w.pass(2 * w.every)
	q := w.quarantined()[id]
	if q.Reason != fleet.QuarantineTampering || !strings.Contains(q.Detail, "RZ-CFG-027") {
		t.Fatalf("the repeated mismatch gives the quarantine %+v", q)
	}
	w.pass(5 * time.Minute)
	if d := w.drifts(); len(d) != 1 || d[0].Kind != DriftTampering || !d[0].Quarantined {
		t.Errorf("the Drift is %+v, want the quarantined Node", d)
	}
	// The Cluster's next assignment mends it.
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	w.pass(2 * time.Minute)
	if d := w.drifts(); len(d) != 0 || n.status.ActiveDigest != b {
		t.Errorf("after the next assignment the Drift is %+v", d)
	}
}

// TestLateTamperingIsNoRepeat answers a mismatch a day after the last one
// with a Snapshot again.
func TestLateTamperingIsNoRepeat(t *testing.T) {
	w, _ := servedWorld(t, 1, nil)
	n := w.of("eu")[0]
	n.tamper()
	w.pass(5 * time.Minute)
	w.every = 5 * time.Minute
	w.pass(tamperedAgain)
	w.every = 5 * time.Second
	n.tamper()
	w.pass(2 * w.every)
	if q := w.quarantined(); len(q) != 0 {
		t.Errorf("a mismatch a day later quarantines: %v", q)
	}
	if e := w.entries("its configuration failed the re-hash, RZ-CFG-027"); len(e) != 2 {
		t.Errorf("%d re-deliveries are audited, want 2", len(e))
	}
}

// TestDriftInTheRestoreHold reports Drift in the hold and acts on none.
func TestDriftInTheRestoreHold(t *testing.T) {
	w, _ := servedWorld(t, 3, nil)
	n := w.of("eu")[0]
	w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
	n.status.ActiveDigest = digest("something else")
	w.of("eu")[1].tamper()
	w.pass(10 * time.Minute)
	kinds := map[DriftKind]int{}
	for _, d := range w.drifts() {
		kinds[d.Kind]++
	}
	if kinds[DriftLaggard] != 1 || kinds[DriftTampering] != 1 || len(kinds) != 2 {
		t.Errorf("the Drift is %v", kinds)
	}
	if len(w.quarantined()) != 0 || w.recorded(fleet.BucketRedeliveries, fleet.Key("eu", n.status.NodeID)) {
		t.Error("the engine acted on Drift in the restore hold")
	}
}

// TestGitDivergence reports a Cluster whose promoted Revision is not of the
// change its source promoted last, since when, critically after an hour,
// until the next change of the source.
func TestGitDivergence(t *testing.T) {
	w, a, b, _ := history(t, 3)
	r, err := w.e.StartRollout(t.Context(), "eu", b, operator("omar"))
	if err != nil {
		t.Fatal(err)
	}
	w.until("reverted", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	since := w.last("eu").UpdatedAt
	d := w.drifts()
	want := Drift{
		Kind: DriftGit, Severity: SeverityWarning, Cluster: "eu", Environment: "prod", Since: since, Digest: b.String(),
		Expected: w.newest().Digest.String(),
		Detail:   "rollout " + r.ID + " delivered commit b of https://git.example/config, and commit c of https://git.example/config was promoted last",
	}
	if len(d) != 1 || d[0] != want {
		t.Fatalf("the Drift is %+v, want %+v", d, want)
	}
	if e := w.entries(r.ID + " of Cluster eu: progressing to complete, diverging from commit c of https://git.example/config, which was promoted last"); len(e) != 1 || e[0].Action != audit.ActionRolloutChanged {
		t.Errorf("the divergence is audited as %+v", e)
	}
	// A second revert goes on diverging since the first.
	w.pass(30 * time.Minute)
	if _, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar")); codeOf(err) != CodeHeld {
		t.Fatal(err)
	}
	if _, err := w.e.ApproveRollout(t.Context(), w.last("eu").ID, a, operator("bob")); err != nil {
		t.Fatal(err)
	}
	w.until("reverted again", time.Minute, w.is("eu", a, fleet.RolloutComplete))
	w.pass(31 * time.Minute)
	if d := w.drifts(); len(d) != 1 || !d[0].Since.Equal(since) || d[0].Severity != SeverityCritical || d[0].Digest != a.String() {
		t.Errorf("after an hour the Drift is %+v", d)
	}
	// Nothing reverts it but the source's next change.
	if w.running("eu", a) != 3 {
		t.Error("the divergence was reverted")
	}
	e := w.build("prod", commit("e"), "content e")
	w.until("complete", time.Minute, w.is("eu", e, fleet.RolloutComplete))
	if d := w.drifts(); len(d) != 0 {
		t.Errorf("after the next change the Drift is %+v", d)
	}
	if n := w.entries("progressing to complete, diverging"); len(n) != 2 {
		t.Errorf("%d divergences are audited, want the two reverts", len(n))
	}
}

// TestRevertOfARevert ends a divergence without a new change: the Cluster
// runs what its source promoted last again.
func TestRevertOfARevert(t *testing.T) {
	w, _, b, c := history(t, 2)
	for _, d := range []controlstore.Digest{b, c} {
		if _, err := w.e.StartRollout(t.Context(), "eu", d, operator("omar")); err != nil {
			t.Fatal(err)
		}
		w.until("complete", time.Minute, w.is("eu", d, fleet.RolloutComplete))
		if got := len(w.drifts()); got != map[controlstore.Digest]int{b: 1}[d] {
			t.Errorf("after the revert to %s there are %d differences", d, got)
		}
	}
}

// TestPushDiverges reports a pushed Bundle as diverging from Git, even one
// no commit was promoted before.
func TestPushDiverges(t *testing.T) {
	pushed := func(ref string) fleet.Source {
		return fleet.Source{Kind: fleet.SourcePush, Name: "prod", Ref: ref, Time: start(), Authors: []fleet.Author{{User: "alice", Verified: true}}}
	}
	t.Run("first", func(t *testing.T) {
		w := newWorld(t)
		w.environment("prod", nil)
		w.cluster("eu", "prod", nil)
		w.join("eu", 2)
		d := w.build("prod", pushed("p1"), "content p1")
		w.until("complete", time.Minute, w.is("eu", d, fleet.RolloutComplete))
		if e := w.entries("progressing to complete, diverging from Git: it was pushed"); len(e) != 1 {
			t.Errorf("the push is audited %d times", len(e))
		}
		if got := w.drifts(); len(got) != 1 || got[0].Kind != DriftGit || got[0].Expected != "" || !strings.HasSuffix(got[0].Detail, "delivered pushed Bundle p1 of prod") {
			t.Errorf("the Drift is %+v", got)
		}
	})
	t.Run("over a commit, which returns", func(t *testing.T) {
		w, a := servedWorld(t, 2, nil)
		p := w.build("prod", pushed("p1"), "content p1")
		w.until("complete", time.Minute, w.is("eu", p, fleet.RolloutComplete))
		if got := w.drifts(); len(got) != 1 || got[0].Digest != p.String() || got[0].Expected != a.String() {
			t.Fatalf("the Drift is %+v", got)
		}
		b := w.build("prod", commit("b"), "content b")
		w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
		if got := w.drifts(); len(got) != 0 {
			t.Errorf("after the next commit the Drift is %+v", got)
		}
	})
	t.Run("a CRD source is a source", func(t *testing.T) {
		w := newWorld(t)
		w.environment("prod", nil)
		w.cluster("eu", "prod", nil)
		w.join("eu", 1)
		d := w.build("prod", fleet.Source{Kind: fleet.SourceCRD, Name: "ruralz/prod", Ref: "42", Time: start()}, "content of objects")
		w.until("complete", time.Minute, w.is("eu", d, fleet.RolloutComplete))
		if got := w.drifts(); len(got) != 0 {
			t.Errorf("a CRD source diverges: %+v", got)
		}
	})
}

// TestConditionsBesideDrift reports failed builds and the Nodes whose
// schema level or binary version is behind.
func TestConditionsBesideDrift(t *testing.T) {
	w, _ := servedWorld(t, 4, nil)
	// A replica of the release after the Control Store version leads, so a Node
	// of the release before that version is two behind.
	store := controlstoretest.StoreVersion()
	before := controlstore.Version{Major: store.Major, Minor: store.Minor - 1}
	after := controlstore.Version{Major: store.Major, Minor: store.Minor + 1}
	w.options = func(o *Options) {
		o.Newest = func() controlstore.Version { return after }
	}
	w.elect()
	nodes := w.of("eu")
	nodes[0].status.BinaryVersion = before.String() + ".4"
	nodes[1].status.BinaryVersion = after.String() + ".0"
	nodes[2].status.SchemaLevels = nil
	nodes[3].status.BinaryVersion = "a build of my own"
	w.propose(nil, w.attempt(fleet.Build{Environment: "prod", Source: commit("bad"), Code: "RZ-CFG-004"}))
	w.pass(30 * time.Second)
	got := map[string]Drift{}
	for _, d := range w.drifts() {
		got[string(d.Kind)+" "+d.NodeID] = d
	}
	for key, want := range map[string]string{
		"failed-build ":        "building commit bad of https://git.example/config failed",
		"version-skew eu-0000": fmt.Sprintf("the Node's binary %s is more than one minor version older than Ruralz Control's %s", before, after),
		"version-skew eu-0001": fmt.Sprintf("the Node's binary %s is newer than the Control Store version %s", after, store),
		"version-skew eu-0003": fmt.Sprintf("the Node's binary 0.2 is more than one minor version older than Ruralz Control's %s", after),
		"schema-skew eu-0002":  "the Node serves schema level 0 of ruralz/v1alpha1 and its Cluster's Revision needs 1",
	} {
		if d, ok := got[key]; !ok || d.Detail != want || d.Severity != SeverityWarning {
			t.Errorf("%s is %+v, want %q", key, d, want)
		}
		delete(got, key)
	}
	if len(got) != 0 {
		t.Errorf("more differences than asked for: %+v", got)
	}
	// A build that succeeds ends the first condition.
	w.build("prod", commit("good"), "content a")
	w.pass(30 * time.Second)
	if slices.ContainsFunc(w.drifts(), func(d Drift) bool { return d.Kind == DriftBuild }) {
		t.Error("the failed build is still shown after one that succeeded")
	}
}

// TestSkewPolicy holds Node binaries to the version skew policy.
func TestSkewPolicy(t *testing.T) {
	v := func(major, minor uint32) controlstore.Version {
		return controlstore.Version{Major: major, Minor: minor}
	}
	tests := []struct {
		node          string
		store, newest controlstore.Version
		in            bool
	}{
		{"0.3.1", v(0, 3), v(0, 3), true},
		{"0.2.9", v(0, 3), v(0, 3), true},
		{"0.1.0", v(0, 3), v(0, 3), false},
		{"0.4.0", v(0, 3), v(0, 4), false},
		{"0.3.0", v(0, 3), v(0, 4), true},
		{"0.2.0", v(0, 3), v(0, 4), false},
		{"1.0.0", v(1, 0), v(1, 0), true},
		{"0.9.0", v(1, 0), v(1, 0), true},
		{"0.9.0", v(1, 1), v(1, 1), false},
		{"1.0.0", v(2, 0), v(2, 0), true},
		{"0.9.0", v(2, 0), v(2, 0), false},
		{"", v(0, 3), v(0, 3), true},
		{"", v(0, 4), v(0, 4), false},
		{"9.9.9", controlstore.Version{}, v(0, 3), true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s of %s with %s", tt.node, tt.store, tt.newest), func(t *testing.T) {
			if why := outOfPolicy(tt.node, tt.store, tt.newest); (why == "") != tt.in {
				t.Errorf("outOfPolicy = %q, want in policy %t", why, tt.in)
			}
		})
	}
}

// TestRecordsOfARevokedNode forgets what the engine keeps about a Node that
// was revoked.
func TestRecordsOfARevokedNode(t *testing.T) {
	w, _ := servedWorld(t, 3, nil)
	n := w.of("eu")[0]
	id := n.status.NodeID
	n.tamper()
	w.pass(time.Minute)
	if err := w.e.QuarantineNode(t.Context(), id, "", operator("omar")); err != nil {
		t.Fatal(err)
	}
	w.put(fleet.BucketNodes, id, fleet.Node{ID: id, Cluster: "eu", RevokedAt: w.now(), NotAfter: w.now().Add(time.Hour)})
	n.drop(time.Time{})
	w.pass(10 * time.Second)
	key := fleet.Key("eu", id)
	for _, bucket := range []string{fleet.BucketQuarantine, fleet.BucketRedeliveries, fleet.BucketTampering} {
		if w.recorded(bucket, key) {
			t.Errorf("%s still holds a record of the revoked Node", bucket)
		}
	}
}

// TestDriftOfADeletedCluster still tells what Nodes of a Cluster without a
// definition run.
func TestDriftOfADeletedCluster(t *testing.T) {
	w, a := servedWorld(t, 2, nil)
	w.propose(nil, controlstore.Delete{Bucket: fleet.BucketClusters, Key: "eu"})
	n := w.of("eu")[0]
	n.status.ActiveDigest = digest("something else")
	n.on[a] = fault{silent: true}
	w.pass(3 * controlstream.AckTimeout)
	if d := w.drifts(); len(d) != 1 || d[0].Kind != DriftLaggard || d[0].Environment != "prod" {
		t.Errorf("the Drift is %+v", d)
	}
}
