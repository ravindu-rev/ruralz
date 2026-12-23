// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestOutage takes a deployment out of its quorum, then away altogether,
// and back, while its Nodes serve: the failures FC-2, FC-6 and FC-7 of
// docs/operations/04-high-availability-and-disaster-recovery.md and
// docs/architecture/04-control-plane-and-gitops.md "Behavior during a Ruralz
// Control outage".
func TestOutage(t *testing.T) {
	s := newSite(t)
	d := s.bringUp(t, "outage", "")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": s.bundle()}, "Add the Bundle")
	c := d.newCluster("outage", "")
	first := c.release(t, "r1")
	nodes := c.start(t, 3)
	restarted, others := nodes[0], nodes[1:]
	d.clk.until(t, "every Node to keep the promoted digest", 0, func() bool {
		return !slices.ContainsFunc(nodes, func(n *node) bool { return n.lastKnownGood() != first })
	})
	fresh := c.newNode(t)
	l := d.load(t, trickle, others...)
	defer l.stop()

	t.Run("one of three replicas is left", func(t *testing.T) { minority(t, c, nodes, fresh) })
	t.Run("no replica is left", func(t *testing.T) { nobody(t, c, restarted, others, fresh) })
	t.Run("the replicas return", func(t *testing.T) { returned(t, c, others) })
	l.stop()
	for _, n := range others {
		if bad := l.refused(n); bad != 0 || l.of(n)[http.StatusOK] == 0 {
			t.Errorf("Node %s answered %v through the outage, want 200 alone", n.name, l.of(n))
		}
	}
}

// minority: the leader and a follower die, so the last replica has no
// quorum. Its tokens go on reading and it takes no write; the Nodes, which
// it delivers nothing to, serve and stay ready, are told to look for another
// replica once it is 30 s without a leader, and a new Node finds nobody to
// enroll it.
func minority(t *testing.T, c *cluster, nodes []*node, fresh *node) {
	d := c.d
	leader := d.leader(t)
	left := d.follower(t)
	for _, r := range d.replicas {
		if r != left {
			r.kill()
		}
	}
	mark := d.tap.mark()
	died := d.clk.Now()
	refused := d.staff.sec.once(t, http.MethodPost, "/api/v1/enrollment-tokens", map[string]string{"cluster": c.name}, nil)
	for ; refused == nil; refused = d.staff.sec.once(t, http.MethodPost, "/api/v1/enrollment-tokens", map[string]string{"cluster": c.name}, nil) {
		// A write that reached the leader before it died.
		d.clk.walk(minStep)
	}
	if refused.Code != codeNoLeader {
		t.Errorf("a write without %s and its quorum: %s, want RZ-CP-004", leader.name, refused)
	}
	if all := c.rollouts(t); len(all) != 1 || all[0].State != "complete" {
		t.Errorf("the last replica lists the Rollouts %+v, want the complete one", all)
	}
	fresh.start(t)
	// A replica measures how long it is without a leader on raft's own clock.
	d.clk.pace(t, "every Node to be told to look elsewhere", func() bool {
		return !slices.ContainsFunc(nodes, func(n *node) bool { return len(d.tap.since(mark, of(n.id(), isReconnect))) == 0 })
	})
	for _, m := range d.tap.since(mark, isReconnect) {
		if m.down.GetReconnect().GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_REBALANCE || m.at.Sub(died) < 30*time.Second {
			t.Errorf("%s with %v %s after its leader died, want rebalance after 30s", m, m.down.GetReconnect(), m.at.Sub(died))
		}
	}
	d.clk.holds(t, "the Nodes to serve and be ready, and the new one not", 30*time.Second, func() bool {
		return ready(nodes) && serve(nodes, "r1") && !fresh.ready() && fresh.id() == ""
	})
	if got := d.tap.since(mark, isRevision); len(got) != 0 {
		t.Errorf("a replica without a leader delivered %v", got)
	}
	if v, err := left.metrics().Value(catalog.ControlLeaderContactAgeSeconds, nil); err != nil || v < 30 {
		t.Errorf("%s = %v, %v, want 30 or more", catalog.ControlLeaderContactAgeSeconds, v, err)
	}
}

// nobody: with the last replica gone every Node is detached, says so and
// serves; one that restarts boots its Last-Known-Good within seconds; and
// one that never had a Revision stays not ready.
func nobody(t *testing.T, c *cluster, restarted *node, others []*node, fresh *node) {
	d := c.d
	for _, r := range d.replicas {
		if r.running.Load() {
			r.kill()
		}
	}
	d.clk.until(t, "every Node to be detached", 0, func() bool {
		return restarted.degraded("detached") && !slices.ContainsFunc(others, func(n *node) bool { return !n.degraded("detached") })
	})
	restarted.stop(t)
	began := d.clk.Now()
	restarted.start(t)
	d.clk.until(t, "the restarted Node to serve", 0, func() bool { return restarted.ready() && serve([]*node{restarted}, "r1") })
	if took := d.clk.Now().Sub(began); took < 5*time.Second || took > 10*time.Second {
		t.Errorf("the restarted Node served after %s, want its Last-Known-Good once it waited 5s for a delivery", took)
	}
	d.clk.fresh()
	if !restarted.degraded("detached") || !restarted.degraded("lkg_boot") {
		t.Error("the Node on its Last-Known-Good does not say that it is detached and booted it")
	}
	d.clk.walk(time.Minute)
	for _, n := range append([]*node{restarted}, others...) {
		if v, err := n.metrics().Value(catalog.NodeDetachedSeconds, nil); err != nil || v < 30 {
			t.Errorf("%s of Node %s = %v, %v, want 30 or more", catalog.NodeDetachedSeconds, n.name, v, err)
		}
		if !n.ready() || !serve([]*node{n}, "r1") {
			t.Errorf("the detached Node %s is not ready or does not serve", n.name)
		}
	}
	if fresh.ready() || fresh.id() != "" {
		t.Error("a Node without a Revision is ready while nobody can enroll it")
	}
}

// returned: once the replicas are back on their data directories the Nodes
// attach again, the new one enrolls with the token it holds, and all of them
// take the next Revision.
func returned(t *testing.T, c *cluster, others []*node) {
	d := c.d
	for _, r := range d.replicas {
		r.start(t)
	}
	d.clk.until(t, "the replicas to be ready", 0, func() bool {
		return !slices.ContainsFunc(d.replicas, func(r *replica) bool { return !r.ready() })
	})
	d.leader(t)
	d.clk.until(t, "every Node to be attached and ready", 0, func() bool {
		return ready(c.nodes) && !slices.ContainsFunc(c.nodes, func(n *node) bool { return n.degraded("detached") })
	})
	d.clk.fresh()
	for _, n := range c.nodes {
		if v, err := n.metrics().Value(catalog.NodeDetachedSeconds, nil); err != nil || v != 0 {
			t.Errorf("%s of the attached Node %s = %v, %v, want 0", catalog.NodeDetachedSeconds, n.name, v, err)
		}
	}
	second := c.release(t, "r2")
	if r := c.reaches(t, second, "complete"); r.Nodes != len(c.nodes) {
		t.Errorf("the Rollout after the outage went to %d Nodes, want %d", r.Nodes, len(c.nodes))
	}
	if !serve(c.nodes, "r2") {
		t.Error("a Node does not serve the Revision after the outage")
	}
	d.clk.until(t, "every Node to be on a Revision of its source", 0, func() bool {
		return !slices.ContainsFunc(c.nodes, func(n *node) bool { return n.degraded("lkg_boot") || n.lastKnownGood() != second })
	})
	for _, result := range []string{"failure", "success"} {
		if got := others[0].metrics().Sum(catalog.NodeControlStreamReconnectsTotal, promtext.L("result", result)); got == 0 {
			t.Errorf("%s = 0 with result %s on a Node that dialed through the outage", catalog.NodeControlStreamReconnectsTotal, result)
		}
	}
}
