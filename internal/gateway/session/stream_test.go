// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"crypto/ecdsa"
	"maps"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// TestHeartbeat covers what a Heartbeat reports: the Node's Revisions and
// who signed them, its schema levels, readiness and the counts of its
// Rollouts.
func TestHeartbeat(t *testing.T) {
	r := newRig(t)
	r.enroll()
	content := document("1", "orders")
	d, last := revision.Sum(content), revision.Sum(document("0", "orders"))
	serving(r, accept(t, r, d), content)
	old := r.srv.Signer()
	r.loader.set(func(l *loader) {
		l.state.LastKnownGood, l.state.LastKnownGoodRecord = last, &lkg.Record{Revision: mockcontrol.Sign(t, mockcontrol.NewKey(t), signed.Revision{Digest: last.String(), Environment: testEnvironment, KeyID: "k", Time: signed.Time{Time: start()}})}
	})
	h1, h2 := r.tracker.Handle("rollout-1"), r.tracker.Handle("rollout-2")
	r.tracker.Activate(h1)
	h1.Observe(0, 200, false)
	h1.Observe(0, 503, false)
	h1.Observe(0, 429, true)
	r.start()
	st := r.srv.Accept(t)
	h := st.Heartbeat(t) // at once after the Hello
	if h.GetActiveDigest() != d.String() || h.GetLkgDigest() != last.String() || !maps.Equal(h.GetSchemaLevels(), levels()) || !h.GetReady() || h.GetDraining() {
		t.Errorf("Heartbeat = %v, want active %s, Last-Known-Good %s and ready", h, d, last)
	}
	if h.GetActiveSigningKeyId() != mockcontrol.KeyID(t, old) || h.GetLkgSigningKeyId() == "" || h.GetLkgSigningKeyId() == h.GetActiveSigningKeyId() {
		t.Errorf("Heartbeat names the signing keys %q and %q, want %q and another", h.GetActiveSigningKeyId(), h.GetLkgSigningKeyId(), mockcontrol.KeyID(t, old))
	}
	want := map[string]*controlv1.RolloutCounters{"rollout-1": {Requests: 3, ServerErrors: 1, Rejections: 1}}
	if !maps.EqualFunc(h.GetRolloutCounters(), want, func(a, b *controlv1.RolloutCounters) bool { return proto.Equal(a, b) }) {
		t.Errorf("rollout counters = %v, want %v", h.GetRolloutCounters(), want)
	}
	st.Reply(t, nil, -1, 0)
	r.tracker.Activate(h2)
	h2.Observe(0, 200, false)
	r.ready.Store(false)
	r.pass(controlstream.HeartbeatInterval)
	h = st.Heartbeat(t)
	if h.GetReady() || h.GetDraining() || h.GetRolloutCounters()["rollout-2"].GetRequests() != 1 || h.GetRolloutCounters()["rollout-1"].GetRequests() != 3 {
		t.Errorf("Heartbeat = %v, want not ready and the counts of both Rollouts", h)
	}
}

// TestHeartbeatWithoutARevision: a Node that never activated one reports no
// digest, not the digest of nothing.
func TestHeartbeatWithoutARevision(t *testing.T) {
	r := newRig(t)
	r.start()
	if h := r.srv.Accept(t).Heartbeat(t); h.GetActiveDigest() != "" || h.GetLkgDigest() != "" || h.GetActiveSigningKeyId() != "" || len(h.GetRolloutCounters()) != 0 {
		t.Errorf("Heartbeat = %v, want no digest, key or count", h)
	}
}

// TestHeartbeatInterval: the interval Ruralz Control asks for counts from
// the last Heartbeat on, between 1 s and 5 minutes.
func TestHeartbeatInterval(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	r.clk.Advance(4 * time.Second)
	st.Reply(t, nil, -1, 10*time.Second)
	r.pass(6 * time.Second)
	st.Heartbeat(t)
	r.pass(10 * time.Second)
	st.Heartbeat(t)
	st.Reply(t, nil, -1, time.Millisecond)
	r.pass(time.Second)
	st.Heartbeat(t)
	st.Reply(t, nil, -1, time.Hour)
	r.due(controlstream.MissedHeartbeats * maxInterval) // the reader took the reply, too: the stream may be silent for as long
	r.pass(5 * time.Minute)
	st.Heartbeat(t)
	st.Send(t, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_HeartbeatReply{HeartbeatReply: &controlv1.HeartbeatReply{HeartbeatInterval: durationpb.New(-time.Second)}}})
	r.pass(time.Second)
	st.Heartbeat(t)
}

// TestNodeCount: every published count reaches the Node, a 0 included, and a
// withheld one changes nothing.
func TestNodeCount(t *testing.T) {
	r := newRig(t)
	counts := make(chan uint32, 16)
	r.cfg.Count = func(n uint32) { counts <- n }
	r.start()
	st := r.attach() // its reply withholds the count
	st.Reply(t, nil, 3, 0)
	st.Reply(t, nil, 0, 0)
	st.Reply(t, nil, -1, 0)
	st.Reply(t, nil, 4, 0)
	for _, want := range []uint32{3, 0, 4} {
		if got := get(r, "a count", counts); got != want {
			t.Errorf("count = %d, want %d", got, want)
		}
	}
}

// TestRepliesPromote: every HeartbeatReply repeats the Cluster's promotion,
// so a Node that missed one catches up; an older one of a replica that fell
// behind changes nothing, and a broken one is logged.
func TestRepliesPromote(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	d1, d2 := revision.Sum([]byte("a")), revision.Sum([]byte("b"))
	one, two := r.srv.Promote(t, d1), r.srv.Promote(t, d2)
	st.Reply(t, &one, -1, 0)
	st.Reply(t, &two, -1, 0)
	st.Reply(t, &two, -1, 0)
	for _, want := range []revision.Digest{d1, d2, d2} {
		if p := get(r, "a promotion", r.loader.promoted); p.digest != want || p.record == nil || !p.record.AcceptedAt.Equal(start()) {
			t.Errorf("promoted %s with %+v, want %s", p.digest, p.record, want)
		}
	}
	st.Reply(t, &one, -1, 0)
	broken := mockcontrol.Tamper(t, two, `"promotionSeq":2`, `"promotionSeq":3`)
	st.Reply(t, &broken, -1, 0)
	st.Send(t, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_HeartbeatReply{HeartbeatReply: &controlv1.HeartbeatReply{Promotion: &controlv1.Signed{}}}})
	r.eventually("the records", func() bool {
		return r.log.count("DEBUG", "an older promotion is ignored") == 1 && r.log.count("WARN", "the promotion of a HeartbeatReply is refused") == 1 &&
			r.log.count("WARN", "a malformed promotion") == 1
	})
	if n := len(r.loader.promoted); n != 0 {
		t.Errorf("%d of the refused promotions reached the loader", n)
	}
	st.Quiet(t)
}

// proven returns when a Node made a RenewRequest: its proof verifies with the key
// of the certificate that the stream presented, and names the request.
func proven(t *testing.T, st *mockcontrol.Stream, req *controlv1.RenewRequest) time.Time {
	t.Helper()
	env, err := controlstream.Envelope(req.GetProof())
	if err != nil {
		t.Fatalf("the proof of a renewal: %v", err)
	}
	pub, err := signed.ParsePublicKey(st.Peer.Certificate.RawSubjectPublicKeyInfo)
	if err != nil {
		t.Fatal(err)
	}
	var proof signed.RenewalProof
	if err := signed.Open(env, map[string]*ecdsa.PublicKey{env.KeyID: pub}, &proof); err != nil {
		t.Fatalf("the proof of a renewal: %v", err)
	}
	if want := signed.RenewalProofOf(req.GetCsr(), proof.Time.Time); proof.CSRDigest != want.CSRDigest {
		t.Fatalf("the proof names the request %s, want %s", proof.CSRDigest, want.CSRDigest)
	}
	return proof.Time.Time
}

// renew answers a RenewRequest as Ruralz Control does.
func renew(t *testing.T, r *rig, st *mockcontrol.Stream, req *controlv1.RenewRequest) {
	t.Helper()
	proven(t, st, req)
	chain, err := r.srv.Certify(req.GetCsr(), nodecert.Identity{Cluster: st.Peer.Cluster, NodeID: st.Peer.NodeID})
	if err != nil {
		t.Fatal(err)
	}
	respond(t, st, &controlv1.RenewResponse{CertificateChain: chain})
}

// respond sends a RenewResponse.
func respond(t *testing.T, st *mockcontrol.Stream, m *controlv1.RenewResponse) {
	t.Helper()
	st.Send(t, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_RenewResponse{RenewResponse: m}})
}

// TestRenewal: at two thirds of its lifetime the Node renews its
// certificate with a new key over the stream, which goes on, and the next
// stream presents the new one.
func TestRenewal(t *testing.T) {
	r := newRig(t)
	r.srv.CertificateLife = 90 * time.Second // renewed after 60 s
	id := r.enroll()
	r.start()
	st := r.attach()
	r.due(60 * time.Second)
	r.clk.Advance(30 * time.Second)
	st.Reply(t, nil, -1, 0)
	r.due(60 * time.Second) // the reply counts: the stream is not silent
	r.pass(30 * time.Second)
	renew(t, r, st, st.RenewRequest(t))
	r.eventually("the renewal", func() bool { return r.store.Current() != id })
	next := r.store.Current()
	if next.NodeID != id.NodeID || !next.Expires().Equal(start().Add(150*time.Second)) || next.Certificate().PrivateKey == id.Certificate().PrivateKey {
		t.Errorf("the renewed identity is %s until %v, want %s with a new key until %v", next.NodeID, next.Expires(), id.NodeID, start().Add(150*time.Second))
	}
	st.Reply(t, nil, -1, 0)
	r.due(60 * time.Second) // the next renewal
	st.End(nil)
	r.pass(500 * time.Millisecond)
	st = r.srv.Accept(t)
	if got := st.Peer.Certificate.Raw; !bytes.Equal(got, next.Certificate().Certificate[0]) {
		t.Error("the next stream does not present the renewed certificate")
	}
	if got := r.newStore().Current(); got == nil || !got.Expires().Equal(next.Expires()) {
		t.Error("the renewed certificate is not saved")
	}
}

// TestRenewalIsProven: each RenewRequest of a stream carries the Node's own
// signature over the request and the time, by the key of the certificate that the
// stream presented, also once the Node has the next one.
func TestRenewalIsProven(t *testing.T) {
	r := newRig(t)
	r.srv.CertificateLife = 90 * time.Second // renewed after 60 s
	id := r.enroll()
	r.start()
	st := r.attach()
	r.due(60 * time.Second)
	var asked []time.Time
	for range 2 {
		for range 2 {
			r.clk.Advance(20 * time.Second)
			st.Reply(t, nil, -1, 0)
			r.due(60 * time.Second) // the reply counts: the stream is not silent
		}
		r.clk.Advance(20 * time.Second)
		req := st.RenewRequest(t)
		asked = append(asked, proven(t, st, req))
		renew(t, r, st, req)
		r.eventually("the renewal", func() bool { return r.store.Current() != id })
		id = r.store.Current()
	}
	if !asked[0].Equal(start().Add(60*time.Second)) || !asked[1].Equal(start().Add(120*time.Second)) {
		t.Errorf("the requests were made at %v", asked)
	}
}

// TestRenewalIsRetried: a renewal Ruralz Control cannot answer, answers
// with something unusable or does not answer at all is asked for again.
func TestRenewalIsRetried(t *testing.T) {
	r := newRig(t)
	r.srv.CertificateLife = 90 * time.Minute // renewed after 60 minutes
	id := r.enroll()
	r.clk.Advance(time.Hour - controlstream.HeartbeatInterval)
	r.start()
	st := r.attach()
	r.pass(controlstream.HeartbeatInterval)
	first := st.RenewRequest(t)
	respond(t, st, &controlv1.RenewResponse{Error: &controlv1.ErrorDetail{Code: "RZ-CP-004", Detail: "no leader"}})
	r.pass(500 * time.Millisecond)
	second := st.RenewRequest(t)
	if bytes.Equal(first.GetCsr(), second.GetCsr()) {
		t.Error("the second request is for the key of the first")
	}
	// The answer to the first request comes late: its key is gone.
	chain, err := r.srv.Certify(first.GetCsr(), nodecert.Identity{Cluster: testCluster, NodeID: id.NodeID.String()})
	if err != nil {
		t.Fatal(err)
	}
	respond(t, st, &controlv1.RenewResponse{CertificateChain: chain})
	r.eventually("the refused answer in the log", func() bool { return r.log.count("WARN", "a RenewResponse is refused") == 1 })
	// Nothing else answers it within a minute.
	for range 3 {
		r.clk.Advance(controlstream.HeartbeatInterval)
		st.Reply(t, nil, -1, 0)
		r.due(controlstream.AckTimeout)
	}
	r.clk.Advance(controlstream.HeartbeatInterval)
	r.pass(time.Second)
	renew(t, r, st, st.RenewRequest(t))
	r.eventually("the renewal", func() bool { return r.store.Current() != id })
	if n := r.log.count("WARN", "was not renewed"); n != 2 {
		t.Errorf("%d warnings of a failed renewal, want 2; the log:\n%s", n, r.log)
	}
	if s := r.log.String(); strings.Contains(s, "RZ-CP-003") || len(r.srv.Enrollments()) != 1 {
		t.Error("the Node enrolled again because of a failed renewal")
	}
}

// TestUnaskedRenewal: an answer nobody asked for changes nothing.
func TestUnaskedRenewal(t *testing.T) {
	r := newRig(t)
	id := r.enroll()
	r.serve()
	req, err := r.store.NewRenewal()
	if err != nil {
		t.Fatal(err)
	}
	chain, err := r.srv.Certify(req.Request, nodecert.Identity{Cluster: testCluster, NodeID: id.NodeID.String()})
	if err != nil {
		t.Fatal(err)
	}
	n := newRenewal(newStream(r.s, id, first, func() {}))
	defer n.timer.Stop()
	n.answered(t.Context(), &controlv1.RenewResponse{CertificateChain: chain})
	n.answered(t.Context(), &controlv1.RenewResponse{Error: &controlv1.ErrorDetail{Code: controlstream.CodeIdentity}})
	if r.store.Current() != id || r.wants() {
		t.Error("an answer without a request changed the identity or asks for another")
	}
}
