// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

const (
	deterministic = controlv1.NackClass_NACK_CLASS_DETERMINISTIC
	transient     = controlv1.NackClass_NACK_CLASS_TRANSIENT
)

// wantAck checks an Ack of the message with nonce that delivered digest d
// by assignment seq of the Authority's storeEpoch.
func wantAck(t *testing.T, r *rig, ack *controlv1.Ack, nonce []byte, d revision.Digest, seq uint64) {
	t.Helper()
	set, _ := r.srv.AnchorSet()
	if !bytes.Equal(ack.GetNonce(), nonce) || ack.GetDigest() != d.String() || ack.GetAssignmentSeq() != seq ||
		!ack.GetStoreEpoch().AsTime().Equal(set.StoreEpoch.Time) || ack.GetSignature() != nil {
		t.Errorf("Ack = %v, want nonce %x, digest %s, storeEpoch %v and assignmentSeq %d", ack, nonce, d, set.StoreEpoch, seq)
	}
}

// wantNack checks a Nack of the message with nonce.
func wantNack(t *testing.T, n *controlv1.Nack, nonce []byte, digest, code string, class controlv1.NackClass, detail string) {
	t.Helper()
	if !bytes.Equal(n.GetNonce(), nonce) || n.GetDigest() != digest || n.GetCode() != code || n.GetClass() != class || !strings.Contains(n.GetDetail(), detail) {
		t.Errorf("Nack = %v, want nonce %x, digest %s, %s %v and a detail naming %q", n, nonce, digest, code, class, detail)
	}
}

// same reports whether two signed objects are the same bytes.
func same(a, b signed.Envelope) bool { return reflect.DeepEqual(a, b) }

// send sends the chunks of a Snapshot.
func send(t *testing.T, st *mockcontrol.Stream, chunks ...*controlv1.Snapshot) {
	t.Helper()
	for _, c := range chunks {
		st.Send(t, &controlv1.StreamResponse{Message: &controlv1.StreamResponse_Snapshot{Snapshot: c}})
	}
}

// TestSnapshot: a Snapshot in chunks reaches the loader whole and verified,
// with what Last-Known-Good keeps beside it, and its Ack names the
// assignment.
func TestSnapshot(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	content := document("1", "orders", "users")
	d := revision.Sum(content)
	promo := r.srv.Promote(t, d)
	del := r.srv.Deliver(t, d, "rollout-1", &promo)
	chunks := mockcontrol.SnapshotChunks(t, content, del, 50)
	send(t, st, chunks...)
	ld := r.offer()
	got := ld.Delivery
	if ld.Trigger != source.TriggerDelivery || !ld.Verified || ld.Err != nil || !ld.Start.Equal(start()) {
		t.Errorf("load = %+v, want a verified delivery", ld)
	}
	if got.Digest != d || !bytes.Equal(got.Content, content) {
		t.Errorf("delivered %s with %q, want %s with %q", got.Digest, got.Content, d, content)
	}
	if a := got.Assignment; a.Digest != d.String() || a.RolloutID != "rollout-1" || a.AssignmentSeq != 1 || a.Cluster != testCluster {
		t.Errorf("assignment = %+v", a)
	}
	if rec := got.Record; !same(rec.Assignment, del.Assignment) || !same(rec.Revision, del.Record) || !rec.AssignmentAcceptedAt.Equal(start()) {
		t.Errorf("record = %+v, want the signed objects, accepted at %v", rec, start())
	}
	wantAck(t, r, st.Ack(t), chunks[0].GetNonce(), d, 1)
	if p := get(r, "a promotion", r.loader.promoted); p.digest != d || !same(p.record.Signed, promo) {
		t.Errorf("promoted %s with %+v, want %s", p.digest, p.record, d)
	}
}

// TestSnapshotRestarts: a chunk at offset 0 starts a Snapshot over whatever
// was being received, and a chunk of a Snapshot given up changes nothing.
func TestSnapshotRestarts(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	oldContent, content := document("1", "orders", "users"), document("2", "orders", "users")
	old := mockcontrol.SnapshotChunks(t, oldContent, r.srv.Deliver(t, revision.Sum(oldContent), "", nil), 50)
	next := mockcontrol.SnapshotChunks(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil), 50)
	send(t, st, old[1], old[0], old[1], next[0], old[2], next[1], old[len(old)-1])
	send(t, st, next[2:]...)
	if ld := r.offer(); ld.Delivery.Digest != revision.Sum(content) {
		t.Errorf("delivered %s, want the second Snapshot %s", ld.Delivery.Digest, revision.Sum(content))
	}
	wantAck(t, r, st.Ack(t), next[0].GetNonce(), revision.Sum(content), 2)
	r.quiet(st)
}

// TestDelta: a Delta patches the active content; one without changes, as a
// new signing key or storeEpoch sends, activates the same content with its
// new signed objects.
func TestDelta(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	base := document("1", "orders", "users")
	st.Snapshot(t, base, r.srv.Deliver(t, revision.Sum(base), "", nil))
	r.offer()
	st.Ack(t)

	next := []byte(strings.Replace(string(document("1", "orders", "billing")), "orders-1", "orders-2", 1))
	d := revision.Sum(next)
	m := mockcontrol.NewDelta(t, base, next, r.srv.Deliver(t, d, "", nil))
	if len(m.GetOps()) != 3 {
		t.Fatalf("the Delta has %d changes, want an addition, a change and a deletion", len(m.GetOps()))
	}
	nonce := st.Delta(t, m)
	if got := r.offer().Delivery; got.Digest != d || !bytes.Equal(got.Content, next) {
		t.Errorf("delivered %s with %q, want %s with %q", got.Digest, got.Content, d, next)
	}
	wantAck(t, r, st.Ack(t), nonce, d, 2)

	r.srv.SignWith(r.srv.AddKey(t))
	st.Trust(t, r.srv.TrustUpdate(t))
	st.Ack(t)
	del := r.srv.Deliver(t, d, "", nil)
	nonce = st.Delta(t, mockcontrol.NewDelta(t, next, next, del))
	if got := r.offer().Delivery; got.Digest != d || !bytes.Equal(got.Content, next) || !same(got.Record.Revision, del.Record) {
		t.Errorf("delivered %s with record %+v, want %s signed again", got.Digest, got.Record, d)
	}
	wantAck(t, r, st.Ack(t), nonce, d, 3)
}

// TestRefusedDeliveries: the Node rejects each broken delivery with the code
// and class of docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Validation gate", offers the loader nothing, and takes the correct
// delivery that follows.
func TestRefusedDeliveries(t *testing.T) {
	base, content := document("1", "orders", "users"), document("2", "orders", "users")
	d := revision.Sum(content)
	snapshot := func(t *testing.T, st *mockcontrol.Stream, content []byte, del mockcontrol.Delivery) []byte {
		return st.Snapshot(t, content, del)
	}
	cases := []struct {
		name string
		// send sends the broken delivery and returns its nonce.
		send   func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte
		digest string // of the Nack, d's when empty
		code   string
		class  controlv1.NackClass
		detail string
	}{
		{
			name: "content over the source size limit",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				c := mockcontrol.SnapshotChunks(t, content, r.srv.Deliver(t, d, "", nil), 50)
				c[0].TotalBytes = maxContent + 1
				send(t, st, c...)
				return c[0].GetNonce()
			},
			code: "RZ-CFG-001", class: deterministic, detail: "over this Node's limit of 1048576",
		},
		{
			name: "a chunk that leaves a gap",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				c := mockcontrol.SnapshotChunks(t, content, r.srv.Deliver(t, d, "", nil), 50)
				send(t, st, c[0], c[2])
				return c[0].GetNonce()
			},
			code: "RZ-CFG-027", class: transient, detail: "at offset 100 does not continue the 50 of",
		},
		{
			name: "a chunk past the announced size",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				c := mockcontrol.SnapshotChunks(t, content, r.srv.Deliver(t, d, "", nil), 50)
				c[0].TotalBytes = 60
				send(t, st, c[0], c[1])
				return c[0].GetNonce()
			},
			code: "RZ-CFG-027", class: transient, detail: "does not continue",
		},
		{
			name: "content of another digest",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				return snapshot(t, st, base, r.srv.Deliver(t, d, "", nil))
			},
			code: "RZ-CFG-027", class: transient, detail: "its content hashes to " + revision.Sum(base).String(),
		},
		{
			name: "a tampered assignment",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				del := r.srv.Deliver(t, d, "", nil)
				del.Assignment = mockcontrol.Tamper(t, del.Assignment, `"assignmentSeq":1`, `"assignmentSeq":9`)
				return snapshot(t, st, content, del)
			},
			code: "RZ-CFG-033", class: deterministic, detail: "assignment",
		},
		{
			name: "a tampered Revision record",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				del := r.srv.Deliver(t, d, "", nil)
				del.Record = mockcontrol.Tamper(t, del.Record, `"environment":"prod"`, `"environment":"prof"`)
				return snapshot(t, st, content, del)
			},
			code: "RZ-CFG-033", class: deterministic, detail: "record",
		},
		{
			name: "an assignment by a key the anchor set does not list",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				del := r.srv.Deliver(t, d, "", nil)
				del.Assignment = mockcontrol.Sign(t, mockcontrol.NewKey(t), r.srv.Assignment(d, ""))
				return snapshot(t, st, content, del)
			},
			code: "RZ-CFG-033", class: deterministic,
		},
		{
			name: "the record of another Revision",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				del := r.srv.Deliver(t, d, "", nil)
				del.Record = r.srv.Record(t, revision.Sum(base))
				return snapshot(t, st, content, del)
			},
			code: "RZ-CFG-033", class: deterministic,
		},
		{
			name: "another Cluster's assignment",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				a := r.srv.Assignment(d, "")
				a.Cluster = "prod-us-east"
				return snapshot(t, st, content, mockcontrol.Delivery{Assignment: mockcontrol.Sign(t, r.srv.Signer(), a), Record: r.srv.Record(t, d)})
			},
			code: "RZ-CFG-033", class: deterministic, detail: "prod-us-east",
		},
		{
			name: "a malformed signed object",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				c := mockcontrol.SnapshotChunks(t, content, r.srv.Deliver(t, d, "", nil), 1<<10)
				c[0].Signature = nil
				send(t, st, c...)
				return c[0].GetNonce()
			},
			code: "RZ-CFG-033", class: deterministic, detail: "the Revision record",
		},
		{
			name: "no signed assignment at all",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				c := mockcontrol.SnapshotChunks(t, content, r.srv.Deliver(t, d, "", nil), 1<<10)
				c[0].Assignment = nil
				send(t, st, c...)
				return c[0].GetNonce()
			},
			digest: "none", code: "RZ-CFG-033", class: deterministic, detail: "the assignment",
		},
		{
			name: "a promotion by another key",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				p := mockcontrol.Tamper(t, r.srv.Promote(t, d), `"promotionSeq":1`, `"promotionSeq":7`)
				return snapshot(t, st, content, r.srv.Deliver(t, d, "", &p))
			},
			code: "RZ-CFG-033", class: deterministic, detail: "promotion",
		},
		{
			name: "a Delta of another base",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				return st.Delta(t, mockcontrol.NewDelta(t, content, content, r.srv.Deliver(t, d, "", nil)))
			},
			code: "RZ-CFG-027", class: transient, detail: "the active Revision is",
		},
		{
			name: "a Delta that makes other content",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				return st.Delta(t, mockcontrol.NewDelta(t, base, document("3", "orders"), r.srv.Deliver(t, d, "", nil)))
			},
			code: "RZ-CFG-027", class: transient, detail: "hashes to",
		},
		{
			name: "a Delta that does not apply",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				m := mockcontrol.NewDelta(t, base, content, r.srv.Deliver(t, d, "", nil))
				m.Ops = append(m.Ops, m.GetOps()[0])
				return st.Delta(t, m)
			},
			code: "RZ-CFG-027", class: transient, detail: "does not apply",
		},
		{
			name: "a Delta with an empty change",
			send: func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
				m := mockcontrol.NewDelta(t, base, content, r.srv.Deliver(t, d, "", nil))
				m.Ops[0].Change = nil
				return st.Delta(t, m)
			},
			code: "RZ-CFG-027", class: transient, detail: "neither a replacement nor a deletion",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.start()
			r.loader.set(func(l *loader) { l.state.Active = revision.Revision{Digest: revision.Sum(base), Content: base} })
			st := r.attach()
			nonce := tc.send(t, r, st)
			want := d.String()
			if tc.digest != "" {
				want = ""
			}
			wantNack(t, st.Nack(t), nonce, want, tc.code, tc.class, tc.detail)
			if n := r.log.count("WARN", tc.code); n != 1 {
				t.Errorf("%d records name %s, want 1; the log:\n%s", n, tc.code, r.log)
			}
			nonce = st.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
			if ld := r.offer(); ld.Delivery.Digest != d {
				t.Errorf("the loader got %s first, want nothing of the broken delivery", ld.Delivery.Digest)
			}
			if ack := st.Ack(t); !bytes.Equal(ack.GetNonce(), nonce) {
				t.Errorf("the correct delivery was answered %v", ack)
			}
		})
	}
}

// TestFencing: the Node never goes back: an assignment below the highest it
// accepted, in the same storeEpoch or of an older one, is a transient
// RZ-CFG-033, and one of a newer storeEpoch starts over.
func TestFencing(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	one, two := document("1", "orders"), document("2", "orders")
	first := r.srv.Deliver(t, revision.Sum(one), "", nil)
	st.Snapshot(t, two, r.srv.Deliver(t, revision.Sum(two), "", nil))
	r.offer()
	st.Ack(t)
	nonce := st.Snapshot(t, one, first)
	wantNack(t, st.Nack(t), nonce, revision.Sum(one).String(), "RZ-CFG-033", transient, "the assignment has the sequence 1, below 2")

	old := r.srv.Deliver(t, revision.Sum(one), "", nil) // seq 3 of the old storeEpoch
	r.srv.Publish(t, mockcontrol.OpenEpoch)
	st.Trust(t, r.srv.TrustUpdate(t))
	st.Ack(t)
	nonce = st.Snapshot(t, one, r.srv.Deliver(t, revision.Sum(one), "", nil))
	r.offer()
	wantAck(t, r, st.Ack(t), nonce, revision.Sum(one), 1)
	nonce = st.Snapshot(t, one, old)
	wantNack(t, st.Nack(t), nonce, revision.Sum(one).String(), "RZ-CFG-033", transient, "storeEpoch")
}

// TestOutcomes: the Ack or Nack of a delivery says what the loader made of
// it, and a delivery it dropped is not answered.
func TestOutcomes(t *testing.T) {
	long := strings.Repeat("é", controlstream.MaxNackDetail)
	cases := []struct {
		name    string
		outcome source.Outcome
		class   controlv1.NackClass
		detail  string
	}{
		{"a broken Revision", source.Outcome{Code: "RZ-CFG-012", Detail: "Route shop: no Upstream"}, deterministic, "Route shop: no Upstream"},
		{"a Node-local failure", source.Outcome{Code: "RZ-CFG-026", Transient: true, Detail: "secret"}, transient, "secret"},
		{"an unsigned artifact", source.Outcome{Code: "RZ-CFG-063", Detail: "no valid signature", SignatureFailed: true}, deterministic, "no valid signature"},
		{"a detail over the limit", source.Outcome{Code: "RZ-CFG-012", Detail: long}, deterministic, strings.Repeat("é", 100)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.loader.outcome = func(*source.Delivery) source.Outcome { return tc.outcome }
			r.start()
			st := r.attach()
			content := document("1", "orders")
			nonce := st.Snapshot(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil))
			n := st.Nack(t)
			wantNack(t, n, nonce, revision.Sum(content).String(), tc.outcome.Code, tc.class, tc.detail)
			if n.GetSignatureFailed() != tc.outcome.SignatureFailed {
				t.Errorf("the Nack says that a signature failed: %v, want %v", n.GetSignatureFailed(), tc.outcome.SignatureFailed)
			}
			if len(n.GetDetail()) > controlstream.MaxNackDetail || strings.Contains(n.GetDetail(), "\ufffd") {
				t.Errorf("the detail has %d bytes, want at most %d and whole characters", len(n.GetDetail()), controlstream.MaxNackDetail)
			}
		})
	}
	t.Run("dropped", func(t *testing.T) {
		r := newRig(t)
		r.loader.outcome = func(*source.Delivery) source.Outcome { return source.Outcome{} }
		r.start()
		st := r.attach()
		content := document("1", "orders")
		st.Snapshot(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil))
		r.offer()
		r.quiet(st)
	})
}

// TestReproducedFailures: a content mismatch and a fault of the release are
// transient until the same Revision fails with the same code again, which
// Ruralz Control then quarantines; another Revision, another code or an
// activation starts over.
func TestReproducedFailures(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	one, two := document("1", "orders"), document("2", "orders")
	// deliver sends content as the Revision of digest d, and next the class
	// of the Nack that follows, zero for an Ack.
	deliver := func(content []byte, d revision.Digest) controlv1.NackClass {
		t.Helper()
		st.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
		return st.Answer(t).GetNack().GetClass()
	}
	fault := func(on bool) {
		r.loader.set(func(l *loader) {
			l.outcome = nil
			if on {
				l.outcome = func(*source.Delivery) source.Outcome {
					return source.Outcome{Code: "RZ-CFG-045", Transient: true, Detail: "fault"}
				}
			}
		})
	}
	d1, d2 := revision.Sum(one), revision.Sum(two)
	steps := []struct {
		name  string
		fault bool
		wrong bool // the content is not the digest's
		of    revision.Digest
		want  controlv1.NackClass
	}{
		{"a first mismatch", false, true, d1, transient},
		{"the same again", false, true, d1, deterministic},
		{"and again", false, true, d1, deterministic},
		{"another Revision", false, true, d2, transient},
		{"the first one after it", false, true, d1, transient},
		{"an activation", false, false, d1, 0},
		{"a mismatch after it", false, true, d1, transient},
		{"a fault", true, false, d1, transient},
		{"the same fault", true, false, d1, deterministic},
		{"a mismatch after the fault", false, true, d1, transient},
	}
	content := map[revision.Digest][]byte{d1: one, d2: two}
	for _, step := range steps {
		fault(step.fault)
		c := content[step.of]
		if step.wrong {
			c = document("9", "orders")
		}
		if got := deliver(c, step.of); got != step.want {
			t.Errorf("%s: class %v, want %v", step.name, got, step.want)
		}
	}
}

// TestLatestDeliveryWins: a delivery the worker did not take yet gives way
// to the next one, which Ruralz Control sends on a new stream.
func TestLatestDeliveryWins(t *testing.T) {
	r := newRig(t)
	r.serve()
	s := r.s
	for i := range 3 {
		s.submit(&message{nonce: []byte{byte(i)}})
	}
	s.submit(&message{nonce: []byte{9}, trust: &controlv1.TrustUpdate{}})
	if m := s.takeMessage(); m.trust == nil {
		t.Error("the worker takes a delivery before the TrustUpdate")
	}
	if m := s.takeMessage(); m == nil || m.nonce[0] != 2 {
		t.Errorf("the worker takes %v, want the latest delivery", m)
	}
	if m := s.takeMessage(); m != nil {
		t.Errorf("the worker takes %v, want nothing", m)
	}
}

// TestAnswersStayOnTheirStream: a delivery that finished after its stream
// ended is answered by the next Hello, not on the next stream.
func TestAnswersStayOnTheirStream(t *testing.T) {
	r := newRig(t)
	r.loader.hold = true
	r.start()
	st := r.attach()
	content := document("1", "orders")
	d := revision.Sum(content)
	nonce := st.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
	ld := r.offer()
	st.End(nil)
	r.pass(500 * time.Millisecond)
	st = r.srv.Accept(t)
	if h := st.Hello; h.GetActiveDigest() != "" || h.GetAssignmentSeq() != 1 || !bytes.Equal(h.GetLastNonce(), nonce) {
		t.Errorf("Hello = %v, want the accepted assignment beside no active Revision", h)
	}
	r.loader.answer(ld, source.Outcome{Active: true})
	st.Heartbeat(t)
	r.quiet(st)
	st.End(nil)
	r.pass(time.Second)
	if h := r.srv.Accept(t).Hello; h.GetActiveDigest() != d.String() || h.GetAssignmentSeq() != 1 {
		t.Errorf("Hello = %v, want the active Revision with its assignment", h)
	}
}

// TestMalformedNonce: a configuration message the Node could not answer ends
// the stream.
func TestMalformedNonce(t *testing.T) {
	content := document("1", "orders")
	for _, name := range []string{"Snapshot", "Delta", "TrustUpdate"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.start()
			st := r.attach()
			d := r.srv.Deliver(t, revision.Sum(content), "", nil)
			switch name {
			case "Snapshot":
				c := mockcontrol.SnapshotChunks(t, content, d, 1<<10)
				c[0].Nonce = []byte("short")
				send(t, st, c...)
			case "Delta":
				m := mockcontrol.NewDelta(t, content, content, d)
				m.Nonce = nil
				st.Delta(t, m)
			default:
				u := r.srv.TrustUpdate(t)
				u.Nonce = append(u.Nonce, 0)
				st.Trust(t, u)
			}
			st.Gone(t)
			st.Quiet(t)
			r.eventually("the reason in the log", func() bool { return r.log.count("WARN", "a nonce of") == 1 })
		})
	}
}

// TestTrustUpdate: an accepted TrustUpdate is acknowledged by its nonce and
// decides what the Node trusts next.
func TestTrustUpdate(t *testing.T) {
	r := newRig(t)
	r.start()
	st := r.attach()
	old := r.srv.Signer()
	r.srv.SignWith(r.srv.AddKey(t))
	nonce := st.Trust(t, r.srv.TrustUpdate(t))
	if ack := st.Ack(t); !bytes.Equal(ack.GetNonce(), nonce) || ack.GetDigest() != "" || ack.GetAssignmentSeq() != 0 || ack.GetSignature() != nil {
		t.Errorf("Ack = %v, want the nonce %x alone", ack, nonce)
	}
	content := document("1", "orders")
	st.Snapshot(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil))
	r.offer()
	st.Ack(t)
	r.srv.DropKey(t, old, nil)
	st.Trust(t, r.srv.TrustUpdate(t))
	st.Ack(t)
	r.srv.SignWith(old)
	nonce = st.Snapshot(t, content, r.srv.Deliver(t, revision.Sum(content), "", nil))
	wantNack(t, st.Nack(t), nonce, revision.Sum(content).String(), "RZ-CFG-033", deterministic, "")
	set, _ := r.srv.AnchorSet()
	st.End(nil)
	r.pass(500 * time.Millisecond)
	if v := r.srv.Accept(t).Hello.GetAnchorSetVersion(); !v.AsTime().Equal(set.Version.Time) {
		t.Errorf("the next Hello names the anchor set of %v, want %v", v.AsTime(), set.Version)
	}
}

// TestRefusedTrustUpdates: a stale anchor set is a transient RZ-CFG-033, as
// a replica that fell behind sends it, and a broken one a deterministic.
func TestRefusedTrustUpdates(t *testing.T) {
	cases := []struct {
		name   string
		update func(t *testing.T, r *rig) *controlv1.TrustUpdate
		class  controlv1.NackClass
		detail string
	}{
		{"older than the accepted set", func(t *testing.T, r *rig) *controlv1.TrustUpdate {
			u := r.srv.TrustUpdate(t)
			r.srv.Publish(t, nil)
			_, env := r.srv.AnchorSet()
			if err := r.store.AcceptTrust(env, nil, nil); err != nil {
				t.Fatal(err)
			}
			return u
		}, transient, "not newer than the accepted one"},
		{"tampered", func(t *testing.T, r *rig) *controlv1.TrustUpdate {
			r.srv.Publish(t, nil)
			u := r.srv.TrustUpdate(t)
			u.AnchorSet.Payload = append([]byte(" "), u.GetAnchorSet().GetPayload()...)
			return u
		}, deterministic, ""},
		{"without an anchor set", func(t *testing.T, r *rig) *controlv1.TrustUpdate {
			u := r.srv.TrustUpdate(t)
			u.AnchorSet = nil
			return u
		}, deterministic, "the anchor set"},
		{"with a malformed root link", func(t *testing.T, r *rig) *controlv1.TrustUpdate {
			u := r.srv.TrustUpdate(t)
			u.RootLinks = []*controlv1.Signed{{}}
			return u
		}, deterministic, "the root links"},
		{"with a malformed retirement record", func(t *testing.T, r *rig) *controlv1.TrustUpdate {
			u := r.srv.TrustUpdate(t)
			u.RetirementRecords = []*controlv1.Signed{{}}
			return u
		}, deterministic, "the retirement records"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.enroll()
			u := tc.update(t, r)
			before := r.store.Current().AnchorSetVersion()
			r.start()
			st := r.attach()
			nonce := st.Trust(t, u)
			wantNack(t, st.Nack(t), nonce, "", "RZ-CFG-033", tc.class, tc.detail)
			if got := r.store.Current().AnchorSetVersion(); got != before {
				t.Errorf("the refused update moved the anchor set from %d to %d", before, got)
			}
		})
	}
}

// TestRetiredDeployment: what a deployment that a retirement record names
// sends is not answered: the Node leaves and tries again later, when the
// deployment that replaced it may answer at the address.
func TestRetiredDeployment(t *testing.T) {
	cases := []struct {
		name string
		// send makes st, a stream of the retired deployment, send something.
		send func(t *testing.T, r *rig, st *mockcontrol.Stream)
	}{
		{"its delivery", func(t *testing.T, r *rig, st *mockcontrol.Stream) {
			content := document("1", "orders")
			late := r.srv.Deliver(t, revision.Sum(content), "", nil)
			set, _ := r.srv.AnchorSet()
			r.srv.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
			r.srv.Publish(t, mockcontrol.OpenEpoch)
			st.Trust(t, r.srv.TrustUpdate(t))
			st.Ack(t)
			st.Snapshot(t, content, late)
		}},
		{"its own retirement record", func(t *testing.T, r *rig, st *mockcontrol.Stream) {
			set, _ := r.srv.AnchorSet()
			r.srv.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
			r.srv.Publish(t, nil)
			st.Trust(t, r.srv.TrustUpdate(t))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.start()
			st := r.attach()
			tc.send(t, r, st)
			st.Gone(t)
			st.Quiet(t)
			r.eventually("the refusal in the log", func() bool { return r.log.count("ERROR", "the Node leaves a Ruralz Control deployment") == 1 })
			r.pass(500 * time.Millisecond)
			if n := len(r.srv.Accept(t).Hello.GetRetirementRecords()); n != 1 {
				t.Errorf("Hello presents %d retirement records, want the one the Node holds", n)
			}
		})
	}
}
