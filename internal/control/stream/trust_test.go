// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"crypto/ecdsa"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// codeTrustRefused is RZ-CP-024: a Node refuses an anchor set.
const codeTrustRefused = "RZ-CP-024"

// accept has the Node verify a TrustUpdate as it does, from the root it
// pinned, take the anchor set over and acknowledge it.
func (l *link) accept(m *controlv1.TrustUpdate) signed.AnchorSet {
	t := l.n.d.t
	t.Helper()
	set := l.verifiedSet(m)
	l.n.anchor = must(set.Version.Nanos())(t)
	l.send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{Nonce: m.GetNonce()}}})
	return set
}

// verifiedSet verifies a TrustUpdate from the first root through its links.
func (l *link) verifiedSet(m *controlv1.TrustUpdate) signed.AnchorSet {
	t := l.n.d.t
	t.Helper()
	root := &l.n.d.root.PublicKey
	for _, env := range m.GetRootLinks() {
		var next signed.RootLink
		if err := signed.Open(must(controlstream.Envelope(env))(t), map[string]*ecdsa.PublicKey{must(signed.KeyID(root))(t): root}, &next); err != nil {
			t.Fatalf("a root link: %v", err)
		}
		root = must(signed.ParsePublicKey(next.RootKey))(t)
	}
	var set signed.AnchorSet
	if err := signed.Open(must(controlstream.Envelope(m.GetAnchorSet()))(t), map[string]*ecdsa.PublicKey{must(signed.KeyID(root))(t): root}, &set); err != nil {
		t.Fatalf("the anchor set: %v", err)
	}
	return set
}

// refuseTrust sends the Nack of a TrustUpdate.
func (l *link) refuseTrust(m *controlv1.TrustUpdate, deterministic bool) {
	l.n.d.t.Helper()
	l.send(nackOf(m.GetNonce(), "", codeTrustRefused, deterministic, "as the test says"))
}

// TestTrustUpdateFirst: a Node behind the accepted anchor set is given it
// before its assignment, with every root link and retirement record.
func TestTrustUpdateFirst(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	next := d.rotateRoot()
	set := d.anchor(next, d.clk.Now(), testStart().Add(-time.Hour))
	d.put(backup.BucketRecovery, backup.RetiredKey(7), d.retirement(next, 7, d.serverCA()))
	l := n.open(r)
	m := l.trust()
	if len(m.GetRootLinks()) != 1 || len(m.GetRetirementRecords()) != 1 {
		t.Errorf("%d root links and %d retirement records, want one of each", len(m.GetRootLinks()), len(m.GetRetirementRecords()))
	}
	l.quiet()
	if got := l.accept(m); !got.Version.Equal(set.Version.Time) {
		t.Errorf("the anchor set of %s, want %s", got.Version, set.Version)
	}
	l.ack(l.take())
	r.settled(n, ref)
	if got, want := r.status(n).AnchorSetVersion, must(set.Version.Nanos())(t); got != want {
		t.Errorf("the status says version %d, want %d", got, want)
	}
	l.quiet()
}

// TestTrustUpdateOfAConnectedNode: a new anchor set reaches a connected Node
// at once, and again after a newer one; the Nodes that hold it get none.
func TestTrustUpdateOfAConnectedNode(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	for i := range 2 {
		d.clk.Advance(time.Second)
		set := d.anchor(d.root, d.clk.Now(), testStart().Add(-time.Hour))
		if got := l.accept(l.trust()); !got.Version.Equal(set.Version.Time) {
			t.Errorf("anchor set %d is of %s, want %s", i, got.Version, set.Version)
		}
		l.quiet()
	}
	n.open(r).quiet()
}

// TestTrustUpdateWaitsForTheWindow: a TrustUpdate shares the window of one
// configuration message.
func TestTrustUpdateWaitsForTheWindow(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	got := l.take()
	d.clk.Advance(time.Second)
	d.anchor(d.root, d.clk.Now(), testStart().Add(-time.Hour))
	l.quiet()
	l.ack(got)
	l.accept(l.trust())
	r.settled(n, ref)
}

// TestTrustUpdateFromAStaleReplica: a replica that lost touch with the
// leader still brings a Node the anchor set, though no assignment.
func TestTrustUpdateFromAStaleReplica(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n := d.node(prod)
	d.clk.Advance(time.Second)
	d.anchor(d.root, d.clk.Now(), testStart().Add(-time.Hour))
	n.ref = d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n.fence = controlstore.Fence{Epoch: n.ref.Epoch, Seq: n.ref.Seq}
	d.deliver(prod, d.revision(upstream("orders", "v2", 10)))
	r.store.setFreshness(controlstore.Stale)
	l := n.open(r)
	l.accept(l.trust())
	l.quiet()
	if st := r.status(n); st.Delivery != fleet.DeliveryPending {
		t.Errorf("a stale replica's assignment is %s", st.Delivery)
	}
}

// TestTrustUpdateUnanswered: a TrustUpdate nobody answers goes out three
// more times, a minute apart, and then holds the assignment back no longer.
func TestTrustUpdateUnanswered(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	d.clk.Advance(time.Second)
	set := d.anchor(d.root, d.clk.Now(), testStart().Add(-time.Hour))
	l := n.open(r)
	m := l.trust()
	for range controlstream.AckRetries {
		l.sync()
		at := d.clk.Now().Add(controlstream.AckTimeout)
		l.until(at.Add(-time.Second))
		d.clk.Set(at)
		again := l.trust()
		if bytes.Equal(again.GetNonce(), m.GetNonce()) {
			t.Fatal("a retry has the nonce of the message before")
		}
		m = again
	}
	l.sync()
	at := d.clk.Now().Add(controlstream.AckTimeout)
	l.until(at.Add(-time.Second))
	d.clk.Set(at)
	l.ack(l.take())
	r.settled(n, ref)
	l.quiet()
	// Another anchor set starts over.
	d.clk.Advance(time.Second)
	set = d.anchor(d.root, d.clk.Now(), set.StoreEpoch.Time)
	if got := l.accept(l.trust()); !got.Version.Equal(set.Version.Time) {
		t.Errorf("the anchor set of %s, want %s", got.Version, set.Version)
	}
}

// TestTrustUpdateRefused: a transient refusal is retried with backoff three
// times, a deterministic one not at all; then the Node gets its assignment
// under the anchor set it has. The leader counts each.
func TestTrustUpdateRefused(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, m := d.node(prod), d.node(prod)
	d.clk.Advance(time.Second)
	d.anchor(d.root, d.clk.Now(), testStart().Add(-time.Hour))
	l := n.open(r)
	l.refuseTrust(l.trust(), false)
	for _, wait := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
		at := d.clk.Now().Add(wait)
		d.due(at)
		l.quiet()
		d.clk.Set(at)
		l.refuseTrust(l.trust(), false)
	}
	l.ack(l.take())
	r.settled(n, ref)

	l = m.open(r)
	l.refuseTrust(l.trust(), true)
	l.ack(l.take())
	r.settled(m, ref)
	for kind, want := range map[string]float64{nackTransient: 4, nackDeterministic: 1} {
		waitFor(t, "the NACKs to be counted", func() bool {
			got, _ := d.leader.series(catalog.ControlNacksTotal, prod, kind, codeTrustRefused)
			return got == want
		})
	}
}

// TestRevocationsFollowTheTrust: a Node behind the accepted anchor set gets
// it before any revocation, which a key may sign that only the set brings. A
// Node that does not take it at once gets its revocations all the same.
func TestRevocationsFollowTheTrust(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.revoke(1, 10)
	n, m := d.node(prod), d.node(prod)
	d.clk.Advance(time.Second)
	d.anchor(d.root, d.clk.Now(), testStart().Add(-time.Hour))
	l := n.open(r)
	trust := l.trust()
	l.quiet()
	l.accept(trust)
	l.hold(l.revocation())
	r.acknowledged(n, 1)

	l = m.open(r)
	l.refuseTrust(l.trust(), false)
	l.hold(l.revocation())
	r.acknowledged(m, 1)
}

// TestRevocationsAgainAfterTheTrust: a TrustUpdate that waits behind an
// assignment holds no revocation back. One the Node could not verify for
// want of the key goes out again as soon as the Node has the anchor set.
func TestRevocationsAgainAfterTheTrust(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	l := n.open(r)
	got := l.take()
	d.clk.Advance(time.Second)
	d.anchor(d.root, d.clk.Now(), testStart().Add(-time.Hour))
	f.revoke(1, 10)
	first := l.revocation()
	l.ack(got)
	l.accept(l.trust())
	second := l.revocation()
	if bytes.Equal(first.nonce, second.nonce) || !slices.Equal(second.entries, first.entries) {
		t.Fatalf("got the entries %v again, want %v under a new nonce", second.entries, first.entries)
	}
	l.hold(second)
	r.acknowledged(n, 1)
	r.settled(n, ref)
	l.quiet()
}

// TestEmergencyRemoval: a Node that holds an anchor set without the key that
// signed the feed, its Revision and the promotion is sent none of them, which
// it would refuse. It gets each as soon as the leader signed it anew, without
// waiting for the ACK timeout of one it could not take.
func TestEmergencyRemoval(t *testing.T) {
	d, f := fed(t, 1)
	r := d.replicas[0]
	f.revoke(2, 10)
	digest := d.revision(upstream("orders", "v1", 10))
	d.promote(prod, digest)
	ref := d.deliver(prod, digest)
	n, m := d.node(prod), d.node(prod)
	l := n.open(r)
	l.hold(l.revocation())
	l.ack(l.take())
	r.settled(n, ref)

	d.clk.Advance(time.Second)
	must(r.keys.Rotate(t.Context(), nil))(t)
	d.anchor(d.root, d.clk.Now(), d.clk.Now())
	l.accept(l.trust())
	k := m.open(r)
	k.accept(k.trust())
	ref = d.deliver(prod, digest)
	for _, link := range []*link{l, k} {
		r.waitStatus(link.n, "the assignment to wait", func(st fleet.NodeStatus) bool { return st.Owed == ref && st.Delivery == fleet.DeliveryPending })
		link.quiet()
		link.beat()
		if link.reply().GetPromotion() != nil {
			t.Error("a reply holds a promotion the Node would refuse")
		}
	}

	f.resign()
	for _, link := range []*link{l, k} {
		u := link.revocation()
		if !slices.Equal(u.entries, []uint64{1, 2, 3}) {
			t.Errorf("got the entries %v, want the whole feed", u.entries)
		}
		link.hold(u)
		r.acknowledged(link.n, 3)
		link.quiet()
	}
	d.sign(digest)
	if got := l.take(); !got.delta || got.ops != 0 || got.promotion != nil {
		t.Errorf("a running Node got %+v, want new signatures alone", got)
	} else {
		l.ack(got)
	}
	if got := k.take(); got.delta || got.promotion != nil {
		t.Errorf("a Node without a Revision got %+v, want a Snapshot", got)
	} else {
		k.ack(got)
	}
	d.promote(prod, digest)
	for _, link := range []*link{l, k} {
		r.settled(link.n, ref)
		link.beat()
		if link.reply().GetPromotion() == nil {
			t.Error("no reply holds the promotion signed anew")
		}
	}
}
