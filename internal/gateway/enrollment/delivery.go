// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrollment

import (
	"bytes"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// CodeRefused is RZ-CFG-033, the code of every delivery, trust change and
// stored Revision whose signatures, binding or sequence the Node refuses
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Validation
// gate", steps 3 and 4).
const CodeRefused = "RZ-CFG-033"

// Reasons a delivery is refused, each behind CodeRefused.
var (
	// ErrSignature reports a signed object that no online key of the
	// accepted anchor set signed, or whose content is invalid.
	ErrSignature = errors.New("no trusted key signed it")
	// ErrBinding reports a delivery for another Cluster or Environment, or
	// objects that name different Revisions.
	ErrBinding = errors.New("it is bound to something else")
	// ErrEnvironment reports a delivery for this Node's Cluster in another
	// Environment: the Cluster changed its spec.environment, so the Node
	// enrolls again. It is also an ErrBinding.
	ErrEnvironment = errors.New("the Cluster is in another Environment now")
	// ErrFenced reports a (storeEpoch, sequence) pair below the highest
	// accepted one, or a storeEpoch no accepted anchor set opened: a stale
	// replica's, which a Node answers with a transient Nack.
	ErrFenced = errors.New("its sequence is not the newest this Node accepted")
)

// also is a reason that is another one too: errors.Is matches both, and
// the message is the first one's.
type also struct {
	error
	other error
}

// Unwrap returns both reasons.
func (a also) Unwrap() []error { return []error{a.error, a.other} }

// refuse wraps the reason a delivery is refused in CodeRefused.
func refuse(reason error, format string, args ...any) error {
	return errcode.Wrap(CodeRefused, fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), reason))
}

// Delivery is a verified assignment with the Revision record beside it and
// the promotion that came with it, if any.
type Delivery struct {
	Assignment signed.Assignment
	// Digest is the digest the assignment and the Revision record name.
	Digest revision.Digest
	// Record holds the signed objects as they arrived, without the
	// promotion, and when the Node accepted them.
	Record *lkg.Record
	// Promoted is the digest the promotion names and Promotion the
	// promotion as Last-Known-Good keeps it; zero and nil without one.
	Promoted  revision.Digest
	Promotion *lkg.PromotionRecord
}

// Accept verifies the signed objects of a Snapshot or Delta: the
// assignment, the Revision record and, when promotion is not nil, the
// promotion. Each must be signed by an online key of the accepted anchor
// set, name this Node's Cluster and Environment, and the pairs of the
// assignment and the promotion must not be below the highest accepted
// ones. Accept saves the pairs before the Revision is compiled, so the
// Node never goes back even when it does not activate, and dates the
// acceptance by the Node's own clock; the same signed objects again keep
// their first date. A refusal carries CodeRefused and changes nothing.
func (s *Store) Accept(assignment, record signed.Envelope, promotion *signed.Envelope) (Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.Current()
	if cur == nil {
		return Delivery{}, ErrNoIdentity
	}
	a, err := cur.openAssignment(assignment, cur.keys)
	if err != nil {
		return Delivery{}, err
	}
	// The sequence comes before the Environment: a stale replica's old
	// assignment may name the Environment the Cluster left.
	assigned, err := cur.advance("assignment", cur.assigned, Mark{StoreEpoch: a.StoreEpoch, Sequence: a.AssignmentSeq, Digest: a.Digest})
	if err != nil {
		return Delivery{}, err
	}
	out := Delivery{Assignment: a}
	if out.Digest, err = cur.bind(a, record, cur.keys); err != nil {
		return Delivery{}, err
	}
	next := cur.clone()
	next.assigned = assigned
	if promotion != nil {
		if out.Promoted, next.promoted, err = cur.acceptPromotion(*promotion); err != nil {
			return Delivery{}, err
		}
		out.Promotion = s.datePromotion(*promotion)
	}
	if err := s.advanceMarks(cur, next); err != nil {
		return Delivery{}, err
	}
	out.Record = &lkg.Record{Revision: record, Assignment: assignment, AssignmentAcceptedAt: s.clk.Now().UTC()}
	if out.Record.Equal(s.lastDelivery) {
		out.Record = s.lastDelivery
	}
	s.lastDelivery = out.Record
	if out.Promotion != nil {
		s.lastPromotion = out.Promotion
	}
	return out, nil
}

// AcceptPromotion verifies the signed promotion of a HeartbeatReply as
// Accept does and saves its pair. It returns the promoted digest and the
// promotion as Last-Known-Good keeps it.
func (s *Store) AcceptPromotion(promotion signed.Envelope) (revision.Digest, *lkg.PromotionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.Current()
	if cur == nil {
		return revision.Digest{}, nil, ErrNoIdentity
	}
	d, promoted, err := cur.acceptPromotion(promotion)
	if err != nil {
		return revision.Digest{}, nil, err
	}
	next := cur.clone()
	next.promoted = promoted
	if err := s.advanceMarks(cur, next); err != nil {
		return revision.Digest{}, nil, err
	}
	s.lastPromotion = s.datePromotion(promotion)
	return d, s.lastPromotion, nil
}

// datePromotion returns a verified promotion with when the Node accepted
// it first; the caller holds mu.
func (s *Store) datePromotion(env signed.Envelope) *lkg.PromotionRecord {
	if p := s.lastPromotion; p != nil && p.Signed.KeyID == env.KeyID && bytes.Equal(p.Signed.Signature, env.Signature) && bytes.Equal(p.Signed.Payload, env.Payload) {
		return p
	}
	return &lkg.PromotionRecord{Signed: env, AcceptedAt: s.clk.Now().UTC()}
}

// advanceMarks saves next, whose accepted pairs may be higher than cur's;
// the caller holds mu.
func (s *Store) advanceMarks(cur, next *Identity) error {
	if next.assigned == cur.assigned && next.promoted == cur.promoted {
		return nil
	}
	return s.apply(next)
}

// open verifies env with keys and decodes it into v.
func open(env signed.Envelope, name string, keys map[string]*ecdsa.PublicKey, v interface{ Validate() error }) error {
	if len(env.Payload) > lkg.MaxSigned {
		return refuse(ErrSignature, "the %s: a payload of %d bytes is over the limit of %d", name, len(env.Payload), lkg.MaxSigned)
	}
	if err := signed.Open(env, keys, v); err != nil {
		return refuse(ErrSignature, "the %s: %v", name, err)
	}
	if err := v.Validate(); err != nil {
		return refuse(ErrSignature, "the %s: %v", name, err)
	}
	return nil
}

// openAssignment verifies an assignment with keys and that it is for this
// Node's Cluster.
func (i *Identity) openAssignment(env signed.Envelope, keys map[string]*ecdsa.PublicKey) (signed.Assignment, error) {
	var a signed.Assignment
	if err := open(env, "assignment", keys, &a); err != nil {
		return a, err
	}
	if a.Cluster != i.Cluster {
		return a, refuse(ErrBinding, "the assignment is for Cluster %q, not %q", a.Cluster, i.Cluster)
	}
	return a, nil
}

// bind verifies the Revision record of assignment a with keys, and that
// both name this Node's Environment and one digest.
func (i *Identity) bind(a signed.Assignment, record signed.Envelope, keys map[string]*ecdsa.PublicKey) (revision.Digest, error) {
	if a.Environment != i.Environment {
		return revision.Digest{}, refuse(also{ErrEnvironment, ErrBinding}, "the assignment is for Environment %q, not %q", a.Environment, i.Environment)
	}
	var r signed.Revision
	if err := open(record, "Revision record", keys, &r); err != nil {
		return revision.Digest{}, err
	}
	switch {
	case r.Digest != a.Digest:
		return revision.Digest{}, refuse(ErrBinding, "the Revision record is for %s, the assignment for %s", r.Digest, a.Digest)
	case r.Environment != i.Environment:
		return revision.Digest{}, refuse(ErrBinding, "the Revision record is for Environment %q, not %q", r.Environment, i.Environment)
	case r.KeyID != record.KeyID:
		return revision.Digest{}, refuse(ErrSignature, "the Revision record names key %s, not the key that signed it", r.KeyID)
	}
	d, err := revision.Parse(a.Digest)
	if err != nil {
		return revision.Digest{}, refuse(ErrSignature, "the assignment's digest: %v", err)
	}
	return d, nil
}

// openPromotion verifies a promotion with keys and that it is for this
// Node's Cluster.
func (i *Identity) openPromotion(env signed.Envelope, keys map[string]*ecdsa.PublicKey) (revision.Digest, signed.Promotion, error) {
	var p signed.Promotion
	if err := open(env, "promotion", keys, &p); err != nil {
		return revision.Digest{}, p, err
	}
	if p.Cluster != i.Cluster {
		return revision.Digest{}, p, refuse(ErrBinding, "the promotion is for Cluster %q, not %q", p.Cluster, i.Cluster)
	}
	d, err := revision.Parse(p.PromotedDigest)
	if err != nil {
		return revision.Digest{}, p, refuse(ErrSignature, "the promoted digest: %v", err)
	}
	return d, p, nil
}

// acceptPromotion verifies a promotion by an online key and returns the
// digest it names and the highest accepted promotion with it.
func (i *Identity) acceptPromotion(env signed.Envelope) (revision.Digest, *Mark, error) {
	d, p, err := i.openPromotion(env, i.keys)
	if err != nil {
		return revision.Digest{}, nil, err
	}
	m, err := i.advance("promotion", i.promoted, Mark{StoreEpoch: p.StoreEpoch, Sequence: p.PromotionSeq, Digest: p.PromotedDigest})
	if err != nil {
		return revision.Digest{}, nil, err
	}
	return d, m, nil
}

// advance returns the highest accepted pair after next: have for the same
// pair again, next for a higher one. It refuses a lower pair, and a
// storeEpoch other than the accepted anchor set's, with ErrFenced, the
// storeEpoch of a retired deployment with ErrRetired, and the same pair
// naming another Revision with ErrBinding.
func (i *Identity) advance(what string, have *Mark, next Mark) (*Mark, error) {
	epoch := i.anchor.StoreEpoch
	switch {
	case i.Refuses(next.StoreEpoch, i.anchor.ServerCAFingerprint):
		return nil, refuse(also{ErrRetired, ErrFenced}, "the %s has the storeEpoch %s", what, stamp(next.StoreEpoch))
	case !next.StoreEpoch.Equal(epoch.Time):
		return nil, refuse(ErrFenced, "the %s has the storeEpoch %s, the accepted anchor set %s", what, stamp(next.StoreEpoch), stamp(epoch))
	}
	// A pair of an older epoch never outranks one of the current epoch.
	if have == nil || !have.StoreEpoch.Equal(epoch.Time) {
		return &next, nil
	}
	switch {
	case next.Sequence < have.Sequence:
		return nil, refuse(ErrFenced, "the %s has the sequence %d, below %d", what, next.Sequence, have.Sequence)
	case next.Sequence > have.Sequence:
		return &next, nil
	case next.Digest != have.Digest:
		return nil, refuse(ErrBinding, "the %s with the sequence %d names %s, not %s as before", what, next.Sequence, next.Digest, have.Digest)
	}
	return have, nil
}

// stamp writes a storeEpoch in an error.
func stamp(t signed.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// VerifyStored verifies the signed objects of a Revision read back from
// lkg/ before the Node boots it: signed by a key the accepted anchor set
// lists, or by one an earlier set listed, for this Node's Cluster and
// Environment, and naming digest d; for Last-Known-Good, promoted, the
// promotion of d too. A key an emergency removal took away verifies only
// what the Node accepted from it up to compromisedSince, by its own clock
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification"). It returns the assignment that delivered the Revision; a
// refusal carries CodeRefused.
//
// A process without the data directory lock, a handover's successor, reads
// the identity again first: its holder may have accepted the anchor set
// that lists the key of the candidate it hands over since.
func (s *Store) VerifyStored(d revision.Digest, rec *lkg.Record, promoted bool) (signed.Assignment, error) {
	if s.lock() == nil {
		if err := s.Load(); err != nil {
			s.log.Warn("the lock holder's identity cannot be read again", catalog.KeyError, err.Error())
		}
	}
	cur := s.Current()
	if cur == nil {
		return signed.Assignment{}, refuse(ErrNoIdentity, "Revision %s cannot be verified", d.Short())
	}
	if rec == nil {
		return signed.Assignment{}, refuse(ErrSignature, "Revision %s holds no signatures", d.Short())
	}
	keys, err := cur.keysFor(rec.AssignmentAcceptedAt)
	if err != nil {
		return signed.Assignment{}, refuse(ErrSignature, "the trusted keys: %v", err)
	}
	a, err := cur.openAssignment(rec.Assignment, keys)
	if err != nil {
		return signed.Assignment{}, err
	}
	got, err := cur.bind(a, rec.Revision, keys)
	if err != nil {
		return signed.Assignment{}, err
	}
	if got != d {
		return signed.Assignment{}, refuse(ErrBinding, "the assignment is for Revision %s, not %s", got.Short(), d.Short())
	}
	if !promoted {
		return a, nil
	}
	if rec.Promotion == nil {
		return signed.Assignment{}, refuse(ErrSignature, "Last-Known-Good %s holds no promotion", d.Short())
	}
	if keys, err = cur.keysFor(rec.Promotion.AcceptedAt); err != nil {
		return signed.Assignment{}, refuse(ErrSignature, "the trusted keys: %v", err)
	}
	pd, _, err := cur.openPromotion(rec.Promotion.Signed, keys)
	if err != nil {
		return signed.Assignment{}, err
	}
	if pd != d {
		return signed.Assignment{}, refuse(ErrBinding, "the promotion is for Revision %s, not %s", pd.Short(), d.Short())
	}
	return a, nil
}

// keysFor returns the keys that verify what the Node accepted at: the
// online keys, and every removed key that was not compromised by then.
func (i *Identity) keysFor(at time.Time) (map[string]*ecdsa.PublicKey, error) {
	keys := make(map[string]*ecdsa.PublicKey, len(i.keys)+len(i.former))
	for id, k := range i.keys {
		keys[id] = k
	}
	for _, f := range i.former {
		if f.CompromisedSince != nil && at.After(f.CompromisedSince.Time) {
			continue
		}
		k, err := f.Key()
		if err != nil {
			return nil, err
		}
		keys[f.KeyID] = k
	}
	return keys, nil
}
