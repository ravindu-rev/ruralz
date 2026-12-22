// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// PreparedKey is the online key ruralz control restore --prepare
// generates before a restore (docs/reference/01-cli-and-api-surface.md
// "Ruralz Control replica verbs"): its public half, which the offline
// root lists in the anchor set opening the restored deployment's
// storeEpoch, and its PKCS #8 private key wrapped under the
// key-encryption key. The restore's data directory keeps it until the
// restore installs it as the active online key.
type PreparedKey struct {
	rec onlineRecord
}

// PrepareOnlineKey generates a new online key wrapped under kek.
func PrepareOnlineKey(kek *KEK, now time.Time) (PreparedKey, error) {
	if kek == nil {
		return PreparedKey{}, errors.New("keys: no key-encryption key")
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return PreparedKey{}, fmt.Errorf("keys: generate the online key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return PreparedKey{}, fmt.Errorf("keys: encode the online key: %w", err)
	}
	ok, err := signed.NewOnlineKey(&priv.PublicKey)
	if err != nil {
		return PreparedKey{}, err
	}
	wrapped, err := kek.seal(purposeOnline, ok.KeyID, der)
	if err != nil {
		return PreparedKey{}, err
	}
	return PreparedKey{rec: onlineRecord{KeyID: ok.KeyID, PublicKey: ok.PublicKey, Wrapped: wrapped, KEK: kek.ID(), Created: now.UTC()}}, nil
}

// ParsePreparedKey reads a prepared key's JSON form strictly.
func ParsePreparedKey(b []byte) (PreparedKey, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var rec onlineRecord
	if err := dec.Decode(&rec); err != nil {
		return PreparedKey{}, fmt.Errorf("keys: the prepared online key: %w", err)
	}
	if rec.External || len(rec.Wrapped) == 0 || rec.KEK == "" || rec.Created.IsZero() {
		return PreparedKey{}, errors.New("keys: the prepared online key lacks its wrapped key, key-encryption key ID or creation time")
	}
	if _, err := (signed.OnlineKey{KeyID: rec.KeyID, PublicKey: rec.PublicKey}).Key(); err != nil {
		return PreparedKey{}, fmt.Errorf("keys: the prepared online key: %w", err)
	}
	return PreparedKey{rec: rec}, nil
}

// MarshalJSON writes the prepared key's JSON form, the online key record
// the restore stores.
func (p PreparedKey) MarshalJSON() ([]byte, error) { return json.Marshal(p.rec) }

// Online returns the key's public half, as an anchor set lists it.
func (p PreparedKey) Online() signed.OnlineKey {
	return signed.OnlineKey{KeyID: p.rec.KeyID, PublicKey: p.rec.PublicKey}
}

// Check unwraps the key with kek, or previous when it wrapped the key,
// and checks it is the key its ID names: a restore under another
// key-encryption key could never sign with it.
func (p PreparedKey) Check(kek, previous *KEK) error {
	var der []byte
	var err error
	switch {
	case kek != nil && p.rec.KEK == kek.ID():
		der, err = kek.open(purposeOnline, p.rec.KeyID, p.rec.Wrapped)
	case previous != nil && p.rec.KEK == previous.ID():
		der, err = previous.open(purposeOnline, p.rec.KeyID, p.rec.Wrapped)
	default:
		return fmt.Errorf("keys: the prepared online key is wrapped under key-encryption key %s, which neither keyEncryptionKeyFile nor previousKeyEncryptionKeyFile holds", p.rec.KEK)
	}
	if err != nil {
		return fmt.Errorf("keys: the prepared online key: %w", err)
	}
	priv, err := parseP256(der)
	if err != nil {
		return fmt.Errorf("keys: the prepared online key: %w", err)
	}
	if id, err := signed.KeyID(&priv.PublicKey); err != nil || id != p.rec.KeyID {
		return errors.New("keys: the prepared online key's wrapped key is another key")
	}
	return nil
}

// RestoreRecords returns the records a restore puts: the key's online key
// record and the active key record naming it.
func (p PreparedKey) RestoreRecords() ([]controlstore.Put, error) {
	rec, err := put(bucketKeys, prefixOnline+p.rec.KeyID, p.rec, controlstore.Cond{})
	if err != nil {
		return nil, err
	}
	active, err := put(bucketKeys, keyActive, activeRecord{KeyID: p.rec.KeyID}, controlstore.Cond{})
	if err != nil {
		return nil, err
	}
	return []controlstore.Put{rec, active}, nil
}

// RootChainOf reads the trust root's chain from a view; false before a
// root is pinned.
func RootChainOf(v controlstore.View) (signed.RootChain, bool, error) {
	r, ok := v.Record(bucketTrust, keyRootChain)
	if !ok {
		return signed.RootChain{}, false, nil
	}
	var rec chainRecord
	if err := json.Unmarshal(r.Value, &rec); err != nil {
		return signed.RootChain{}, true, fmt.Errorf("keys: the root chain record: %w", err)
	}
	return rec.Chain, true, nil
}
