// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package identity compiles the Consumers of a Revision for the data plane
// (docs/architecture/08-security-and-identity.md "Consumers and tiers"):
// the read-only expr.Consumer views shared by CEL, quota keys, cache
// partitions and logs; the per-snapshot credential Index that auth Filters
// consult to bind a Consumer (API key digests, JWT issuer plus subject or
// claims, OAuth client identifiers, basic usernames, certificate subjects
// and URI SANs); the KeyIndex that holds the digests of secretRef-held API
// keys and follows their rotations copy-on-write; the non-secret principal
// keys; the static Consumer checks (RZ-CFG-035, RZ-CFG-036) the
// configuration validator runs in every binary; and the Revoker hook that
// the revocation list, internal/revocation, implements.
//
// Everything built here is immutable once published and read without
// locks. The package never logs, never resolves a secret by itself (it
// reads a secret.Store handed to it) and never keeps a raw API key: keys
// are hashed and their revealed bytes cleared at once.
package identity

import (
	"math/big"
	"time"
)

// Revoker is the revocation hook (Security and identity, "Revocation").
// Every auth Filter consults it after verification and before binding, the
// auth.basic success cache on every hit, and the JWKS manager on every key
// load. Implementations are safe for concurrent use and never block.
type Revoker interface {
	// RevokedJWT reports whether a verified token is revoked by jti or by a
	// subject cut-off (iat is the zero time when the token has none).
	RevokedJWT(iss, kid, jti, sub string, iat time.Time) bool
	// RevokedKey reports whether the issuer's key kid is revoked.
	RevokedKey(iss, kid string) bool
	// RevokedAPIKey reports whether the API key with this SHA-256 digest is
	// revoked.
	RevokedAPIKey(digest [32]byte) bool
	// RevokedBasic reports whether the auth.basic username is revoked.
	RevokedBasic(username string) bool
	// RevokedCert reports whether the certificate with this issuer (the
	// DER RawIssuer) and serial is revoked outside the Policy's CRL.
	RevokedCert(issuer []byte, serial *big.Int) bool
}

// KeyRevoker is a Revoker whose revoked IdP keys change while the Node
// runs, and which reports the ones an issuer still serves. The JWKS
// manager follows it: it drops a newly revoked key at once and fetches the
// issuer's keys again (docs/architecture/08-security-and-identity.md
// "Revocation").
type KeyRevoker interface {
	Revoker
	// KeysChanged returns a channel closed when the revoked keys next
	// change. A caller takes it before it reads RevokedKey, so no change
	// is missed. It closes before RevokedKey shows the change: whoever
	// reads a change finds every channel taken before it closed.
	KeysChanged() <-chan struct{}
	// ObserveKeys records the revoked keys, by kid, that the issuer's JWKS
	// at url held at its last successful fetch; none forgets the JWKS.
	ObserveKeys(issuer, url string, kids []string)
}

// NopRevoker is the Revoker of a Node without a revocation list: it never
// revokes anything.
type NopRevoker struct{}

var _ Revoker = NopRevoker{}

// RevokedJWT returns false.
func (NopRevoker) RevokedJWT(string, string, string, string, time.Time) bool { return false }

// RevokedKey returns false.
func (NopRevoker) RevokedKey(string, string) bool { return false }

// RevokedAPIKey returns false.
func (NopRevoker) RevokedAPIKey([32]byte) bool { return false }

// RevokedBasic returns false.
func (NopRevoker) RevokedBasic(string) bool { return false }

// RevokedCert returns false.
func (NopRevoker) RevokedCert([]byte, *big.Int) bool { return false }
