// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package gitsig parses Git commit objects and verifies the signatures Git
// writes into them, SSH (git's gpg.format ssh) and OpenPGP, against public
// keys registered to Ruralz Console users
// (docs/architecture/04-control-plane-and-gitops.md "Commit authorship").
// Under requireApproval a commit's author is known only from a signature
// that verifies here; the names and emails a commit holds are claims.
package gitsig

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// Kinds of a signing key.
const (
	// KindSSH is an SSH public key.
	KindSSH = "ssh"
	// KindOpenPGP is an OpenPGP public key.
	KindOpenPGP = "openpgp"
)

// MaxKeyBytes bounds the text of one public key.
const MaxKeyBytes = 64 << 10

// Errors.
var (
	// ErrKey reports text that is not a public key a commit signature can be
	// verified with.
	ErrKey = errors.New("not a commit signing key")
	// ErrUnsigned reports a commit without a signature.
	ErrUnsigned = errors.New("the commit is not signed")
	// ErrUnverified reports a signature no registered key verifies.
	ErrUnverified = errors.New("the commit's signature does not verify")
)

// Key is a public key that verifies commit signatures.
type Key struct {
	// Kind is KindSSH or KindOpenPGP.
	Kind string
	// Fingerprint names the key as its tools do: SHA256: and the unpadded
	// base64 of an SSH key's hash, or an OpenPGP primary key's fingerprint
	// in upper-case hexadecimal.
	Fingerprint string
	// Public is the key: an authorized_keys line without options or
	// comment, or an ASCII-armored OpenPGP public key block.
	Public string
}

// ParseKey parses a public key: one line in the authorized_keys form, TYPE
// BASE64 and an optional comment, or an ASCII-armored OpenPGP public key
// block holding one key. An SSH key is Ed25519, ECDSA on P-256, P-384 or
// P-521, RSA of 2,048 bits or more, or a FIDO security key's Ed25519 or
// ECDSA P-256 key. Every error matches ErrKey.
func ParseKey(text string) (Key, error) {
	text = strings.TrimSpace(text)
	switch {
	case len(text) > MaxKeyBytes:
		return Key{}, fmt.Errorf("%w: it holds more than %d bytes", ErrKey, MaxKeyBytes)
	case strings.Contains(text, "PRIVATE KEY"):
		return Key{}, fmt.Errorf("%w: it is a private key, which stays with its owner: register the public key, and replace this one", ErrKey)
	case strings.HasPrefix(text, "-----BEGIN PGP"):
		k, _, err := parseOpenPGP(text)
		return k, err
	}
	k, _, err := parseAuthorizedKey(text)
	return k, err
}

// Keyring verifies commit signatures against a set of keys.
type Keyring struct {
	ssh map[string]sshPublic
	pgp openpgp.EntityList
	// keys holds each key by its fingerprint.
	keys map[string]Key
	now  func() time.Time
}

// NewKeyring returns a keyring of keys, each as ParseKey returned it. An
// OpenPGP key or signature that has expired by now, or a key revoked, does
// not verify.
func NewKeyring(keys []Key, now func() time.Time) (*Keyring, error) {
	r := &Keyring{ssh: map[string]sshPublic{}, keys: map[string]Key{}, now: now}
	for _, k := range keys {
		switch k.Kind {
		case KindSSH:
			parsed, pub, err := parseAuthorizedKey(k.Public)
			if err != nil {
				return nil, err
			}
			r.ssh[string(pub.blob)], r.keys[parsed.Fingerprint] = pub, parsed
		case KindOpenPGP:
			parsed, e, err := parseOpenPGP(k.Public)
			if err != nil {
				return nil, err
			}
			r.pgp, r.keys[parsed.Fingerprint] = append(r.pgp, e), parsed
		default:
			return nil, fmt.Errorf("%w: kind %q", ErrKey, k.Kind)
		}
	}
	return r, nil
}

// Verify returns the key of the ring that signed c: ErrUnsigned without a
// signature, else an error matching ErrUnverified when none did.
func (r *Keyring) Verify(c *Commit) (Key, error) {
	switch {
	case !c.Signed():
		return Key{}, ErrUnsigned
	case bytes.HasPrefix(c.signature, []byte("-----BEGIN SSH SIGNATURE-----")):
		pub, err := r.verifySSH(c)
		if err != nil {
			return Key{}, fmt.Errorf("%w: %w", ErrUnverified, err)
		}
		return r.keys[sshFingerprint(pub.blob)], nil
	case bytes.HasPrefix(c.signature, []byte("-----BEGIN PGP")):
		e, err := r.verifyOpenPGP(c)
		if err != nil {
			return Key{}, fmt.Errorf("%w: %w", ErrUnverified, err)
		}
		return r.keys[openPGPFingerprint(e)], nil
	default:
		return Key{}, fmt.Errorf("%w: it is neither an SSH nor an OpenPGP signature", ErrUnverified)
	}
}
