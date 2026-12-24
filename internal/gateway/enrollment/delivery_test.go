// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"errors"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockcontrol"
)

// accept hands the Node a delivery and fails the test unless it accepts
// it.
func (r *rig) accept(d mockcontrol.Delivery) Delivery {
	r.t.Helper()
	got, err := r.store.Accept(d.Assignment, d.Record, d.Promotion)
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

// TestAcceptDelivery covers a delivery the Node accepts: its content, the
// saved pairs, and the date the same signed objects keep when they arrive
// again.
func TestAcceptDelivery(t *testing.T) {
	r := newRig(t)
	if _, err := r.store.Accept(signed.Envelope{}, signed.Envelope{}, nil); !errors.Is(err, ErrNoIdentity) {
		t.Errorf("Accept() before Enrollment = %v, want ErrNoIdentity", err)
	}
	r.enroll()
	promotion := r.auth.Promote(t, digest("lkg"))
	d := r.auth.Deliver(t, digest("a"), "01J9ZK3M7Q8R2T4V6X8Y0A1B2C", &promotion)
	got := r.accept(d)
	if got.Digest != digest("a") || got.Promoted != digest("lkg") || got.Assignment.RolloutID != "01J9ZK3M7Q8R2T4V6X8Y0A1B2C" || got.Assignment.AssignmentSeq != 1 {
		t.Errorf("Accept() = %+v", got)
	}
	if !got.Record.Equal(&lkg.Record{Revision: d.Record, Assignment: d.Assignment}) || !got.Record.AssignmentAcceptedAt.Equal(start()) || !got.Promotion.AcceptedAt.Equal(start()) {
		t.Errorf("record = %+v, want the signed objects accepted at %v", got.Record, start())
	}
	r.restart()
	id := r.store.Current()
	set, _ := r.auth.AnchorSet()
	if m := id.Assigned(); m == nil || m.Sequence != 1 || m.Digest != digest("a").String() || !m.StoreEpoch.Equal(set.StoreEpoch.Time) {
		t.Errorf("saved assignment = %+v", m)
	}
	if m := id.Promoted(); m == nil || m.Sequence != 1 || m.Digest != digest("lkg").String() {
		t.Errorf("saved promotion = %+v", m)
	}

	first := r.accept(d)
	r.clk.Advance(time.Hour)
	if again := r.accept(d); !again.Record.AssignmentAcceptedAt.Equal(first.Record.AssignmentAcceptedAt) || !again.Promotion.AcceptedAt.Equal(first.Promotion.AcceptedAt) {
		t.Errorf("the same signed objects are dated %v and %v, want their first date %v", again.Record.AssignmentAcceptedAt, again.Promotion.AcceptedAt, first.Record.AssignmentAcceptedAt)
	}
	if _, p, err := r.store.AcceptPromotion(promotion); err != nil || !p.AcceptedAt.Equal(first.Promotion.AcceptedAt) {
		t.Errorf("AcceptPromotion() of the same promotion = %+v, %v, want its first date", p, err)
	}
	// A re-signed one at the next sequence is a new acceptance.
	if next := r.accept(r.auth.Deliver(t, digest("a"), "", nil)); !next.Record.AssignmentAcceptedAt.Equal(r.clk.Now()) || next.Promotion != nil || !next.Promoted.IsZero() {
		t.Errorf("a re-signed delivery = %+v, want it dated now, without a promotion", next)
	}
}

// TestAcceptRefusesDelivery covers steps 3 and 4 of the validation gate:
// both signatures, the Cluster, the Environment, the digests and the
// sequences. A refusal keeps the accepted pairs.
func TestAcceptRefusesDelivery(t *testing.T) {
	sign := func(t *testing.T, r *rig, edit func(a *signed.Assignment)) signed.Envelope {
		a := r.auth.Assignment(digest("a"), "")
		edit(&a)
		return mockcontrol.Sign(t, r.auth.Signer(), a)
	}
	for name, tc := range map[string]struct {
		deliver func(t *testing.T, r *rig) mockcontrol.Delivery
		reason  error
		text    string
	}{
		"an assignment of an unknown key": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				return mockcontrol.Delivery{Assignment: mockcontrol.Sign(t, mockcontrol.NewKey(t), r.auth.Assignment(digest("a"), "")), Record: r.auth.Record(t, digest("a"))}
			}, reason: ErrSignature, text: "the assignment",
		},
		"a tampered assignment": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				d := r.auth.Deliver(t, digest("a"), "", nil)
				d.Assignment = mockcontrol.Tamper(t, d.Assignment, `"assignmentSeq":1`, `"assignmentSeq":9`)
				return d
			}, reason: ErrSignature, text: "the assignment",
		},
		"a tampered Revision record": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				d := r.auth.Deliver(t, digest("a"), "", nil)
				d.Record = mockcontrol.Tamper(t, d.Record, `"environment":"prod"`, `"environment":"prof"`)
				return d
			}, reason: ErrSignature, text: "the Revision record",
		},
		"an incomplete assignment": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				return mockcontrol.Delivery{Assignment: sign(t, r, func(a *signed.Assignment) { a.AssignmentSeq = 0 }), Record: r.auth.Record(t, digest("a"))}
			}, reason: ErrSignature, text: "assignmentSeq above 0",
		},
		"another Cluster": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				return mockcontrol.Delivery{Assignment: sign(t, r, func(a *signed.Assignment) { a.Cluster = "staging-eu" }), Record: r.auth.Record(t, digest("a"))}
			}, reason: ErrBinding, text: `Cluster "staging-eu"`,
		},
		"another Environment": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				return mockcontrol.Delivery{Assignment: sign(t, r, func(a *signed.Assignment) { a.Environment = "staging" }), Record: r.auth.Record(t, digest("a"))}
			}, reason: ErrEnvironment, text: `Environment "staging"`,
		},
		"a Revision record of another digest": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				d := r.auth.Deliver(t, digest("a"), "", nil)
				d.Record = r.auth.Record(t, digest("b"))
				return d
			}, reason: ErrBinding, text: "the Revision record is for",
		},
		"a Revision record of another Environment": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				d := r.auth.Deliver(t, digest("a"), "", nil)
				d.Record = mockcontrol.Sign(t, r.auth.Signer(), signed.Revision{
					Digest: digest("a").String(), Environment: "staging", KeyID: mockcontrol.KeyID(t, r.auth.Signer()), Time: signed.Time{Time: start()},
				})
				return d
			}, reason: ErrBinding, text: `for Environment "staging"`,
		},
		"a Revision record that names another key": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				d := r.auth.Deliver(t, digest("a"), "", nil)
				d.Record = mockcontrol.Sign(t, r.auth.Signer(), signed.Revision{
					Digest: digest("a").String(), Environment: testEnvironment, KeyID: mockcontrol.KeyID(t, mockcontrol.NewKey(t)), Time: signed.Time{Time: start()},
				})
				return d
			}, reason: ErrSignature, text: "not the key that signed it",
		},
		"a lower sequence": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				old := r.auth.Deliver(t, digest("a"), "", nil)
				r.accept(r.auth.Deliver(t, digest("b"), "", nil))
				return old
			}, reason: ErrFenced, text: "sequence 1, below 2",
		},
		"the accepted sequence for another Revision": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				r.accept(r.auth.Deliver(t, digest("b"), "", nil))
				a := r.auth.Assignment(digest("a"), "")
				a.AssignmentSeq = 1
				return mockcontrol.Delivery{Assignment: mockcontrol.Sign(t, r.auth.Signer(), a), Record: r.auth.Record(t, digest("a"))}
			}, reason: ErrBinding, text: "names " + digest("a").String(),
		},
		"a storeEpoch no anchor set opened": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				return mockcontrol.Delivery{Assignment: sign(t, r, func(a *signed.Assignment) {
					a.StoreEpoch = signed.Time{Time: a.StoreEpoch.Add(time.Hour)}
				}), Record: r.auth.Record(t, digest("a"))}
			}, reason: ErrFenced, text: "storeEpoch",
		},
		"the storeEpoch before an accepted one": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				old := r.auth.Deliver(t, digest("a"), "", nil)
				r.auth.Publish(t, mockcontrol.OpenEpoch)
				acceptTrust(t, r)
				return old
			}, reason: ErrFenced, text: "storeEpoch",
		},
		"the storeEpoch of a retired deployment": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				old := r.auth.Deliver(t, digest("a"), "", nil)
				set, _ := r.auth.AnchorSet()
				r.auth.Retire(t, set.StoreEpoch, set.ServerCAFingerprint)
				r.auth.Publish(t, mockcontrol.OpenEpoch)
				acceptTrust(t, r)
				return old
			}, reason: ErrRetired, text: "retirement record",
		},
		"a promotion of another Cluster": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				set, _ := r.auth.AnchorSet()
				p := mockcontrol.Sign(t, r.auth.Signer(), signed.Promotion{Cluster: "staging-eu", PromotedDigest: digest("a").String(), StoreEpoch: set.StoreEpoch, PromotionSeq: 1})
				return r.auth.Deliver(t, digest("a"), "", &p)
			}, reason: ErrBinding, text: "the promotion is for Cluster",
		},
		"a tampered promotion": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				p := mockcontrol.Tamper(t, r.auth.Promote(t, digest("a")), `"promotionSeq":1`, `"promotionSeq":7`)
				return r.auth.Deliver(t, digest("a"), "", &p)
			}, reason: ErrSignature, text: "the promotion",
		},
		"a lower promotion": {
			deliver: func(t *testing.T, r *rig) mockcontrol.Delivery {
				old, next := r.auth.Promote(t, digest("a")), r.auth.Promote(t, digest("b"))
				if _, _, err := r.store.AcceptPromotion(next); err != nil {
					t.Fatal(err)
				}
				if _, _, err := r.store.AcceptPromotion(old); !errors.Is(err, ErrFenced) {
					t.Errorf("AcceptPromotion() of a lower one = %v, want ErrFenced", err)
				}
				return r.auth.Deliver(t, digest("a"), "", &old)
			}, reason: ErrFenced, text: "the promotion has the sequence 1, below 2",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.enroll()
			d := tc.deliver(t, r)
			before := r.store.Current()
			_, err := r.store.Accept(d.Assignment, d.Record, d.Promotion)
			wantRefusal(t, err, tc.reason, tc.text)
			if r.store.Current() != before {
				t.Error("a refused delivery changed the accepted pairs")
			}
		})
	}
}

// TestStaleEnvironment: a stale replica's old assignment, made before the
// Cluster changed its Environment, is fenced and does not read as another
// change of the Environment.
func TestStaleEnvironment(t *testing.T) {
	r := newRig(t)
	r.enroll()
	old := r.auth.Deliver(t, digest("a"), "", nil)
	r.auth.Environment = "staging"
	r.newToken()
	r.enroll()
	r.accept(r.auth.Deliver(t, digest("b"), "", nil))
	_, err := r.store.Accept(old.Assignment, old.Record, nil)
	if !errors.Is(err, ErrFenced) || errors.Is(err, ErrEnvironment) {
		t.Errorf("Accept() = %v, want ErrFenced alone", err)
	}
}

// TestNewEpochResetsSequences: a new storeEpoch starts both sequences
// over, so one inflated by a stolen key is worth nothing.
func TestNewEpochResetsSequences(t *testing.T) {
	r := newRig(t)
	r.enroll()
	a := r.auth.Assignment(digest("a"), "")
	a.AssignmentSeq = 1 << 60
	if _, err := r.store.Accept(mockcontrol.Sign(t, r.auth.Signer(), a), r.auth.Record(t, digest("a")), nil); err != nil {
		t.Fatal(err)
	}
	r.auth.Publish(t, mockcontrol.OpenEpoch)
	acceptTrust(t, r)
	promotion := r.auth.Promote(t, digest("a"))
	if got := r.accept(r.auth.Deliver(t, digest("a"), "", &promotion)); got.Assignment.AssignmentSeq != 1 {
		t.Errorf("accepted sequence %d, want 1", got.Assignment.AssignmentSeq)
	}
}

// TestVerifyStored covers the verification of a candidate and of
// Last-Known-Good before a boot, the emergency removal's compromisedSince
// included.
func TestVerifyStored(t *testing.T) {
	// stored delivers and promotes digest a and returns its record.
	stored := func(r *rig) *lkg.Record {
		p := r.auth.Promote(r.t, digest("a"))
		d := r.accept(r.auth.Deliver(r.t, digest("a"), "", &p))
		return d.Record.WithPromotion(d.Promotion)
	}
	removed := func(r *rig, since time.Time) {
		old := r.auth.Signer()
		r.auth.SignWith(r.auth.AddKey(r.t))
		r.auth.DropKey(r.t, old, func(set *signed.AnchorSet) {
			mockcontrol.OpenEpoch(set)
			if !since.IsZero() {
				set.CompromisedSince = &signed.Time{Time: since}
			}
		})
		acceptTrust(r.t, r)
	}
	for name, tc := range map[string]struct {
		// prepare returns the record to verify, after what happened since.
		prepare func(r *rig) *lkg.Record
		// reason is why it is refused, nil when it verifies.
		reason error
		text   string
	}{
		"signed by a listed key": {prepare: stored},
		"signed by a key a rotation retired": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				removed(r, time.Time{})
				return rec
			},
		},
		"accepted before the key was compromised": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				r.clk.Advance(2 * time.Hour)
				removed(r, start().Add(time.Hour))
				return rec
			},
		},
		"accepted when the key was compromised": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				removed(r, start())
				return rec
			},
		},
		"accepted after the key was compromised": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				removed(r, start().Add(-time.Minute))
				return rec
			}, reason: ErrSignature, text: "is not trusted",
		},
		"promoted after the key was compromised": {
			prepare: func(r *rig) *lkg.Record {
				p := r.auth.Promote(r.t, digest("b"))
				d := r.accept(r.auth.Deliver(r.t, digest("a"), "", &p))
				r.clk.Advance(2 * time.Hour)
				_, promotion, err := r.store.AcceptPromotion(r.auth.Promote(r.t, digest("a")))
				if err != nil {
					r.t.Fatal(err)
				}
				removed(r, start().Add(time.Hour))
				return d.Record.WithPromotion(promotion)
			}, reason: ErrSignature, text: "the promotion",
		},
		"a later emergency covers a key a rotation retired": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				removed(r, time.Time{})
				removed(r, start().Add(-time.Minute))
				return rec
			}, reason: ErrSignature, text: "is not trusted",
		},
		"signed by a key no set listed": {
			prepare: func(r *rig) *lkg.Record {
				rec := *stored(r)
				rec.Assignment = mockcontrol.Sign(r.t, mockcontrol.NewKey(r.t), r.auth.Assignment(digest("a"), ""))
				return &rec
			}, reason: ErrSignature, text: "is not trusted",
		},
		"without a record": {
			prepare: func(*rig) *lkg.Record { return nil }, reason: ErrSignature, text: "holds no signatures",
		},
		"without a promotion": {
			prepare: func(r *rig) *lkg.Record { return stored(r).WithPromotion(nil) }, reason: ErrSignature, text: "holds no promotion",
		},
		"promoted for another Revision": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				_, p, err := r.store.AcceptPromotion(r.auth.Promote(r.t, digest("b")))
				if err != nil {
					r.t.Fatal(err)
				}
				return rec.WithPromotion(p)
			}, reason: ErrBinding, text: "the promotion is for",
		},
		"delivered for another Revision": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				return r.accept(r.auth.Deliver(r.t, digest("b"), "", nil)).Record.WithPromotion(rec.Promotion)
			}, reason: ErrBinding, text: "the assignment is for Revision",
		},
		"for the Environment the Cluster left": {
			prepare: func(r *rig) *lkg.Record {
				rec := stored(r)
				r.auth.Environment = "staging"
				r.newToken()
				r.enroll()
				return rec
			}, reason: ErrBinding, text: `Environment "prod"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.enroll()
			rec := tc.prepare(r)
			r.restart()
			a, err := r.store.VerifyStored(digest("a"), rec, true)
			if tc.reason == nil {
				if err != nil || a.Digest != digest("a").String() || a.AssignmentSeq != 1 {
					t.Errorf("VerifyStored() = %+v, %v, want its assignment", a, err)
				}
				return
			}
			wantRefusal(t, err, tc.reason, tc.text)
		})
	}
	r := newRig(t)
	_, err := r.store.VerifyStored(digest("a"), nil, false)
	wantRefusal(t, err, ErrNoIdentity, "cannot be verified")
	r.enroll()
	d := r.accept(r.auth.Deliver(t, digest("a"), "01J9ZK3M7Q8R2T4V6X8Y0A1B2C", nil))
	if a, err := r.store.VerifyStored(digest("a"), d.Record, false); err != nil || a.RolloutID != "01J9ZK3M7Q8R2T4V6X8Y0A1B2C" {
		t.Errorf("VerifyStored() of a candidate = %+v, %v, want it verified without a promotion", a, err)
	}
}

// TestVerifyStoredFollowsTheHolder: a handover's successor, which holds no
// lock, verifies the candidate its holder wrote while both run under the
// anchor set the holder accepted meanwhile, whose key signed it.
func TestVerifyStoredFollowsTheHolder(t *testing.T) {
	r := newRig(t)
	r.enroll()
	successor, err := NewStore(Config{Dir: r.dir, Lock: func() *nodedir.Lock { return nil }, Clock: r.clk})
	if err != nil {
		t.Fatal(err)
	}
	r.auth.SignWith(r.auth.AddKey(t))
	acceptTrust(t, r)
	d := r.accept(r.auth.Deliver(t, digest("a"), "", nil))
	if a, err := successor.VerifyStored(digest("a"), d.Record, false); err != nil || a.Digest != digest("a").String() {
		t.Errorf("VerifyStored = %+v, %v, want the holder's delivery verified", a, err)
	}
	if got, want := successor.Current().AnchorSetVersion(), r.store.Current().AnchorSetVersion(); got != want {
		t.Errorf("the successor's anchor set is version %d, want the holder's %d", got, want)
	}
}

// TestFormerKeysAreBounded: the newest removed keys are kept, and a key a
// set lists again is no longer one.
func TestFormerKeysAreBounded(t *testing.T) {
	r := newRig(t)
	r.enroll()
	first := r.auth.Signer()
	online, err := signed.NewOnlineKey(&first.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	for n := range maxFormerKeys + 2 {
		old := r.auth.Signer()
		r.auth.SignWith(r.auth.AddKey(t))
		r.auth.DropKey(t, old, nil)
		acceptTrust(t, r)
		if n == 0 {
			if id := r.store.Current(); len(id.former) != 1 || id.former[0].KeyID != online.KeyID {
				t.Fatalf("removed keys = %+v, want the first key", id.former)
			}
			r.auth.Publish(t, func(set *signed.AnchorSet) { set.OnlineKeys = append(set.OnlineKeys, online) })
			acceptTrust(t, r)
			if id := r.store.Current(); len(id.former) != 0 || keyOf(t, id, first) == nil {
				t.Fatalf("removed keys = %+v after a set listed the key again", id.former)
			}
			r.auth.DropKey(t, first, nil)
			acceptTrust(t, r)
		}
	}
	id := r.store.Current()
	if len(id.former) != maxFormerKeys || id.former[0].KeyID == online.KeyID {
		t.Errorf("%d removed keys, the first %s; want the newest %d", len(id.former), id.former[0].KeyID, maxFormerKeys)
	}
}
