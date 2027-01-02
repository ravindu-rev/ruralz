// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestPostgres takes a deployment whose Control Store is in PostgreSQL
// (docs/architecture/04-control-plane-and-gitops.md "Control Store in
// PostgreSQL") through what one over Raft goes through with the same Nodes,
// its Rollouts and the ends of its leaders, and through what only this one
// has: a last replica that still leads, a database that goes away and returns,
// and replicas that come without a join.
func TestPostgres(t *testing.T) {
	s := newSite(t)
	s.onDatabase(t)
	d := s.bringUp(t, "postgres", "")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": s.bundle()}, "Add the Bundle")
	t.Run("a first release", func(t *testing.T) { firstRelease(t, d) })
	t.Run("in batches", func(t *testing.T) { batches(t, d) })
	t.Run("a replica that drains", func(t *testing.T) { drainedReplica(t, d) })
	t.Run("the replica that holds an Ack dies", func(t *testing.T) { lostAck(t, d) })
	t.Run("an assignment of a deposed leader", func(t *testing.T) { deposedLeader(t, d) })
	t.Run("one of three replicas is left", func(t *testing.T) { lastReplica(t, d) })
	t.Run("the database goes and returns", func(t *testing.T) { lostDatabase(t, d) })
	t.Run("a replica is removed", func(t *testing.T) { removedReplica(t, d) })
}

// lastReplica: every replica takes Enrollments and holds streams. When the
// leader and another one die, the last replica has the quorum that there is,
// the database: it leads once the lease expired, takes writes and delivers the
// next Revision to every Node. The others are back with their start.
func lastReplica(t *testing.T, d *deployment) {
	c := d.newCluster("last", "")
	c.reaches(t, c.release(t, "r1"), "complete")
	nodes := c.start(t, 3)
	held := map[string]bool{}
	for _, n := range nodes {
		held[last(d.tap.streamsOf(n.id())).replica] = true
	}
	if len(held) != len(d.replicas) {
		t.Errorf("the Nodes enrolled by %v, want one by each replica", held)
	}
	l := d.load(t, trickle, nodes...)
	defer l.stop()
	left := d.follower(t)
	for _, r := range d.replicas {
		if r != left {
			r.kill()
		}
	}
	second := c.release(t, "r2")
	c.reaches(t, second, "complete")
	d.clk.until(t, "every Node to serve the release", 0, func() bool { return serve(nodes, "r2") })
	d.clk.fresh()
	if !left.leads() {
		t.Errorf("replica %s does not lead, and it is the last", left.name)
	}
	for _, r := range d.replicas {
		if r != left {
			r.start(t)
		}
	}
	d.clk.until(t, "the replicas to be back", 0, d.whole)
	l.stop()
	l.served(nodes)
	c.stop(t)
}

// whole reports whether every replica is ready.
func (d *deployment) whole() bool {
	return !slices.ContainsFunc(d.replicas, func(r *replica) bool { return !r.ready() })
}

// served checks that the Nodes answered every request with 200, and got some.
func (l *traffic) served(nodes []*node) {
	l.t.Helper()
	for _, n := range nodes {
		if bad := l.refused(n); bad != 0 || l.of(n)[http.StatusOK] == 0 {
			l.t.Errorf("Node %s answered %v, want 200 alone", n.name, l.of(n))
		}
	}
}

// lostDatabase: without the database nobody leads. The replicas go on with what
// they hold on their disks: tokens go on reading, no write is taken, and no
// Node is sent anything; the Nodes serve and stay ready, are told to look for
// another replica once theirs is 30 s without a leader, and a new one finds
// nobody to enroll it. A replica that starts meanwhile waits and says for
// what. Once the database is back, all of it goes on without an operator.
func lostDatabase(t *testing.T, d *deployment) {
	c := d.newCluster("away", "")
	first := c.release(t, "r1")
	c.reaches(t, first, "complete")
	nodes := c.start(t, 3)
	d.clk.until(t, "every Node to keep the promoted digest", 0, func() bool {
		return !slices.ContainsFunc(nodes, func(n *node) bool { return n.lastKnownGood() != first })
	})
	fresh := c.newNode(t)
	l := d.load(t, trickle, nodes...)
	defer l.stop()

	mark := d.tap.mark()
	d.database.crash()
	// The lease runs on the real clock, and so does the time without a leader.
	d.clk.pace(t, "no replica to lead", func() bool {
		return !slices.ContainsFunc(d.replicas, func(r *replica) bool { return r.leads() })
	})
	if refused := d.staff.sec.once(t, http.MethodPost, "/api/v1/enrollment-tokens", map[string]string{"cluster": c.name}, nil); refused == nil || refused.Code != codeNoLeader {
		t.Errorf("a write without the database: %v, want %s", refused, codeNoLeader)
	}
	if all := c.rollouts(t); len(all) != 1 || all[0].State != "complete" {
		t.Errorf("a replica without the database lists the Rollouts %+v, want the complete one", all)
	}
	d.clk.pace(t, "every Node to be told to look elsewhere", func() bool {
		return !slices.ContainsFunc(nodes, func(n *node) bool { return len(d.tap.since(mark, of(n.id(), isReconnect))) == 0 })
	})
	for _, r := range d.replicas {
		if v, err := r.metrics().Value(catalog.ControlLeaderContactAgeSeconds, nil); err != nil || v < 30 {
			t.Errorf("%s of %s = %v, %v, want 30 or more", catalog.ControlLeaderContactAgeSeconds, r.name, v, err)
		}
	}
	late := d.replicas[len(d.replicas)-1]
	late.stop(t)
	late.start(t)
	d.clk.until(t, "the replica that starts to say what it waits for", 0, func() bool {
		code, body := late.admin("/readyz")
		return code == http.StatusServiceUnavailable && strings.Contains(body, "control_store_loading") && strings.Contains(body, "there is no connection to the database")
	})
	fresh.start(t)
	d.clk.holds(t, "the Nodes to serve and be ready, and the new one not", time.Minute, func() bool {
		return ready(nodes) && serve(nodes, "r1") && !fresh.ready() && fresh.id() == "" && !late.ready()
	})
	if got := d.tap.since(mark, isRevision); len(got) != 0 {
		t.Errorf("a replica without the database delivered %v", got)
	}

	d.database.back()
	d.clk.until(t, "the replicas to be ready", 0, d.whole)
	second := c.release(t, "r2")
	c.reaches(t, second, "complete")
	d.clk.until(t, "every Node to serve the release, and the new one", 0, func() bool { return ready(c.nodes) && serve(c.nodes, "r2") })
	l.stop()
	l.served(nodes)
	c.stop(t)
}

// removedReplica: a replica that an admin removes ends, and its Nodes go to
// the others. Started again on its data directory it refuses, and says why. On
// an empty one it is a new replica, which the deployment takes in by its start
// alone.
func removedReplica(t *testing.T, d *deployment) {
	c := d.newCluster("removed", "")
	c.reaches(t, c.release(t, "r1"), "complete")
	gone := d.follower(t)
	n := c.start(t, 1)[0]
	n.moveTo(t, gone)
	n.back(d)
	l := d.load(t, trickle, n)
	defer l.stop()
	at := func() []string {
		var ids []string
		for _, m := range d.members(t) {
			if m.Address == gone.advertise() {
				ids = append(ids, m.ServerID)
			}
		}
		return ids
	}
	was := at()
	if len(was) != 1 {
		t.Fatalf("the members at %s are %v, want one", gone.advertise(), was)
	}
	d.staff.root.call(t, http.MethodDelete, "/api/v1/replicas/"+was[0], nil, nil)
	gone.endedWith(t, control.ExitFailure)
	gone.running.Store(false)
	d.clk.until(t, "the Node to hold a stream on another replica", 0, func() bool {
		s := last(d.tap.streamsOf(n.id()))
		return s.ended.IsZero() && s.replica != gone.name
	})

	before := len(gone.log.String())
	gone.start(t)
	gone.endedWith(t, control.ExitRefused)
	gone.running.Store(false)
	want := "server " + was[0] + " was removed from the deployment; a replica that is to take its place starts with an empty data directory"
	if !strings.Contains(gone.log.String()[before:], want) {
		t.Errorf("the removed replica does not say %q as it starts again", want)
	}

	if err := os.RemoveAll(gone.dir); err != nil {
		t.Fatal(err)
	}
	d.join(t, gone)
	if is := at(); len(is) != 1 || is[0] == was[0] {
		t.Errorf("the members at %s are %v, want a new one in place of %s", gone.advertise(), is, was[0])
	}
	c.reaches(t, c.release(t, "r2"), "complete")
	d.clk.until(t, "the Node to serve the release", 0, func() bool { return serve(c.nodes, "r2") })
	l.stop()
	l.served(c.nodes)
	c.stop(t)
}
