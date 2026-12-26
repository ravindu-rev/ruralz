// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	randv2 "math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// world is a deployment of Ruralz Control with its Clusters in one test:
// the in-memory Control Store, the custody of the online keys under an
// offline root, the engine of the leader, and Nodes that answer what the
// stream servers would send them. Time moves only when a test says so.
type world struct {
	t       *testing.T
	clk     *clocktest.Fake
	store   *watched
	custody *keys.Custodian
	root    *ecdsa.PrivateKey
	// set is the accepted anchor set and trusted its online keys.
	set      signed.AnchorSet
	trusted  map[string]*ecdsa.PublicKey
	compiler *compilerFake
	live     *liveFake
	entropy  *randv2.ChaCha8
	// options change the next engine's, and query answers its external
	// gates' queries.
	options func(*Options)
	query   querier
	e       *Engine
	term    *Term
	terms   int
	// every is how far one tick moves time.
	every time.Duration
	nodes []*simNode
	// plans are the plan indexes by digest, and verified the signed objects
	// a Node checked already.
	plans    map[controlstore.Digest]*fleet.PlanIndex
	verified map[string]bool
	builds   int
}

// newWorld returns a deployment without Environments, whose online key an
// anchor set of a new storeEpoch lists.
func newWorld(t *testing.T) *world {
	t.Helper()
	clk := clocktest.New(start())
	w := &world{
		t: t, clk: clk, root: newKey(t), every: 5 * time.Second,
		live:     &liveFake{nodes: map[string]fleet.NodeStatus{}, steady: start().Add(-time.Hour), changed: make(chan struct{})},
		entropy:  randv2.NewChaCha8([32]byte{1}),
		plans:    map[controlstore.Digest]*fleet.PlanIndex{},
		verified: map[string]bool{},
		compiler: &compilerFake{codes: map[controlstore.Digest][]string{}, impacts: map[controlstore.Digest]Impact{}},
	}
	w.store = &watched{Store: controlstoretest.New(clk), w: w}
	kek, err := keys.NewKEK([]byte(strings.Repeat("k", keys.KEKSize)))
	if err != nil {
		t.Fatal(err)
	}
	if w.custody, err = keys.New(keys.Options{Store: w.store.Store, KEK: kek, Clock: clk}); err != nil {
		t.Fatal(err)
	}
	if err := w.custody.PinRoot(t.Context(), &w.root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	first, err := w.custody.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	w.anchor(true, first)
	return w
}

// newKey returns a P-256 key.
func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// now returns the time.
func (w *world) now() time.Time { return w.clk.Now().UTC() }

// anchor has the root sign an anchor set that lists keys and the leader
// accept it, opening a new storeEpoch or not.
func (w *world) anchor(opens bool, online ...signed.OnlineKey) {
	w.t.Helper()
	// Two sets of one instant need versions of their own.
	version := signed.Time{Time: w.now()}
	if !version.After(w.set.Version.Time) {
		version = signed.Time{Time: w.set.Version.Add(time.Nanosecond)}
	}
	set := signed.AnchorSet{Version: version, StoreEpoch: w.set.StoreEpoch, OnlineKeys: online, ServerCAFingerprint: "sha256:" + strings.Repeat("ab", 32)}
	if opens {
		set.StoreEpoch = version
	}
	env, err := signed.Sign(w.t.Context(), signed.KeySigner{Key: w.root}, set)
	if err != nil {
		w.t.Fatal(err)
	}
	if w.set, err = w.custody.AcceptAnchorSet(w.t.Context(), env, nil); err != nil {
		w.t.Fatal(err)
	}
	if w.trusted, err = w.set.Keys(); err != nil {
		w.t.Fatal(err)
	}
}

// propose commits ops another part of Ruralz Control would.
func (w *world) propose(content []controlstore.Object, ops ...controlstore.Op) {
	w.t.Helper()
	if _, err := w.store.Store.Propose(w.t.Context(), controlstore.Proposal{Content: content, Ops: ops}); err != nil {
		w.t.Fatal(err)
	}
}

// put writes a record another part writes.
func (w *world) put(bucket, key string, rec any) {
	w.t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		w.t.Fatal(err)
	}
	w.propose(nil, op)
}

// view reads committed state.
func (w *world) view(fn func(controlstore.View)) {
	w.t.Helper()
	if err := w.store.View(fn); err != nil {
		w.t.Fatal(err)
	}
}

// environment defines an Environment with the promotion gates given, none
// for nil.
func (w *world) environment(name string, promotion *v1alpha1.Promotion) {
	w.t.Helper()
	w.put(fleet.BucketEnvironments, name, fleet.Environment{Name: name, Spec: v1alpha1.EnvironmentSpec{Promotion: promotion}, At: w.now()})
}

// cluster defines a Cluster with Rollout settings, the defaults for nil.
func (w *world) cluster(name, env string, spec *v1alpha1.ClusterRollout) {
	w.t.Helper()
	w.put(fleet.BucketClusters, name, fleet.Cluster{Name: name, Spec: v1alpha1.ClusterSpec{Environment: env, Rollout: spec}, At: w.now()})
}

// after promotes a change once it completed another Environment, and
// approved once somebody approved it.
func after(from string, approved bool) *v1alpha1.Promotion {
	return &v1alpha1.Promotion{From: from, RequireApproval: &approved}
}

// commit is a change by one verified author.
func commit(ref string) fleet.Source {
	return fleet.Source{
		Kind: fleet.SourceGit, Name: "https://git.example/config", Ref: ref, Time: start(),
		Authors: []fleet.Author{{User: "alice", Name: "Alice", Verified: true}},
	}
}

// build records an Environment's Revision of a change, signed, with its
// build, and returns its digest. Two builds of the same content are one
// Revision.
func (w *world) build(env string, s fleet.Source, content string) controlstore.Digest {
	w.t.Helper()
	return w.buildWith(env, s, content, fleet.RevisionMeta{Levels: levels(1)})
}

// buildWith is build with metadata of its own.
func (w *world) buildWith(env string, s fleet.Source, content string, meta fleet.RevisionMeta) controlstore.Digest {
	w.t.Helper()
	meta.Source = s
	o := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: []byte(content)}
	d := o.Digest()
	raw, err := json.Marshal(meta)
	if err != nil {
		w.t.Fatal(err)
	}
	ops := []controlstore.Op{controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: env, Digest: d, Meta: raw}}}
	key := fleet.Key(env, d.String())
	known := false
	w.view(func(v controlstore.View) { _, known = v.Record(fleet.BucketRevisionSignatures, key) })
	if !known {
		signer, err := w.custody.Signer()
		if err != nil {
			w.t.Fatal(err)
		}
		id, err := signed.KeyID(signer.Public())
		if err != nil {
			w.t.Fatal(err)
		}
		sig, err := signed.Sign(w.t.Context(), signer, signed.Revision{Digest: d.String(), Environment: env, KeyID: id, Time: signed.Time{Time: w.now()}})
		if err != nil {
			w.t.Fatal(err)
		}
		op, err := fleet.Put(fleet.BucketRevisionSignatures, key, sig, controlstore.Cond{})
		if err != nil {
			w.t.Fatal(err)
		}
		ops = append(ops, op)
	}
	ops = append(ops, w.attempt(fleet.Build{Environment: env, Source: s, Digest: d}))
	w.propose([]controlstore.Object{o}, ops...)
	return d
}

// attempt returns the op that records a build now.
func (w *world) attempt(b fleet.Build) controlstore.Op {
	w.t.Helper()
	w.builds++
	b.ID, b.At = fmt.Sprintf("%026d", w.builds), w.now()
	op, err := fleet.Put(fleet.BucketBuilds, fleet.Key(b.Environment, b.ID), b, controlstore.Cond{})
	if err != nil {
		w.t.Fatal(err)
	}
	return op
}

// levels returns the schema levels of a Revision that needs n.
func levels(n uint32) map[string]uint32 { return map[string]uint32{"ruralz/v1alpha1": n} }

// simNode is one simulated Node and the stream it is served by.
type simNode struct {
	w      *world
	status fleet.NodeStatus
	env    string
	// up says whether the Node holds a stream, back when it opens the next
	// one, never for the zero time.
	up         bool
	back, left time.Time
	// beat is when its next heartbeat is due, and served how much time its
	// counters stand for.
	beat, served time.Time
	// heard says whether the leader heard of the Node since it was elected:
	// from the Node's next heartbeat or answer on.
	heard bool
	// rps is how many requests a second it serves.
	rps uint64
	// on is what goes wrong with a Revision.
	on map[controlstore.Digest]fault
	// stale keeps the Node on the anchor set it has, and behind on its
	// Last-Known-Good. unread keeps the orders of re-deliveries from its
	// replica, as one that lags behind the leader has not read them yet.
	stale, behind, unread bool
	// rollout is the Rollout ID its counters count for.
	rollout string
	// sentAt is when the assignment was last sent and waits for its answer,
	// zero while none does, tries how often, and firstAt since when.
	// answerAt is when the Node answers it, retryAt when an assignment it
	// refused for now is sent again, zero for never, redelivered the
	// re-delivery its stream acted on, and orderedAt when that was ordered
	// until the Node acknowledges its Snapshot.
	sentAt, firstAt, answerAt, retryAt time.Time
	tries                              int
	redelivered                        uint64
	orderedAt                          time.Time
}

// fault is what goes wrong when a Node is served a Revision, and once it
// runs it.
type fault struct {
	// nack is the code the Node answers with, claims whether it says that
	// reproduces, and times how often it does so before it acknowledges,
	// zero for always.
	nack   string
	claims bool
	times  int
	// silent Nodes never answer, and gone ones lose their stream instead,
	// for 30 s unless away says for how long, below zero for good.
	silent, gone bool
	away         time.Duration
	// delay is how long the Node takes to answer.
	delay time.Duration
	// errors is how many of 1,000 requests fail while it runs the Revision,
	// and unready reports that it is not ready then.
	errors  uint64
	unready bool
}

// join enrolls and connects Nodes of a Cluster, named after it.
func (w *world) join(cluster string, n int) []*simNode {
	w.t.Helper()
	env := ""
	w.view(func(v controlstore.View) {
		c, _, _, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, cluster)
		if err != nil {
			w.t.Fatal(err)
		}
		env = c.Spec.Environment
	})
	have := len(w.of(cluster))
	var ops []controlstore.Op
	var out []*simNode
	for i := range n {
		id := fmt.Sprintf("%s-%04d", cluster, have+i)
		op, err := fleet.Put(fleet.BucketNodes, id, fleet.Node{
			ID: id, Cluster: cluster, Environment: env, EnrolledAt: w.now(), NotAfter: w.now().Add(365 * 24 * time.Hour),
		}, controlstore.Cond{})
		if err != nil {
			w.t.Fatal(err)
		}
		ops = append(ops, op)
		node := &simNode{
			w: w, env: env, rps: 10, on: map[controlstore.Digest]fault{},
			status: fleet.NodeStatus{NodeID: id, Cluster: cluster, BinaryVersion: controlstoretest.StoreVersion().String() + ".0", SchemaLevels: levels(1), Ready: true, Delivery: fleet.DeliverySettled},
		}
		out = append(out, node)
	}
	w.propose(nil, ops...)
	w.nodes = append(w.nodes, out...)
	for i, node := range out {
		node.connect(time.Duration(i) * controlstream.HeartbeatInterval / time.Duration(n))
	}
	return out
}

// of returns the Nodes of a Cluster.
func (w *world) of(cluster string) []*simNode {
	return slices.DeleteFunc(slices.Clone(w.nodes), func(n *simNode) bool { return n.status.Cluster != cluster })
}

// connect opens the Node's stream, its first heartbeat after phase.
func (n *simNode) connect(phase time.Duration) {
	now := n.w.now()
	// A redial within three heartbeats is no new connection.
	if n.status.ConnectedAt.IsZero() || now.Sub(n.left) >= controlstream.MissedHeartbeats*controlstream.HeartbeatInterval {
		n.status.ConnectedAt = now
	}
	n.up, n.back, n.heard, n.status.Connected, n.status.LastSeen = true, time.Time{}, true, true, now
	n.beat, n.served = now.Add(phase), now
	// The new stream sends what the last one was still waiting for.
	n.status.Owed, n.status.Delivery, n.sentAt, n.retryAt, n.tries = fleet.AssignmentRef{}, fleet.DeliverySettled, time.Time{}, time.Time{}, 0
	n.redelivered, n.orderedAt = 0, time.Time{}
	if n.status.Acked.Digest != n.status.ActiveDigest {
		// Its Hello names an assignment and another Revision than that one's,
		// which acknowledges nothing.
		n.status.Acked = fleet.AssignmentRef{}
	}
	n.status.RehashFailures, n.status.RehashFailedAt = 0, time.Time{}
}

// drop closes the Node's stream until back, for good when it is zero.
func (n *simNode) drop(back time.Time) {
	n.up, n.back, n.left, n.status.Connected = false, back, n.w.now(), false
}

// reset makes the Node start again without its data: it runs nothing and
// acknowledged nothing.
func (n *simNode) reset() {
	st := &n.status
	st.Acked, st.ActiveDigest, st.LKGDigest = fleet.AssignmentRef{}, controlstore.Digest{}, controlstore.Digest{}
	st.ActiveSigningKeyID, st.LKGSigningKeyID, st.Counters, n.rollout = "", "", nil, ""
	n.drop(n.w.now().Add(20 * time.Second))
}

// disturb notes that the streams were disturbed now.
func (w *world) disturb() { w.live.disturb(w.now()) }

// servers does what the stream servers and the Nodes do in one tick: each
// connected Node is served what committed state says, answers what it was
// sent, and sends its heartbeat when that is due.
func (w *world) servers() {
	w.t.Helper()
	w.view(func(v controlstore.View) {
		served := map[string]*serving{}
		for _, n := range w.nodes {
			switch {
			case !n.up && !n.back.IsZero() && !w.now().Before(n.back):
				n.connect(0)
			case !n.up:
				continue
			}
			s := served[n.status.Cluster]
			if s == nil {
				s = w.serving(v, n.status.Cluster)
				served[n.status.Cluster] = s
			}
			n.step(v, s)
		}
	})
	for _, n := range w.nodes {
		if n.heard {
			w.live.report(n.status)
		}
	}
}

// serving is what a Cluster's stream servers read of committed state.
type serving struct {
	d         fleet.Delivery
	ok        bool
	plan      *fleet.PlanIndex
	accepted  map[uint64]controlstore.Assignment
	promotion controlstore.Promotion
	promoted  bool
}

// serving reads what a Cluster is served.
func (w *world) serving(v controlstore.View, cluster string) *serving {
	w.t.Helper()
	s := &serving{accepted: map[uint64]controlstore.Assignment{}}
	var err error
	if s.d, _, s.ok, err = fleet.DeliveryOf(v, cluster); err != nil {
		w.t.Fatal(err)
	}
	for _, a := range v.Assignments(cluster) {
		s.accepted[a.Fence.Seq] = a
	}
	s.promotion, s.promoted = v.Promotion(cluster)
	if s.ok && !s.d.Plan.IsZero() {
		if s.plan = w.plans[s.d.Plan]; s.plan == nil {
			o, err := w.store.Content(w.t.Context(), s.d.Plan)
			if err != nil {
				w.t.Fatal(err)
			}
			p, err := fleet.ParsePlan(o)
			if err != nil {
				w.t.Fatal(err)
			}
			s.plan = p.Index()
			w.plans[s.d.Plan] = s.plan
		}
	}
	return s
}

// step moves a connected Node on by one tick.
func (n *simNode) step(v controlstore.View, s *serving) {
	w, st, now := n.w, &n.status, n.w.now()
	if !now.Before(n.beat) {
		n.heartbeat(v, s)
	}
	seq := uint64(0)
	if s.ok {
		seq = s.d.Served(s.plan, st.NodeID)
	}
	a, assigned := s.accepted[seq]
	key := fleet.Key(st.Cluster, st.NodeID)
	q, _, held, err := fleet.Get[fleet.Quarantine](v, fleet.BucketQuarantine, key)
	if err != nil {
		w.t.Fatal(err)
	}
	if seq == 0 || (held && q.Holds(v.Epoch(), seq)) {
		st.Owed, st.Delivery, n.tries = fleet.AssignmentRef{}, fleet.DeliverySettled, 0
		return
	}
	if !assigned {
		w.t.Errorf("Node %s is served assignment %d, which is not accepted", st.NodeID, seq)
		return
	}
	ref := fleet.AssignmentRef{Epoch: a.Fence.Epoch, Seq: a.Fence.Seq, Digest: a.Digest}
	if st.Acked.Epoch == ref.Epoch && ref.Seq < st.Acked.Seq {
		w.t.Errorf("Node %s acknowledged assignment %d and is served %d: it refuses an older one", st.NodeID, st.Acked.Seq, ref.Seq)
		return
	}
	order, index, ordered, err := fleet.Get[fleet.Redelivery](v, fleet.BucketRedeliveries, key)
	if err != nil {
		w.t.Fatal(err)
	}
	again := ordered && index != n.redelivered && !n.unread
	if again {
		n.redelivered, n.orderedAt = index, order.At
	}
	switch {
	case again || (st.Owed != ref && st.Acked != ref):
		w.verify(v, s, a)
		// The NACK of before a re-delivery is reported until the Node answers.
		if st.Owed != ref {
			st.Nack = nil
		}
		st.Owed, n.tries, n.firstAt = ref, 0, now
		n.send()
	case st.Acked == ref && st.Delivery != fleet.DeliverySent && n.orderedAt.IsZero():
		st.Owed, st.Delivery, st.Nack = ref, fleet.DeliverySettled, nil
	case n.sentAt.IsZero():
		if !n.retryAt.IsZero() && !now.Before(n.retryAt) {
			n.send()
		}
	case !n.answerAt.IsZero() && !now.Before(n.answerAt):
		n.answer(v, a, ref)
	case now.Before(n.sentAt.Add(controlstream.AckTimeout)):
	case n.tries <= controlstream.AckRetries:
		n.send()
	default:
		st.Delivery, n.sentAt, n.retryAt = fleet.DeliveryLagging, time.Time{}, time.Time{}
	}
}

// send sends the Node the assignment it is owed.
func (n *simNode) send() {
	now := n.w.now()
	n.tries++
	if n.sentAt, n.retryAt = now, (time.Time{}); n.tries == 1 || n.status.Delivery != fleet.DeliveryLagging {
		n.status.Delivery = fleet.DeliverySent
	}
	n.answerAt = now.Add(max(time.Second, n.on[n.status.Owed.Digest].delay))
}

// answer makes the Node answer what it was sent.
func (n *simNode) answer(v controlstore.View, a controlstore.Assignment, ref fleet.AssignmentRef) {
	st, now, f := &n.status, n.w.now(), n.on[ref.Digest]
	n.answerAt, n.heard = time.Time{}, true
	count := 0
	if st.Nack != nil {
		count = st.Nack.Count
	}
	switch {
	case f.gone && f.away < 0:
		n.drop(time.Time{})
		return
	case f.gone:
		n.drop(now.Add(cmp.Or(f.away, controlstream.AckTimeout/2)))
		return
	case f.silent:
		return
	case f.nack != "" && (f.times == 0 || count < f.times):
		// A failure that reproduces is not sent again, and another one after
		// a backoff, until the Node lags and beyond.
		st.Nack = &fleet.NodeNack{Assignment: ref, Code: f.nack, Deterministic: f.claims, Detail: "simulated", At: now, Count: count + 1}
		n.sentAt = time.Time{}
		if !f.claims {
			n.retryAt = now.Add(min(controlstream.RedialCap, controlstream.RedialBase<<min(count, 10)))
		}
		if st.Delivery = fleet.DeliveryPending; !f.claims && now.Sub(n.firstAt) >= lostAfter {
			st.Delivery = fleet.DeliveryLagging
		}
		return
	}
	st.Acked, st.Nack, st.Delivery, n.sentAt = ref, nil, fleet.DeliverySettled, time.Time{}
	if !n.orderedAt.IsZero() {
		st.RedeliveredAt, n.orderedAt = n.orderedAt, time.Time{}
	}
	if st.ActiveDigest != ref.Digest || n.rollout != a.RolloutID {
		n.rollout = a.RolloutID
		st.Counters = map[string]fleet.Counters{}
		n.served = now
	}
	st.ActiveDigest, st.Ready = ref.Digest, !f.unready
	sig, ok, err := fleet.SignatureOf(v, a.Environment, ref.Digest)
	if err != nil || !ok {
		n.w.t.Fatalf("Revision %s of %s has no signature: %v", ref.Digest, a.Environment, err)
	}
	st.ActiveSigningKeyID = sig.KeyID
}

// heartbeat sends what the Node counted and takes the promoted digest and
// the anchor set of the answer.
func (n *simNode) heartbeat(v controlstore.View, s *serving) {
	st, now := &n.status, n.w.now()
	n.beat, n.heard = n.beat.Add(controlstream.HeartbeatInterval), true
	st.LastSeen = now
	if !st.ActiveDigest.IsZero() {
		c := st.Counters[n.rollout]
		served := n.rps * uint64(now.Sub(n.served)/time.Second) //nolint:gosec // G115: a test's own times.
		c.Requests += served
		c.ServerErrors += served * n.on[st.ActiveDigest].errors / 1000
		st.Counters = map[string]fleet.Counters{n.rollout: c}
	}
	n.served = now
	if a, ok := v.AnchorSet(); ok && !n.stale {
		st.AnchorSetVersion = a.Version
	}
	if s.promoted && s.promotion.PromotedDigest == st.ActiveDigest && !st.ActiveDigest.IsZero() && !n.behind {
		n.w.check(v.Epoch(), s.promotion)
		st.LKGDigest, st.LKGSigningKeyID = st.ActiveDigest, st.ActiveSigningKeyID
	}
}

// open verifies the JSON form of a signed object as a Node does, against
// the online keys of the accepted anchor set, and decodes its content.
func (w *world) open(b []byte, content any) {
	w.t.Helper()
	env, err := signed.ParseEnvelope(b)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := signed.Open(env, w.trusted, content); err != nil {
		w.t.Fatalf("a Node refuses what it is sent: %v", err)
	}
}

// verify checks an assignment and its Revision's record as a Node does.
func (w *world) verify(v controlstore.View, s *serving, a controlstore.Assignment) {
	w.t.Helper()
	seen := fmt.Sprintf("%s %d %d %d %s", a.Cluster, a.Fence.Epoch, a.Fence.Seq, a.Index, w.set.Version)
	if w.verified[seen] {
		return
	}
	w.verified[seen] = true
	var got signed.Assignment
	w.open(a.Signed, &got)
	want := signed.Assignment{
		Cluster: a.Cluster, Environment: s.d.Environment, Digest: a.Digest.String(), RolloutID: a.RolloutID,
		StoreEpoch: signed.TimeOf(v.Epoch()), AssignmentSeq: a.Fence.Seq,
	}
	if !got.StoreEpoch.Equal(want.StoreEpoch.Time) {
		w.t.Errorf("assignment %d of %s is signed for epoch %s, want %s", a.Fence.Seq, a.Cluster, got.StoreEpoch, want.StoreEpoch)
	}
	if got.StoreEpoch = want.StoreEpoch; got != want {
		w.t.Errorf("assignment %d of %s signs %+v, want %+v", a.Fence.Seq, a.Cluster, got, want)
	}
	sig, ok, err := fleet.SignatureOf(v, a.Environment, a.Digest)
	if err != nil || !ok {
		w.t.Fatalf("Revision %s has no signature: %v", a.Digest, err)
	}
	raw, err := json.Marshal(sig)
	if err != nil {
		w.t.Fatal(err)
	}
	var rev signed.Revision
	w.open(raw, &rev)
	if rev.Digest != a.Digest.String() || rev.Environment != a.Environment || rev.KeyID != sig.KeyID || rev.Validate() != nil {
		w.t.Errorf("Revision %s of %s is signed as %+v", a.Digest, a.Environment, rev)
	}
}

// check verifies a promotion as a Node does.
func (w *world) check(epoch uint64, p controlstore.Promotion) {
	w.t.Helper()
	seen := fmt.Sprintf("%s promotion %d %d %s", p.Cluster, p.Fence.Epoch, p.Fence.Seq, w.set.Version)
	if w.verified[seen] {
		return
	}
	w.verified[seen] = true
	var got signed.Promotion
	w.open(p.Signed, &got)
	if got.Cluster != p.Cluster || got.PromotedDigest != p.PromotedDigest.String() || got.PromotionSeq != p.Fence.Seq || !got.StoreEpoch.Equal(signed.TimeOf(epoch).Time) {
		w.t.Errorf("promotion %d of %s signs %+v", p.Fence.Seq, p.Cluster, got)
	}
}

// elect ends the leader's term and starts the next one's on another
// replica, which hears of every Node anew.
func (w *world) elect() {
	w.t.Helper()
	if w.term != nil {
		w.term.End()
		w.live.disturb(w.now())
		for _, n := range w.nodes {
			n.heard = false
			w.live.forget(n.status.NodeID)
		}
	}
	w.terms++
	o := Options{
		Store: w.store, Keys: w.custody, Live: w.live, Compiler: w.compiler, Replica: fmt.Sprintf("cp-%d", w.terms),
		Clock: w.clk, Entropy: w.entropy,
	}
	if w.options != nil {
		w.options(&o)
	}
	e, err := New(o)
	if err != nil {
		w.t.Fatal(err)
	}
	if w.query != nil {
		e.query = w.query
	}
	w.e, w.term = e, e.Begin()
}

// tick moves time by one step: the Nodes answer, then the leader works. A
// leader that died in its pass gives way to the next.
func (w *world) tick() {
	w.t.Helper()
	w.clk.Advance(w.every)
	w.servers()
	if w.term == nil {
		w.elect()
	}
	w.term.Pass(w.t.Context())
	if w.store.died {
		w.store.died = false
		w.elect()
	}
}

// pass lets time pass.
func (w *world) pass(d time.Duration) {
	w.t.Helper()
	for end := w.now().Add(d); w.now().Before(end); {
		w.tick()
	}
}

// until lets time pass until something holds, at most limit, and returns
// how long that took.
func (w *world) until(what string, limit time.Duration, holds func() bool) time.Duration {
	w.t.Helper()
	from := w.now()
	for !holds() {
		if w.now().Sub(from) >= limit {
			w.t.Fatalf("after %s: not %s\n%s", limit, what, w.describe())
		}
		w.tick()
	}
	return w.now().Sub(from)
}

// describe writes what the Clusters are doing, for a failure.
func (w *world) describe() string {
	var b strings.Builder
	w.view(func(v controlstore.View) {
		all, _ := fleet.List[fleet.Rollout](v, fleet.BucketRollouts, "")
		for _, r := range all {
			fmt.Fprintf(&b, "rollout %s %s: %s, batch %d of %d, %d members, %s %s\n", r.Cluster, r.ID, r.State, r.Dispatched, r.Batches, r.Members, r.Code, r.Reason)
		}
		ps, _ := fleet.List[fleet.Promotion](v, fleet.BucketPromotions, "")
		for _, p := range ps {
			fmt.Fprintf(&b, "promotion %s %s: %s, %s\n", p.Environment, p.ID, p.State, p.Reason)
		}
	})
	if notes := w.e.notes.Load(); notes != nil {
		for _, id := range slices.Sorted(maps.Keys(*notes)) {
			fmt.Fprintf(&b, "waiting %s: %s %s\n", id, (*notes)[id].Code, (*notes)[id].Waiting)
		}
	}
	return b.String()
}

// rollouts returns a Cluster's Rollouts, newest first.
func (w *world) rollouts(cluster string) []fleet.Rollout {
	w.t.Helper()
	var out []fleet.Rollout
	var err error
	w.view(func(v controlstore.View) { out, err = fleet.Rollouts(v, cluster) })
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// last returns a Cluster's newest Rollout, the zero one without any.
func (w *world) last(cluster string) fleet.Rollout {
	w.t.Helper()
	if all := w.rollouts(cluster); len(all) > 0 {
		return all[0]
	}
	return fleet.Rollout{}
}

// is returns a condition: the Cluster's newest Rollout delivers d and is in
// a state.
func (w *world) is(cluster string, d controlstore.Digest, state fleet.RolloutState) func() bool {
	return func() bool {
		r := w.last(cluster)
		return r.Digest == d && r.State == state
	}
}

// promotions returns an Environment's promotions, oldest first.
func (w *world) promotions(env string) []fleet.Promotion {
	w.t.Helper()
	var out []fleet.Promotion
	var err error
	w.view(func(v controlstore.View) {
		out, err = fleet.Promotions(v, func(p fleet.Promotion) bool { return p.Environment == env })
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return out
}

// moved returns a condition: the Environment's newest promotion is in a
// state.
func (w *world) moved(env string, state fleet.PromotionState) func() bool {
	return func() bool {
		all := w.promotions(env)
		return len(all) > 0 && all[len(all)-1].State == state
	}
}

// reach returns how many Nodes of its plan a Rollout delivers its Revision
// to.
func (w *world) reach(r fleet.Rollout) int {
	w.t.Helper()
	if r.Dispatched == 0 {
		return 0
	}
	o, err := w.store.Content(w.t.Context(), r.Plan)
	if err != nil {
		w.t.Fatal(err)
	}
	p, err := fleet.ParsePlan(o)
	if err != nil {
		w.t.Fatal(err)
	}
	return p.Batches[r.Dispatched-1].End
}

// promotedDigest returns a Cluster's promoted digest, zero for none.
func (w *world) promotedDigest(cluster string) controlstore.Digest {
	w.t.Helper()
	var d controlstore.Digest
	w.view(func(v controlstore.View) {
		p, _ := v.Promotion(cluster)
		d = p.PromotedDigest
	})
	return d
}

// running returns how many Nodes of a Cluster run a Revision.
func (w *world) running(cluster string, d controlstore.Digest) int {
	n := 0
	for _, node := range w.of(cluster) {
		if node.status.ActiveDigest == d {
			n++
		}
	}
	return n
}

// quarantined returns the quarantines of Cluster eu by node.id.
func (w *world) quarantined() map[string]fleet.Quarantine {
	w.t.Helper()
	out := map[string]fleet.Quarantine{}
	var all []fleet.Quarantine
	var err error
	w.view(func(v controlstore.View) {
		all, err = fleet.List[fleet.Quarantine](v, fleet.BucketQuarantine, fleet.Under("eu"))
	})
	if err != nil {
		w.t.Fatal(err)
	}
	for _, q := range all {
		out[q.NodeID] = q
	}
	return out
}

// entries returns the audit entries whose target holds text.
func (w *world) entries(text string) []audit.Entry {
	w.t.Helper()
	var out []audit.Entry
	w.view(func(v controlstore.View) {
		for _, a := range v.AuditEntries() {
			var e audit.Entry
			if err := json.Unmarshal(a.Data, &e); err != nil {
				w.t.Fatal(err)
			}
			if strings.Contains(e.Target, text) {
				out = append(out, e)
			}
		}
	})
	return out
}

// operator is a user who asks for actions.
func operator(user string) Operator {
	return Operator{User: user, Who: access.Who{Actor: audit.Actor{Kind: "user", Name: user}, Role: "operator", Source: "192.0.2.1"}}
}

// watched is the Control Store as the engine sees it. It checks every
// proposal the engine makes, and may let the leader die at one.
type watched struct {
	*controlstoretest.Store
	w *world
	// commits counts the engine's proposals. At the one numbered dies the
	// leader is lost, before it commits or, with after, once it did.
	commits, dies int
	after, died   bool
}

// errDied is what a leader that lost its leadership in a proposal sees.
var errDied = errors.New("leadership lost")

// Propose implements Store.
func (s *watched) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if s.died {
		return controlstore.Result{}, errDied
	}
	s.commits++
	dies := s.commits == s.dies
	if dies && !s.after {
		s.died = true
		return controlstore.Result{}, errDied
	}
	s.inspect(p)
	res, err := s.Store.Propose(ctx, p)
	if err != nil {
		if code := controlstore.CodeOf(err); !errors.Is(err, controlstore.ErrRejected) && code == "" {
			s.w.t.Errorf("a proposal of the engine is invalid: %v", err)
		}
		return res, err
	}
	if dies {
		s.died = true
		return controlstore.Result{}, errDied
	}
	return res, nil
}

// inspect checks what must hold of every proposal: its size, the audit
// entry of each change of state in it, and the transitions it makes.
func (s *watched) inspect(p controlstore.Proposal) {
	t := s.w.t
	t.Helper()
	data, err := controlstore.EncodeCommand(controlstore.Command{Version: controlstoretest.StoreVersion(), At: s.w.now(), Ops: p.Ops})
	if err != nil || len(data) >= controlstore.MaxEntryBytes {
		t.Errorf("a proposal of %d ops takes %d bytes: %v", len(p.Ops), len(data), err)
	}
	var said []audit.Entry
	for _, op := range p.Ops {
		if a, ok := op.(controlstore.AppendAudit); ok {
			for _, b := range a.Entries {
				var e audit.Entry
				if err := json.Unmarshal(b, &e); err != nil {
					t.Error(err)
				}
				said = append(said, e)
			}
		}
	}
	audited := func(what, action, name string) {
		t.Helper()
		if !slices.ContainsFunc(said, func(e audit.Entry) bool { return e.Action == action && strings.Contains(e.Target, name) }) {
			t.Errorf("%s of %s commits without its %s audit entry: %+v", what, name, action, said)
		}
	}
	s.w.view(func(v controlstore.View) {
		for _, op := range p.Ops {
			switch o := op.(type) {
			case controlstore.Put:
				s.written(v, o, audited)
			case controlstore.Delete:
				s.deleted(v, o, audited)
			default:
			}
		}
	})
}

// decoded returns a record's value.
func decoded[T any](t *testing.T, b []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// written checks a record the engine writes.
func (s *watched) written(v controlstore.View, o controlstore.Put, audited func(what, action, name string)) {
	t := s.w.t
	t.Helper()
	old, had := v.Record(o.Bucket, o.Key)
	switch o.Bucket {
	case fleet.BucketRollouts:
		r := decoded[fleet.Rollout](t, o.Value)
		if !had {
			audited("the start", audit.ActionRolloutChanged, r.ID)
			if a, active, err := fleet.ActiveRollout(v, r.Cluster); err != nil || (active && !r.State.Terminal()) {
				t.Errorf("rollout %s starts while %s is active in %s: %v", r.ID, a.ID, r.Cluster, err)
			}
			return
		}
		was := decoded[fleet.Rollout](t, old.Value)
		if was.State.Terminal() {
			t.Errorf("rollout %s is %s and changes again", r.ID, was.State)
		}
		if was.State != r.State {
			audited("a transition", audit.ActionRolloutChanged, r.ID)
			if !Allowed(was.State, r.State) {
				t.Errorf("rollout %s moves from %s to %s, which the state table lacks", r.ID, was.State, r.State)
			}
		}
	case fleet.BucketPromotions:
		p := decoded[fleet.Promotion](t, o.Value)
		if !had || decoded[fleet.Promotion](t, old.Value).State != p.State {
			audited("a promotion's state", audit.ActionRolloutChanged, p.ID)
		}
	case fleet.BucketQuarantine:
		audited("the quarantine", audit.ActionNodeQuarantined, decoded[fleet.Quarantine](t, o.Value).NodeID)
	case fleet.BucketRedeliveries:
		audited("the re-delivery", audit.ActionNodeRedelivered, decoded[fleet.Redelivery](t, o.Value).NodeID)
	case fleet.BucketEnvironments, fleet.BucketClusters:
		audited("a definition", audit.ActionDefinitionChanged, o.Key)
	}
}

// deleted checks a record the engine deletes.
func (s *watched) deleted(v controlstore.View, o controlstore.Delete, audited func(what, action, name string)) {
	t := s.w.t
	t.Helper()
	old, had := v.Record(o.Bucket, o.Key)
	if !had {
		return
	}
	switch o.Bucket {
	case fleet.BucketRollouts:
		if r := decoded[fleet.Rollout](t, old.Value); !r.State.Terminal() {
			audited("the end", audit.ActionRolloutChanged, r.ID)
		}
	case fleet.BucketEnvironments, fleet.BucketClusters:
		audited("a deletion", audit.ActionDefinitionChanged, o.Key)
	}
}
