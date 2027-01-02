// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// counted returns the published Node count of Cluster eu, zero while it is
// withheld.
func (w *world) counted() uint32 {
	w.t.Helper()
	var out uint32
	w.view(func(v controlstore.View) {
		n, _, ok, err := fleet.Get[fleet.NodeCount](v, fleet.BucketNodeCounts, "eu")
		if err != nil {
			w.t.Fatal(err)
		}
		if ok && n.Count == 0 {
			w.t.Error("the published Node count is 0, which Nodes take for their Cluster's size")
		}
		out = n.Count
	})
	return out
}

// countedWorld starts a world whose Cluster "eu" published the count of
// its n Nodes.
func countedWorld(t *testing.T, n int) *world {
	t.Helper()
	w, _ := servedWorld(t, n, nil)
	w.until("counted", qualifyAfter+time.Minute, func() bool { return w.counted() != 0 })
	return w
}

// TestFirstCount withholds a Cluster's Node count until its Nodes stayed
// connected for ten minutes, and then publishes it at once.
func TestFirstCount(t *testing.T) {
	w, _ := servedWorld(t, 200, nil)
	from := w.of("eu")[0].status.ConnectedAt
	w.pass(qualifyAfter - w.now().Sub(from) - w.every)
	if n := w.counted(); n != 0 {
		t.Fatalf("a count of %d is published before any Node qualified", n)
	}
	w.pass(2 * w.every)
	if n := w.counted(); n != 200 {
		t.Errorf("the count is %d, want 200", n)
	}
}

// TestWithheldCountNeedsNearlyEveryNode publishes no first count while many
// connected Nodes have yet to qualify, as a low one would multiply every
// Node's share of a limit.
func TestWithheldCountNeedsNearlyEveryNode(t *testing.T) {
	w, _ := servedWorld(t, 80, nil)
	w.pass(5 * time.Minute)
	w.join("eu", 20)
	w.pass(8 * time.Minute)
	if n := w.counted(); n != 0 {
		t.Fatalf("a count of %d is published while 80 of 100 Nodes qualified", n)
	}
	w.pass(3 * time.Minute)
	if n := w.counted(); n != 100 {
		t.Errorf("the count is %d, want 100", n)
	}
}

// TestNodesThatDoNotCount leaves out the Nodes that are not ready or never
// acknowledged a Revision.
func TestNodesThatDoNotCount(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	nodes := w.join("eu", 40)
	a := w.build("prod", commit("a"), "content a")
	nodes[0].on[a] = fault{unready: true}
	nodes[1].on[a] = fault{silent: true}
	w.pass(qualifyAfter + 10*time.Minute)
	if n := w.counted(); n != 38 {
		t.Errorf("the count is %d, want 38", n)
	}
}

// TestCountRises raises a published count by at most 10% a minute, one
// value a minute, and goes on from the committed one after a leader change.
func TestCountRises(t *testing.T) {
	w := countedWorld(t, 100)
	w.join("eu", 60)
	w.pass(qualifyAfter)
	at, last := w.now(), uint32(100)
	values := []uint32{last}
	w.until("risen", 15*time.Minute, func() bool {
		n := w.counted()
		if n == last {
			return n == 160
		}
		since := w.now().Sub(at)
		if len(values) > 1 && since < time.Minute {
			t.Errorf("the count rose from %d to %d after %s", last, n, since)
		}
		if float64(n) > float64(last)*1.1+1 {
			t.Errorf("the count rose from %d to %d, more than 10%%", last, n)
		}
		at, last, values = w.now(), n, append(values, n)
		if n == 133 {
			w.elect()
		}
		return n == 160
	})
	if want := []uint32{100, 110, 121, 133, 146, 160}; !slices.Equal(values, want) {
		t.Errorf("the count rose over %v, want %v", values, want)
	}
}

// TestSmallCountRises lets a count too small for 10% to be a Node rise
// still.
func TestSmallCountRises(t *testing.T) {
	w := countedWorld(t, 2)
	w.join("eu", 2)
	w.pass(qualifyAfter)
	took := w.until("risen", 20*time.Minute, func() bool { return w.counted() == 4 })
	if took < 5*time.Minute {
		t.Errorf("the count doubled in %s", took)
	}
}

// TestCountDrops lowers a published count at once when Nodes went silent
// for three heartbeats, and withholds it once none is left.
func TestCountDrops(t *testing.T) {
	w := countedWorld(t, 100)
	for _, n := range w.of("eu")[:60] {
		n.drop(time.Time{})
	}
	w.pass(30 * time.Second)
	if n := w.counted(); n != 100 {
		t.Fatalf("the count is %d before three heartbeats were missed", n)
	}
	w.pass(30 * time.Second)
	if n := w.counted(); n != 40 {
		t.Errorf("the count is %d, want 40", n)
	}
	for _, n := range w.of("eu")[60:] {
		n.drop(time.Time{})
	}
	w.pass(time.Minute)
	w.view(func(v controlstore.View) {
		if _, ok := v.Record(fleet.BucketNodeCounts, "eu"); ok {
			t.Error("a Cluster without a qualified Node still has a count")
		}
		v.Records(fleet.BucketQualifications, "", func(r controlstore.Record) bool {
			t.Errorf("the qualification %s stays", r.Key)
			return true
		})
	})
}

// TestCountOutlivesReplicas keeps a count while a lost replica's Nodes
// reconnect, and through a leader change: only what is missing once the
// reconnect grace passed lowers it.
func TestCountOutlivesReplicas(t *testing.T) {
	for name, lost := range map[string]bool{"replica lost": false, "leader lost": true} {
		t.Run(name, func(t *testing.T) {
			w := countedWorld(t, 100)
			if lost {
				w.elect()
			}
			w.disturb()
			for i, n := range w.of("eu") {
				if i >= 20 {
					n.drop(w.now().Add(time.Duration(i) * 2 * time.Second))
				}
			}
			for _, n := range w.of("eu")[:10] {
				n.drop(time.Time{})
			}
			for end := w.now().Add(ReconnectGrace - 10*time.Second); w.now().Before(end); w.tick() {
				if n := w.counted(); n != 100 {
					t.Fatalf("the count fell to %d in the reconnect grace", n)
				}
			}
			w.pass(20 * time.Second)
			if n := w.counted(); n != 90 {
				t.Errorf("the count is %d after the grace, want 90: a Node that reconnected stays qualified", n)
			}
		})
	}
}

// TestCountOfADisturbedCluster keeps the count of a Cluster whose regional relay
// was lost, and of no other.
func TestCountOfADisturbedCluster(t *testing.T) {
	for cluster, want := range map[string]uint32{"eu": 100, "us": 40} {
		t.Run(cluster, func(t *testing.T) {
			w := countedWorld(t, 100)
			w.pass(ReconnectGrace)
			w.live.disturbCluster(cluster, w.now())
			for _, n := range w.of("eu")[:60] {
				n.drop(time.Time{})
			}
			w.pass(time.Minute)
			if n := w.counted(); n != want {
				t.Errorf("the count is %d, want %d", n, want)
			}
		})
	}
}

// TestCountAfterARestore withholds the count from the restore hold on,
// until the Nodes that connect to the restored deployment qualified.
func TestCountAfterARestore(t *testing.T) {
	w := countedWorld(t, 20)
	w.restore(w.backup(), false)
	w.pass(5 * time.Minute)
	if n := w.counted(); n != 0 {
		t.Fatalf("a count of %d is published in the restore hold", n)
	}
	w.confirm()
	w.pass(4 * time.Minute)
	if n := w.counted(); n != 0 {
		t.Fatalf("a count of %d is published before the Nodes qualified again", n)
	}
	w.pass(2 * time.Minute)
	if n := w.counted(); n != 20 {
		t.Errorf("the count is %d, want 20", n)
	}
}

// TestCountInALongHold publishes nothing in the hold, however long the
// Nodes stay connected, and at once when it ends.
func TestCountInALongHold(t *testing.T) {
	w := countedWorld(t, 5)
	w.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: w.now(), Reason: backup.HoldReasonRestore})
	w.pass(20 * time.Minute)
	if n := w.counted(); n != 0 {
		t.Fatalf("the hold publishes a count of %d", n)
	}
	w.confirm()
	w.pass(10 * time.Second)
	if n := w.counted(); n != 5 {
		t.Errorf("the count is %d, want 5", n)
	}
}

// TestCountOfALargeCluster records the qualifications of thousands of Nodes
// in entries the Control Store takes.
func TestCountOfALargeCluster(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	w.join("eu", 2500)
	w.build("prod", commit("a"), "content a")
	w.every = 30 * time.Second
	w.pass(qualifyAfter + 2*time.Minute)
	if n := w.counted(); n != 2500 {
		t.Errorf("the count is %d, want 2500", n)
	}
	for _, n := range w.of("eu")[:2000] {
		n.drop(time.Time{})
	}
	w.pass(3 * time.Minute)
	if n := w.counted(); n != 500 {
		t.Errorf("the count is %d, want 500", n)
	}
}

// TestRolloutKeepsTheCount notes the Cluster's Node count with each complete
// Rollout, which the next plan is held against.
func TestRolloutKeepsTheCount(t *testing.T) {
	w := countedWorld(t, 20)
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	if r := w.last("eu"); r.NodeCount != 20 {
		t.Fatalf("the Rollout notes %d Nodes", r.NodeCount)
	}
	// Every Node leaves: the next change waits for half of them.
	back := w.now().Add(30 * time.Minute)
	for _, n := range w.of("eu") {
		n.drop(back)
	}
	w.pass(10 * time.Minute)
	c := w.build("prod", commit("c"), "content c")
	w.pass(5 * time.Minute)
	r := w.last("eu")
	if r.Digest != c || r.State != fleet.RolloutPending {
		t.Fatalf("a Cluster whose Nodes all left has the Rollout %+v", r)
	}
	if n := (*w.e.notes.Load())[r.ID]; n.Waiting != "0 Nodes are connected, fewer than half of the 20 the Cluster had" {
		t.Errorf("the Rollout waits for %q", n.Waiting)
	}
	w.until("complete", time.Hour, w.is("eu", c, fleet.RolloutComplete))
	if w.running("eu", c) != 20 {
		t.Errorf("%d of 20 Nodes run the change", w.running("eu", c))
	}
}

// TestHeldAgainst returns the Node count a plan is held against.
func TestHeldAgainst(t *testing.T) {
	for _, tt := range []struct {
		name      string
		members   int
		last      *fleet.Rollout
		published uint32
		want      uint32
	}{
		{"the last Rollout's count", 30, &fleet.Rollout{NodeCount: 20, Members: 40}, 50, 20},
		{"the plan's size without one", 30, &fleet.Rollout{}, 50, 30},
		{"the published count before the plan", 0, &fleet.Rollout{}, 50, 50},
		{"the last plan's size once its Nodes left", 0, &fleet.Rollout{Members: 40}, 0, 40},
		{"the last plan's size when fewer Nodes are counted yet", 0, &fleet.Rollout{Members: 40}, 5, 40},
		{"the last plan's size when it is the larger", 30, &fleet.Rollout{Members: 40}, 0, 40},
		{"the plan's size when the last one missed late Nodes", 30, &fleet.Rollout{Members: 1}, 0, 30},
		{"the plan's size of the first Rollout", 30, nil, 50, 30},
		{"the published count before the first plan", 0, nil, 50, 50},
		{"none at all", 0, nil, 0, 0},
	} {
		if got := heldAgainst(fleet.Rollout{Members: tt.members}, tt.last, tt.published); got != tt.want {
			t.Errorf("%s: the plan is held against %d Nodes, want %d", tt.name, got, tt.want)
		}
	}
}

// TestLateNodesAreCounted holds a Rollout against every Node its plan has
// where the Cluster has no Node count yet, although its first Rollout was
// planned before most of them enrolled.
func TestLateNodesAreCounted(t *testing.T) {
	w, a := servedWorld(t, 1, baked(10, 2*time.Minute))
	w.join("eu", 19)
	w.until("late", time.Minute, func() bool { return w.running("eu", a) == 20 })
	if r := w.last("eu"); r.Members != 1 || r.NodeCount != 0 {
		t.Fatalf("the first Rollout completed with %d members and the count %d, want 1 and none", r.Members, r.NodeCount)
	}
	b := w.build("prod", commit("b"), "content b")
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	back := w.now().Add(20 * time.Minute)
	for _, n := range w.of("eu")[8:] {
		n.drop(back)
	}
	w.until("paused", 10*time.Minute, w.is("eu", b, fleet.RolloutPaused))
	if r := w.last("eu"); !r.Short || !strings.Contains(r.Reason, "8 Nodes are connected, fewer than half of the 20 the Cluster had") {
		t.Errorf("the pause is %+v", r)
	}
	w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	if n := w.running("eu", b); w.now().Before(back) || n != 20 {
		t.Errorf("the Rollout completed at %s with %d of 20 Nodes, want all of them, which return at %s", w.now(), n, back)
	}
}

// TestNodesLeaveAYoungCluster holds the next Rollout of a Cluster whose Nodes
// all left before any of them counted.
func TestNodesLeaveAYoungCluster(t *testing.T) {
	w, _ := servedWorld(t, 20, nil)
	back := w.now().Add(30 * time.Minute)
	for _, n := range w.of("eu") {
		n.drop(back)
	}
	b := w.build("prod", commit("b"), "content b")
	w.pass(20 * time.Minute)
	r := w.last("eu")
	if r.Digest != b || r.State != fleet.RolloutPending || w.counted() != 0 {
		t.Fatalf("with the count %d the Cluster has the Rollout %+v", w.counted(), r)
	}
	if n := (*w.e.notes.Load())[r.ID]; n.Waiting != "0 Nodes are connected, fewer than half of the 20 the Cluster had" {
		t.Errorf("the Rollout waits for %q", n.Waiting)
	}
	w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	if n := w.running("eu", b); n != 20 {
		t.Errorf("%d of 20 Nodes run the change", n)
	}
}

// TestResumeWithFewNodes lets an operator go on with the Nodes there are.
func TestResumeWithFewNodes(t *testing.T) {
	w := countedWorld(t, 20)
	b := w.build("prod", commit("b"), "content b")
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	for _, n := range w.of("eu")[4:] {
		n.drop(time.Time{})
	}
	c := w.build("prod", commit("c"), "content c")
	w.pass(10 * time.Minute)
	r := w.last("eu")
	if r.State != fleet.RolloutPending {
		t.Fatalf("the Rollout is %s", r.State)
	}
	if _, err := w.e.ResumeRollout(t.Context(), r.ID, operator("omar")); err != nil {
		t.Fatal(err)
	}
	if e := w.entries(r.ID + " of Cluster eu: resumed by omar with the Nodes connected now"); len(e) != 1 {
		t.Errorf("the resumption is audited %d times", len(e))
	}
	w.until("complete", time.Minute, w.is("eu", c, fleet.RolloutComplete))
	if w.running("eu", c) != 4 {
		t.Errorf("%d Nodes run the change, want the 4 connected ones", w.running("eu", c))
	}
}
