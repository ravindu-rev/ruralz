// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package access

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/gitsig"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// MaxSigningKeys bounds the commit signing keys of one user (target).
const MaxSigningKeys = 16

// bucketSigningKeys holds the commit signing keys by ID.
const bucketSigningKeys = "access-signing-keys"

// SigningKey is a public key registered to a user: a commit it signed is
// that user's
// (docs/architecture/04-control-plane-and-gitops.md "Commit authorship").
type SigningKey struct {
	// ID names the key in the API: the first 32 hexadecimal digits of the
	// SHA-256 of its kind and fingerprint, so one key has one ID, and one
	// user.
	ID   string `json:"id"`
	User string `json:"user"`
	// Kind is ssh or openpgp, and Fingerprint and PublicKey are the key's as
	// gitsig.ParseKey returns them.
	Kind        string    `json:"kind"`
	Fingerprint string    `json:"fingerprint"`
	PublicKey   string    `json:"publicKey"`
	Created     time.Time `json:"created"`
}

// signingKeyID returns the ID of the key k.
func signingKeyID(k gitsig.Key) string {
	sum := sha256.Sum256([]byte(k.Kind + " " + k.Fingerprint))
	return hex.EncodeToString(sum[:16])
}

// CreateSigningKey registers publicKey, an SSH public key in the
// authorized_keys form or an armored OpenPGP public key, as one user signs
// commits with. A key belongs to one user: one that is registered, to
// whomever, is ErrExists.
func (d *Directory) CreateSigningKey(ctx context.Context, user, publicKey string, who Who) (SigningKey, error) {
	parsed, err := gitsig.ParseKey(publicKey)
	if err != nil {
		return SigningKey{}, errcode.Wrap(CodeInvalid, err)
	}
	guard, err := d.userGuard(user)
	if err != nil {
		return SigningKey{}, err
	}
	all, err := d.SigningKeys()
	if err != nil {
		return SigningKey{}, err
	}
	k := SigningKey{
		ID: signingKeyID(parsed), User: user, Kind: parsed.Kind, Fingerprint: parsed.Fingerprint, PublicKey: parsed.Public, Created: d.o.Clock.Now().UTC(),
	}
	held := 0
	for _, o := range all {
		if o.ID == k.ID {
			return SigningKey{}, fmt.Errorf("%w: signing key %s of user %s", ErrExists, o.Fingerprint, o.User)
		}
		if o.User == user {
			held++
		}
	}
	if held >= MaxSigningKeys {
		return SigningKey{}, errcode.Errorf(CodeInvalid, "user %s has %d signing keys, the most one user holds", user, held)
	}
	op, err := put(bucketSigningKeys, k.ID, k, controlstore.Cond{Absent: true})
	if err != nil {
		return SigningKey{}, err
	}
	e, err := d.entry(who, audit.ActionUserChanged, fmt.Sprintf("signing key %s of user %s created: %s", k.ID, user, k.Fingerprint))
	if err != nil {
		return SigningKey{}, err
	}
	if err := d.propose(ctx, []controlstore.Op{guard, op}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return SigningKey{}, fmt.Errorf("%w: signing key %s, or user %s changed", ErrExists, k.Fingerprint, user)
		}
		return SigningKey{}, err
	}
	return k, nil
}

// DeleteSigningKey deletes a user's signing key: from then on it verifies
// no commit, while commits recorded already keep their authors.
func (d *Directory) DeleteSigningKey(ctx context.Context, user, id string, who Who) error {
	k, idx, ok, err := read[SigningKey](d, bucketSigningKeys, id)
	if err != nil {
		return err
	}
	if !ok || k.User != user {
		return fmt.Errorf("%w: signing key %s of user %s", ErrNotFound, id, user)
	}
	e, err := d.entry(who, audit.ActionUserChanged, signingKeyDeleted(k))
	if err != nil {
		return err
	}
	if err := d.propose(ctx, []controlstore.Op{controlstore.Delete{Bucket: bucketSigningKeys, Key: id, Cond: controlstore.Cond{Index: idx}}}, e); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return fmt.Errorf("%w: signing key %s of user %s", ErrNotFound, id, user)
		}
		return err
	}
	return nil
}

// signingKeyDeleted is the audit target of a deleted key.
func signingKeyDeleted(k SigningKey) string {
	return fmt.Sprintf("signing key %s of user %s deleted: %s", k.ID, k.User, k.Fingerprint)
}

// SigningKeys returns every registered signing key by ID.
func (d *Directory) SigningKeys() ([]SigningKey, error) {
	return list[SigningKey](d, bucketSigningKeys)
}
