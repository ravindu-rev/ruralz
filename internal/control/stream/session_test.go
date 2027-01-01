// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// piped starts a stream of a Node in memory, whose first message is m, nil
// for none; the channel gives why it ended.
func (r *replica) piped(n *scripted, m *controlv1.StreamRequest) (*pipe, <-chan error) {
	t := r.d.t
	t.Helper()
	p := newPipe()
	if m != nil {
		p.in <- m
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		done <- r.s.Stream(ctx, n.peer(), p)
	}()
	t.Cleanup(func() {
		cancel()
		p.abort()
		<-returned
	})
	return p, done
}

// result waits until a stream in memory ends.
func (d *deployment) result(done <-chan error) error {
	d.t.Helper()
	bound := time.NewTimer(waitBound)
	defer bound.Stop()
	select {
	case err := <-done:
		return err
	case <-bound.C:
		d.t.Fatal("timed out waiting for the stream to end")
		return nil
	}
}

// sending waits until a replica sends its nth message on a stream in
// memory, which blocks it until the test takes that message.
func (d *deployment) sending(p *pipe, n int64) {
	d.t.Helper()
	waitFor(d.t, "a message to be sent", func() bool { return p.begun.Load() == n })
}

// taken returns the next message a replica sends on a stream in memory.
func (d *deployment) taken(p *pipe) *controlv1.StreamResponse {
	d.t.Helper()
	bound := time.NewTimer(waitBound)
	defer bound.Stop()
	select {
	case m := <-p.out:
		return m
	case <-bound.C:
		d.t.Fatal("timed out waiting for a message")
		return nil
	}
}

// TestFirstMessage: a stream whose Node sends something else than a Hello,
// nothing, or nothing within ten seconds ends as malformed.
func TestFirstMessage(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n := d.node(prod)
	_, done := r.piped(n, request(n.heartbeat()))
	if err := d.result(done); !errors.Is(err, controlstream.ErrMalformed) {
		t.Errorf("a stream that starts with a Heartbeat ended with %v", err)
	}
	p, done := r.piped(n, nil)
	close(p.in)
	if err := d.result(done); !errors.Is(err, controlstream.ErrMalformed) {
		t.Errorf("a stream without a message ended with %v", err)
	}
	at := d.clk.Now().Add(helloTimeout)
	_, done = r.piped(n, nil)
	d.due(at)
	d.clk.Set(at)
	if err := d.result(done); !errors.Is(err, controlstream.ErrMalformed) || !strings.Contains(err.Error(), "no Hello within") {
		t.Errorf("a silent stream ended with %v", err)
	}
	if got, ok := r.series(catalog.ControlConnectedNodes, prod); ok && got != 0 {
		t.Errorf("%v Nodes are connected", got)
	}
}

// TestStreamRefusals: a stream ends with the code of what its certificate
// lacks before anything of the Node is recorded.
func TestStreamRefusals(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	revoked := d.node(prod)
	rec := d.record(revoked.id.NodeID)
	rec.RevokedAt = d.clk.Now()
	d.put(fleet.BucketNodes, revoked.id.NodeID, rec)
	unknown := d.stranger(prod)
	d.tick(2 * time.Minute)
	for name, n := range map[string]*scripted{"revoked": revoked, "unknown": unknown} {
		n.open(r).refused(controlstream.CodeIdentity)
		if _, ok := r.s.Node(n.id.NodeID); ok {
			t.Errorf("%s: the Node has a status", name)
		}
	}
	bare := d.node(prod)
	bare.cert = nil
	bare.open(r).refused(controlstream.CodeIdentity)
}

// TestUnknownMessages: messages of a kind this release does not know, which
// a newer Node sends, change nothing, and one record counts those of a
// stream.
func TestUnknownMessages(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	const record = "messages of a kind this release does not know"
	for range 2 {
		l.send(&controlv1.StreamRequest{})
	}
	l.sync()
	if !r.status(n).Connected || r.logs.count(record) != 0 {
		t.Errorf("the stream after them: %+v; the log:\n%s", r.status(n), r.logs.text())
	}
	l.conn.Close()
	waitFor(t, "the record", func() bool { return r.logs.count(record) == 1 })
	if want := "node_id=" + n.id.NodeID + " cluster=" + prod + " count=2"; r.logs.count(want) != 1 {
		t.Errorf("the log does not hold %q:\n%s", want, r.logs.text())
	}
}

// TestStreamWaitsForTheEnrollment: a Node that enrolled through the leader
// may dial a replica that has not applied its record yet: its stream waits
// for the record, and ends with RZ-CP-004 when it does not come.
func TestStreamWaitsForTheEnrollment(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	r.lag()
	n, m := d.node(prod), d.node(prod)
	// No other timer is due then.
	d.clk.Advance(300 * time.Millisecond)
	at := d.clk.Now().Add(catchUp)
	l := n.open(r)
	d.due(at)
	r.catchUp()
	l.ack(l.take())
	r.settled(n, ref)

	r.lag()
	d.remove(fleet.BucketNodes, m.id.NodeID)
	r.catchUp()
	l = m.open(r)
	d.due(at)
	d.clk.Set(at)
	l.refused(controlstream.CodeNoLeader)
}

// TestSilentNode: three heartbeat intervals without a message end the
// stream, and any message counts as contact.
func TestSilentNode(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	d.clk.Advance(40 * time.Second)
	l.send(ackOf(nonce(), fleet.AssignmentRef{}))
	l.sync()
	silent := d.clk.Now().Add(3 * controlstream.HeartbeatInterval)
	d.due(silent)
	d.clk.Set(silent.Add(-time.Second))
	if st := r.status(n); !st.Connected {
		t.Fatal("the stream ended before three intervals")
	}
	d.clk.Set(silent)
	l.refused(controlstream.CodeShed)
	seen := silent.Add(-3 * controlstream.HeartbeatInterval)
	waitFor(t, "the leader to know the end", func() bool { st := r.known(n); return !st.Connected && st.LastSeen.Equal(seen) })
}

// TestHeartbeatStatusReaches: a Heartbeat's status is the Node's, on this
// replica at once and on the leader with the next report.
func TestHeartbeatStatusReaches(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	h := n.heartbeat()
	h.Draining, h.ActiveSigningKeyId = true, digestText
	h.RolloutCounters = map[string]*controlv1.RolloutCounters{"r1": {Requests: 12, ServerErrors: 3}}
	l.beatWith(h)
	l.reply()
	if st := r.status(n); !st.Ready || !st.Draining || st.ActiveSigningKeyID != digestText || st.Counters["r1"].ServerErrors != 3 {
		t.Errorf("the replica knows %+v", st)
	}
	d.clk.Advance(reportInterval)
	waitFor(t, "the leader to know the counters", func() bool { return d.leader.known(n).Counters["r1"].Requests == 12 })
	if st := d.leader.known(n); st.Replica != r.id || !st.Draining {
		t.Errorf("the leader knows %+v", st)
	}
}

// load makes a replica count n more streams than it holds.
func (r *replica) load(n int) {
	r.s.local.mu.Lock()
	defer r.s.local.mu.Unlock()
	r.s.local.open += n
}

// TestHeartbeatInterval: past the streams a replica is sized for the
// interval grows with their number up to a minute, never for the Nodes of
// an active Rollout, and a Node may keep the longer of the last two.
func TestHeartbeatInterval(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	_, l := d.running(r, ref)
	interval := func() time.Duration {
		t.Helper()
		l.beat()
		return l.reply().GetHeartbeatInterval().AsDuration()
	}
	if got := interval(); got != controlstream.HeartbeatInterval {
		t.Errorf("the interval is %s, want %s", got, controlstream.HeartbeatInterval)
	}
	r.load(2*streamCapacity - 1)
	if got := interval(); got != 30*time.Second {
		t.Errorf("at twice the streams the interval is %s, want 30s", got)
	}
	d.serve(fleet.Delivery{Cluster: prod, Target: ref.Seq, Rollout: "rollout-1"})
	waitFor(t, "the Rollout", func() bool { return interval() == controlstream.HeartbeatInterval })
	d.serve(fleet.Delivery{Cluster: prod, Target: ref.Seq})
	waitFor(t, "the Rollout's end", func() bool { return interval() == 30*time.Second })
	r.load(10 * streamCapacity)
	if got := interval(); got != maxInterval {
		t.Errorf("at twelve times the streams the interval is %s, want %s", got, maxInterval)
	}
	r.load(-12*streamCapacity + 1)
	// The Node may still beat by the minute it was told before.
	if got := interval(); got != controlstream.HeartbeatInterval {
		t.Errorf("without the load the interval is %s", got)
	}
	d.due(d.clk.Now().Add(3 * maxInterval))
	interval()
	d.due(d.clk.Now().Add(3 * controlstream.HeartbeatInterval))
}

// TestExpiredCertificate: a stream ends when its certificate expires: with
// a Reconnect when the Node holds a newer one, else with RZ-CP-003.
func TestExpiredCertificate(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	alone, renewed := d.node(prod), d.node(prod)
	rec := d.record(renewed.id.NodeID)
	rec.NotAfter = rec.NotAfter.Add(24 * time.Hour)
	d.put(fleet.BucketNodes, renewed.id.NodeID, rec)
	expiry := alone.cert.Leaf.NotAfter
	d.clk.Set(expiry.Add(-20 * time.Second))
	al, rl := alone.open(r), renewed.open(r)
	al.sync()
	rl.sync()
	d.clk.Set(expiry)
	al.refused(controlstream.CodeIdentity)
	if rc := rl.reconnected(); rc.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_UNSPECIFIED {
		t.Errorf("a Node with a renewed certificate reads %v", rc)
	}
}

// TestNewerStreamOnOneReplica: a Node's newer stream ends the older one
// with RZ-CP-002 and stays, and the Node counts as connected since the
// first.
func TestNewerStreamOnOneReplica(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	start := d.clk.Now()
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	d.clk.Advance(20 * time.Second)
	next := n.open(r)
	l.refused(controlstream.CodeNodeTaken)
	next.quiet()
	if st := r.status(n); !st.Connected || !st.ConnectedAt.Equal(start) {
		t.Errorf("status = %+v, want connected since %s", st, start)
	}
	if got := r.value(catalog.ControlConnectedNodes, prod); got != 1 {
		t.Errorf("%v Nodes are connected, want 1", got)
	}
}

// TestRedialAfterALateReport: a Node that dials its replica again counts as
// connected since its first stream there, however long that stream's report
// was on its way to the leader.
func TestRedialAfterALateReport(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	start := d.clk.Now()
	held, release := r.store.delay(kindReport)
	n := d.node(prod)
	l := n.open(r)
	waitFor(t, "the stream's report to be on its way", held)
	d.clk.Advance(20 * time.Second)
	release()
	waitFor(t, "the leader to know the stream", func() bool { return r.known(n).Connected })
	next := n.open(r)
	l.refused(controlstream.CodeNodeTaken)
	// Of three more reports the second at the latest names the newer stream,
	// and the replica took the answer to it before it sent the third.
	d.pass(3, next)
	if st := r.status(n); !st.ConnectedAt.Equal(start) {
		t.Errorf("connected since %s, want since the first stream at %s", st.ConnectedAt, start)
	}
}

// TestNewerStreamOnAnotherReplica: a Node's newer stream on another replica
// ends the older one with RZ-CP-002 once its replica heard from the leader.
func TestNewerStreamOnAnotherReplica(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	a, b := d.replicas[1], d.replicas[2]
	start := d.clk.Now()
	n, l := d.running(a, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	waitFor(t, "the leader to know the stream", func() bool { return d.leader.known(n).Replica == a.id })
	d.clk.Advance(time.Second)
	next := n.open(b)
	waitFor(t, "the leader to know the newer stream", func() bool { return d.leader.known(n).Replica == b.id })
	waitFor(t, "the new replica to learn since when the Node is connected", func() bool { return b.status(n).ConnectedAt.Equal(start) })
	// The clock stops at the report: the end has half a second to reach the
	// Node before the stream is reset.
	at := start.Add(reportInterval)
	d.due(at)
	d.clk.Set(at)
	l.refused(controlstream.CodeNodeTaken)
	next.quiet()
	waitFor(t, "the older stream's end to be reported", func() bool {
		st := d.leader.known(n)
		return st.Connected && st.Replica == b.id && st.ConnectedAt.Equal(start)
	})
}

// TestCopiedIdentity: two Nodes with one identity end each other's streams
// three times; then the next stream is refused with RZ-CP-002 while the one
// held lives.
func TestCopiedIdentity(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	l.sync()
	for range maxTakeovers {
		next := n.open(r)
		next.sync()
		l.refused(controlstream.CodeNodeTaken)
		l = next
	}
	n.open(r).refused(controlstream.CodeNodeTaken)
	l.quiet()
	l.conn.Close()
	r.waitStatus(n, "the stream to end", func(st fleet.NodeStatus) bool { return !st.Connected })
	n.open(r).quiet()
}

// TestDrainingNodeMoves: the streams of a Node that drains, as one that
// upgrades, are taken over without an end.
func TestDrainingNodeMoves(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n := d.node(prod)
	h := n.heartbeat()
	h.Draining = true
	l := n.open(r)
	for i := range 3 * maxTakeovers {
		l.beatWith(h)
		l.reply()
		next := n.open(r)
		next.sync()
		if err := l.end(); code(err) != controlstream.CodeNodeTaken {
			t.Fatalf("stream %d ended with %v", i, err)
		}
		l = next
	}
	l.quiet()
}

// TestDrain: a replica that stops ends every stream with a Reconnect of
// reason drain, spread over the time its Nodes take elsewhere, those still
// opening included, and answers a new one the same.
func TestDrain(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	opening := d.node(prod)
	_, done := r.piped(opening, nil)
	waitFor(t, "the other stream to open", func() bool { return len(r.s.all()) == 2 })
	r.load(10*openRate - 1)
	r.s.Drain()
	rc := l.reconnected()
	if rc.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_DRAIN || rc.GetRetryAfter().AsDuration() != 10*time.Second {
		t.Errorf("the Node reads %v, want drain with a retry after 10s", rc)
	}
	rc = n.open(r).reconnected()
	if rc.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_DRAIN {
		t.Errorf("a new stream reads %v", rc)
	}
	select {
	case err := <-done:
		t.Errorf("the stream still opening ended with %v before it took its Reconnect", err)
	default:
	}
	r.load(-10*openRate + 1)
}

// TestServing: a replica says why it would not keep a stream of a Node now,
// which takes none of the streams it may open.
func TestServing(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	r := d.replicas[0]
	check := func(when, want string) {
		t.Helper()
		if err := r.s.Serving(); want == "" && err != nil || want != "" && code(err) != want {
			t.Errorf("%s: Serving() = %v, want code %q", when, err, want)
		}
	}
	check("a fresh replica", "")
	for range openBurst {
		if err := r.s.Serving(); err != nil {
			t.Fatal(err)
		}
		r.s.opens.take()
	}
	check("past the rate of new streams", controlstream.CodeShed)
	d.clk.Advance(time.Second)
	check("a second later", "")

	r.store.setFreshness(controlstore.Stale)
	d.clk.Advance(tickInterval)
	check("a stale replica, which keeps its Nodes", "")
	r.store.setFreshness(controlstore.Rebalancing)
	waitFor(t, "the replica to send its Nodes away", func() bool { d.clk.Advance(tickInterval); return r.s.rebalancing.Load() })
	check("a replica that sends its Nodes away", controlstream.CodeNoLeader)
	r.store.setFreshness(controlstore.Fresh)
	waitFor(t, "the replica to keep them again", func() bool { d.clk.Advance(tickInterval); return !r.s.rebalancing.Load() })
	check("a replica that hears the leader again", "")

	r.s.Drain()
	check("a replica that stops", controlstream.CodeNoLeader)
	r = d.replicas[1]
	r.s.retire(nil)
	check("a retired deployment", controlstream.CodeNoLeader)
}

// TestShedding: past the rate of new streams a replica answers with a
// Reconnect of reason shed that says when to come back, and past a minute
// of them with RZ-CP-010.
func TestShedding(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n := d.node(prod)
	n.open(r).quiet()
	for range openBurst - 1 {
		r.s.opens.take()
	}
	rc := n.open(r).reconnected()
	if rc.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_SHED || rc.GetRetryAfter().AsDuration() != time.Second {
		t.Errorf("a stream past the burst reads %v", rc)
	}
	for {
		if after, _ := r.s.opens.take(); after == 0 {
			break
		}
	}
	n.open(r).refused(controlstream.CodeShed)
	if a, s := r.value(catalog.ControlStreamReconnectsTotal, "accepted"), r.value(catalog.ControlStreamReconnectsTotal, "shed"); a != 1 || s != 2 {
		t.Errorf("%v streams accepted and %v shed, want 1 and 2", a, s)
	}
}

// TestUnreadableRecord: a record that does not decode serves nobody, which
// is logged once, and the Node keeps its stream and what it runs.
func TestUnreadableRecord(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	d.commit(controlstore.Put{Bucket: fleet.BucketDeliveries, Key: prod, Value: []byte(`{"target":"x"}`)})
	waitFor(t, "the record to be logged", func() bool { return r.logs.count("a stream's records do not read") == 1 })
	l.until(d.clk.Now().Add(time.Minute))
	l.quiet()
	if got := r.logs.count("a stream's records do not read"); got != 1 {
		t.Errorf("logged %d times", got)
	}
	ref := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	l.ack(l.take())
	r.settled(n, ref)
}

// TestOtherMessagesPassASnapshot: a Heartbeat is answered between the
// chunks of a Snapshot, so a large one never makes a Node look silent.
func TestOtherMessagesPassASnapshot(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	d.deliver(prod, d.revision(upstream("orders", "v1", 3*controlstream.MaxChunkBytes)))
	n := d.node(prod)
	p, _ := r.piped(n, request(n.hello()))
	if m := d.taken(p); m.GetSnapshot() == nil {
		t.Fatalf("got %T, want a Snapshot", m.GetMessage())
	}
	// The Heartbeat arrives while the second chunk of four is on its way.
	d.sending(p, 2)
	p.in <- request(n.heartbeat())
	waitFor(t, "the Heartbeat to arrive", func() bool { return r.unread(n) == 1 })
	for i, reply := range []bool{false, true, false, false} {
		m := d.taken(p)
		if (m.GetHeartbeatReply() != nil) != reply {
			t.Errorf("message %d is %T", i, m.GetMessage())
		}
	}
}

// TestNodeThatTakesNothing: a stream whose Node takes nothing for a minute
// is reset.
func TestNodeThatTakesNothing(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	at := d.clk.Now().Add(sendTimeout)
	_, done := r.piped(n, request(n.hello()))
	d.due(at)
	d.clk.Set(at)
	if err := d.result(done); !errors.Is(err, errGone) {
		t.Errorf("the stream ended with %v, want it reset", err)
	}
}

// TestRevokedNodeThatTakesNothing: a Node loses its stream when it is
// revoked, within half a second when it takes nothing.
func TestRevokedNodeThatTakesNothing(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	_, done := r.piped(n, request(n.hello()))
	waitFor(t, "the Snapshot to be sent", func() bool {
		r.s.snapshots.mu.Lock()
		defer r.s.snapshots.mu.Unlock()
		return r.s.snapshots.n == 1
	})
	at := d.clk.Now().Add(endGrace)
	rec := d.record(n.id.NodeID)
	rec.RevokedAt = d.clk.Now()
	d.put(fleet.BucketNodes, n.id.NodeID, rec)
	d.due(at)
	d.clk.Set(at)
	if err := d.result(done); code(err) != controlstream.CodeIdentity {
		t.Errorf("the stream ended with %v, want %s", err, controlstream.CodeIdentity)
	}
}

// TestSnapshotAdmission: a replica sends 32 Snapshots at once; the next
// Nodes wait in order, without an ACK timeout, until one was sent whole.
func TestSnapshotAdmission(t *testing.T) {
	const more = 8
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", controlstream.MaxChunkBytes)))
	pipes := map[*scripted]*pipe{}
	for range maxSnapshots + more {
		n := d.node(prod)
		pipes[n], _ = r.piped(n, request(n.hello()))
	}
	queued := func() (admitted, waiting int) {
		r.s.snapshots.mu.Lock()
		defer r.s.snapshots.mu.Unlock()
		return r.s.snapshots.n, len(r.s.snapshots.queue)
	}
	waitFor(t, "every Snapshot to ask for its place", func() bool { a, w := queued(); return a == maxSnapshots && w == more })
	served := 0
	for len(pipes) > 0 {
		progress := false
		for n, p := range pipes {
			select {
			case m := <-p.out:
				if m.GetSnapshot().GetOffset() != 0 {
					t.Fatal("a Snapshot starts in the middle")
				}
			default:
				continue
			}
			if m := d.taken(p); m.GetSnapshot().GetOffset() == 0 {
				t.Fatal("a Snapshot starts twice")
			}
			r.sent(n, ref)
			delete(pipes, n)
			served++
			progress = true
			if a, w := queued(); a > maxSnapshots || a+w != len(pipes) {
				t.Fatalf("after %d Snapshots %d are sent and %d wait", served, a, w)
			}
		}
		if !progress {
			pause := time.NewTimer(time.Millisecond)
			<-pause.C
		}
	}
}
