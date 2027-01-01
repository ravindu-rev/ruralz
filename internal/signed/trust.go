// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signed

import (
	"crypto/ecdsa"
	"fmt"
)

// Root is one key of the trust root's chain: its ID, its DER
// SubjectPublicKeyInfo and, for every root after the pinned one, the
// version of the root link that named it.
type Root struct {
	KeyID     string `json:"keyId"`
	PublicKey []byte `json:"publicKey"`
	Since     *Time  `json:"since,omitempty"`
}

// RootChain is the trust root's chain: the root Ruralz Control was pinned
// to (trust.rootKeyFile) and the root each accepted link named after it,
// newest last. Each link is signed by the root before it, and anchor sets
// verify against the newest root
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification").
type RootChain struct {
	Roots []Root `json:"roots"`
}

// NewRootChain returns the chain of the pinned root.
func NewRootChain(pinned *ecdsa.PublicKey) (RootChain, error) {
	der, err := PublicKeyDER(pinned)
	if err != nil {
		return RootChain{}, err
	}
	return RootChain{Roots: []Root{{KeyID: digestOf(der), PublicKey: der}}}, nil
}

// Newest returns the newest root and its key.
func (c RootChain) Newest() (Root, *ecdsa.PublicKey, error) {
	if len(c.Roots) == 0 {
		return Root{}, nil, fmt.Errorf("%w: an empty root chain", ErrKey)
	}
	r := c.Roots[len(c.Roots)-1]
	pub, err := ParsePublicKey(r.PublicKey)
	if err != nil {
		return Root{}, nil, err
	}
	if digestOf(r.PublicKey) != r.KeyID {
		return Root{}, nil, fmt.Errorf("%w: root %s does not match its key", ErrKey, r.KeyID)
	}
	return r, pub, nil
}

// Extend verifies a root link and returns the chain with the root it
// names. The newest root must have signed it, it must name that root as
// its previous key, carry a version after the newest link's, and name a
// P-256 key not yet in the chain.
func (c RootChain) Extend(link Envelope) (RootChain, RootLink, error) {
	newest, pub, err := c.Newest()
	if err != nil {
		return RootChain{}, RootLink{}, err
	}
	var l RootLink
	if err := Open(link, map[string]*ecdsa.PublicKey{newest.KeyID: pub}, &l); err != nil {
		return RootChain{}, RootLink{}, err
	}
	if l.PreviousKeyID != newest.KeyID {
		return RootChain{}, RootLink{}, fmt.Errorf("%w: the link follows root %s, not the newest root %s", ErrOrder, l.PreviousKeyID, newest.KeyID)
	}
	if _, err := l.Version.Nanos(); err != nil {
		return RootChain{}, RootLink{}, fmt.Errorf("version: %w", err)
	}
	if newest.Since != nil && !l.Version.After(newest.Since.Time) {
		return RootChain{}, RootLink{}, fmt.Errorf("%w: the link's version is not after the newest link's", ErrOrder)
	}
	next, err := ParsePublicKey(l.RootKey)
	if err != nil {
		return RootChain{}, RootLink{}, err
	}
	id, err := KeyID(next)
	if err != nil {
		return RootChain{}, RootLink{}, err
	}
	for _, r := range c.Roots {
		if r.KeyID == id {
			return RootChain{}, RootLink{}, fmt.Errorf("%w: root %s is already in the chain", ErrOrder, id)
		}
	}
	since := l.Version
	roots := append(append([]Root(nil), c.Roots...), Root{KeyID: id, PublicKey: l.RootKey, Since: &since})
	return RootChain{Roots: roots}, l, nil
}

// OpenAnchorSet verifies an anchor set against the newest root and
// validates its content.
func (c RootChain) OpenAnchorSet(env Envelope) (AnchorSet, error) {
	newest, pub, err := c.Newest()
	if err != nil {
		return AnchorSet{}, err
	}
	var a AnchorSet
	if err := Open(env, map[string]*ecdsa.PublicKey{newest.KeyID: pub}, &a); err != nil {
		return AnchorSet{}, err
	}
	if err := a.Validate(); err != nil {
		return AnchorSet{}, err
	}
	return a, nil
}

// OpenRetirementRecord verifies a retirement record against the newest
// root and validates its content.
func (c RootChain) OpenRetirementRecord(env Envelope) (RetirementRecord, error) {
	newest, pub, err := c.Newest()
	if err != nil {
		return RetirementRecord{}, err
	}
	var r RetirementRecord
	if err := Open(env, map[string]*ecdsa.PublicKey{newest.KeyID: pub}, &r); err != nil {
		return RetirementRecord{}, err
	}
	if err := r.Validate(); err != nil {
		return RetirementRecord{}, err
	}
	return r, nil
}

// CheckOrder applies the acceptance order of anchor sets to next, given
// the accepted version and current storeEpoch as Unix nanoseconds, zero
// before any: next must be above the accepted version; one whose
// storeEpoch equals its version opens that epoch, any other must carry the
// current epoch, so the first set always opens one.
func CheckOrder(next AnchorSet, acceptedVersion, currentEpoch uint64) error {
	v, err := next.Version.Nanos()
	if err != nil {
		return fmt.Errorf("version: %w", err)
	}
	e, err := next.StoreEpoch.Nanos()
	if err != nil {
		return fmt.Errorf("storeEpoch: %w", err)
	}
	if v <= acceptedVersion {
		return fmt.Errorf("%w: version %s is not above the accepted %s", ErrOrder, next.Version.UTC().Format(timeLayout), TimeOf(acceptedVersion).Format(timeLayout))
	}
	if e != v && e != currentEpoch {
		return fmt.Errorf("%w: the set neither opens an epoch nor carries the current storeEpoch", ErrOrder)
	}
	return nil
}

// timeLayout writes times in errors.
const timeLayout = "2006-01-02T15:04:05.999999999Z07:00"
