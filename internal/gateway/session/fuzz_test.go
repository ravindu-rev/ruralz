// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// Fuzz targets of what a Node does with each message Ruralz Control sends
// on a stream (docs/engineering/03-testing-and-quality-strategy.md
// "Fuzzing"): every message, decoded from arbitrary bytes, is answered as
// the protocol says, is ignored, or ends the stream, and what the Node
// accepted it can read again after a restart. The argument sign puts valid
// signatures on the payloads as they are, so a run also reaches what lies
// behind the signature checks. EnrollResponse, the one message that comes
// on no stream, is fuzzed in internal/gateway/enrollment.

// fuzzNode is the enrolled Node every run of a target starts from.
type fuzzNode struct {
	r *rig
	// identity is its identity.json, content its active Revision.
	identity, content []byte
}

func newFuzzNode(f *testing.F) *fuzzNode {
	f.Helper()
	r := newRig(f)
	r.enroll()
	b, err := r.dir.ReadFile(nodedir.IdentityFile, 1<<20)
	if err != nil {
		f.Fatal(err)
	}
	r.cfg.Logger = nil
	return &fuzzNode{r: r, identity: b, content: document("1", "orders", "users")}
}

// store returns the Store of a process that starts now.
func (n *fuzzNode) store(t *testing.T) *enrollment.Store {
	t.Helper()
	s, err := enrollment.NewStore(enrollment.Config{Dir: n.r.dir, Lock: func() *nodedir.Lock { return n.r.lock }, Clock: n.r.clk})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// open returns a session of the Node whose stream is open and which serves
// content, without its goroutines: a run takes their steps itself.
func (n *fuzzNode) open(t *testing.T) *stream {
	t.Helper()
	if b, err := n.r.dir.ReadFile(nodedir.IdentityFile, 1<<20); err != nil || !bytes.Equal(b, n.identity) {
		if err := n.r.lock.WriteFile(nodedir.IdentityFile, n.identity); err != nil {
			t.Fatal(err)
		}
	}
	cfg := n.r.cfg
	cfg.Store = n.store(t)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	l := newLoader()
	l.state.Active = revision.Revision{Digest: revision.Sum(n.content), Content: n.content}
	s.Attach(l)
	s.takeFirst()
	return newStream(s, cfg.Store.Current(), first, func() {})
}

// sign signs the payloads of objects with key as they are.
func sign(t *testing.T, key *ecdsa.PrivateKey, objects ...*controlv1.Signed) {
	t.Helper()
	for _, o := range objects {
		if o != nil {
			env := mockcontrol.SignPayload(t, key, o.GetPayload())
			o.KeyId, o.Signature = env.KeyID, env.Signature
		}
	}
}

// take takes one message and does everything it causes. It returns what the
// Node answers, and false once the message ended the stream.
func take(t *testing.T, st *stream, m *controlv1.StreamResponse) ([]*controlv1.StreamRequest, bool) {
	t.Helper()
	s := st.s
	err := st.take(t.Context(), m)
	for s.handleNext(t.Context()) {
		continue
	}
	for len(s.revoked) > 0 {
		_ = s.revoke(t.Context(), <-s.revoked) // an update without an answer
	}
	var out []*controlv1.StreamRequest
	for len(st.queue) > 0 {
		out = append(out, <-st.queue)
	}
	for _, a := range out {
		sendable(t, a)
	}
	id := s.cfg.Store.Current()
	sendable(t, &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Hello{Hello: s.hello(id)}})
	sendable(t, s.heartbeat(false))
	return out, err == nil && st.cause.Load() == nil
}

// sendable checks that a message can be sent.
func sendable(t *testing.T, m *controlv1.StreamRequest) {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil || len(b) > controlstream.MaxMessageBytes {
		t.Fatalf("a message of %d bytes cannot be sent (%v): %v", len(b), err, m)
	}
}

// saved checks that a restarted Node reads the identity and trust st's Node
// holds.
func (n *fuzzNode) saved(t *testing.T, st *stream) {
	t.Helper()
	have := st.s.cfg.Store.Current()
	if have == st.id {
		return
	}
	got := n.store(t).Current()
	if got == nil {
		t.Fatal("a restarted Node cannot read the identity it saved")
	}
	if got.AnchorSetVersion() != have.AnchorSetVersion() || !sameMark(got.Assigned(), have.Assigned()) || !sameMark(got.Promoted(), have.Promoted()) ||
		len(got.Retired()) != len(have.Retired()) || !bytes.Equal(got.Certificate().Certificate[0], have.Certificate().Certificate[0]) {
		t.Fatalf("a restarted Node holds %+v, want %+v", got, have)
	}
}

func sameMark(a, b *enrollment.Mark) bool {
	return a == b || a != nil && b != nil && a.Sequence == b.Sequence && a.Digest == b.Digest && a.StoreEpoch.Equal(b.StoreEpoch.Time)
}

// checkNack checks the Nack of the message with nonce: a registered code, a
// class, a digest or none, and a bounded detail.
func checkNack(t *testing.T, n *controlv1.Nack, nonce []byte) {
	t.Helper()
	_, registered := errcode.Lookup(n.GetCode())
	class := n.GetClass() == controlv1.NackClass_NACK_CLASS_TRANSIENT || n.GetClass() == controlv1.NackClass_NACK_CLASS_DETERMINISTIC
	if !bytes.Equal(n.GetNonce(), nonce) || !registered || !class || n.GetDigest() != "" && !signed.IsDigest(n.GetDigest()) ||
		n.GetDetail() == "" || len(n.GetDetail()) > controlstream.MaxNackDetail || !utf8.ValidString(n.GetDetail()) {
		t.Fatalf("Nack = %v, want one of the nonce %x with a registered code, a class and a detail", n, nonce)
	}
}

// checkDelivery checks the one answer to a whole Snapshot or Delta: an Ack
// of the Revision the Node serves since, or a Nack that left the active
// Revision alone.
func (n *fuzzNode) checkDelivery(t *testing.T, st *stream, out []*controlv1.StreamRequest, nonce []byte) {
	t.Helper()
	if len(out) != 1 {
		t.Fatalf("the Node answered a delivery %d times, want once: %v", len(out), out)
	}
	active := st.s.loader.State()
	a := out[0].GetAck()
	if a == nil {
		checkNack(t, out[0].GetNack(), nonce)
		if active.Active.Digest != revision.Sum(n.content) {
			t.Fatalf("a refused delivery changed the active Revision to %s", active.Active.Digest)
		}
		return
	}
	m := st.s.cfg.Store.Current().Assigned()
	if !bytes.Equal(a.GetNonce(), nonce) || a.GetDigest() != active.Active.Digest.String() || revision.Sum(active.Active.Content) != active.Active.Digest ||
		m == nil || m.Digest != a.GetDigest() || m.Sequence != a.GetAssignmentSeq() || !a.GetStoreEpoch().AsTime().Equal(m.StoreEpoch.Time) {
		t.Fatalf("Ack = %v, want one of the nonce %x and the active Revision %s", a, nonce, active.Active.Digest)
	}
}

// encode returns the wire form of a message.
func encode(f *testing.F, m proto.Message) []byte {
	f.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		f.Fatal(err)
	}
	return b
}

// FuzzSnapshot feeds two chunks, of one Snapshot or of two.
func FuzzSnapshot(f *testing.F) {
	n := newFuzzNode(f)
	next := document("2", "orders")
	promotion := n.r.srv.Promote(f, revision.Sum(next))
	d := n.r.srv.Deliver(f, revision.Sum(next), "rollout", &promotion)
	whole := mockcontrol.SnapshotChunks(f, next, d, controlstream.MaxChunkBytes)[0]
	parts := mockcontrol.SnapshotChunks(f, next, d, len(next)/2+1)
	first, second := encode(f, parts[0]), encode(f, parts[1])
	other := mockcontrol.SnapshotChunks(f, next[:len(next)-1], d, controlstream.MaxChunkBytes)[0]
	huge := mockcontrol.SnapshotChunks(f, next, d, controlstream.MaxChunkBytes)[0]
	huge.TotalBytes = 1 << 62
	unsigned := mockcontrol.SnapshotChunks(f, next, d, controlstream.MaxChunkBytes)[0]
	unsigned.Assignment = &controlv1.Signed{Payload: []byte(`{"digest":"` + revision.Sum(next).String() + `"}`), KeyId: "k", Signature: []byte{1}}
	for _, s := range []struct {
		first, second []byte
		sign          bool
	}{
		{encode(f, whole), nil, false},
		{first, second, false},
		{second, first, false},
		{first, first, false},
		{first, encode(f, whole), true},
		{encode(f, other), encode(f, whole), false},
		{encode(f, huge), second, false},
		{encode(f, unsigned), nil, true},
		{encode(f, unsigned), nil, false},
		{[]byte{0x0a, 0x01}, nil, false},
		{nil, nil, true},
	} {
		f.Add(s.first, s.second, s.sign)
	}
	f.Fuzz(func(t *testing.T, first, second []byte, resign bool) {
		n := *n // the first Snapshot may replace its content
		st := n.open(t)
		for _, b := range [][]byte{first, second} {
			m := new(controlv1.Snapshot)
			if proto.Unmarshal(b, m) != nil {
				return // the stream ends
			}
			if resign {
				sign(t, n.r.srv.Signer(), m.GetAssignment(), m.GetSignature(), m.GetPromotion())
			}
			before := st.snapshot
			out, open := take(t, st, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_Snapshot{Snapshot: m}})
			n.saved(t, st)
			switch {
			case !open:
				return
			case st.snapshot != nil:
				if len(out) != 0 || uint64(len(st.snapshot.content)) >= st.snapshot.total {
					t.Fatalf("the Node waits for chunks after %d of %d bytes and %d answers", len(st.snapshot.content), st.snapshot.total, len(out))
				}
			case m.GetOffset() != 0 && before == nil:
				if len(out) != 0 {
					t.Fatalf("the Node answered a chunk of a Snapshot it does not receive: %v", out)
				}
			default:
				n.checkDelivery(t, st, out, m.GetNonce())
				n.content = st.s.loader.State().Active.Content
			}
		}
	})
}

// FuzzDelta applies a Delta to the active content.
func FuzzDelta(f *testing.F) {
	n := newFuzzNode(f)
	next := document("2", "orders", "carts")
	d := n.r.srv.Deliver(f, revision.Sum(next), "", nil)
	valid := mockcontrol.NewDelta(f, n.content, next, d)
	other := mockcontrol.NewDelta(f, next, n.content, d)
	same := mockcontrol.NewDelta(f, n.content, n.content, n.r.srv.Deliver(f, revision.Sum(n.content), "", nil))
	unknown := mockcontrol.NewDelta(f, n.content, next, d)
	unknown.Ops = []*controlv1.DeltaOp{{Kind: "Upstream", Name: "orders"}}
	broken := mockcontrol.NewDelta(f, n.content, next, d)
	broken.Ops = []*controlv1.DeltaOp{{Kind: "Upstream", Name: "orders", Change: &controlv1.DeltaOp_Replace{Replace: []byte(`{"kind":`)}}}
	for _, m := range []*controlv1.Delta{valid, other, same, unknown, broken, {}} {
		f.Add(encode(f, m), false)
		f.Add(encode(f, m), true)
	}
	f.Fuzz(func(t *testing.T, data []byte, resign bool) {
		m := new(controlv1.Delta)
		if proto.Unmarshal(data, m) != nil {
			return // the stream ends
		}
		if resign {
			sign(t, n.r.srv.Signer(), m.GetAssignment(), m.GetSignature(), m.GetPromotion())
		}
		st := n.open(t)
		out, open := take(t, st, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_Delta{Delta: m}})
		n.saved(t, st)
		if open {
			n.checkDelivery(t, st, out, m.GetNonce())
		}
	})
}

// FuzzTrustUpdate applies an anchor set, root links and retirement records.
func FuzzTrustUpdate(f *testing.F) {
	n := newFuzzNode(f)
	old, _ := n.r.srv.AnchorSet()
	same := n.r.srv.TrustUpdate(f)
	n.r.srv.AddKey(f)
	added := n.r.srv.TrustUpdate(f)
	n.r.srv.RotateRoot(f)
	n.r.srv.Publish(f, mockcontrol.PluginPolicy(`{"allowUnsigned":true}`))
	rotated := n.r.srv.TrustUpdate(f)
	n.r.srv.Retire(f, old.StoreEpoch, n.r.srv.ServerCA().Fingerprint())
	retired := n.r.srv.TrustUpdate(f)
	n.r.srv.Publish(f, mockcontrol.OpenEpoch)
	epoch := n.r.srv.TrustUpdate(f)
	for _, m := range []*controlv1.TrustUpdate{same, added, rotated, retired, epoch, {}} {
		f.Add(encode(f, m), false)
		f.Add(encode(f, m), true)
	}
	f.Fuzz(func(t *testing.T, data []byte, resign bool) {
		m := new(controlv1.TrustUpdate)
		if proto.Unmarshal(data, m) != nil {
			return // the stream ends
		}
		if resign {
			sign(t, n.r.srv.Root(0), m.GetAnchorSet())
			sign(t, n.r.srv.Root(0), m.GetRootLinks()...)
			sign(t, n.r.srv.Root(0), m.GetRetirementRecords()...)
		}
		st := n.open(t)
		out, open := take(t, st, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_TrustUpdate{TrustUpdate: m}})
		n.saved(t, st)
		id := st.s.cfg.Store.Current()
		if id.AnchorSetVersion() < st.id.AnchorSetVersion() {
			t.Fatalf("the accepted anchor set went back from %d to %d", st.id.AnchorSetVersion(), id.AnchorSetVersion())
		}
		if !open {
			return
		}
		if len(out) != 1 {
			t.Fatalf("the Node answered a TrustUpdate %d times, want once: %v", len(out), out)
		}
		a := out[0].GetAck()
		if a == nil {
			checkNack(t, out[0].GetNack(), m.GetNonce())
			if id.AnchorSetVersion() != st.id.AnchorSetVersion() {
				t.Fatal("a refused TrustUpdate changed the accepted anchor set")
			}
			return
		}
		var set signed.AnchorSet
		if err := json.Unmarshal(m.GetAnchorSet().GetPayload(), &set); err != nil || !bytes.Equal(a.GetNonce(), m.GetNonce()) || !id.AnchorSet().Version.Equal(set.Version.Time) {
			t.Fatalf("Ack = %v (%v) with the anchor set %v accepted, want the nonce %x and %v", a, err, id.AnchorSet().Version, m.GetNonce(), set.Version)
		}
	})
}

// FuzzHeartbeatReply applies a promotion, a Node count and an interval.
func FuzzHeartbeatReply(f *testing.F) {
	n := newFuzzNode(f)
	counts := make([]uint32, 0, 1)
	n.r.cfg.Count = func(c uint32) { counts = append(counts, c) }
	promotion := n.r.srv.Promote(f, revision.Sum(n.content))
	three, none := uint32(3), uint32(0)
	for _, m := range []*controlv1.HeartbeatReply{
		{Promotion: controlstream.Signed(promotion), ClusterNodeCount: &three, HeartbeatInterval: durationpb.New(15 * time.Second)},
		{ClusterNodeCount: &none, HeartbeatInterval: durationpb.New(0)},
		{HeartbeatInterval: &durationpb.Duration{Seconds: 1 << 62, Nanos: -1}},
		{HeartbeatInterval: &durationpb.Duration{Seconds: -1 << 62, Nanos: 1 << 30}},
		{Promotion: &controlv1.Signed{}},
		{},
	} {
		f.Add(encode(f, m), false)
		f.Add(encode(f, m), true)
	}
	f.Fuzz(func(t *testing.T, data []byte, resign bool) {
		m := new(controlv1.HeartbeatReply)
		if proto.Unmarshal(data, m) != nil {
			return // the stream ends
		}
		if resign {
			sign(t, n.r.srv.Signer(), m.GetPromotion())
		}
		counts = counts[:0]
		st := n.open(t)
		out, open := take(t, st, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_HeartbeatReply{HeartbeatReply: m}})
		n.saved(t, st)
		if len(out) != 0 || !open {
			t.Fatalf("a HeartbeatReply is answered with %v or ends the stream: %t", out, !open)
		}
		if every := st.every(); every < minInterval || every > maxInterval {
			t.Fatalf("the heartbeat interval is %v", every)
		}
		if (m.ClusterNodeCount != nil) != (len(counts) == 1) || len(counts) == 1 && counts[0] != m.GetClusterNodeCount() {
			t.Fatalf("the counts are %v, want %v", counts, m.ClusterNodeCount)
		}
		l := st.s.loader.(*loader)
		mark := st.s.cfg.Store.Current().Promoted()
		switch len(l.promoted) {
		case 0:
			if mark != nil {
				t.Fatalf("the promotion %+v is saved and not applied", mark)
			}
		case 1:
			if p := <-l.promoted; mark == nil || p.digest.String() != mark.Digest || !bytes.Equal(p.record.Signed.Payload, m.GetPromotion().GetPayload()) {
				t.Fatalf("promoted %s with %+v, want the saved %+v", p.digest, p.record, mark)
			}
		default:
			t.Fatalf("%d promotions of one message", len(l.promoted))
		}
	})
}

// FuzzRevocationUpdate applies revocation entries and a mark.
func FuzzRevocationUpdate(f *testing.F) {
	n := newFuzzNode(f)
	v := newRevocations(n.r)
	entry := mockcontrol.Sign(f, n.r.srv.Signer(), signed.RevocationEntry{Cluster: testCluster, StoreEpoch: storeEpoch(n.r), Sequence: 1, Item: json.RawMessage(`{"type":"jti"}`)})
	hwm := mockcontrol.Sign(f, n.r.srv.Signer(), signed.HighWaterMark{Sequence: 1, Cluster: testCluster, StoreEpoch: storeEpoch(n.r), IssueTime: signed.Time{Time: start()}})
	for _, m := range []*controlv1.RevocationUpdate{
		{Nonce: mockcontrol.Nonce(f), Entries: []*controlv1.Signed{controlstream.Signed(entry)}, HighWaterMark: controlstream.Signed(hwm)},
		{Nonce: mockcontrol.Nonce(f), HighWaterMark: controlstream.Signed(hwm)},
		{Nonce: mockcontrol.Nonce(f), Entries: []*controlv1.Signed{{}}, HighWaterMark: controlstream.Signed(hwm)},
		{Nonce: mockcontrol.Nonce(f), HighWaterMark: controlstream.Signed(entry)},
		{},
	} {
		f.Add(encode(f, m), false, false)
		f.Add(encode(f, m), true, false)
		f.Add(encode(f, m), true, true)
	}
	f.Fuzz(func(t *testing.T, data []byte, resign, refuse bool) {
		m := new(controlv1.RevocationUpdate)
		if proto.Unmarshal(data, m) != nil {
			return // the stream ends
		}
		if resign {
			sign(t, n.r.srv.Signer(), append(m.GetEntries(), m.GetHighWaterMark())...)
		}
		v.set(func(v *revocations) {
			v.seq, v.err = 0, nil
			if refuse {
				v.err = errors.New("refused")
			}
		})
		st := n.open(t)
		out, open := take(t, st, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_RevocationUpdate{RevocationUpdate: m}})
		calls := len(v.calls)
		if calls == 1 {
			<-v.calls
		}
		if taken := open && calls == 1 && !refuse; len(out) == 1 != taken || calls > 1 {
			t.Fatalf("the Node answered %v after %d calls of Apply that fails: %t", out, calls, refuse)
		}
		if len(out) == 0 {
			return
		}
		env, err := controlstream.Envelope(out[0].GetAck().GetSignature())
		if err != nil {
			t.Fatal(err)
		}
		pub, err := signed.ParsePublicKey(st.id.Certificate().Leaf.RawSubjectPublicKeyInfo)
		if err != nil {
			t.Fatal(err)
		}
		var ack signed.RevocationAck
		if err := signed.Verify(env, pub); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(env.Payload, &ack); err != nil || !bytes.Equal(ack.Nonce, m.GetNonce()) || ack.Sequence != v.Sequence() {
			t.Fatalf("the Node signed %+v (%v), want the nonce %x and the sequence %d", ack, err, m.GetNonce(), v.Sequence())
		}
	})
}

// FuzzRenewResponse answers a RenewRequest; certify puts a certificate for
// the request at the front of the chain.
func FuzzRenewResponse(f *testing.F) {
	n := newFuzzNode(f)
	have := n.r.store.Current()
	for _, m := range []*controlv1.RenewResponse{
		{CertificateChain: have.Certificate().Certificate},
		{CertificateChain: [][]byte{nil, n.r.srv.NodeCA().Certificate.Raw}},
		{CertificateChain: [][]byte{nil, []byte("no certificate")}},
		{CertificateChain: bytes.SplitAfter(bytes.Repeat([]byte("a"), 100), []byte("a"))},
		{Error: &controlv1.ErrorDetail{Code: "RZ-CP-004", Detail: "no leader"}},
		{Error: &controlv1.ErrorDetail{Code: controlstream.CodeIdentity}, CertificateChain: have.Certificate().Certificate},
		{},
	} {
		f.Add(encode(f, m), false)
		f.Add(encode(f, m), true)
	}
	f.Fuzz(func(t *testing.T, data []byte, certify bool) {
		m := new(controlv1.RenewResponse)
		if proto.Unmarshal(data, m) != nil {
			return // the stream ends
		}
		st := n.open(t)
		r := newRenewal(st)
		defer r.timer.Stop()
		cs := newFakeStream()
		if err := r.due(t.Context(), cs); err != nil {
			t.Fatal(err)
		}
		csr := (<-cs.sent).GetRenewRequest().GetCsr()
		if certify && len(m.GetCertificateChain()) > 0 {
			chain, err := n.r.srv.Certify(csr, nodecert.Identity{Cluster: testCluster, NodeID: st.id.NodeID.String()})
			if err != nil {
				t.Fatal(err)
			}
			m.CertificateChain[0] = chain[0]
		}
		if out, open := take(t, st, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_RenewResponse{RenewResponse: m}}); len(out) != 0 || !open {
			t.Fatalf("a RenewResponse is answered with %v or ends the stream: %t", out, !open)
		}
		r.answered(t.Context(), <-st.renewed)
		n.saved(t, st)
		id := st.s.cfg.Store.Current()
		if m.GetError() != nil && (id != st.id || r.pending != nil) {
			t.Fatal("a refusal changed the certificate, or the Node waits on")
		}
		if id != st.id && (!certify || r.pending != nil || id.NodeID != st.id.NodeID || !bytes.Equal(id.Certificate().Certificate[0], m.GetCertificateChain()[0])) {
			t.Fatal("the Node took a certificate that is not the answer to its request")
		}
		if st.s.want != wantNone && m.GetError().GetCode() != controlstream.CodeIdentity {
			t.Fatal("the Node enrolls again without RZ-CP-003")
		}
	})
}

// FuzzReconnect waits before the next dial.
func FuzzReconnect(f *testing.F) {
	n := newFuzzNode(f)
	for _, m := range []*controlv1.Reconnect{
		{RetryAfter: durationpb.New(10 * time.Second), Reason: controlv1.ReconnectReason_RECONNECT_REASON_DRAIN},
		{RetryAfter: &durationpb.Duration{Seconds: 1 << 62, Nanos: 1 << 30}, Reason: 99},
		{RetryAfter: &durationpb.Duration{Seconds: -1 << 62, Nanos: -1 << 30}, Reason: -1},
		{},
	} {
		f.Add(encode(f, m), int64(500))
		f.Add(encode(f, m), int64(999))
	}
	f.Fuzz(func(t *testing.T, data []byte, jitter int64) {
		m := new(controlv1.Reconnect)
		if proto.Unmarshal(data, m) != nil {
			return // the stream ends
		}
		n.r.jitter.Store(max(jitter, -jitter, 0) % 1000)
		st := n.open(t)
		b := controlstream.Backoff{Rand: st.s.cfg.Rand}
		e := ending{id: st.id, reconnect: m}
		wait := st.s.pause(&b, e)
		if after := m.GetRetryAfter().AsDuration(); wait < min(after, maxRetryAfter) || wait > 2*maxRetryAfter {
			t.Fatalf("the Node waits %v after a retry_after of %v", wait, after)
		}
		if st.s.report(t.Context(), e, ""); reconnectReason(m) == "" {
			t.Fatal("the reason has no name")
		}
	})
}
