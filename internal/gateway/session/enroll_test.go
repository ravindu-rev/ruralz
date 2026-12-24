// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package session

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/enrollment"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// TestFirstEnrollment: a Node without an identity enrolls, then opens its
// first stream under the identity it bought.
func TestFirstEnrollment(t *testing.T) {
	r := newRig(t)
	r.serve()
	r.run()
	st := r.attach()
	id := r.store.Current()
	if id == nil || st.Peer.NodeID != id.NodeID.String() || len(r.srv.Enrollments()) != 1 {
		t.Fatalf("the stream is of %+v after %d Enrollments, want the enrolled Node", st.Peer.Identity, len(r.srv.Enrollments()))
	}
	if r.reconnected.n.Load() != 0 || r.failed.n.Load() != 0 {
		t.Errorf("%d reconnects and %d failures, want none: no stream was tried before", r.reconnected.n.Load(), r.failed.n.Load())
	}
	r.quiet(st)
}

// TestEnrollmentIsRetried: an Enrollment that fails is tried again by the
// redial backoff, and at once after a SIGHUP; its reason is a warning once.
func TestEnrollmentIsRetried(t *testing.T) {
	r := newRig(t)
	r.srv.OnEnroll(func(*controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
		return nil, errcode.Errorf(controlstream.CodeNoLeader, "no leader")
	})
	r.serve()
	r.run()
	r.pass(500 * time.Millisecond)
	r.pass(time.Second)
	r.due(2 * time.Second)
	if n := len(r.srv.Enrollments()); n != 3 {
		t.Errorf("%d Enrollments tried, want 3", n)
	}
	if n := r.log.count("WARN", "could not enroll"); n != 1 {
		t.Errorf("%d warnings of the same reason, want 1; the log:\n%s", n, r.log)
	}
	r.srv.OnEnroll(nil)
	r.s.Reload()
	r.attach()
}

// TestEnrollmentTimesOut: an Enroll call that is not answered ends after
// 30 s, and the next one follows.
func TestEnrollmentTimesOut(t *testing.T) {
	r := newRig(t)
	calls := make(chan struct{}, 8)
	r.cfg.Enroller = enrollFunc(func(ctx context.Context) error {
		calls <- struct{}{}
		<-ctx.Done()
		return errors.New("canceled")
	})
	r.serve()
	r.run()
	get(r, "the first call", calls)
	r.pass(enrollTimeout)
	r.pass(500 * time.Millisecond)
	get(r, "the second call", calls)
	if n := r.log.count("WARN", errUnanswered.Error()); n != 1 {
		t.Errorf("%d warnings of the deadline, want 1; the log:\n%s", n, r.log)
	}
}

// TestUnusableToken: only the operator ends the wait of a Node whose token
// file is missing or whose token was spent, which is an error in its log.
func TestUnusableToken(t *testing.T) {
	r := newRig(t)
	if err := os.Remove(r.token); err != nil {
		t.Fatal(err)
	}
	r.serve()
	r.run()
	r.due(500 * time.Millisecond)
	if n := len(r.srv.Enrollments()); n != 0 {
		t.Errorf("%d Enrollments without a token", n)
	}
	r.newToken()
	r.clk.Advance(500 * time.Millisecond)
	r.attach()

	r = newRig(t)
	r.cfg.Enroller = enrollFunc(func(context.Context) error { return enrollment.ErrNoCredential })
	r.serve()
	r.run()
	r.due(500 * time.Millisecond)
	if n := r.log.count("ERROR", "could not enroll"); n != 1 {
		t.Errorf("%d errors, want 1; the log:\n%s", n, r.log)
	}
}

// TestRefusedIdentity: when Ruralz Control refuses the Node's identity with
// RZ-CP-003 the Node enrolls again in the background under a new node.id
// with the token file read again, still dialing with the identity it has,
// and moves to the new one at once.
func TestRefusedIdentity(t *testing.T) {
	r := newRig(t)
	old := r.enroll()
	r.srv.Refuse(errcode.Errorf(controlstream.CodeIdentity, "the certificate is revoked"))
	r.start()
	r.due(500 * time.Millisecond) // both the redial and the next Enrollment
	if r.store.Current() != old || len(r.srv.Enrollments()) != 1 {
		t.Fatalf("%d Enrollments with a spent token, want the first alone", len(r.srv.Enrollments()))
	}
	r.eventually("an error that names the spent token", func() bool { return r.log.count("ERROR", enrollment.ErrTokenSpent.Error()) == 1 })
	r.newToken()
	r.srv.Refuse(nil)
	r.s.Reload()
	st := r.srv.Accept(t)
	if st.Peer.NodeID == old.NodeID.String() { // the redial came first
		st = r.srv.Accept(t)
	}
	if got := r.store.Current(); st.Peer.NodeID != got.NodeID.String() || got.NodeID == old.NodeID {
		t.Errorf("the stream is of %s, want the Node's new node.id %s, not %s", st.Peer.NodeID, got.NodeID, old.NodeID)
	}
}

// TestAcceptedIdentityEndsTheWish: a Node whose identity is accepted after
// all, as once a replica caught up, does not enroll again.
func TestAcceptedIdentityEndsTheWish(t *testing.T) {
	r := newRig(t)
	id := r.enroll()
	r.srv.Refuse(errcode.Errorf(controlstream.CodeIdentity, "unknown Node"))
	r.start()
	r.eventually("the refusal", r.wants)
	r.eventually("the attempt with the spent token", func() bool { return r.log.count("ERROR", "could not enroll") == 1 })
	r.srv.Refuse(nil)
	r.s.Reload()
	st := r.attach()
	if r.wants() {
		t.Error("the Node still wants to enroll")
	}
	r.newToken()
	r.s.Reload()
	r.eventually("the Enrollment loop to look", func() bool { return len(r.s.enrollNow) == 0 })
	r.beat(st)
	if r.store.Current() != id || len(r.srv.Enrollments()) != 1 {
		t.Error("the Node enrolled again")
	}
}

// TestExpiredIdentity: a Node whose certificate expired while it was away
// enrolls again, and dials with the identity it has meanwhile, which Ruralz
// Control refuses.
func TestExpiredIdentity(t *testing.T) {
	r := newRig(t)
	r.srv.CertificateLife = time.Hour
	old := r.enroll()
	r.clk.Advance(2 * time.Hour)
	r.newToken()
	r.start()
	st := r.srv.Accept(t)
	if got := r.store.Current(); got.NodeID == old.NodeID || st.Peer.NodeID != got.NodeID.String() {
		t.Errorf("the stream is of %s, want the new node.id %s, not the expired %s", st.Peer.NodeID, got.NodeID, old.NodeID)
	}
}

// TestDeliveriesThatAskForAnEnrollment: a delivery for another Environment
// and an anchor set of a root the retained links do not reach are refused
// and make the Node enroll again; the stream stays open until the new
// identity opens the next one.
func TestDeliveriesThatAskForAnEnrollment(t *testing.T) {
	content := document("1", "orders")
	d := revision.Sum(content)
	cases := []struct {
		name string
		// send sends the message after the deployment changed.
		send   func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte
		digest string
	}{
		{"another Environment", func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
			r.srv.Environment = "prod-2"
			return st.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
		}, d.String()},
		{"a root out of reach", func(t *testing.T, r *rig, st *mockcontrol.Stream) []byte {
			r.srv.RotateRoot(t)
			r.srv.RotateRoot(t)
			r.srv.DropLinks(2)
			r.srv.Publish(t, nil)
			return st.Trust(t, r.srv.TrustUpdate(t))
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.start()
			old := r.store.Current()
			st := r.attach()
			nonce := tc.send(t, r, st)
			wantNack(t, st.Nack(t), nonce, tc.digest, "RZ-CFG-033", deterministic, "")
			r.due(500 * time.Millisecond) // the token is spent
			r.quiet(st)
			r.newToken()
			r.s.Reload()
			next := r.srv.Accept(t)
			st.Gone(t)
			if got := r.store.Current(); got.NodeID == old.NodeID || next.Peer.NodeID != got.NodeID.String() || got.Environment != r.srv.Environment {
				t.Errorf("the next stream is of %s, want a new node.id in Environment %s", next.Peer.NodeID, r.srv.Environment)
			}
			if r.failed.n.Load() != 0 {
				t.Errorf("%d failures counted for the change of identity, want none", r.failed.n.Load())
			}
			next.Heartbeat(t)
			next.Reply(t, nil, -1, 0)
			next.Snapshot(t, content, r.srv.Deliver(t, d, "", nil))
			next.Ack(t)
		})
	}
}

// TestRevokedRenewal: a renewal Ruralz Control refuses with RZ-CP-003 makes
// the Node enroll again, even while its stream lasts.
func TestRevokedRenewal(t *testing.T) {
	r := newRig(t)
	r.srv.CertificateLife = 45 * time.Second // renewed after 30 s
	r.start()
	old := r.store.Current()
	st := r.attach()
	r.pass(30 * time.Second)
	st.RenewRequest(t)
	r.newToken()
	respond(t, st, &controlv1.RenewResponse{Error: &controlv1.ErrorDetail{Code: controlstream.CodeIdentity, Detail: "revoked"}})
	next := r.srv.Accept(t)
	st.Gone(t)
	if got := r.store.Current(); got.NodeID == old.NodeID || next.Peer.NodeID != got.NodeID.String() {
		t.Errorf("the next stream is of %s, want a new node.id, not %s", next.Peer.NodeID, old.NodeID)
	}
}

// TestRefusalOfAReplacedCertificate: RZ-CP-003 on a stream opened with a
// certificate the Node renewed since says nothing about the new one: the
// Node dials at once and does not enroll.
func TestRefusalOfAReplacedCertificate(t *testing.T) {
	r := newRig(t)
	r.srv.CertificateLife = 45 * time.Second // renewed after 30 s
	r.start()
	id := r.store.Current()
	st := r.attach()
	r.pass(30 * time.Second)
	renew(t, r, st, st.RenewRequest(t))
	r.eventually("the renewal", func() bool { return r.store.Current() != id })
	st.End(errcode.Errorf(controlstream.CodeIdentity, "the certificate expired"))
	next := r.srv.Accept(t) // without the clock
	if !bytes.Equal(next.Peer.Certificate.Raw, r.store.Current().Certificate().Certificate[0]) || r.wants() {
		t.Errorf("the Node dials with another certificate, or wants to enroll: %t", r.wants())
	}
}
