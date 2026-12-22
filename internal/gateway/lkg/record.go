// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package lkg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// MaxSigned bounds the payload of each signed object a Record holds, so a
// pointer stays far under maxPointerBytes: a Revision record, an
// assignment and a promotion are a few hundred bytes each (target).
const MaxSigned = 16 << 10

// Record holds the signed objects that delivered a Revision to a
// Control-mode Node, as they arrived, and when the Node accepted them by
// its own clock (docs/architecture/03-data-plane.md "Last-Known-Good
// files"). The Node verifies them again before it boots the Revision, and
// refuses one whose assignment or promotion it accepted from a removed key
// after that key's compromisedSince. A Record is immutable.
type Record struct {
	// Revision is the signed Revision record.
	Revision signed.Envelope `json:"revision"`
	// Assignment is the signed assignment that named the Revision, and
	// AssignmentAcceptedAt when the Node accepted it.
	Assignment           signed.Envelope `json:"assignment"`
	AssignmentAcceptedAt time.Time       `json:"assignmentAcceptedAt"`
	// Promotion is the signed promotion that made the Revision
	// Last-Known-Good, with when the Node accepted it; nil in
	// candidate.json, whose Revision no promotion needs to name.
	Promotion *PromotionRecord `json:"promotion,omitempty"`
}

// PromotionRecord is a signed promotion and when the Node accepted it.
type PromotionRecord struct {
	Signed     signed.Envelope `json:"signed"`
	AcceptedAt time.Time       `json:"acceptedAt"`
}

// WithPromotion returns r with p as its promotion.
func (r *Record) WithPromotion(p *PromotionRecord) *Record {
	if r == nil {
		return nil
	}
	c := *r
	c.Promotion = p
	return &c
}

// SigningKeyID returns the ID of the key that signed the Revision record,
// "" for nil: what a Heartbeat reports as activeSigningKeyId and
// lkgSigningKeyId.
func (r *Record) SigningKeyID() string {
	if r == nil {
		return ""
	}
	return r.Revision.KeyID
}

// Equal reports whether r and o hold the same signed objects, whenever
// they were accepted.
func (r *Record) Equal(o *Record) bool {
	if r == nil || o == nil {
		return r == o
	}
	if !sameEnvelope(r.Revision, o.Revision) || !sameEnvelope(r.Assignment, o.Assignment) || (r.Promotion == nil) != (o.Promotion == nil) {
		return false
	}
	return r.Promotion == nil || sameEnvelope(r.Promotion.Signed, o.Promotion.Signed)
}

// sameEnvelope reports whether two signed objects are the same bytes.
func sameEnvelope(a, b signed.Envelope) bool {
	return a.KeyID == b.KeyID && bytes.Equal(a.Payload, b.Payload) && bytes.Equal(a.Signature, b.Signature)
}

// errDelivery reports an incomplete Record.
var errDelivery = errors.New("a delivery record needs its signed Revision record and assignment")

// check refuses a Record that could not be verified when it is read back.
func (r *Record) check() error {
	envs := []signed.Envelope{r.Revision, r.Assignment}
	if r.Promotion != nil {
		envs = append(envs, r.Promotion.Signed)
	}
	for _, e := range envs {
		if len(e.Payload) == 0 || len(e.Payload) > MaxSigned || e.KeyID == "" || len(e.Signature) == 0 || len(e.Signature) > MaxSigned {
			return errDelivery
		}
	}
	return nil
}

// WriteDelivered writes rev, a Revision Ruralz Control delivered, as Write
// does, with rec, the signed objects that delivered it, in the pointers:
// candidate.json always, without a promotion, and lkg.json when promote,
// which rec's Promotion then names. The signatures and the digest change
// in one rename, so no pointer ever names a Revision beside another one's
// signatures.
func (s *Store) WriteDelivered(lock *nodedir.Lock, rev revision.Revision, rec *Record, promote bool) error {
	if rec == nil {
		return fmt.Errorf("lkg: write: %w", errDelivery)
	}
	if err := rec.check(); err != nil {
		return fmt.Errorf("lkg: write: %w", err)
	}
	if promote && rec.Promotion == nil {
		return errors.New("lkg: write: a promoted Revision needs its promotion")
	}
	return s.store(lock, rev, rec, promote)
}

// UpdatePromotion replaces the promotion beside d, the Revision lkg.json
// names, with p, and changes nothing else: Ruralz Control signed it again,
// as after a key rotation, while the Node serves another Revision. A
// lkg.json that names no delivered d is left alone.
func (s *Store) UpdatePromotion(lock *nodedir.Lock, d revision.Digest, p *PromotionRecord) error {
	if lock == nil {
		return ErrNotHolder
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	have, ptr, err := s.pointer(LKGFile)
	if err != nil || have != d || ptr.Delivery == nil {
		return nil //nolint:nilerr // a pointer that cannot be read has no promotion to update; the next write replaces it.
	}
	rec := ptr.Delivery.WithPromotion(p)
	if err := rec.check(); err != nil {
		return fmt.Errorf("lkg: write: %w", err)
	}
	b, err := s.encodePointer(d, rec)
	if err != nil {
		return err
	}
	if err := lock.WriteFile(rel(LKGFile), b); err != nil {
		err = fmt.Errorf("lkg: write %s: %w", LKGFile, err)
		if !errors.Is(err, nodedir.ErrReleased) {
			s.setFailing(true)
		}
		return err
	}
	s.setFailing(false)
	return nil
}

// Rehash hashes the content files candidate.json and lkg.json name and
// returns the digests whose content no longer matches, each once: a
// Node's hourly re-hash (docs/architecture/04-control-plane-and-gitops.md
// "Drift detection"). A content file that is gone, or larger than the
// Node's limit, does not match. It runs between writes, never beside one.
func (s *Store) Rehash() (mismatched []revision.Digest, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	seen := make(map[revision.Digest]bool, 2)
	for _, n := range []string{CandidateFile, LKGFile} {
		d, _, perr := s.pointer(n)
		if perr != nil {
			if !errors.Is(perr, ErrAbsent) {
				errs = append(errs, perr)
			}
			continue
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		e, rerr := s.Revision(d)
		switch {
		case errors.Is(rerr, fs.ErrNotExist):
			mismatched = append(mismatched, d)
		case rerr != nil:
			errs = append(errs, rerr)
		case revision.Sum(e.Content) != d:
			mismatched = append(mismatched, d)
		}
	}
	return mismatched, errors.Join(errs...)
}

// Records returns the Records of candidate.json and lkg.json, each nil
// when the pointer is absent or holds none, as in file mode.
func (s *Store) Records() (candidate, lastKnownGood *Record) {
	for _, p := range []struct {
		name string
		to   **Record
	}{{CandidateFile, &candidate}, {LKGFile, &lastKnownGood}} {
		if _, ptr, err := s.pointer(p.name); err == nil {
			*p.to = ptr.Delivery
		}
	}
	return candidate, lastKnownGood
}

// encodePointer returns the JSON of a pointer with its final newline.
func (s *Store) encodePointer(d revision.Digest, rec *Record) ([]byte, error) {
	p, err := json.Marshal(Pointer{
		Format: Format, Digest: d.String(),
		WrittenAt: s.clk.Now().UTC().Format(time.RFC3339Nano), Version: s.version, Delivery: rec,
	})
	if err != nil {
		return nil, fmt.Errorf("lkg: encode the pointer: %w", err)
	}
	return append(p, '\n'), nil
}
