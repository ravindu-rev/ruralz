// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"fmt"
	randv2 "math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// baked returns Rollout settings with a canary of percent that bakes for d.
func baked(percent int32, d time.Duration) *v1alpha1.ClusterRollout {
	s := canarySpec(percent)
	b := v1alpha1.Duration(d)
	s.Canary.Bake = &b
	return s
}

// servedWorld starts a world with one Environment "prod" of one Cluster
// "eu", whose n Nodes run a first Revision, which it returns, and gives the
// Cluster its Rollout settings after that.
func servedWorld(t *testing.T, n int, spec *v1alpha1.ClusterRollout) (*world, controlstore.Digest) {
	t.Helper()
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	w.join("eu", n)
	a := w.build("prod", commit("a"), "content a")
	w.until("complete", 10*time.Minute, w.is("eu", a, fleet.RolloutComplete))
	if got := w.running("eu", a); got != n {
		t.Fatalf("%d of %d Nodes run the first Revision", got, n)
	}
	w.cluster("eu", "prod", spec)
	return w, a
}

// all has every Node of Cluster eu do something with a Revision.
func (w *world) all(d controlstore.Digest, f fault) {
	for _, n := range w.of("eu") {
		n.on[d] = f
	}
}

// TestFirstRollout delivers an Environment's first Revision to a Cluster
// that has none: all at once, without a gate, and promotes it.
func TestFirstRollout(t *testing.T) {
	w, a := servedWorld(t, 40, nil)
	r := w.last("eu")
	if r.Batches != 1 || r.Members != 40 || r.Dispatched != 1 || !r.Previous.IsZero() || r.Promotion == "" || len(r.Gates) != 0 {
		t.Errorf("the first Rollout is %+v", r)
	}
	if took := r.UpdatedAt.Sub(r.StartedAt); took > 30*time.Second {
		t.Errorf("an all-at-once Rollout to 40 Nodes took %s, want at most 30 s", took)
	}
	if got := w.promotedDigest("eu"); got != a {
		t.Errorf("the promoted digest is %s, want %s", got, a)
	}
	w.pass(time.Minute)
	for _, n := range w.of("eu") {
		if n.status.LKGDigest != a {
			t.Fatalf("Node %s keeps %s as its Last-Known-Good, want the promoted Revision", n.status.NodeID, n.status.LKGDigest)
		}
	}
}

// TestFirstRolloutOfACanaryCluster delivers the first Revision to every Node
// that enrolled before it, in any strategy: they serve nothing, and wait for
// no gate that asks for requests. The next Revision has its canary.
func TestFirstRolloutOfACanaryCluster(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", baked(10, 15*time.Minute))
	for _, n := range w.join("eu", 40) {
		n.rps = 0
	}
	w.pass(time.Minute)
	a := w.build("prod", commit("a"), "content a")
	w.until("complete", time.Minute, w.is("eu", a, fleet.RolloutComplete))
	if r := w.last("eu"); r.Strategy != v1alpha1.RolloutStrategyAllAtOnce || r.Members != 40 || len(r.Gates) != 0 || w.running("eu", a) != 40 {
		t.Errorf("%d of 40 Nodes run the first Revision after %+v", w.running("eu", a), r)
	}
	b := w.build("prod", commit("b"), "content b")
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	w.pass(time.Minute)
	if r := w.last("eu"); r.Strategy != v1alpha1.RolloutStrategyCanary || w.running("eu", b) != 4 {
		t.Errorf("%d of 40 Nodes run the second Revision in %+v, want its canary set of 4", w.running("eu", b), r)
	}
}

// TestRolloutAfterAFailedFirst: a Cluster whose first Rollout failed serves
// its Revision where a Node took it, so the next one has its canary. The
// Nodes that refused it have nothing to acknowledge before that one: they
// are not late, but members, and the canary set is its share of them all.
func TestRolloutAfterAFailedFirst(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", baked(10, time.Minute))
	w.join("eu", 40)
	a := w.build("prod", commit("a"), "content a")
	for _, n := range w.of("eu")[:6] {
		n.on[a] = fault{nack: "RZ-CFG-026"}
	}
	w.until("failed", time.Hour, w.is("eu", a, fleet.RolloutFailed))
	if n := w.running("eu", a); n != 34 {
		t.Fatalf("%d Nodes run the Revision that failed, want those that did not refuse it, 34", n)
	}
	b := w.build("prod", commit("b"), "content b")
	w.until("in canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	w.pass(10 * time.Second)
	if n, r := w.running("eu", b), w.last("eu"); n != 4 || r.Members != 40 {
		t.Errorf("the canary set is %d of %d Nodes, want 4 of 40", n, r.Members)
	}
	w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	if n := w.running("eu", b); n != 40 {
		t.Errorf("%d of 40 Nodes run the Revision", n)
	}
}

// TestSimulatedCanaryPasses brings a healthy Revision to 300 Nodes: the
// canary set first, for as long as it bakes, then batch by batch, no Node
// ahead of its batch.
func TestSimulatedCanaryPasses(t *testing.T) {
	w, _ := servedWorld(t, 300, baked(10, 5*time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	w.pass(5*time.Minute - 10*time.Second)
	if r := w.last("eu"); r.State != fleet.RolloutCanary || r.Dispatched != 1 || w.running("eu", b) != 30 {
		t.Fatalf("before the bake ended the Rollout is %s with %d Nodes on the Revision, want canary with 30", r.State, w.running("eu", b))
	}
	var reached []int
	w.until("complete", 20*time.Minute, func() bool {
		r := w.last("eu")
		if n, most := w.running("eu", b), w.reach(r); n > most {
			t.Fatalf("%d Nodes run the Revision while batch %d reaches %d", n, r.Dispatched, most)
		}
		if n := w.reach(r); len(reached) == 0 || reached[len(reached)-1] != n {
			reached = append(reached, n)
		}
		return r.State == fleet.RolloutComplete
	})
	if want := []int{30, 98, 166, 300}; !slices.Equal(reached, want) {
		t.Errorf("the batches reached %v Nodes, want %v", reached, want)
	}
	r := w.last("eu")
	if len(r.Gates) != 4 || slices.ContainsFunc(r.Gates, func(g fleet.GateResult) bool { return g.Outcome != fleet.GatePassed }) {
		t.Errorf("the gates of the batches are %+v, want 4 passed", r.Gates)
	}
	if w.running("eu", b) != 300 || w.promotedDigest("eu") != b || len(w.quarantined()) != 0 {
		t.Errorf("%d Nodes run the Revision, %s is promoted and %v quarantined", w.running("eu", b), w.promotedDigest("eu"), w.quarantined())
	}
	if p := w.promotions("prod"); p[len(p)-1].State != fleet.PromotionRunning && p[len(p)-1].State != fleet.PromotionComplete {
		t.Errorf("the promotion is %+v", p[len(p)-1])
	}
	for _, want := range []string{"pending to canary, batch 1 of 4 dispatched to 30 Nodes", "canary to progressing, batch 2 of 4 dispatched to 68 Nodes", "batch 4 of 4 dispatched to 134 Nodes", "progressing to complete"} {
		if got := w.entries(r.ID + " of Cluster eu: " + want); len(got) != 1 || got[0].Actor.Name != "cp-1" || !slices.Equal(got[0].Digests, []string{b.String()}) {
			t.Errorf("the audit log holds %q %d times: %+v", want, len(got), got)
		}
	}
}

// TestSimulatedCanaryFails ends a Rollout at its canary set for each signal
// that may fail, and has every Node back on the previous Revision within
// three ACK timeouts. No other Node ever runs the Revision.
func TestSimulatedCanaryFails(t *testing.T) {
	refused := fault{nack: "RZ-CFG-045", claims: true}
	tests := map[string]struct {
		fault  fault
		codes  []string
		code   string
		reason string
	}{
		"server errors":           {fault: fault{errors: 200}, reason: "the canary gate failed: its 5xx ratio of 20.00% is more than 1 percentage point above the baseline of 0.00%"},
		"not ready":               {fault: fault{unready: true}, reason: "is not ready"},
		"refused, reproduced":     {fault: refused, codes: []string{"RZ-CFG-045"}, code: "RZ-CFG-045", reason: "which reproduces from it"},
		"refused, not reproduced": {fault: refused, code: "RZ-CFG-045", reason: "20 of the 20 Nodes of batch 1 lag; Node "},
		"refused as transient":    {fault: fault{nack: "RZ-CFG-026"}, code: "RZ-CFG-026", reason: "20 of the 20 Nodes of batch 1 lag; Node "},
		"never acknowledged":      {fault: fault{silent: true}, reason: "20 of the 20 Nodes of batch 1 lag"},
		"crashes":                 {fault: fault{gone: true}, reason: "20 of the 20 Nodes of batch 1 lag"},
		"crashes for longer":      {fault: fault{gone: true, away: time.Minute}, reason: "20 of the 20 Nodes of batch 1 lag"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			w, a := servedWorld(t, 200, baked(10, 5*time.Minute))
			b := w.build("prod", commit("b"), "content b")
			w.compiler.codes[b] = test.codes
			w.all(b, test.fault)
			most := 0
			var failed time.Time
			w.until("rolled back", 30*time.Minute, func() bool {
				r := w.last("eu")
				most = max(most, w.running("eu", b))
				if r.Digest == b && r.Revert != nil && failed.IsZero() {
					failed = r.Revert.At
				}
				return r.Digest == b && r.State == fleet.RolloutRolledBack
			})
			r := w.last("eu")
			if most > 20 {
				t.Errorf("%d Nodes ran a Revision its canary of 20 refused", most)
			}
			if r.Code != test.code || !strings.Contains(r.Reason, test.reason) {
				t.Errorf("the Rollout ended with %q %q, want %q %q", r.Code, r.Reason, test.code, test.reason)
			}
			if n := w.running("eu", a); n != 200 || w.promotedDigest("eu") != a {
				t.Errorf("%d Nodes run the previous Revision and %s is promoted", n, w.promotedDigest("eu"))
			}
			if took := r.UpdatedAt.Sub(failed); took > 3*controlstream.AckTimeout {
				t.Errorf("the revert took %s", took)
			}
			w.pass(time.Minute)
			if p := w.promotions("prod"); p[len(p)-1].State != fleet.PromotionStopped || !strings.Contains(p[len(p)-1].Reason, r.ID) {
				t.Errorf("the promotion is %+v, want stopped by Rollout %s", p[len(p)-1], r.ID)
			}
			if again := w.last("eu"); again.ID != r.ID {
				t.Errorf("rollout %s started after the promotion stopped", again.ID)
			}
			if len(w.quarantined()) != 0 {
				t.Errorf("the next assignment released no quarantine: %v", w.quarantined())
			}
		})
	}
}

// TestSimulatedNackQuarantines quarantines only the Nodes whose NACK does
// not reproduce from the Revision or never ends, and completes without
// them.
func TestSimulatedNackQuarantines(t *testing.T) {
	w, a := servedWorld(t, 200, baked(10, time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.compiler.codes[b] = []string{"RZ-CFG-046"}
	nodes := w.of("eu")
	nodes[3].on[b] = fault{nack: "RZ-CFG-045", claims: true}
	nodes[4].on[b] = fault{nack: "RZ-CFG-028"}
	nodes[5].on[b] = fault{nack: "RZ-CFG-028", times: 2}
	w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	q := w.quarantined()
	for i, want := range map[int]string{3: "which does not reproduce from the Revision", 4: "it kept answering the assignment with RZ-CFG-028"} {
		if got := q[nodes[i].status.NodeID]; got.Reason != fleet.QuarantineNack || !strings.Contains(got.Detail, want) {
			t.Errorf("Node %d is quarantined as %+v, want for %q", i, got, want)
		}
	}
	if len(q) != 2 || w.running("eu", b) != 198 || w.running("eu", a) != 2 {
		t.Errorf("%d Nodes are quarantined, %d run the Revision", len(q), w.running("eu", b))
	}
	if w.compiler.calls != 1 {
		t.Errorf("the Revision was compiled %d times, want once", w.compiler.calls)
	}
	// The next assignment releases them.
	for _, n := range nodes {
		delete(n.on, b)
	}
	c := w.build("prod", commit("c"), "content c")
	w.until("complete", time.Hour, w.is("eu", c, fleet.RolloutComplete))
	if n := w.running("eu", c); n != 200 {
		t.Errorf("%d of 200 Nodes run the next Revision", n)
	}
	w.pass(10 * time.Second)
	if q := w.quarantined(); len(q) != 0 {
		t.Errorf("released quarantines stay: %v", q)
	}
}

// TestCheckThatFails waits with the verdict on a claimed deterministic NACK
// until the Revision can be compiled again.
func TestCheckThatFails(t *testing.T) {
	w, _ := servedWorld(t, 50, baked(10, time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.compiler.codes[b] = []string{"RZ-CFG-045"}
	w.compiler.broken = true
	w.all(b, fault{nack: "RZ-CFG-045", claims: true})
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	w.pass(30 * time.Second)
	if r := w.last("eu"); r.State != fleet.RolloutCanary || r.Revert != nil || len(w.quarantined()) != 0 {
		t.Fatalf("without a verdict the Rollout is %+v", r)
	}
	w.compiler.broken = false
	w.until("rolled back", 5*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
	if r := w.last("eu"); r.Code != "RZ-CFG-045" {
		t.Errorf("the Rollout failed with %s", r.Code)
	}
}

// TestCheckThatNeverEnds quarantines a Node whose claimed NACK stays
// unchecked for as long as an assignment and its retries take, so the
// lagging threshold decides.
func TestCheckThatNeverEnds(t *testing.T) {
	w, _ := servedWorld(t, 50, baked(10, time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.compiler.broken = true
	w.all(b, fault{nack: "RZ-CFG-045", claims: true})
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	from := w.now()
	w.until("rolled back", 10*time.Minute, w.is("eu", b, fleet.RolloutRolledBack))
	if took := w.now().Sub(from); took < lostAfter || took > lostAfter+30*time.Second {
		t.Errorf("the Rollout ended after %s, want %s", took, lostAfter)
	}
	e := w.entries(": nack, it answered the assignment with RZ-CFG-045: simulated, which could not be checked against the Revision")
	if len(e) != 5 || e[0].Action != audit.ActionNodeQuarantined {
		t.Errorf("%d quarantines are audited, want one for each Node of the canary set: %+v", len(e), e)
	}
}

// TestSimulatedLaggingBatch fails a later batch of which more than 5% of
// the Nodes never take the Revision, and leaves fewer behind quarantined.
func TestSimulatedLaggingBatch(t *testing.T) {
	for _, test := range []struct {
		silent int
		want   fleet.RolloutState
	}{{3, fleet.RolloutComplete}, {4, fleet.RolloutRolledBack}} {
		t.Run(fmt.Sprint(test.silent), func(t *testing.T) {
			w, a := servedWorld(t, 300, baked(10, time.Minute))
			b := w.build("prod", commit("b"), "content b")
			w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
			// The second batch holds 68 Nodes: 5% of them are three.
			o, err := w.store.Content(t.Context(), w.last("eu").Plan)
			if err != nil {
				t.Fatal(err)
			}
			p, err := fleet.ParsePlan(o)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range w.nodes {
				if slices.Contains(p.Nodes[30:30+test.silent], n.status.NodeID) {
					n.on[b] = fault{silent: true}
				}
			}
			w.until("ended", time.Hour, func() bool { return w.last("eu").State.Terminal() })
			r := w.last("eu")
			if r.State != test.want {
				t.Fatalf("with %d lagging Nodes the Rollout is %s: %s", test.silent, r.State, r.Reason)
			}
			if test.want == fleet.RolloutComplete {
				if n := len(w.quarantined()); n != test.silent || w.running("eu", b) != 300-n {
					t.Errorf("%d Nodes are quarantined and %d run the Revision", n, w.running("eu", b))
				}
				return
			}
			if want := "4 of the 68 Nodes of batch 2 lag"; r.Reason != want || w.running("eu", a) != 300 {
				t.Errorf("the Rollout ended for %q with %d Nodes on the previous Revision, want %q", r.Reason, w.running("eu", a), want)
			}
		})
	}
}

// TestReconnectStorm loses a replica that holds two thirds of the streams
// at each stage of a Rollout: its Nodes return over four minutes, and
// nothing fails, pauses or is quarantined for it.
func TestReconnectStorm(t *testing.T) {
	for batch := 1; batch <= 4; batch++ {
		t.Run(fmt.Sprintf("batch %d", batch), func(t *testing.T) {
			w, _ := servedWorld(t, 300, baked(10, 2*time.Minute))
			b := w.build("prod", commit("b"), "content b")
			w.until("dispatched", time.Hour, func() bool { r := w.last("eu"); return r.Digest == b && r.Dispatched == batch })
			w.disturb()
			rng := randv2.New(randv2.NewPCG(uint64(batch), 1)) //nolint:gosec // G404 and G115: deterministic test data.
			for _, n := range w.of("eu") {
				if rng.IntN(3) > 0 {
					n.drop(w.now().Add(time.Duration(rng.IntN(240)) * time.Second))
				}
			}
			w.until("complete", time.Hour, func() bool {
				r := w.last("eu")
				if r.State == fleet.RolloutPaused || r.Revert != nil {
					t.Fatalf("the storm made the Rollout %s: %s", r.State, r.Reason)
				}
				return r.State == fleet.RolloutComplete
			})
			if n := w.running("eu", b); n != 300 || len(w.quarantined()) != 0 {
				t.Errorf("%d Nodes run the Revision, %v quarantined", n, w.quarantined())
			}
		})
	}
}

// TestLongOutage pauses a Rollout while more than half of its Cluster is
// gone past the reconnect grace, and goes on by itself once the Nodes
// return.
func TestLongOutage(t *testing.T) {
	w, _ := servedWorld(t, 100, baked(10, 2*time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.until("progressing", time.Hour, w.is("eu", b, fleet.RolloutProgressing))
	w.disturb()
	back := w.now().Add(20 * time.Minute)
	for _, n := range w.of("eu")[:60] {
		n.drop(back)
	}
	w.until("paused", 10*time.Minute, w.is("eu", b, fleet.RolloutPaused))
	if r := w.last("eu"); !r.Short || !strings.Contains(r.Reason, "40 Nodes are connected, fewer than half of the 100") {
		t.Errorf("the pause is %+v", r)
	}
	w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	if w.now().Before(back) {
		t.Error("the Rollout completed before its Nodes returned")
	}
	w.pass(time.Minute)
	if n := w.running("eu", b); n != 100 {
		t.Errorf("%d of 100 Nodes run the Revision", n)
	}
}

// TestSiteReturnsNodeByNode takes every Node of a Cluster away for longer
// than an assignment and its retries take, at each stage of a Rollout, as an
// uplink does that a site shares: its Nodes return within a minute of each
// other, and the Rollout completes with every one of them.
func TestSiteReturnsNodeByNode(t *testing.T) {
	for _, nodes := range []int{2, 40} {
		for batch := 1; batch <= 4; batch++ {
			if nodes == 2 && batch > 1 {
				continue // its strategy has one batch
			}
			t.Run(fmt.Sprintf("%d Nodes, batch %d", nodes, batch), func(t *testing.T) {
				spec, atOnce := baked(10, 2*time.Minute), v1alpha1.RolloutStrategyAllAtOnce
				if nodes == 2 {
					spec = &v1alpha1.ClusterRollout{Strategy: &atOnce}
				}
				w, _ := servedWorld(t, nodes, spec)
				b := w.build("prod", commit("b"), "content b")
				w.until("dispatched", time.Hour, func() bool { r := w.last("eu"); return r.Digest == b && r.Dispatched == batch })
				back := w.now().Add(20 * time.Minute)
				for i, n := range w.of("eu") {
					n.drop(back.Add(time.Duration(i) * time.Minute / time.Duration(nodes)))
				}
				w.until("paused", 10*time.Minute, w.is("eu", b, fleet.RolloutPaused))
				w.until("complete", time.Hour, func() bool {
					r := w.last("eu")
					if r.Revert != nil {
						t.Fatalf("the outage failed the Rollout: %s", r.Reason)
					}
					return r.State == fleet.RolloutComplete
				})
				w.pass(time.Minute)
				if n := w.running("eu", b); n != nodes || len(w.quarantined()) != 0 {
					t.Errorf("%d of %d Nodes run the Revision, %v quarantined", n, nodes, w.quarantined())
				}
			})
		}
	}
}

// TestNodesThatLoseTheirStream quarantines the few Nodes that vanish when
// they are sent the Revision, or crash each time, and completes without
// them. A quarantined Node is sent nothing, so it stops crashing.
func TestNodesThatLoseTheirStream(t *testing.T) {
	for name, f := range map[string]fault{
		"for good":          {gone: true, away: -1},
		"again and again":   {gone: true},
		"for longer":        {gone: true, away: time.Minute},
		"for longer a time": {gone: true, away: 3 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			w, a := servedWorld(t, 100, baked(10, 2*time.Minute))
			b := w.build("prod", commit("b"), "content b")
			nodes := w.of("eu")[:2]
			for _, n := range nodes {
				n.on[b] = f
			}
			w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
			w.pass(5 * time.Minute)
			q := w.quarantined()
			for _, n := range nodes {
				if got := q[n.status.NodeID]; got.Reason != fleet.QuarantineLagging || n.status.ActiveDigest != a || n.up != (f.away >= 0) {
					t.Errorf("Node %s is quarantined as %+v and its stream is up: %t", n.status.NodeID, got, n.up)
				}
			}
			if n := w.running("eu", b); n != 98 || len(q) != 2 {
				t.Errorf("%d Nodes run the Revision and %d are quarantined", n, len(q))
			}
		})
	}
}

// TestYoungClusterLosesItsNodes pauses a Rollout of a Cluster too young for
// a published count once more than half of its plan's Nodes are gone: they
// tell nothing about the Revision.
func TestYoungClusterLosesItsNodes(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	w.join("eu", 50)
	a := w.build("prod", commit("a"), "content a")
	w.all(a, fault{delay: 20 * time.Second})
	w.until("dispatched", time.Minute, func() bool { return w.last("eu").Dispatched == 1 })
	back := w.now().Add(15 * time.Minute)
	for _, n := range w.of("eu")[:30] {
		n.drop(back)
	}
	w.disturb()
	w.until("paused", 10*time.Minute, w.is("eu", a, fleet.RolloutPaused))
	w.until("complete", time.Hour, w.is("eu", a, fleet.RolloutComplete))
	if n := w.running("eu", a); w.now().Before(back) || n != 50 {
		t.Errorf("the Rollout completed at %s with %d Nodes on the Revision", w.now(), n)
	}
}

// TestUnrevertedNodes ends a Rollout failed when more than one Node, or 5%,
// does not return to the previous Revision.
func TestUnrevertedNodes(t *testing.T) {
	w, a := servedWorld(t, 100, baked(10, 2*time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.all(b, fault{errors: 500})
	w.until("reverting", time.Hour, func() bool { return w.last("eu").Digest == b && w.last("eu").Revert != nil })
	stuck := 0
	for _, n := range w.of("eu") {
		if n.status.ActiveDigest == b && stuck < 2 {
			n.on[a] = fault{silent: true}
			stuck++
		}
	}
	w.until("failed", 10*time.Minute, w.is("eu", b, fleet.RolloutFailed))
	q := w.quarantined()
	if len(q) != 2 || !strings.Contains(w.last("eu").Reason, "2 Nodes did not return to the previous Revision") {
		t.Errorf("the Rollout failed for %q with %v quarantined", w.last("eu").Reason, q)
	}
	for _, one := range q {
		if one.Reason != fleet.QuarantineUnreverted {
			t.Errorf("Node %s is quarantined for %s", one.NodeID, one.Reason)
		}
	}
	w.pass(time.Minute)
	if p := w.promotions("prod"); p[len(p)-1].State != fleet.PromotionStopped {
		t.Errorf("the promotion is %s", p[len(p)-1].State)
	}
}

// TestDataLostInQuarantine: Nodes that start again without their data while
// a quarantine keeps the served Revision from them are members of the next
// Rollout. They have none to acknowledge before it, so holding it until they
// did would leave the Cluster on its Revision for good.
func TestDataLostInQuarantine(t *testing.T) {
	auto := false
	w, _ := servedWorld(t, 3, &v1alpha1.ClusterRollout{AutoRollback: &auto})
	b := w.build("prod", commit("b"), "content b")
	w.all(b, fault{nack: "RZ-CFG-026"})
	w.until("paused", time.Hour, w.is("eu", b, fleet.RolloutPaused))
	if _, err := w.e.ResumeRollout(t.Context(), w.last("eu").ID, operator("omar")); err != nil {
		t.Fatal(err)
	}
	w.until("resumed to the end", time.Minute, w.is("eu", b, fleet.RolloutComplete))
	if q := w.quarantined(); len(q) != 3 || w.last("eu").Members != 3 {
		t.Fatalf("the Rollout ended with %d Nodes quarantined of the %d in its plan, want 3 of 3", len(q), w.last("eu").Members)
	}
	for _, n := range w.of("eu")[:2] {
		n.reset()
	}
	w.pass(time.Minute)
	c := w.build("prod", commit("c"), "content c")
	w.until("the next change is complete", time.Hour, w.is("eu", c, fleet.RolloutComplete))
	if n, r := w.running("eu", c), w.last("eu"); n != 3 || r.Members != 3 {
		t.Errorf("%d Nodes run the next change after a plan of %d, want 3 of 3", n, r.Members)
	}
	if q := w.quarantined(); len(q) != 0 {
		t.Errorf("%v is quarantined past the assignment that released it", q)
	}
}

// TestLateNodesWaitForTheFinalBatch serves Nodes that join during a Rollout
// what the last batch is served, never the Revision before.
func TestLateNodesWaitForTheFinalBatch(t *testing.T) {
	w, a := servedWorld(t, 100, baked(10, 5*time.Minute))
	b := w.build("prod", commit("b"), "content b")
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	late := w.join("eu", 20)
	w.pass(time.Minute)
	for _, n := range late {
		if n.status.ActiveDigest != a {
			t.Fatalf("late Node %s runs %s before the final batch", n.status.NodeID, n.status.ActiveDigest)
		}
	}
	w.until("complete", time.Hour, w.is("eu", b, fleet.RolloutComplete))
	w.pass(time.Minute)
	if n := w.running("eu", b); n != 120 || w.last("eu").Members != 100 {
		t.Errorf("%d Nodes run the Revision after a plan of %d", n, w.last("eu").Members)
	}
}

// TestClusterWithoutNodes completes at once, and a Node that enrolls later
// receives the Revision.
func TestClusterWithoutNodes(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", baked(10, time.Hour))
	a := w.build("prod", commit("a"), "content a")
	w.until("complete", time.Minute, w.is("eu", a, fleet.RolloutComplete))
	w.join("eu", 3)
	w.pass(time.Minute)
	if n := w.running("eu", a); n != 3 {
		t.Errorf("%d of 3 Nodes that enrolled later run the Revision", n)
	}
}

// TestSchemaSkewHoldsThePromotion starts no Rollout while a Node serves a
// lower schema level than the Revision needs (RZ-CFG-024), and does once it
// was upgraded.
func TestSchemaSkewHoldsThePromotion(t *testing.T) {
	w, _ := servedWorld(t, 10, nil)
	b := w.buildWith("prod", commit("b"), "content b", fleet.RevisionMeta{Levels: levels(2)})
	for _, n := range w.of("eu")[1:] {
		n.status.SchemaLevels = levels(2)
	}
	w.pass(time.Minute)
	p := w.promotions("prod")
	if last := p[len(p)-1]; last.State != fleet.PromotionRunning || last.Reason != "RZ-CFG-024: Nodes of Cluster eu serve a lower schema level than the Revision needs" {
		t.Fatalf("the promotion is %s: %s", last.State, last.Reason)
	}
	if w.last("eu").Digest == b {
		t.Fatal("a Rollout started that a Node cannot serve")
	}
	w.of("eu")[0].status.SchemaLevels = levels(2)
	w.until("complete", 5*time.Minute, w.is("eu", b, fleet.RolloutComplete))
}

// TestUnsignedRolloutWaits assigns nothing while no online key signs
// (RZ-CP-014), and goes on once one does.
func TestUnsignedRolloutWaits(t *testing.T) {
	w, _ := servedWorld(t, 10, nil)
	locked := &lockedKeys{Keys: w.custody, locked: true}
	w.options = func(o *Options) { o.Keys = locked }
	w.elect()
	b := w.build("prod", commit("b"), "content b")
	w.pass(time.Minute)
	r := w.last("eu")
	if r.Digest != b || r.State != fleet.RolloutPending {
		t.Fatalf("without a key the Rollout is %+v", r)
	}
	if n := (*w.e.notes.Load())[r.ID]; n.Code != "RZ-CP-014" {
		t.Errorf("the Rollout waits for %+v", n)
	}
	locked.locked = false
	w.until("complete", 5*time.Minute, w.is("eu", b, fleet.RolloutComplete))
}

// TestLeaderLostAtEveryCommit loses the leader at every commit of a Rollout
// in turn, before it and right after it: the next leader ends the Rollout
// the same way.
func TestLeaderLostAtEveryCommit(t *testing.T) {
	scenarios := map[string]struct {
		fault fault
		want  fleet.RolloutState
	}{
		"canary that passes": {want: fleet.RolloutComplete},
		"canary that fails":  {fault: fault{errors: 300}, want: fleet.RolloutRolledBack},
	}
	for name, sc := range scenarios {
		t.Run(name, func(t *testing.T) {
			run := func(dies int, after bool) int {
				w, a := servedWorld(t, 20, baked(10, time.Minute))
				w.store.commits, w.store.dies, w.store.after = 0, dies, after
				b := w.build("prod", commit("b"), "content b")
				w.all(b, sc.fault)
				w.until("ended", time.Hour, func() bool { return w.last("eu").Digest == b && w.last("eu").State.Terminal() })
				w.pass(30 * time.Second)
				state := fleet.PromotionComplete
				runs := b
				if sc.want != fleet.RolloutComplete {
					runs, state = a, fleet.PromotionStopped
				}
				r, p := w.last("eu"), w.promotions("prod")
				if r.State != sc.want || w.running("eu", runs) != 20 || p[len(p)-1].State != state || len(w.rollouts("eu")) != 2 {
					t.Errorf("leader lost at commit %d (after it: %t): the Rollout is %s, the promotion %s, %d Nodes run the Revision they should:\n%s",
						dies, after, r.State, p[len(p)-1].State, w.running("eu", runs), w.describe())
				}
				if dies > 0 && w.terms != 2 {
					t.Errorf("commit %d lost no leader", dies)
				}
				return w.store.commits
			}
			commits := run(0, false)
			if commits < 10 {
				t.Fatalf("the Rollout took %d commits", commits)
			}
			for i := 1; i <= commits; i++ {
				for _, after := range []bool{false, true} {
					run(i, after)
				}
			}
		})
	}
}

// TestLeaderChangesAllTheTime elects a new leader after every pass that
// lasts one ACK timeout: the Rollout still completes.
func TestLeaderChangesAllTheTime(t *testing.T) {
	w, _ := servedWorld(t, 60, baked(10, 3*time.Minute))
	b := w.build("prod", commit("b"), "content b")
	for range 200 {
		w.pass(controlstream.AckTimeout + w.every)
		if w.last("eu").Digest == b && w.last("eu").State.Terminal() {
			break
		}
		w.elect()
	}
	if r := w.last("eu"); r.Digest != b || r.State != fleet.RolloutComplete || w.running("eu", b) != 60 {
		t.Errorf("the Rollout is %s with %d Nodes on the Revision\n%s", r.State, w.running("eu", b), w.describe())
	}
}

// TestChangedUnderThePass starts a part of a pass over when another part of
// Ruralz Control committed since the pass read committed state.
func TestChangedUnderThePass(t *testing.T) {
	w, _ := servedWorld(t, 5, nil)
	b := w.build("prod", commit("b"), "content b")
	w.until("dispatched", time.Minute, func() bool { return w.last("eu").Digest == b && w.last("eu").Dispatched == 1 })
	// An operator of another replica cannot write the record, but a
	// restored one may; what counts is that its index moved.
	r := w.last("eu")
	w.term.st.rollouts.recs[fleet.Key("eu", r.ID)].index--
	w.until("complete", time.Minute, w.is("eu", b, fleet.RolloutComplete))
}

// TestSimulatedMixedFailures drives Clusters through random failures of
// their Nodes, storms, lost leaders, new changes and operator actions. The
// Control Store checks every proposal, and once the trouble ends the next
// change reaches every Node.
func TestSimulatedMixedFailures(t *testing.T) {
	ends := map[fleet.RolloutState]int{}
	for seed := range uint64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := randv2.New(randv2.NewPCG(seed, 7)) //nolint:gosec // G404: deterministic test data.
			chance := func(n int) bool { return rng.IntN(1000) < n }
			w, _ := servedWorld(t, 20+rng.IntN(80), baked(int32(5+rng.IntN(30)), time.Duration(1+rng.IntN(5))*time.Minute)) //nolint:gosec // G115: small.
			for tick := range 700 {
				if tick%140 == 0 {
					ref := fmt.Sprintf("m%d", tick)
					d := w.build("prod", commit(ref), "content "+ref)
					bad := chance(400)
					if bad && chance(500) {
						w.compiler.codes[d] = []string{"RZ-CFG-045"}
					}
					for _, n := range w.of("eu") {
						switch {
						case chance(15):
							n.on[d] = fault{silent: true}
						case chance(15): //nolint:gocritic // dupCase: every case draws anew.
							n.on[d] = fault{nack: "RZ-CFG-028", times: rng.IntN(5)}
						case chance(10):
							n.on[d] = fault{gone: true}
						case bad && chance(300):
							n.on[d] = fault{nack: "RZ-CFG-045", claims: true}
						case bad:
							n.on[d] = fault{errors: uint64(rng.IntN(400)), unready: chance(100)} //nolint:gosec // G115: small.
						default:
							n.on[d] = fault{errors: uint64(rng.IntN(3)), delay: time.Duration(rng.IntN(50)) * time.Second} //nolint:gosec // G115: small.
						}
					}
				}
				for _, n := range w.of("eu") {
					if n.up && chance(1) {
						n.drop(w.now().Add(time.Duration(rng.IntN(600)) * time.Second))
					}
				}
				if chance(5) {
					w.disturb()
					for _, n := range w.of("eu") {
						if n.up && chance(400) {
							n.drop(w.now().Add(time.Duration(rng.IntN(200)) * time.Second))
						}
					}
				}
				if chance(10) {
					w.elect()
				}
				if r := w.last("eu"); chance(30) && !r.State.Terminal() {
					var err error
					switch rng.IntN(4) {
					case 0:
						_, err = w.e.PauseRollout(t.Context(), r.ID, operator("omar"))
					case 1:
						_, err = w.e.RollbackRollout(t.Context(), r.ID, operator("omar"))
					default:
						_, err = w.e.ResumeRollout(t.Context(), r.ID, operator("omar"))
					}
					if err != nil && codeOf(err) != CodeTransition {
						t.Errorf("an operator's action failed: %v", err)
					}
				}
				w.tick()
			}
			for _, r := range w.rollouts("eu") {
				ends[r.State]++
			}
			// The trouble ends: every Node heals and returns.
			for _, n := range w.of("eu") {
				clear(n.on)
				if !n.up {
					n.connect(0)
				}
			}
			if r := w.last("eu"); !r.State.Terminal() {
				if _, err := w.e.RollbackRollout(t.Context(), r.ID, operator("omar")); err != nil && codeOf(err) != CodeTransition {
					t.Fatal(err)
				}
			}
			d := w.build("prod", commit("final"), "content final")
			w.until("complete", 2*time.Hour, w.is("eu", d, fleet.RolloutComplete))
			w.pass(5 * time.Minute)
			if n := w.running("eu", d); n != len(w.of("eu")) || len(w.quarantined()) != 0 {
				t.Errorf("once healed %d of %d Nodes run the last change, %v quarantined", n, len(w.of("eu")), w.quarantined())
			}
		})
	}
	for _, s := range []fleet.RolloutState{fleet.RolloutComplete, fleet.RolloutRolledBack} {
		if ends[s] == 0 {
			t.Errorf("no simulated Rollout ended %s: %v", s, ends)
		}
	}
}
