// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"errors"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Codes of a Node's NACKs: one that a retry may clear, and one that
// reproduces from the Revision.
const (
	codeCompileTimeout = "RZ-CFG-044"
	codeBadPlugin      = "RZ-CFG-021"
)

// running returns a Node that runs an assignment, and its stream.
func (d *deployment) running(r *replica, ref fleet.AssignmentRef) (*scripted, *link) {
	d.t.Helper()
	n := d.node(prod)
	l := n.open(r)
	l.ack(l.take())
	r.settled(n, ref)
	return n, l
}

// TestSnapshotThenDelta: a Node without a Revision gets a Snapshot, a new
// Revision comes as the Delta of the resources that changed, and a new
// assignment of the same Revision as a Delta without ops; each Ack settles
// it, on this replica and in the Node's status.
func TestSnapshotThenDelta(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	first := d.revision(upstream("orders", "v1", 10), upstream("users", "v1", 10))
	ref := d.deliver(prod, first)
	n := d.node(prod)
	l := n.open(r)
	got := l.take()
	if got.delta || got.ref != ref || got.chunks != 1 || got.promotion != nil {
		t.Fatalf("the first delivery = %+v, want a Snapshot of %+v", got, ref)
	}
	r.sent(n, ref)
	l.ack(got)
	st := r.settled(n, ref)
	if st.ActiveDigest != first || st.ActiveSigningKeyID != got.signature || st.BinaryVersion != "0.2.0" || !st.Connected {
		t.Errorf("status = %+v", st)
	}

	d.promote(prod, first)
	second := d.revision(upstream("orders", "v2", 10), upstream("users", "v1", 10))
	ref = d.deliver(prod, second)
	got = l.take()
	if !got.delta || got.ops != 1 || got.ref != ref || got.promotion == nil || got.promotion.PromotedDigest != first.String() {
		t.Fatalf("the change = %+v, want a Delta of one op with the promotion", got)
	}
	l.ack(got)
	r.settled(n, ref)

	ref = d.deliver(prod, second)
	if got = l.take(); !got.delta || got.ops != 0 || got.ref != ref {
		t.Fatalf("the same Revision again = %+v, want a Delta without ops", got)
	}
	l.ack(got)
	r.settled(n, ref)
	l.quiet()
}

// TestHelloIsAnAck: a Hello that names the owed assignment is its Ack,
// whether the Ack was lost with the stream or the Node only dialed again,
// and nothing is sent.
func TestHelloIsAnAck(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	// The Node runs the Revision, but its stream breaks before the Ack.
	n.run(l.take())
	l.conn.Close()
	r.waitStatus(n, "the stream to end", func(st fleet.NodeStatus) bool { return !st.Connected })
	if st := r.status(n); st.Acked == ref {
		t.Fatal("a lost Ack counts")
	}
	l = n.open(r)
	r.settled(n, ref)
	l.quiet()
}

// TestMissedSignaturesFollowAReconnect: a Node that missed the Delta that
// re-signs its Revision, whose digest did not change, gets it after its
// Hello.
func TestMissedSignaturesFollowAReconnect(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	digest := d.revision(upstream("orders", "v1", 10))
	n, l := d.running(r, d.deliver(prod, digest))
	l.conn.Close()
	r.waitStatus(n, "the stream to end", func(st fleet.NodeStatus) bool { return !st.Connected })
	ref := d.deliver(prod, digest)
	l = n.open(r)
	got := l.take()
	if !got.delta || got.ops != 0 || got.ref != ref {
		t.Fatalf("after its Hello the Node gets %+v, want a Delta without ops of %+v", got, ref)
	}
	l.ack(got)
	r.settled(n, ref)
}

// TestUnknownBaseGetsASnapshot: a Node that runs a Revision this deployment
// never recorded gets a Snapshot, as nothing can be compared to it.
func TestUnknownBaseGetsASnapshot(t *testing.T) {
	d := deploy(t, options{})
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	n.ref = fleet.AssignmentRef{Digest: controlstore.Digest{1}}
	l := n.open(d.replicas[0])
	if got := l.take(); got.delta || got.ref != ref {
		t.Errorf("got %+v, want a Snapshot of %+v", got, ref)
	}
}

// TestLargeChangeIsASnapshot: a change that encodes above 1 MiB comes as a
// Snapshot in chunks of at most 1 MiB, and one below it as a Delta though
// the Revision itself is larger.
func TestLargeChangeIsASnapshot(t *testing.T) {
	const large = controlstream.MaxChunkBytes + 5
	d := deploy(t, options{})
	r := d.replicas[0]
	_, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10), upstream("users", "v1", large)))
	got := l.take()
	if got.delta || got.chunks != 2 || got.ref != ref {
		t.Fatalf("a large change comes as a Delta %v in %d chunks", got.delta, got.chunks)
	}
	l.ack(got)
	r.settled(l.n, ref)
	d.deliver(prod, d.revision(upstream("orders", "v2", 10), upstream("users", "v1", large)))
	if got = l.take(); !got.delta || got.ops != 1 {
		t.Errorf("a small change of a large Revision comes as a Delta %v of %d ops", got.delta, got.ops)
	}
}

// TestStaleNonce: an Ack or a Nack with another nonce than the last
// message's changes nothing, and the right Ack still settles it.
func TestStaleNonce(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	got := l.take()
	r.sent(n, ref)
	l.send(ackOf(nonce(), ref))
	l.send(nackOf(nonce(), ref.Digest.String(), codeBadPlugin, true, ""))
	l.quiet()
	if st := r.status(n); st.Acked == ref || st.Nack != nil || st.Delivery != fleet.DeliverySent {
		t.Fatalf("stale answers left %+v", st)
	}
	l.ack(got)
	r.settled(n, ref)
	// Its nonce is spent: the same answers again are stale too.
	l.send(nackOf(got.nonce, ref.Digest.String(), codeBadPlugin, true, ""))
	l.quiet()
	if st := r.status(n); st.Nack != nil || st.Delivery != fleet.DeliverySettled {
		t.Errorf("an answer after the Ack left %+v", st)
	}
}

// TestAckTimeout: the ACK timeout runs 60 s from the last byte sent, then
// come three retries, each a new message, and then the Node lags. A late
// Ack still settles the assignment, and a new one starts over.
func TestAckTimeout(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	var last delivery
	nonces := map[string]bool{}
	for try := range controlstream.AckRetries + 1 {
		last = l.take()
		if last.ref != ref || last.delta || nonces[string(last.nonce)] {
			t.Fatalf("message %d = %+v, want another Snapshot of %+v", try, last, ref)
		}
		nonces[string(last.nonce)] = true
		l.sync()
		deadline := d.clk.Now().Add(controlstream.AckTimeout)
		l.until(deadline.Add(-time.Second))
		l.quiet()
		if st := r.status(n); st.Delivery != fleet.DeliverySent {
			t.Fatalf("a second before message %d times out the delivery is %s", try, st.Delivery)
		}
		d.clk.Set(deadline)
	}
	r.waitStatus(n, "the Node to lag", func(st fleet.NodeStatus) bool { return st.Delivery == fleet.DeliveryLagging })
	l.until(d.clk.Now().Add(5 * time.Minute))
	l.quiet()

	second := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	if got := l.take(); got.ref != second {
		t.Fatalf("after another assignment the Node gets %+v", got.ref)
	}
	r.sent(n, second)
	// The Ack of the exhausted message is stale by now.
	l.send(ackOf(last.nonce, last.ref))
	l.quiet()
	if st := r.status(n); st.Acked != (fleet.AssignmentRef{}) {
		t.Errorf("the Ack of an older message settled %+v", st.Acked)
	}
}

// TestLateAck: the Ack of a message whose timeout passed settles the
// assignment, as long as no retry replaced the message.
func TestLateAck(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	var last delivery
	for range controlstream.AckRetries + 1 {
		last = l.take()
		l.sync()
		deadline := d.clk.Now().Add(controlstream.AckTimeout)
		l.until(deadline.Add(-time.Second))
		d.clk.Set(deadline)
	}
	r.waitStatus(n, "the Node to lag", func(st fleet.NodeStatus) bool { return st.Delivery == fleet.DeliveryLagging })
	l.ack(last)
	r.settled(n, ref)
}

// TestTransientNack: a message a Node refuses for now goes out again after
// a backoff that doubles up to a minute, without a limit, and the Node lags
// once that lasted as long as four ACK timeouts.
func TestTransientNack(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	first := d.clk.Now()
	for i, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60, 60, 60, 60} {
		got := l.take()
		if got.ref != ref {
			t.Fatalf("retry %d brings %+v", i, got.ref)
		}
		now := d.clk.Now()
		l.nack(got, codeCompileTimeout, false)
		st := r.waitStatus(n, "the NACK", func(st fleet.NodeStatus) bool {
			return st.Nack != nil && st.Nack.Count == i+1 && st.Delivery != fleet.DeliverySent
		})
		want := fleet.DeliveryPending
		if now.Sub(first) >= 4*controlstream.AckTimeout {
			want = fleet.DeliveryLagging
		}
		if st.Delivery != want || st.Nack.Code != codeCompileTimeout || st.Nack.Deterministic || st.Nack.Assignment != ref || !st.Nack.At.Equal(now) {
			t.Fatalf("after %s the delivery is %s with %+v, want %s", now.Sub(first), st.Delivery, st.Nack, want)
		}
		at := now.Add(time.Duration(seconds) * time.Second)
		l.until(at.Add(-500 * time.Millisecond))
		l.quiet()
		d.clk.Set(at)
	}
	l.ack(l.take())
	if st := r.settled(n, ref); st.Nack != nil {
		t.Errorf("the acknowledged assignment keeps %+v", st.Nack)
	}
}

// TestDeterministicNack: a Revision a Node refuses for good is not sent
// again, until another assignment, or an operator orders it again.
func TestDeterministicNack(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	l.nack(l.take(), codeBadPlugin, true)
	st := r.waitStatus(n, "the NACK", func(st fleet.NodeStatus) bool { return st.Nack != nil && st.Delivery == fleet.DeliveryPending })
	if !st.Nack.Deterministic || st.Nack.Assignment != ref || st.Nack.Detail != "as the test says" {
		t.Errorf("NACK = %+v", st.Nack)
	}
	l.until(d.clk.Now().Add(10 * time.Minute))
	l.quiet()
	d.put(fleet.BucketRedeliveries, fleet.Key(prod, n.id.NodeID), fleet.Redelivery{NodeID: n.id.NodeID, Cluster: prod, At: d.clk.Now(), By: "user:ada"})
	again := l.take()
	if again.ref != ref {
		t.Fatalf("a re-delivery brings %+v", again.ref)
	}
	l.nack(again, codeBadPlugin, true)
	second := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	got := l.take()
	if got.ref != second {
		t.Fatalf("the next assignment is %+v, want %+v", got.ref, second)
	}
	r.waitStatus(n, "the NACK of the last assignment to go", func(st fleet.NodeStatus) bool { return st.Nack == nil })
	l.ack(got)
	r.settled(n, second)
}

// TestPatchMismatch: a Delta whose patched content does not hash to the
// digest says nothing of the Revision: the Node gets a Snapshot at once,
// and the NACK counts as one that a retry clears.
func TestPatchMismatch(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	ref := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	got := l.take()
	if !got.delta {
		t.Fatal("the change is no Delta")
	}
	l.nack(got, codeDigest, true)
	got = l.take()
	if got.delta || got.ref != ref {
		t.Fatalf("after a mismatching Delta the Node gets %+v, want a Snapshot of %+v", got, ref)
	}
	if st := r.waitStatus(n, "the NACK", func(st fleet.NodeStatus) bool { return st.Nack != nil }); st.Nack.Deterministic || st.Nack.Code != codeDigest {
		t.Errorf("NACK = %+v", st.Nack)
	}
	l.ack(got)
	r.settled(n, ref)
	if got := d.leader.value(catalog.ControlNacksTotal, prod, nackTransient, codeDigest); got != 1 {
		t.Errorf("%v transient NACKs of the digest counted", got)
	}
	// The Revision after it comes as a Delta again.
	d.deliver(prod, d.revision(upstream("orders", "v3", 10)))
	if got = l.take(); !got.delta {
		t.Error("the order for a Snapshot outlives it")
	}
}

// TestFailedRehash: a Nack with RZ-CFG-027 and no nonce says that the
// configuration the Node runs changed: it gets it again as a Snapshot, and
// the failure is counted and audited.
func TestFailedRehash(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	d.clk.Advance(time.Second)
	at := d.clk.Now()
	l.send(nackOf(nil, ref.Digest.String(), codeDigest, true, "orders differs"))
	got := l.take()
	if got.delta || got.ref != ref {
		t.Fatalf("after a failed re-hash the Node gets %+v, want a Snapshot of %+v", got, ref)
	}
	l.ack(got)
	st := r.settled(n, ref)
	if st.RehashFailures != 1 || !st.RehashFailedAt.Equal(at) || st.Nack != nil {
		t.Errorf("status = %+v", st)
	}
	waitFor(t, "the leader to count it", func() bool {
		v, _ := r.series(catalog.ControlNacksTotal, prod, nackTransient, codeDigest)
		return v == 1
	})
	d.clk.Advance(auditInterval)
	waitFor(t, "the audit entry", func() bool { d.clk.Advance(tickInterval); return len(d.audits(audit.ActionRevisionRejected)) == 1 })
	if e := d.audits(audit.ActionRevisionRejected)[0]; len(e.Digests) != 1 || e.Digests[0] != ref.Digest.String() || e.Result != audit.ResultFailure {
		t.Errorf("audit entry %+v", e)
	}
	l.quiet()
}

// TestRedelivery: a re-delivery sends the acknowledged assignment again as
// a Snapshot, once per order, and the Node's status then names the order.
func TestRedelivery(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	order := fleet.Redelivery{NodeID: n.id.NodeID, Cluster: prod, At: d.clk.Now(), By: "user:ada"}
	d.put(fleet.BucketRedeliveries, fleet.Key(prod, n.id.NodeID), order)
	got := l.take()
	if got.delta || got.ref != ref {
		t.Fatalf("a re-delivery brings %+v, want a Snapshot of %+v", got, ref)
	}
	l.nack(got, codeCompileTimeout, false)
	r.waitStatus(n, "the NACK", func(st fleet.NodeStatus) bool { return st.Nack != nil })
	d.clk.Advance(time.Second)
	if got = l.take(); got.delta {
		t.Fatal("the retry of a re-delivery is no Snapshot")
	}
	l.ack(got)
	r.waitStatus(n, "the re-delivery", func(st fleet.NodeStatus) bool {
		return st.RedeliveredAt.Equal(order.At) && st.Delivery == fleet.DeliverySettled
	})
	l.quiet()
	// The Node's next stream carries the order out again while it stands.
	d.remove(fleet.BucketRedeliveries, fleet.Key(prod, n.id.NodeID))
	l.conn.Close()
	l = n.open(r)
	r.settled(n, ref)
	l.quiet()
}

// TestQuarantineHoldsTheAssignment: a quarantined Node is owed nothing
// until another assignment or the end of the quarantine.
func TestQuarantineHoldsTheAssignment(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	first := d.revision(upstream("orders", "v1", 10))
	n, l := d.running(r, d.deliver(prod, first))
	key := fleet.Key(prod, n.id.NodeID)
	ref := d.assign(prod, d.revision(upstream("orders", "v2", 10)), "")
	d.put(fleet.BucketQuarantine, key, fleet.Quarantine{NodeID: n.id.NodeID, Cluster: prod, Epoch: ref.Epoch, Seq: ref.Seq, Reason: fleet.QuarantineLagging, At: d.clk.Now()})
	d.serve(fleet.Delivery{Cluster: prod, Target: ref.Seq})
	r.waitStatus(n, "the quarantine to hold", func(st fleet.NodeStatus) bool { return st.Owed == (fleet.AssignmentRef{}) })
	l.quiet()
	next := d.deliver(prod, d.revision(upstream("orders", "v3", 10)))
	got := l.take()
	if got.ref != next {
		t.Fatalf("the next assignment is %+v, want %+v", got.ref, next)
	}
	l.ack(got)
	r.settled(n, next)
	d.put(fleet.BucketQuarantine, key, fleet.Quarantine{NodeID: n.id.NodeID, Cluster: prod, Epoch: next.Epoch, Seq: next.Seq, Reason: fleet.QuarantineLaggard, At: d.clk.Now()})
	r.waitStatus(n, "the quarantine to hold", func(st fleet.NodeStatus) bool { return st.Owed == (fleet.AssignmentRef{}) })
	d.remove(fleet.BucketQuarantine, key)
	r.settled(n, next)
}

// TestOneMessageAtATime: a Node has one unanswered configuration message,
// a newer assignment replaces one not sent yet, and at an ACK timeout the
// newest goes instead of a retry.
func TestOneMessageAtATime(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	first := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	got := l.take()
	r.sent(n, first)
	d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	third := d.deliver(prod, d.revision(upstream("orders", "v3", 10)))
	r.waitStatus(n, "the third assignment", func(st fleet.NodeStatus) bool { return st.Owed == third && st.Delivery == fleet.DeliveryPending })
	l.quiet()
	l.ack(got)
	if got = l.take(); got.ref != third || !got.delta {
		t.Fatalf("after the Ack the Node gets %+v, want a Delta to %+v", got, third)
	}
	r.sent(n, third)
	if st := r.status(n); st.Acked != first {
		t.Errorf("the Ack of the first assignment left %+v acknowledged", st.Acked)
	}
	fourth := d.deliver(prod, d.revision(upstream("orders", "v4", 10)))
	r.waitStatus(n, "the fourth assignment", func(st fleet.NodeStatus) bool { return st.Owed == fourth })
	l.sync()
	deadline := d.clk.Now().Add(controlstream.AckTimeout)
	l.until(deadline.Add(-time.Second))
	l.quiet()
	d.clk.Set(deadline)
	if got = l.take(); got.ref != fourth {
		t.Fatalf("at the timeout the Node gets %+v, want %+v", got.ref, fourth)
	}
	l.ack(got)
	r.settled(n, fourth)
}

// TestAnswerToAnotherAssignment: an Ack that has the message's nonce but
// names another assignment, or comes before the last chunk, is malformed
// and ends the stream.
func TestAnswerToAnotherAssignment(t *testing.T) {
	t.Run("another sequence", func(t *testing.T) {
		d := deploy(t, options{})
		ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
		n := d.node(prod)
		l := n.open(d.replicas[0])
		got := l.take()
		d.replicas[0].sent(n, ref)
		got.ref.Seq++
		l.send(ackOf(got.nonce, got.ref))
		l.refused("")
	})
	t.Run("before the last chunk", func(t *testing.T) {
		d := deploy(t, options{})
		ref := d.deliver(prod, d.revision(upstream("orders", "v1", 2*controlstream.MaxChunkBytes)))
		n, p := d.node(prod), newPipe()
		p.in <- request(n.hello())
		done := make(chan error, 1)
		go func() { done <- d.replicas[0].s.Stream(t.Context(), n.peer(), p) }()
		first := (<-p.out).GetSnapshot()
		// The replica is sending the second chunk of three.
		p.in <- ackOf(first.GetNonce(), ref)
		waitFor(t, "the Ack to arrive", func() bool { return d.replicas[0].unread(n) == 1 })
		<-p.out
		if err := <-done; !errors.Is(err, controlstream.ErrMalformed) {
			t.Errorf("the stream ended with %v", err)
		}
	})
}

// TestCanaryServes: while a Rollout is under way each Node gets what its
// batch was dispatched, a Node late to the plan what the last batch gets,
// and a reconnect never brings a Node past its batch.
func TestCanaryServes(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	base := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	canary, cl := d.running(r, base)
	rest, rl := d.running(r, base)
	late := d.node(prod)

	target := d.assign(prod, d.revision(upstream("orders", "v2", 10)), "rollout-1")
	plan := fleet.Plan{Rollout: "rollout-1", Nodes: []string{canary.id.NodeID, rest.id.NodeID}, Batches: []fleet.Batch{{End: 1, Digest: target.Digest}, {End: 2, Digest: target.Digest}}}
	object := must(plan.Object())(t)
	v := fleet.Delivery{Cluster: prod, Target: target.Seq, Base: base.Seq, Rollout: "rollout-1", Plan: object.Digest(), Batches: 2, Dispatched: 1}
	d.serve(v)
	// Until the plan is there nobody knows who gets what.
	r.waitStatus(canary, "the plan to be missing", func(st fleet.NodeStatus) bool { return st.Delivery == fleet.DeliveryPending })
	cl.quiet()
	rl.quiet()
	if err := r.store.PutContent(t.Context(), object); err != nil {
		t.Fatal(err)
	}
	d.clk.Advance(contentRetry)
	got := cl.take()
	if got.ref != target {
		t.Fatalf("the canary gets %+v, want %+v", got.ref, target)
	}
	cl.ack(got)
	r.settled(canary, target)
	r.settled(rest, base)
	rl.quiet()

	// The Node outside the canary dials again, and stays at the base.
	rl.conn.Close()
	r.waitStatus(rest, "the stream to end", func(st fleet.NodeStatus) bool { return !st.Connected })
	rl = rest.open(r)
	r.settled(rest, base)
	rl.quiet()
	ll := late.open(r)
	if got := ll.take(); got.ref != base {
		t.Fatalf("a Node late to the plan gets %+v, want %+v", got.ref, base)
	} else {
		ll.ack(got)
	}
	r.settled(late, base)

	v.Dispatched = 2
	d.serve(v)
	for _, l := range []*link{rl, ll} {
		got := l.take()
		if got.ref != target {
			t.Fatalf("the last batch gets %+v, want %+v", got.ref, target)
		}
		l.ack(got)
		r.settled(l.n, target)
	}
}

// TestUnsignedRevisionWaits: an assignment is sent only once its Revision
// has a signature.
func TestUnsignedRevisionWaits(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	digest := d.revision(upstream("orders", "v1", 10))
	d.remove(fleet.BucketRevisionSignatures, fleet.Key(live, digest.String()))
	ref := d.deliver(prod, digest)
	n := d.node(prod)
	l := n.open(r)
	r.waitStatus(n, "the assignment to wait", func(st fleet.NodeStatus) bool { return st.Owed == ref && st.Delivery == fleet.DeliveryPending })
	l.quiet()
	d.sign(digest)
	l.ack(l.take())
	r.settled(n, ref)
}

// TestFenceOfTheNode: an assignment below the pair the Node accepted is
// never sent, which the Node would refuse; the next one above it is.
func TestFenceOfTheNode(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	first := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	n.fence = controlstore.Fence{Epoch: first.Epoch, Seq: first.Seq + 1}
	l := n.open(r)
	r.waitStatus(n, "the assignment to wait", func(st fleet.NodeStatus) bool { return st.Owed == first && st.Delivery == fleet.DeliveryPending })
	l.quiet()
	d.assign(prod, d.revision(upstream("orders", "v2", 10)), "")
	third := d.deliver(prod, d.revision(upstream("orders", "v3", 10)))
	got := l.take()
	if got.ref != third {
		t.Fatalf("got %+v, want %+v", got.ref, third)
	}
	l.ack(got)
	r.settled(n, third)
}

// TestStaleReplica: a replica out of touch with the leader sends the last
// committed assignment only to a Node that runs nothing, answers every
// heartbeat with the last promotion, and sends its Nodes away once that
// lasts, the ones that run nothing first being served.
func TestStaleReplica(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	first := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	d.promote(prod, first.Digest)
	n, l := d.running(r, first)
	r.store.setFreshness(controlstore.Stale)
	second := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	r.waitStatus(n, "the assignment to wait", func(st fleet.NodeStatus) bool { return st.Owed == second && st.Delivery == fleet.DeliveryPending })
	l.beat()
	if reply := l.reply(); reply.GetPromotion() == nil {
		t.Error("a stale replica answers without its promotion")
	}
	l.quiet()
	fresh := d.node(prod)
	fl := fresh.open(r)
	got := fl.take()
	if got.ref != second {
		t.Fatalf("a Node that runs nothing gets %+v, want the last committed %+v", got.ref, second)
	}

	r.store.setFreshness(controlstore.Rebalancing)
	d.clk.Advance(tickInterval)
	if rc := l.reconnected(); rc.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_REBALANCE || rc.GetRetryAfter().AsDuration() < time.Second {
		t.Errorf("the Node that runs a Revision reads %+v", rc)
	}
	fl.ack(got)
	if rc := fl.reconnected(); rc.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_REBALANCE {
		t.Errorf("the Node that ran nothing reads %+v", rc)
	}
	// A Node that dials now and runs nothing is served before it is sent
	// away; one that runs a Revision is not kept.
	late := d.node(prod)
	ll := late.open(r)
	ll.ack(ll.take())
	ll.reconnected()
	n.open(r).reconnected()

	r.store.setFreshness(controlstore.Fresh)
	d.clk.Advance(tickInterval)
	waitFor(t, "the replica to serve again", func() bool { return !r.s.rebalancing.Load() })
	l = n.open(r)
	l.ack(l.take())
	r.settled(n, second)
}

// TestAFreshReplicaGoesOn: what a stale replica held back goes out once it
// is fresh again.
func TestAFreshReplicaGoesOn(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n, l := d.running(r, d.deliver(prod, d.revision(upstream("orders", "v1", 10))))
	r.store.setFreshness(controlstore.Stale)
	ref := d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	r.waitStatus(n, "the assignment to wait", func(st fleet.NodeStatus) bool { return st.Owed == ref })
	l.quiet()
	r.store.setFreshness(controlstore.Fresh)
	d.clk.Advance(recheck)
	l.ack(l.take())
	r.settled(n, ref)
}

// TestRestoreHold: while a restore waits for its confirmation no Snapshot,
// Delta, promotion or Node count reaches a Node; trust does.
func TestRestoreHold(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	first := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	d.promote(prod, first.Digest)
	d.put(fleet.BucketNodeCounts, prod, fleet.NodeCount{Cluster: prod, Count: 3, At: d.clk.Now()})
	d.put(backup.BucketRecovery, backup.KeyHold, backup.Hold{Since: d.clk.Now(), Reason: backup.HoldReasonRestore})
	n := d.node(prod)
	n.anchor = 0
	l := n.open(r)
	u := l.trust()
	l.send(ackOf(u.GetNonce(), fleet.AssignmentRef{}))
	l.beat()
	if reply := l.reply(); reply.GetPromotion() != nil || reply.ClusterNodeCount != nil || reply.GetHeartbeatInterval().AsDuration() != controlstream.HeartbeatInterval {
		t.Errorf("in the hold a heartbeat is answered with %v", reply)
	}
	l.quiet()
	if st := r.status(n); st.Owed != (fleet.AssignmentRef{}) || st.Delivery != fleet.DeliverySettled || st.AnchorSetVersion == 0 {
		t.Errorf("in the hold the Node is owed %+v, %s", st.Owed, st.Delivery)
	}
	d.remove(backup.BucketRecovery, backup.KeyHold)
	got := l.take()
	if got.ref != first || got.promotion == nil {
		t.Fatalf("after the hold the Node gets %+v", got)
	}
	l.ack(got)
	r.settled(n, first)
	l.beat()
	if reply := l.reply(); reply.GetPromotion() == nil || reply.GetClusterNodeCount() != 3 {
		t.Errorf("after the hold a heartbeat is answered with %v", reply)
	}
}
