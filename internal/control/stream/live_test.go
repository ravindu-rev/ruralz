// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestLeaderChange: the Nodes keep their streams through a leader change;
// the next leader is told everything anew and says since when their
// statuses are complete.
func TestLeaderChange(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	a, al := d.running(d.replicas[1], ref)
	b, bl := d.running(d.replicas[2], ref)
	c, cl := d.running(d.replicas[0], ref)
	al.send(nackOf(nil, ref.Digest.String(), codeDigest, false, "the re-hash differs"))
	al.ack(al.take())
	complete := func(r *replica) bool {
		for _, n := range []*scripted{a, b, c} {
			if st := r.known(n); !st.Connected || st.Acked != ref || !st.Ready {
				return false
			}
		}
		return len(r.s.Nodes(prod)) == 3 && len(r.s.Nodes("")) == 3 && len(r.s.Nodes(other)) == 0 && r.known(a).RehashFailures == 1
	}
	d.pass(2, al, bl, cl)
	waitFor(t, "the first leader to know every Node", func() bool { return complete(d.replicas[0]) })
	d.pass(4, al, bl, cl)
	if since := d.clk.Now().Sub(d.replicas[0].s.Steady(prod)); since < 20*time.Second {
		t.Errorf("the statuses moved %s ago without a change of the replicas", since)
	}

	changed := d.replicas[1].s.Changed()
	d.lead(d.replicas[1])
	select {
	case <-changed:
	default:
		t.Error("who waits for a change did not hear of the new leader")
	}
	if since := d.clk.Now().Sub(d.replicas[1].s.Steady(prod)); since > time.Second {
		t.Errorf("the next leader calls its statuses complete since %s", since)
	}
	d.pass(1)
	waitFor(t, "the next leader to know every Node", func() bool { return complete(d.replicas[1]) })
	for _, l := range []*link{al, bl, cl} {
		l.quiet()
	}
	// The failed re-hash was counted by the leader that heard of it.
	if got := d.replicas[1].value(catalog.ControlNacksTotal, prod, nackTransient, codeDigest); got != 0 {
		t.Errorf("the next leader counts it %v times again", got)
	}
}

// TestServedWithoutALeader: the replicas go on serving accepted assignments
// and hearing their Nodes without a leader, and the next one learns what
// happened.
func TestServedWithoutALeader(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	d.lead(nil)
	n, l := d.running(r, ref)
	l.send(nackOf(nil, ref.Digest.String(), codeDigest, false, "the re-hash differs"))
	got := l.take()
	if got.delta {
		t.Error("a failed re-hash is answered with a Delta")
	}
	l.nack(got, codeCompileTimeout, false)
	r.waitStatus(n, "the NACK", func(st fleet.NodeStatus) bool { return st.Nack != nil })
	d.clk.Advance(controlstream.RedialBase)
	l.ack(l.take())
	r.settled(n, ref)
	d.lead(d.replicas[0])
	d.pass(1, l)
	waitFor(t, "the leader to know the Node", func() bool {
		st := d.leader.known(n)
		return st.Connected && st.Acked == ref && st.RehashFailures == 1
	})
	for code, want := range map[string]float64{codeDigest: 1, codeCompileTimeout: 1} {
		d.leader.counts(want, catalog.ControlNacksTotal, prod, nackTransient, code)
	}
}

// TestAckOutlivesItsReplica: a Node whose Ack is lost with the replica that
// took it, before the leader heard of it, is still acknowledged: its next
// Hello, to another replica, names the assignment.
func TestAckOutlivesItsReplica(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	dies, next := d.replicas[1], d.replicas[2]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	dies.store.setCut(true)
	l := n.open(dies)
	l.ack(l.take())
	dies.settled(n, ref)
	dies.stop()
	if err := l.end(); err == nil {
		t.Fatal("the stream outlives its replica")
	}
	if st := d.leader.known(n); st.Acked == ref {
		t.Fatal("the leader heard of the Ack")
	}
	l = n.open(next)
	l.quiet()
	waitFor(t, "the leader to count the Node", func() bool { st := d.leader.known(n); return st.Acked == ref && st.Replica == next.id })
}

// TestSilentReplica: the streams of a replica the leader stops hearing from
// are not steady, and its Nodes are not connected once they are silent for
// three heartbeats.
func TestSilentReplica(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	waitFor(t, "the leader to know the Node", func() bool { return d.leader.known(n).Acked == ref })
	d.pass(4, l)
	if since := d.clk.Now().Sub(d.leader.s.Steady(prod)); since < 4*reportInterval {
		t.Fatalf("the statuses moved %s ago without a change of the replicas", since)
	}
	r.store.setCut(true)
	cut := d.clk.Now()
	d.pass(4, l)
	waitFor(t, "the replica to be lost", func() bool { return d.leader.s.Steady(prod).After(cut) })
	if lost := d.leader.s.Steady(prod).Sub(cut); lost < lostAfter-reportInterval || lost > lostAfter+reportInterval {
		t.Errorf("the replica was lost after %s, want about %s", lost, lostAfter)
	}
	if !d.leader.known(n).Connected {
		t.Error("the Node is not connected before three of its heartbeats passed")
	}
	d.pass(6, l)
	waitFor(t, "a Node nobody heard of for 50 s to count as disconnected", func() bool { return !d.leader.known(n).Connected })
	r.store.setCut(false)
	back := d.clk.Now()
	d.pass(2, l)
	waitFor(t, "the replica to come back", func() bool { return d.leader.known(n).Connected && !d.leader.s.Steady(prod).Before(back) })
}

// TestManyStreams: a replica admits a fleet of 1,000 Nodes that dial at
// once at the rate it bounds, reads the Revision they lack once, sends it
// to at most 32 at a time, and tells the leader of every one of them.
func TestManyStreams(t *testing.T) {
	const nodes, dialers = 1000, 16
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	d.limits.set(2*nodes, nodes)
	digest := d.revision(upstream("orders", "v1", 50<<10))
	ref := d.deliver(prod, digest)
	waiting := make([]*scripted, nodes)
	for i := range waiting {
		waiting[i] = d.node(prod)
	}
	open := make([]*link, 0, nodes)
	rounds, shed, highest := 0, 0, 0
	for len(waiting) > 0 {
		if rounds++; rounds > 5 {
			t.Fatalf("%d Nodes still wait after %d rounds", len(waiting), rounds)
		}
		dialed, failed := make(chan *link), make(chan error)
		for i := range dialers {
			go func(waiting []*scripted) {
				for j := i; j < len(waiting); j += dialers {
					l, err := waiting[j].dial(r, waiting[j].hello())
					if err != nil {
						failed <- err
						return
					}
					dialed <- l
				}
			}(waiting)
		}
		links := make([]*link, 0, len(waiting))
		for len(links) < len(waiting) {
			select {
			case l := <-dialed:
				links = append(links, l)
			case err := <-failed:
				t.Fatalf("open: %v", err)
			}
			r.s.snapshots.mu.Lock()
			highest = max(highest, r.s.snapshots.n)
			r.s.snapshots.mu.Unlock()
		}
		waiting = nil
		var longest time.Duration
		for _, l := range links {
			m := l.next()
			if rc := m.GetReconnect(); rc != nil {
				if rc.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_SHED || rc.GetRetryAfter().AsDuration() < time.Second {
					t.Fatalf("a shed Node reads %v", rc)
				}
				longest = max(longest, rc.GetRetryAfter().AsDuration())
				waiting, shed = append(waiting, l.n), shed+1
				continue
			}
			if m.GetSnapshot() == nil {
				t.Fatalf("got %T", m.GetMessage())
			}
			l.ack(l.assembled(m.GetSnapshot()))
			open = append(open, l)
		}
		d.clk.Advance(longest)
	}
	if len(open) != nodes || shed != nodes-openBurst {
		t.Errorf("%d Nodes were shed and %d are connected, want %d and %d", shed, len(open), nodes-openBurst, nodes)
	}
	if highest > maxSnapshots {
		t.Errorf("%d Snapshots were sent at once, want at most %d", highest, maxSnapshots)
	}
	d.pass(2, open...)
	waitFor(t, "the leader to know every Node", func() bool {
		settled := 0
		for _, st := range d.leader.s.Nodes(prod) {
			if st.Connected && st.Acked == ref && st.Delivery == fleet.DeliverySettled && st.Replica == r.id {
				settled++
			}
		}
		return settled == nodes
	})
	if got := r.value(catalog.ControlConnectedNodes, prod); got != nodes {
		t.Errorf("%v Nodes are connected, want %d", got, nodes)
	}
	if got := r.store.reads(digest); got != 1 {
		t.Errorf("the Revision was read %d times for %d Nodes", got, nodes)
	}
	r.s.snapshots.mu.Lock()
	defer r.s.snapshots.mu.Unlock()
	if r.s.snapshots.n != 0 || r.s.snapshots.used != 0 {
		t.Errorf("%d Snapshots of %d bytes hold their place", r.s.snapshots.n, r.s.snapshots.used)
	}
}

// TestAnswersAreOneChange: a Node's answer and how far its assignment got
// with it are one change of its status, so no report tells the leader of
// the one without the other, which would follow an aggregate later.
func TestAnswersAreOneChange(t *testing.T) {
	refused := func(st fleet.NodeStatus) bool { return st.Nack != nil }
	for name, tc := range map[string]struct {
		answer func(l *link, got delivery)
		told   func(st fleet.NodeStatus) bool
		want   fleet.DeliveryState
	}{
		"Ack":                {(*link).ack, func(st fleet.NodeStatus) bool { return st.Acked.Seq != 0 }, fleet.DeliverySettled},
		"transient NACK":     {func(l *link, got delivery) { l.nack(got, codeCompileTimeout, false) }, refused, fleet.DeliveryPending},
		"deterministic NACK": {func(l *link, got delivery) { l.nack(got, codeBadPlugin, true) }, refused, fleet.DeliveryPending},
		"failed re-hash": {func(l *link, got delivery) {
			l.ack(got)
			l.sync()
			l.send(nackOf(nil, got.ref.Digest.String(), codeDigest, false, "the re-hash differs"))
		}, func(st fleet.NodeStatus) bool { return st.RehashFailures != 0 }, fleet.DeliveryPending},
	} {
		t.Run(name, func(t *testing.T) {
			d := deploy(t, options{})
			r := d.replicas[0]
			ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
			n := d.node(prod)
			l := n.open(r)
			got := l.take()
			r.sent(n, ref)
			// A stream looks at the Control Store between what it was told
			// and what it sends next.
			first := make(chan fleet.DeliveryState, 1)
			look := func() {
				if st := r.status(n); tc.told(st) {
					select {
					case first <- st.Delivery:
					default:
					}
				}
			}
			r.store.before.Store(&look)
			tc.answer(l, got)
			waitFor(t, "the answer to be handled", func() bool { return len(first) == 1 })
			if got := <-first; got != tc.want {
				t.Errorf("the status that tells the answer says %s, want %s", got, tc.want)
			}
		})
	}
}

// TestHelloSettlesAtOnce: a Hello that acknowledges what the Node is owed
// settles it for the leader at once, also when the stream first waits for
// the Rollout's plan that says what that is.
func TestHelloSettlesAtOnce(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	leader, r := d.replicas[0], d.replicas[1]
	base := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, base)
	l.conn.Close()
	waitFor(t, "the leader to know the end", func() bool { return !leader.known(n).Connected })

	target := d.assign(prod, d.revision(upstream("orders", "v2", 10)), "rollout-1")
	object := must(fleet.Plan{Rollout: "rollout-1", Nodes: []string{n.id.NodeID}, Batches: []fleet.Batch{{End: 1, Digest: target.Digest}}}.Object())(t)
	if err := r.store.PutContent(t.Context(), object); err != nil {
		t.Fatal(err)
	}
	loaded := r.store.stall(object.Digest())
	d.serve(fleet.Delivery{Cluster: prod, Target: target.Seq, Base: base.Seq, Rollout: "rollout-1", Plan: object.Digest(), Batches: 1})
	l = n.open(r)
	waitFor(t, "the leader to know what the Hello acknowledged", func() bool { st := leader.known(n); return st.Connected && st.Acked == base })
	l.quiet()
	if st := leader.known(n); st.Delivery != fleet.DeliveryPending {
		t.Errorf("the Node's assignment is %s before the plan is there", st.Delivery)
	}
	loaded()
	waitFor(t, "the leader to know that the assignment is settled", func() bool {
		st := leader.known(n)
		return st.Owed == base && st.Delivery == fleet.DeliverySettled
	})
}

// TestEventTimesStay: the times of a NACK and of a failed re-hash tell one
// from the next, so they are the same in every later report, on the
// replica that holds the stream and for the next leader, whose clock moved
// on by no whole number of milliseconds.
func TestEventTimesStay(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	r := d.replicas[2]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	d.clk.Advance(1234567 * time.Nanosecond)
	at := d.clk.Now()
	l.send(nackOf(nil, ref.Digest.String(), codeDigest, false, "the re-hash differs"))
	l.nack(l.take(), codeBadPlugin, true)
	r.waitStatus(n, "the NACK", func(st fleet.NodeStatus) bool { return st.Nack != nil })
	same := func(leader *replica) {
		t.Helper()
		waitFor(t, "the leader to know of both", func() bool {
			st := leader.known(n)
			return st.Nack != nil && st.RehashFailures == 1 && st.RevocationSeq == n.revocation
		})
		if st := leader.known(n); !st.RehashFailedAt.Equal(at) || !st.Nack.At.Equal(at) {
			t.Errorf("a re-hash that failed and a NACK sent at %s are of %s and %s", at, st.RehashFailedAt, st.Nack.At)
		}
	}
	same(d.replicas[0])
	for i := range 3 {
		// Any other change has the whole status reported again.
		d.clk.Advance(1700 * time.Microsecond)
		h := n.heartbeat()
		h.Draining = i%2 == 0
		l.beatWith(h)
		l.reply()
		d.clk.Advance(reportInterval + 300*time.Microsecond)
		waitFor(t, "the next report", func() bool { return d.replicas[0].known(n).Draining == h.GetDraining() })
		same(d.replicas[0])
	}
	d.lead(d.replicas[1])
	d.clk.Advance(reportInterval + 700*time.Microsecond)
	same(d.replicas[1])
}
