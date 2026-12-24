// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"iter"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// applied is one Apply call.
type applied struct {
	entries []signed.Envelope
	mark    signed.Envelope
	keys    map[string]*ecdsa.PublicKey
}

// revocations is a Revocations that notes what it is given.
type revocations struct {
	calls chan applied
	// hold, when set, keeps Apply waiting until it is closed.
	hold chan struct{}

	mu     sync.Mutex
	seq    uint64
	err    error
	served [][2]string
}

func newRevocations(r *rig) *revocations {
	v := &revocations{calls: make(chan applied, 16)}
	r.cfg.Revocations = v
	return v
}

func (v *revocations) Sequence() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.seq
}

func (v *revocations) Apply(entries []signed.Envelope, mark signed.Envelope, keys map[string]*ecdsa.PublicKey) error {
	v.calls <- applied{entries, mark, maps.Clone(keys)}
	if v.hold != nil {
		<-v.hold
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.err != nil {
		return v.err
	}
	var m signed.HighWaterMark
	if err := json.Unmarshal(mark.Payload, &m); err != nil {
		return err
	}
	v.seq = m.Sequence
	return nil
}

func (v *revocations) RevokedKeysServed() iter.Seq2[string, string] {
	v.mu.Lock()
	served := v.served
	v.mu.Unlock()
	return func(yield func(string, string) bool) {
		for _, k := range served {
			if !yield(k[0], k[1]) {
				return
			}
		}
	}
}

// set changes what the implementation answers.
func (v *revocations) set(f func(v *revocations)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f(v)
}

// mark returns the high-water mark of seq, signed by key.
func mark(t *testing.T, r *rig, key *ecdsa.PrivateKey, seq uint64) signed.Envelope {
	t.Helper()
	return mockcontrol.Sign(t, key, signed.HighWaterMark{Sequence: seq, Cluster: testCluster, StoreEpoch: storeEpoch(r), IssueTime: signed.Time{Time: r.clk.Now()}})
}

// storeEpoch returns the storeEpoch the anchor set names, under which the
// leader signs.
func storeEpoch(r *rig) signed.Time {
	set, _ := r.srv.AnchorSet()
	return set.StoreEpoch
}

// revoke sends the entries with the sequences from first to last, and the
// mark of the last, and returns the update.
func revoke(t *testing.T, r *rig, st *mockcontrol.Stream, first, last uint64) *controlv1.RevocationUpdate {
	t.Helper()
	m := &controlv1.RevocationUpdate{Nonce: mockcontrol.Nonce(t)}
	for seq := first; seq <= last; seq++ {
		e := mockcontrol.Sign(t, r.srv.Signer(), signed.RevocationEntry{Cluster: testCluster, StoreEpoch: storeEpoch(r), Sequence: seq, Item: json.RawMessage(`{"type":"jti","value":"a"}`)})
		m.Entries = append(m.Entries, controlstream.Signed(e))
	}
	m.HighWaterMark = controlstream.Signed(mark(t, r, r.srv.Signer(), last))
	sendRevocations(t, st, m)
	return m
}

// sendRevocations sends a RevocationUpdate.
func sendRevocations(t *testing.T, st *mockcontrol.Stream, m *controlv1.RevocationUpdate) {
	t.Helper()
	st.Send(t, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_RevocationUpdate{RevocationUpdate: m}})
}

// wantSignedAck checks the answer to a RevocationUpdate: the nonce, and the
// Node's signature, by the key of the certificate the stream presents, over
// the nonce and the mark's sequence.
func wantSignedAck(t *testing.T, st *mockcontrol.Stream, nonce []byte, seq uint64) {
	t.Helper()
	ack := st.Ack(t)
	if string(ack.GetNonce()) != string(nonce) || ack.GetDigest() != "" || ack.GetAssignmentSeq() != 0 || ack.GetStoreEpoch() != nil {
		t.Errorf("Ack = %v, want one that names the nonce %x alone", ack, nonce)
	}
	pub, err := signed.ParsePublicKey(st.Peer.Certificate.RawSubjectPublicKeyInfo)
	if err != nil {
		t.Fatal(err)
	}
	env, err := controlstream.Envelope(ack.GetSignature())
	if err != nil {
		t.Fatalf("the Ack's signature: %v", err)
	}
	if err := signed.Verify(env, pub); err != nil {
		t.Errorf("the Ack does not verify with the key of the stream's certificate: %v", err)
	}
	var got signed.RevocationAck
	if err := json.Unmarshal(env.Payload, &got); err != nil || string(got.Nonce) != string(nonce) || got.Sequence != seq {
		t.Errorf("the Node signed %+v (%v), want the nonce %x and the sequence %d", got, err, nonce, seq)
	}
}

// TestRevocationUpdate: an update reaches the implementation with its
// entries, its mark and the online keys of the accepted anchor set, and its
// Ack is signed; Hello and Heartbeat report the sequence that is held.
func TestRevocationUpdate(t *testing.T) {
	r := newRig(t)
	v := newRevocations(r)
	v.seq = 7
	r.start()
	st := r.srv.Accept(t)
	if h := st.Heartbeat(t); st.Hello.GetRevocationSeq() != 7 || h.GetRevocationSeq() != 7 {
		t.Errorf("Hello and Heartbeat name the sequences %d and %d, want 7", st.Hello.GetRevocationSeq(), h.GetRevocationSeq())
	}
	m := revoke(t, r, st, 8, 9)
	wantSignedAck(t, st, m.GetNonce(), 9)
	got := <-v.calls
	if len(got.entries) != 2 || string(got.entries[1].Payload) != string(m.GetEntries()[1].GetPayload()) || string(got.mark.Payload) != string(m.GetHighWaterMark().GetPayload()) {
		t.Errorf("Apply got %d entries and the mark %s, want the update's", len(got.entries), got.mark.Payload)
	}
	first := mockcontrol.KeyID(t, r.srv.Signer())
	if len(got.keys) != 1 || got.keys[first] == nil {
		t.Errorf("Apply got the keys %v, want %s", got.keys, first)
	}

	// The keys follow the accepted anchor set, and a mark alone, which
	// arrives every 10 s, is an update like any other.
	next := r.srv.AddKey(t)
	st.Trust(t, r.srv.TrustUpdate(t))
	st.Ack(t)
	r.srv.SignWith(next)
	m = &controlv1.RevocationUpdate{Nonce: mockcontrol.Nonce(t), HighWaterMark: controlstream.Signed(mark(t, r, next, 9))}
	sendRevocations(t, st, m)
	wantSignedAck(t, st, m.GetNonce(), 9)
	got = <-v.calls
	if len(got.entries) != 0 || len(got.keys) != 2 || got.keys[mockcontrol.KeyID(t, next)] == nil {
		t.Errorf("Apply got %d entries and the keys %v, want none and the new key too", len(got.entries), got.keys)
	}
	r.pass(controlstream.HeartbeatInterval)
	if h := st.Heartbeat(t); h.GetRevocationSeq() != 9 {
		t.Errorf("Heartbeat names the sequence %d, want 9", h.GetRevocationSeq())
	}
}

// TestRevocationAckAfterARenewal: the answers of a stream stay signed by
// the key its certificate names, whatever the Node holds since.
func TestRevocationAckAfterARenewal(t *testing.T) {
	r := newRig(t)
	newRevocations(r)
	r.srv.CertificateLife = 45 * time.Second // renewed after 30 s
	id := r.enroll()
	r.start()
	st := r.attach()
	r.pass(30 * time.Second)
	renew(t, r, st, st.RenewRequest(t))
	r.eventually("the renewal", func() bool { return r.store.Current() != id })
	m := revoke(t, r, st, 1, 1)
	wantSignedAck(t, st, m.GetNonce(), 1)
}

// TestRefusedRevocationUpdates: an update the Node cannot verify, save or
// enforce has no answer, so Ruralz Control sends it again; the reason is
// logged, and the next one is taken.
func TestRefusedRevocationUpdates(t *testing.T) {
	broken := func(t *testing.T, m *controlv1.Signed) *controlv1.Signed {
		t.Helper()
		env, err := controlstream.Envelope(m)
		if err != nil {
			t.Fatal(err)
		}
		return controlstream.Signed(mockcontrol.Tamper(t, env, `"sequence":1`, `"sequence":2`))
	}
	cases := []struct {
		name string
		edit func(t *testing.T, r *rig, v *revocations, m *controlv1.RevocationUpdate)
		// calls is how often Apply is asked.
		calls int
		text  string
	}{
		{"the implementation refuses it", func(_ *testing.T, _ *rig, v *revocations, _ *controlv1.RevocationUpdate) {
			v.set(func(v *revocations) { v.err = errors.New("the disk is full") })
		}, 1, "the disk is full"},
		{"a tampered mark", func(t *testing.T, _ *rig, _ *revocations, m *controlv1.RevocationUpdate) {
			m.HighWaterMark = broken(t, m.GetHighWaterMark())
		}, 0, "the high-water mark"},
		{"a mark of another key", func(t *testing.T, r *rig, _ *revocations, m *controlv1.RevocationUpdate) {
			m.HighWaterMark = controlstream.Signed(mark(t, r, mockcontrol.NewKey(t), 1))
		}, 0, "the high-water mark"},
		{"a mark of another Cluster", func(t *testing.T, r *rig, _ *revocations, m *controlv1.RevocationUpdate) {
			other := signed.HighWaterMark{Sequence: 1, Cluster: "prod-us-east", StoreEpoch: storeEpoch(r), IssueTime: signed.Time{Time: r.clk.Now()}}
			m.HighWaterMark = controlstream.Signed(mockcontrol.Sign(t, r.srv.Signer(), other))
		}, 0, "it is of the Cluster prod-us-east"},
		{"no mark", func(_ *testing.T, _ *rig, _ *revocations, m *controlv1.RevocationUpdate) { m.HighWaterMark = nil }, 0, "the high-water mark"},
		{"a malformed entry", func(_ *testing.T, _ *rig, _ *revocations, m *controlv1.RevocationUpdate) {
			m.Entries[0] = &controlv1.Signed{}
		}, 0, "the entries"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			v := newRevocations(r)
			r.start()
			st := r.attach()
			m := &controlv1.RevocationUpdate{Nonce: mockcontrol.Nonce(t)}
			e := mockcontrol.Sign(t, r.srv.Signer(), signed.RevocationEntry{Cluster: testCluster, StoreEpoch: storeEpoch(r), Sequence: 1, Item: json.RawMessage(`{}`)})
			m.Entries = []*controlv1.Signed{controlstream.Signed(e)}
			m.HighWaterMark = controlstream.Signed(mark(t, r, r.srv.Signer(), 1))
			tc.edit(t, r, v, m)
			sendRevocations(t, st, m)
			r.eventually("the reason in the log", func() bool { return r.log.count("WARN", "a RevocationUpdate is not acknowledged") == 1 })
			if r.log.count("WARN", tc.text) != 1 || len(v.calls) != tc.calls {
				t.Errorf("Apply was asked %d times, want %d, and the reason names %q; the log:\n%s", len(v.calls), tc.calls, tc.text, r.log)
			}
			v.set(func(v *revocations) { v.err = nil })
			again := revoke(t, r, st, 1, 1)
			wantSignedAck(t, st, again.GetNonce(), 1) // the first answer
		})
	}
}

// TestRevocationsWithoutAnImplementation: a Node that enforces none
// acknowledges none and reports the sequence 0.
func TestRevocationsWithoutAnImplementation(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.srv.Accept(t)
	h := st.Heartbeat(t)
	if st.Hello.GetRevocationSeq() != 0 || h.GetRevocationSeq() != 0 || len(h.GetRevokedKeysServed()) != 0 {
		t.Errorf("Hello = %v and Heartbeat = %v, want the sequence 0 and no key", st.Hello, h)
	}
	revoke(t, r, st, 1, 2)
	r.quiet(st)
}

// TestRevocationsPassASnapshot: an update has its own window, so a Revision
// being compiled does not delay it, nor one being applied a Revision.
func TestRevocationsPassASnapshot(t *testing.T) {
	r := newRig(t)
	v := newRevocations(r)
	r.loader.hold = true
	r.start()
	st := r.attach()
	content := document("1", "orders")
	nonce := st.Snapshot(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil))
	ld := r.offer()
	m := revoke(t, r, st, 1, 1)
	wantSignedAck(t, st, m.GetNonce(), 1)
	<-v.calls

	v.hold = make(chan struct{}) // no Apply runs: the last one was answered
	m = revoke(t, r, st, 2, 2)
	<-v.calls
	r.loader.answer(ld, source.Outcome{Active: true})
	if got := st.Ack(t); string(got.GetNonce()) != string(nonce) {
		t.Errorf("the first answer is %v, want the Snapshot's", got)
	}
	close(v.hold)
	wantSignedAck(t, st, m.GetNonce(), 2)
}

// TestRevocationUpdatesAreBounded: a peer that does not wait for the
// answers loses the stream, and the next Hello names what the Node holds.
func TestRevocationUpdatesAreBounded(t *testing.T) {
	r := newRig(t)
	v := newRevocations(r)
	v.hold = make(chan struct{})
	r.start()
	st := r.attach()
	revoke(t, r, st, 1, 1)
	<-v.calls // it is being applied
	for seq := uint64(2); seq < 2+updates; seq++ {
		revoke(t, r, st, seq, seq)
	}
	st.Reply(t, nil, 1, 0)
	revoke(t, r, st, 10, 10)
	st.Gone(t)
	r.eventually("the reason in the log", func() bool { return r.log.count("WARN", "more revocation updates than answers came") == 1 })
	close(v.hold)
	r.eventually("the queued updates", func() bool { return v.Sequence() == 1+updates })
	r.pass(500 * time.Millisecond)
	if got := r.srv.Accept(t).Hello.GetRevocationSeq(); got != 1+updates {
		t.Errorf("Hello names the sequence %d, want %d", got, 1+updates)
	}
}

// TestRevocationNonce: an update whose answer could not name it ends the
// stream.
func TestRevocationNonce(t *testing.T) {
	r := newRig(t)
	v := newRevocations(r)
	r.start()
	st := r.attach()
	sendRevocations(t, st, &controlv1.RevocationUpdate{Nonce: []byte("short"), HighWaterMark: controlstream.Signed(mark(t, r, r.srv.Signer(), 1))})
	st.Gone(t)
	if len(v.calls) != 0 {
		t.Error("the update was applied")
	}
}

// TestRevokedKeysServed: a Heartbeat names the revoked IdP keys their
// issuers still serve, as many as leave room in the message.
func TestRevokedKeysServed(t *testing.T) {
	r := newRig(t)
	v := newRevocations(r)
	v.served = [][2]string{{"https://idp.example", "k1"}, {"https://idp.example", "k2"}}
	r.start()
	st := r.srv.Accept(t)
	got := st.Heartbeat(t).GetRevokedKeysServed()
	if len(got) != 2 || got[0].GetIssuer() != "https://idp.example" || got[0].GetKid() != "k1" || got[1].GetKid() != "k2" {
		t.Errorf("the keys served = %v, want k1 and k2 of https://idp.example", got)
	}
	st.Reply(t, nil, 1, 0)
	issuer := "https://" + strings.Repeat("i", 2000)
	v.set(func(v *revocations) {
		v.served = nil
		for range 2 * controlstream.MaxMessageBytes / 2000 {
			v.served = append(v.served, [2]string{issuer, "k"})
		}
	})
	r.pass(controlstream.HeartbeatInterval)
	if n := len(st.Heartbeat(t).GetRevokedKeysServed()); n < 400 || n*2000 > controlstream.MaxMessageBytes {
		t.Errorf("a Heartbeat names %d keys, want as many as fit half a message", n)
	}
}
