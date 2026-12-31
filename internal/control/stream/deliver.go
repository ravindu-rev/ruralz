// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
)

// lagAfter is how long after an assignment was first sent a Node that still
// answers it with transient NACKs lags: as long as the ACK timeout and its
// retries take for one that does not answer.
const lagAfter = (controlstream.AckRetries + 1) * controlstream.AckTimeout

// configuration is the window of one unacknowledged configuration message,
// a TrustUpdate included, and what the Node is owed through it.
type configuration struct {
	// fence is the highest pair the Node accepted or was sent: nothing below
	// it is sent, which the Node would refuse.
	fence controlstore.Fence
	// hello is what the Hello said the Node runs, until it runs another.
	hello fleet.AssignmentRef

	// want is the assignment the Node is owed, nil for none; undecided is
	// true before the stream first looked and while the Rollout's plan that
	// says which is not loaded.
	want      *assigned
	undecided bool
	// done is the assignment the Node acknowledged on this stream, and redo
	// orders a Snapshot all the same: a re-hash failed, a patch did not hash
	// to its digest, or an operator asked for one at redelivery.
	done       fleet.AssignmentRef
	redo       bool
	redelivery time.Time
	prog       progress

	// recorded says that the Revision the Node runs is one this deployment
	// recorded, whose content a Delta can start from.
	recorded bool
	// place is the message's place at a gate while it waits to be sent, and
	// waits names that message.
	place *ticket
	waits transfer
	// msg is the message under way or awaiting its answer, nil once
	// answered.
	msg *configMsg

	// trustTried counts the unanswered or refused TrustUpdates of the
	// anchor set version trusting; at trustGivenUp no more are sent.
	trusting     uint64
	trustTried   int
	trustGivenUp bool
	trustRetry   time.Time
	trustBackoff controlstream.Backoff
}

// progress is how far the assignment the Node is owed got. It starts over
// with another assignment and with an ordered re-delivery.
type progress struct {
	// timeouts counts the messages nobody answered in time; past the last
	// retry the assignment is exhausted.
	timeouts  int
	exhausted bool
	// first is when a message first went out whole.
	first time.Time
	// refused is true after a deterministic NACK: sending the Revision again
	// would fail again.
	refused bool
	// retryAt is when the message a transient NACK answered goes out again.
	retryAt time.Time
	backoff controlstream.Backoff
	lagging bool
}

// transfer names a message a gate admits: a Snapshot of target, or the Delta
// to it from base.
type transfer struct {
	base, target controlstore.Digest
	delta        bool
}

// configMsg is one configuration message.
type configMsg struct {
	nonce []byte
	// a is the assignment it delivers; without one it is a TrustUpdate of
	// the anchor set version trust.
	a     *assigned
	trust uint64
	delta bool
	// forced is true for a Snapshot sent whatever the Node acknowledged, and
	// redelivery when the re-delivery it carries out was ordered.
	forced     bool
	redelivery time.Time
	// data is a Snapshot's content, sent up to offset, and place its place
	// at the gate; both are given back with its last byte.
	data   []byte
	offset int
	place  *ticket
	// sent is when its last byte was sent, zero before. A message timedOut
	// no longer fills the window, but its answer still counts.
	sent     time.Time
	timedOut bool
}

// refOf returns the reference of an assignment, zero for none.
func refOf(a *assigned) fleet.AssignmentRef {
	if a == nil {
		return fleet.AssignmentRef{}
	}
	return a.ref
}

// owed returns the assignment the Node is owed.
func (c *configuration) owed() fleet.AssignmentRef { return refOf(c.want) }

// settled reports whether nothing is left to deliver.
func (c *configuration) settled() bool { return c.want == nil || c.done == c.want.ref && !c.redo }

// waiting reports whether a message fills the window.
func (c *configuration) waiting() bool { return c.msg != nil && !c.msg.timedOut }

// state returns how far the owed assignment got.
func (c *configuration) state() fleet.DeliveryState {
	switch {
	case c.undecided:
		return fleet.DeliveryPending
	case c.settled():
		return fleet.DeliverySettled
	case c.prog.lagging:
		return fleet.DeliveryLagging
	case c.waiting() && !c.msg.sent.IsZero() && refOf(c.msg.a) == c.want.ref:
		return fleet.DeliverySent
	default:
		return fleet.DeliveryPending
	}
}

// redeliver orders the owed assignment sent again as a Snapshot, whatever
// became of it so far.
func (c *configuration) redeliver(at time.Time) {
	c.redo, c.redelivery = true, at
	c.prog = progress{backoff: controlstream.Backoff{Rand: c.prog.backoff.Rand}}
}

// read reads what a Delta needs to know of the Revision the Node runs, and
// reports whether its Hello names an assignment this deployment accepted.
func (c *configuration) read(v controlstore.View, environment, cluster string, active controlstore.Digest) bool {
	c.recorded = false
	if !active.IsZero() {
		_, c.recorded = v.Revision(environment, active)
	}
	if c.hello == (fleet.AssignmentRef{}) {
		return false
	}
	a, ok := v.Assignment(cluster, c.hello.Seq)
	return ok && a.Fence.Epoch == c.hello.Epoch && a.Digest == c.hello.Digest
}

// decide derives what the Node is owed from what refresh read.
func (x *session) decide(now time.Time) {
	c := &x.config
	a, known := x.owe()
	if c.undecided = !known; c.undecided {
		x.at(now.Add(recheck))
		return
	}
	if refOf(a) != refOf(c.want) {
		c.prog = progress{backoff: controlstream.Backoff{Rand: c.prog.backoff.Rand}}
	}
	c.want = a
	if a != nil && a.ref == c.hello && !c.redo {
		// A Hello that matches the assignment is its Ack.
		c.done = a.ref
	}
}

// owe returns the assignment the Node is owed, nil for none, from committed
// state alone; false while the plan that says which is not loaded.
func (x *session) owe() (*assigned, bool) {
	cs := x.cs
	if cs.hold || !cs.delivers {
		return nil, true
	}
	var ix *fleet.PlanIndex
	if !cs.delivery.Plan.IsZero() {
		var ok bool
		if ix, ok = x.s.contents.plan(cs.delivery.Plan, x); !ok {
			return nil, false
		}
	}
	seq := cs.delivery.Served(ix, x.peer.NodeID)
	for _, a := range []*assigned{cs.target, cs.base} {
		if a != nil && seq != 0 && a.Fence.Seq == seq {
			if x.held(a) {
				return nil, true
			}
			return a, true
		}
	}
	return nil, true
}

// verifies reports whether the Node trusts what an online key signed, as far
// as this replica can tell: a Node that holds the accepted anchor set trusts
// the keys it lists and no other. A set that drops the active key, an
// emergency removal, leaves what the leader has not signed anew yet to a
// Node that would refuse it, so it is not sent.
func (x *session) verifies(keyID string) bool {
	t := x.cs.trust
	if t == nil || t.version != x.st.AnchorSetVersion {
		return true
	}
	_, ok := t.online[keyID]
	return ok
}

// promotion returns the Cluster's promotion, nil for none or one that the
// Node would refuse.
func (x *session) promotion() *controlv1.Signed {
	if p := x.cs.promotion; p != nil && x.verifies(p.GetKeyId()) {
		return p
	}
	return nil
}

// servable reports whether the owed assignment may be sent to the Node now:
// its Revision is signed, by a key the Node trusts as is the assignment, its
// fence not below the Node's, the Node holds the revocations that cover it,
// and this replica may serve it.
func (x *session) servable() bool {
	c := &x.config
	a := c.want
	if c.settled() || c.prog.refused || c.prog.exhausted {
		return false
	}
	if a.signature == nil || !x.verifies(a.signature.GetKeyId()) || !x.verifies(a.wire.GetKeyId()) || a.Fence.Compare(c.fence) < 0 {
		return false
	}
	if r := x.s.o.Revocations; r != nil && r.Covering(x.peer.Cluster, a.Digest) > x.feed.verified {
		return false
	}
	return x.s.o.Store.MayServe(a.Assignment, !x.st.ActiveDigest.IsZero())
}

// sendConfiguration sends the next piece of configuration: the rest of a
// Snapshot under way, a TrustUpdate the Node lacks, or its assignment.
func (x *session) sendConfiguration(_ context.Context, now time.Time) (bool, error) {
	c := &x.config
	if c.waiting() {
		if c.msg.sent.IsZero() {
			return true, x.sendChunk(c.msg)
		}
		if deadline := c.msg.sent.Add(controlstream.AckTimeout); now.Before(deadline) {
			x.at(deadline)
			return false, nil
		}
		x.unanswered(c.msg)
	}
	if first, sent, err := x.sendTrust(now); first {
		return sent, err
	}
	return x.sendAssignment(now)
}

// trustFirst reports whether the Node is sent no revocations before it
// answered a TrustUpdate, which may bring the key that signs them. One that
// waits behind an assignment, or that the Node did not take at once, holds
// them back no longer.
func (x *session) trustFirst() bool {
	c, t := &x.config, x.cs.trust
	if t == nil || t.version <= x.st.AnchorSetVersion || c.trusting == t.version && (c.trustGivenUp || c.trustTried > 0) {
		return false
	}
	return !c.waiting() || c.msg.a == nil
}

// sendTrust sends the anchor set a Node lacks. first is true while the Node
// gets no assignment before it.
func (x *session) sendTrust(now time.Time) (first, sent bool, err error) {
	c, t := &x.config, x.cs.trust
	if t == nil || t.version <= x.st.AnchorSetVersion {
		return false, false, nil
	}
	if c.trusting != t.version {
		c.trusting, c.trustTried, c.trustGivenUp, c.trustRetry = t.version, 0, false, time.Time{}
		c.trustBackoff.Reset()
	}
	if c.trustGivenUp {
		return false, false, nil
	}
	x.leaveQueue()
	if now.Before(c.trustRetry) {
		x.at(c.trustRetry)
		return true, false, nil
	}
	nonce, err := controlstream.NewNonce()
	if err != nil {
		return true, false, err
	}
	if err := x.send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_TrustUpdate{TrustUpdate: &controlv1.TrustUpdate{
		Nonce: nonce, AnchorSet: t.anchorSet, RootLinks: t.links, RetirementRecords: t.retired,
	}}}); err != nil {
		return true, false, err
	}
	c.msg = &configMsg{nonce: nonce, trust: t.version, sent: x.s.clk.Now()}
	return true, true, nil
}

// sendAssignment sends the assignment the Node is owed: as a Delta when the
// change from the Revision it runs fits one, else as a Snapshot, once the
// replica has room for it.
func (x *session) sendAssignment(now time.Time) (bool, error) {
	c := &x.config
	if c.undecided || c.settled() || c.prog.refused || c.prog.exhausted {
		x.leaveQueue()
		return false, nil
	}
	if now.Before(c.prog.retryAt) {
		x.at(c.prog.retryAt)
		return false, nil
	}
	// Whatever holds the message back, nothing need announce its end.
	x.at(now.Add(recheck))
	if !x.servable() {
		x.leaveQueue()
		return false, nil
	}
	if !c.redo {
		if fits, sent, err := x.sendDelta(c.want); fits {
			return sent, err
		}
	}
	return x.sendSnapshot(c.want)
}

// admit takes a place at a gate for a transfer, and reports whether it may
// start; the session is woken when it may.
func (c *configuration) admit(x *session, g *gate, t transfer, size int) bool {
	if c.place != nil && c.waits != t {
		c.place.leave()
		c.place = nil
	}
	if c.place == nil {
		c.place, c.waits = g.enter(size, x), t
	}
	return c.place.admitted()
}

// sendDelta sends an assignment as the change from the Revision the Node
// runs, without a change when only signatures are new. fits is false when a
// Snapshot carries it.
func (x *session) sendDelta(a *assigned) (fits, sent bool, err error) {
	c, base := &x.config, x.st.ActiveDigest
	if base.IsZero() {
		return false, false, nil
	}
	var ch change
	if base != a.Digest {
		if !c.recorded {
			return false, false, nil
		}
		var ready bool
		if ch, ready = x.s.contents.change(base, a.Digest, x); !ready {
			return true, false, nil
		}
		if ch.large {
			return false, false, nil
		}
	}
	if !c.admit(x, x.s.deltas, transfer{base: base, target: a.Digest, delta: true}, ch.size) {
		return true, false, nil
	}
	defer x.leaveQueue()
	nonce, err := controlstream.NewNonce()
	if err != nil {
		return true, false, err
	}
	if err := x.send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_Delta{Delta: &controlv1.Delta{
		Nonce: nonce, BaseDigest: base.String(), Ops: ch.ops, Assignment: a.wire, Signature: a.signature, Promotion: x.promotion(),
	}}}); err != nil {
		return true, false, err
	}
	c.msg = &configMsg{nonce: nonce, a: a, delta: true}
	x.wentOut(c.msg)
	return true, true, nil
}

// sendSnapshot starts sending an assignment as a Snapshot, once its content
// is there and the replica has room for it.
func (x *session) sendSnapshot(a *assigned) (bool, error) {
	c := &x.config
	size, err := x.s.contents.size(a.Digest, x)
	if err != nil {
		// Content that does not read is asked for again; it holds no place.
		x.leaveQueue()
		return false, nil //nolint:nilerr // The loader logged it, and the session asks again.
	}
	if !c.admit(x, x.s.snapshots, transfer{target: a.Digest}, size) {
		return false, nil
	}
	data, err := x.s.contents.hold(a.Digest, x)
	if err != nil {
		if !errors.Is(err, errLoading) {
			x.leaveQueue()
		}
		return false, nil // As above; content being loaded again keeps its place.
	}
	m := &configMsg{a: a, forced: c.redo, redelivery: c.redelivery, data: data, place: c.place}
	c.msg, c.place = m, nil
	c.redo, c.redelivery = false, time.Time{}
	if m.nonce, err = controlstream.NewNonce(); err != nil {
		return false, err
	}
	return true, x.sendChunk(m)
}

// sendChunk sends the next chunk of a Snapshot. The first carries the signed
// objects for the whole message.
func (x *session) sendChunk(m *configMsg) error {
	end := min(m.offset+controlstream.MaxChunkBytes, len(m.data))
	s := &controlv1.Snapshot{Nonce: m.nonce, Offset: uint64(m.offset), TotalBytes: uint64(len(m.data)), Chunk: m.data[m.offset:end]} //nolint:gosec // G115: a length and an offset within it are never negative.
	if m.offset == 0 {
		s.Assignment, s.Signature, s.Promotion = m.a.wire, m.a.signature, x.promotion()
	}
	if err := x.send(&controlv1.StreamResponse{Message: &controlv1.StreamResponse_Snapshot{Snapshot: s}}); err != nil {
		return err
	}
	if m.offset = end; m.offset == len(m.data) {
		x.drop(m)
		x.wentOut(m)
	}
	return nil
}

// wentOut notes that the last byte of an assignment's message was sent,
// from which its ACK timeout runs.
func (x *session) wentOut(m *configMsg) {
	c := &x.config
	m.sent = x.s.clk.Now()
	if m.a.Fence.Compare(c.fence) > 0 {
		c.fence = m.a.Fence
	}
	if refOf(c.want) == m.a.ref && c.prog.first.IsZero() {
		c.prog.first = m.sent
	}
}

// drop gives back what a message under way holds.
func (x *session) drop(m *configMsg) {
	if m.data != nil {
		x.s.contents.release(m.a.Digest)
		m.data = nil
	}
	if m.place != nil {
		m.place.leave()
		m.place = nil
	}
}

// leaveQueue gives up the place of a message that waits for one.
func (x *session) leaveQueue() {
	if c := &x.config; c.place != nil {
		c.place.leave()
		c.place = nil
	}
}

// release gives back everything the session holds of the replica's, as its
// stream ends.
func (x *session) release() {
	x.leaveQueue()
	if x.config.msg != nil {
		x.drop(x.config.msg)
	}
}

// unanswered frees the window of a message whose ACK timeout passed. The
// retry is another message, of the assignment owed by then.
func (x *session) unanswered(m *configMsg) {
	c := &x.config
	m.timedOut = true
	if m.a == nil {
		if c.trustTried++; c.trustTried > controlstream.AckRetries {
			c.trustGivenUp = true
		}
		return
	}
	x.forceAgain(m)
	if refOf(c.want) != m.a.ref {
		return
	}
	if c.prog.timeouts++; c.prog.timeouts > controlstream.AckRetries {
		c.prog.exhausted, c.prog.lagging = true, true
	}
}

// forceAgain keeps the order for a Snapshot that a message did not carry
// out.
func (x *session) forceAgain(m *configMsg) {
	c := &x.config
	if !m.forced {
		return
	}
	c.redo = true
	if c.redelivery.IsZero() {
		c.redelivery = m.redelivery
	}
}

// acked handles an Ack of a configuration message. One with another nonce
// than the last message's is stale and changes nothing; one that names
// another assignment than its message is no answer to it.
func (x *session) acked(m ackMsg, now time.Time) error {
	c := &x.config
	msg := c.msg
	if msg == nil || !sameNonce(msg.nonce, m.nonce) {
		return nil
	}
	if msg.sent.IsZero() {
		return malformed("an Ack before the last chunk of its Snapshot")
	}
	if msg.a == nil {
		c.msg = nil
		c.trustBackoff.Reset()
		x.update(true, func(st *fleet.NodeStatus) { st.AnchorSetVersion, st.LastSeen = msg.trust, now })
		// The Node trusts other keys now: revocations it could not verify
		// need not wait for their ACK timeout.
		x.feed.again()
		return nil
	}
	if m.ref != msg.a.ref {
		return malformed("an Ack of assignment %d answers assignment %d", m.ref.Seq, msg.a.ref.Seq)
	}
	c.msg, c.done, c.hello = nil, msg.a.ref, fleet.AssignmentRef{}
	if refOf(c.want) == msg.a.ref {
		c.prog = progress{backoff: controlstream.Backoff{Rand: c.prog.backoff.Rand}}
	}
	x.update(true, func(st *fleet.NodeStatus) {
		st.Acked, st.ActiveDigest, st.LastSeen, st.Nack = msg.a.ref, msg.a.Digest, now, nil
		if msg.a.signature != nil {
			st.ActiveSigningKeyID = msg.a.signature.GetKeyId()
		}
		if !msg.redelivery.IsZero() {
			st.RedeliveredAt = msg.redelivery
		}
	})
	return nil
}

// nacked handles a Nack: of a configuration message, or, without a nonce,
// of the Node's own configuration, whose re-hash mismatched.
func (x *session) nacked(m nackMsg, now time.Time) {
	c := &x.config
	if len(m.nonce) == 0 {
		c.redo, c.hello = true, fleet.AssignmentRef{}
		x.update(true, func(st *fleet.NodeStatus) {
			st.RehashFailures++
			st.RehashFailedAt, st.LastSeen = now, now
		})
		x.record(event{Kind: eventRehash, Code: m.code, Digest: text(m.digest), Detail: m.detail})
		return
	}
	msg := c.msg
	if msg == nil || !sameNonce(msg.nonce, m.nonce) {
		return
	}
	// A Node may refuse a Snapshot before its last chunk, as one above its
	// size limit: the rest is not sent.
	x.drop(msg)
	c.msg = nil
	if msg.a == nil {
		x.trustRefused(m, now)
		return
	}
	x.forceAgain(msg)
	patched := msg.delta && m.code == codeDigest
	if patched {
		// The patch went wrong, which says nothing of the Revision: the next
		// delivery replaces the Node's whole configuration.
		m.deterministic, c.redo = false, true
	}
	x.record(event{
		Kind: eventNack, Code: m.code, Deterministic: m.deterministic, Digest: msg.a.Digest.String(), Detail: m.detail, SignatureFailed: m.signatureFailed,
	})
	if refOf(c.want) != msg.a.ref {
		x.update(true, func(st *fleet.NodeStatus) { st.LastSeen = now })
		return
	}
	p := &c.prog
	if p.first.IsZero() {
		// A Snapshot refused before its last byte was sent all the same.
		p.first = now
	}
	switch {
	case patched:
	case m.deterministic:
		p.refused = true
	default:
		p.retryAt = now.Add(p.backoff.Next())
		p.lagging = p.lagging || now.Sub(p.first) >= lagAfter
	}
	x.update(true, func(st *fleet.NodeStatus) {
		n := &fleet.NodeNack{Assignment: msg.a.ref, Code: m.code, Deterministic: m.deterministic, Detail: m.detail, At: now, Count: 1}
		if st.Nack != nil && st.Nack.Assignment == n.Assignment {
			n.Count += st.Nack.Count
		}
		st.Nack, st.LastSeen = n, now
	})
}

// trustRefused handles the Nack of a TrustUpdate: a transient one is sent
// again with backoff, and after a deterministic one, or the last retry, the
// Node goes on with the anchor set it has.
func (x *session) trustRefused(m nackMsg, now time.Time) {
	c := &x.config
	x.record(event{Kind: eventNack, Code: m.code, Deterministic: m.deterministic, Detail: m.detail})
	x.update(true, func(st *fleet.NodeStatus) { st.LastSeen = now })
	if c.trustTried++; m.deterministic || c.trustTried > controlstream.AckRetries {
		c.trustGivenUp = true
		return
	}
	c.trustRetry = now.Add(c.trustBackoff.Next())
}

// record reports an event of the Node to the leader, which counts and
// audits it.
func (x *session) record(e event) {
	e.Cluster, e.NodeID, e.Detail = x.peer.Cluster, x.peer.NodeID, clean(e.Detail, maxEventDetail)
	x.s.local.record(e)
}

// text returns a digest's text, empty for none.
func text(d controlstore.Digest) string {
	if d.IsZero() {
		return ""
	}
	return d.String()
}
