// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package lkg

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// envelope returns a signed object of a payload; the Store never verifies
// it.
func envelope(payload, key string) signed.Envelope {
	return signed.Envelope{Payload: []byte(payload), KeyID: key, Signature: []byte("signature of " + payload)}
}

// record returns the Record of a delivery signed by key.
func record(key string) *Record {
	return &Record{Revision: envelope(`{"digest":"d"}`, key), Assignment: envelope(`{"assignmentSeq":7}`, key), AssignmentAcceptedAt: epoch()}
}

// promotion returns a promotion signed by key.
func promotion(key string) *PromotionRecord {
	return &PromotionRecord{Signed: envelope(`{"promotionSeq":3}`, key), AcceptedAt: epoch()}
}

// TestWriteDeliveredCandidate: a delivered Revision is a candidate with
// its signed objects, and never Last-Known-Good before its promotion.
func TestWriteDeliveredCandidate(t *testing.T) {
	r := newRig(t)
	good, canary := rev(`{"a":1}`), rev(`{"a":2}`)
	if err := r.s.WriteDelivered(r.lock, good, record("k1").WithPromotion(promotion("k1")), true); err != nil {
		t.Fatal(err)
	}
	if err := r.s.WriteDelivered(r.lock, canary, record("k2").WithPromotion(promotion("k1")), false); err != nil {
		t.Fatal(err)
	}
	cand, last, err := r.s.Pointers()
	if err != nil || cand != canary.Digest || last != good.Digest {
		t.Fatalf("Pointers() = %v, %v, %v, want the canary and the promoted Revision", cand.Short(), last.Short(), err)
	}
	if got, want := r.files(), []string{CandidateFile, LKGFile, ContentName(good.Digest), ContentName(canary.Digest)}; len(got) != len(want) {
		t.Errorf("files = %v, want both contents kept", got)
	}
	c, l := r.s.Records()
	if !c.Equal(record("k2")) {
		t.Errorf("candidate record = %+v, want the delivery without a promotion", c)
	}
	if !l.Equal(record("k1").WithPromotion(promotion("k1"))) || !l.Promotion.AcceptedAt.Equal(epoch()) {
		t.Errorf("Last-Known-Good record = %+v, want the delivery and its promotion", l)
	}
	e, err := r.s.LastKnownGood()
	if err != nil || e.Pointer.Delivery.SigningKeyID() != "k1" || !bytes.Equal(e.Content, good.Content) {
		t.Errorf("LastKnownGood() = %+v, %v", e, err)
	}
}

// TestUpdatePromotion: a promotion signed again for Last-Known-Good while
// the Node serves another Revision replaces the one lkg.json holds, and
// changes nothing else.
func TestUpdatePromotion(t *testing.T) {
	r := newRig(t)
	good, canary := rev(`{"a":1}`), rev(`{"a":2}`)
	if err := r.s.UpdatePromotion(r.lock, good.Digest, promotion("k2")); err != nil {
		t.Errorf("UpdatePromotion() without lkg.json = %v, want nothing written", err)
	}
	if err := r.s.WriteDelivered(r.lock, good, record("k1").WithPromotion(promotion("k1")), true); err != nil {
		t.Fatal(err)
	}
	if err := r.s.WriteDelivered(r.lock, canary, record("k2"), false); err != nil {
		t.Fatal(err)
	}
	if err := r.s.UpdatePromotion(r.lock, canary.Digest, promotion("k2")); err != nil {
		t.Errorf("UpdatePromotion() for a Revision lkg.json does not name = %v, want nothing written", err)
	}
	if _, l := r.s.Records(); !l.Equal(record("k1").WithPromotion(promotion("k1"))) {
		t.Errorf("Last-Known-Good record = %+v, want it left alone", l)
	}
	if err := r.s.UpdatePromotion(r.lock, good.Digest, promotion("k2")); err != nil {
		t.Fatal(err)
	}
	c, l := r.s.Records()
	if !l.Equal(record("k1").WithPromotion(promotion("k2"))) || !c.Equal(record("k2")) {
		t.Errorf("records = %+v and %+v, want the new promotion beside the old delivery", c, l)
	}
	if e, err := r.s.LastKnownGood(); err != nil || e.Digest != good.Digest || !bytes.Equal(e.Content, good.Content) {
		t.Errorf("LastKnownGood() = %+v, %v, want the same Revision", e, err)
	}
	if err := r.s.UpdatePromotion(nil, good.Digest, promotion("k3")); !errors.Is(err, ErrNotHolder) {
		t.Errorf("UpdatePromotion() without the lock = %v, want ErrNotHolder", err)
	}
	if err := r.s.UpdatePromotion(r.lock, good.Digest, &PromotionRecord{}); err == nil {
		t.Error("UpdatePromotion() took an empty promotion")
	}
	path := r.s.Path(LKGFile)
	if err := r.lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := r.s.UpdatePromotion(r.lock, good.Digest, promotion("k3")); !errors.Is(err, nodedir.ErrReleased) || r.s.Failing() {
		t.Errorf("UpdatePromotion() after the lock's release = %v, failing %t", err, r.s.Failing())
	}
	if _, err := os.Stat(path); err != nil {
		t.Error(err)
	}
}

// TestWriteDeliveredRefuses covers records that could not be verified when
// they are read back.
func TestWriteDeliveredRefuses(t *testing.T) {
	r := newRig(t)
	for name, tc := range map[string]struct {
		rec     *Record
		promote bool
	}{
		"no record":                    {},
		"no assignment":                {rec: &Record{Revision: envelope("{}", "k")}},
		"no Revision record":           {rec: &Record{Assignment: envelope("{}", "k")}},
		"promoted without a promotion": {rec: record("k"), promote: true},
		"an empty promotion":           {rec: record("k").WithPromotion(&PromotionRecord{}), promote: true},
		"an oversized payload":         {rec: &Record{Revision: envelope(strings.Repeat("x", MaxSigned+1), "k"), Assignment: envelope("{}", "k")}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := r.s.WriteDelivered(r.lock, rev(`{}`), tc.rec, tc.promote); err == nil {
				t.Error("WriteDelivered succeeded")
			}
			if got := r.files(); len(got) != 0 {
				t.Errorf("files = %v, want none", got)
			}
		})
	}
	if err := r.s.WriteDelivered(nil, rev(`{}`), record("k"), false); !errors.Is(err, ErrNotHolder) {
		t.Errorf("WriteDelivered without the lock: %v, want ErrNotHolder", err)
	}
}

// TestLargestRecordReadsBack: a pointer holding three signed objects at
// their size limit is still read.
func TestLargestRecordReadsBack(t *testing.T) {
	r := newRig(t)
	big := func() signed.Envelope {
		return signed.Envelope{Payload: bytes.Repeat([]byte{'x'}, MaxSigned), KeyID: "sha256:" + strings.Repeat("0", 64), Signature: bytes.Repeat([]byte{'s'}, MaxSigned)}
	}
	rec := &Record{Revision: big(), Assignment: big(), AssignmentAcceptedAt: epoch(), Promotion: &PromotionRecord{Signed: big(), AcceptedAt: epoch()}}
	if err := r.s.WriteDelivered(r.lock, rev(`{}`), rec, true); err != nil {
		t.Fatal(err)
	}
	if _, l := r.s.Records(); !l.Equal(rec) {
		t.Error("the largest record did not read back")
	}
}

// TestFileModePointerHasNoDelivery: file mode writes the same pointer as
// before Control mode, and its Records are nil.
func TestFileModePointerHasNoDelivery(t *testing.T) {
	r := newRig(t)
	if err := r.s.Write(r.lock, rev(`{}`), true); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(r.dir.Path(nodedir.LKGDir + "/" + LKGFile))
	if err != nil {
		t.Fatal(err)
	}
	var members map[string]any
	if err := json.Unmarshal(b, &members); err != nil {
		t.Fatal(err)
	}
	if _, ok := members["delivery"]; ok || len(members) != 4 {
		t.Errorf("lkg.json = %s, want the four file-mode members", b)
	}
	if c, l := r.s.Records(); c != nil || l != nil {
		t.Errorf("Records() = %v, %v, want none", c, l)
	}
	if (*Record)(nil).SigningKeyID() != "" || (*Record)(nil).WithPromotion(nil) != nil {
		t.Error("a nil Record names a key or takes a promotion")
	}
}

// TestRehash covers the hourly re-hash of the files the pointers name.
func TestRehash(t *testing.T) {
	good, canary := rev(`{"a":1}`), rev(`{"a":2}`)
	for name, tc := range map[string]struct {
		tamper func(t *testing.T, r *rig)
		want   []revision.Digest
	}{
		"both match": {tamper: func(*testing.T, *rig) {}},
		"the candidate changed": {
			tamper: func(t *testing.T, r *rig) {
				write(t, r.s.Path(ContentName(canary.Digest)), `{"a":3}`)
			}, want: []revision.Digest{canary.Digest},
		},
		"Last-Known-Good changed": {
			tamper: func(t *testing.T, r *rig) { write(t, r.s.Path(ContentName(good.Digest)), `{"a":3}`) },
			want:   []revision.Digest{good.Digest},
		},
		"both changed": {
			tamper: func(t *testing.T, r *rig) {
				write(t, r.s.Path(ContentName(good.Digest)), ``)
				write(t, r.s.Path(ContentName(canary.Digest)), ``)
			}, want: []revision.Digest{canary.Digest, good.Digest},
		},
		"the content is gone": {
			tamper: func(t *testing.T, r *rig) {
				if err := os.Remove(r.s.Path(ContentName(good.Digest))); err != nil {
					t.Fatal(err)
				}
			}, want: []revision.Digest{good.Digest},
		},
		"no pointer": {
			tamper: func(t *testing.T, r *rig) {
				for _, n := range []string{CandidateFile, LKGFile} {
					if err := os.Remove(r.s.Path(n)); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if err := r.s.Write(r.lock, good, true); err != nil {
				t.Fatal(err)
			}
			if err := r.s.WriteDelivered(r.lock, canary, record("k"), false); err != nil {
				t.Fatal(err)
			}
			tc.tamper(t, r)
			got, err := r.s.Rehash()
			if err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("Rehash() = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// write replaces a file's content.
func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
