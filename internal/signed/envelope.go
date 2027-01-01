// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package signed holds the Signed objects of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification"). Each travels as a payload, the RFC 8785 canonical JSON
// of its signed content, the signing key's ID and an ASN.1 DER ECDSA
// P-256 signature over the payload's SHA-256. A receiver verifies the
// payload before it parses it, so a member a newer signer adds never
// breaks an older verifier. The leader's online key signs Revisions,
// assignments, promotions, revocation entries, high-water marks, backup
// manifests and Node revocation lists; only the offline trust root signs
// anchor sets, the root links that extend its chain and retirement
// records; and a Node signs its answers to revocation updates and its
// requests for the next certificate with its enrollment key. Ruralz Control
// signs, Nodes and the CLI verify, and ruralz trust sign signs for the root
// offline.
package signed

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The package's errors; callers wrap them in their codes.
var (
	// ErrKey reports a key that is not an ECDSA P-256 key, or a key ID
	// that does not name its key.
	ErrKey = errors.New("signed: not an ECDSA P-256 key")
	// ErrSignature reports a signature that does not verify, or one by a
	// key the verifier does not trust.
	ErrSignature = errors.New("signed: the signature does not verify")
	// ErrContent reports signed content that is invalid.
	ErrContent = errors.New("signed: invalid content")
	// ErrOrder reports an anchor set or root link out of order: not above
	// the accepted version, or carrying the wrong storeEpoch.
	ErrOrder = errors.New("signed: out of order")
)

// MaxPayload bounds a payload, as a Raft entry stays under 1 MiB
// (target).
const MaxPayload = 1 << 20

// maxDepth bounds the nesting of signed content.
const maxDepth = 64

// Envelope is one Signed object. Its JSON form, which files and the REST
// API carry, holds Payload and Signature in standard base64.
type Envelope struct {
	Payload   []byte `json:"payload"`
	KeyID     string `json:"keyId"`
	Signature []byte `json:"signature"`
}

// ParseEnvelope reads an envelope's JSON form strictly: the three members
// only, each once.
func ParseEnvelope(b []byte) (Envelope, error) {
	if len(b) > 2*MaxPayload {
		return Envelope{}, fmt.Errorf("%w: an envelope of %d bytes", ErrContent, len(b))
	}
	if err := jsonval.Validate(b, jsonval.ScanOptions{MaxDepth: maxDepth}); err != nil {
		return Envelope{}, fmt.Errorf("%w: %w", ErrContent, err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var env Envelope
	if err := dec.Decode(&env); err != nil {
		return Envelope{}, fmt.Errorf("%w: %w", ErrContent, err)
	}
	if len(env.Payload) == 0 || env.KeyID == "" || len(env.Signature) == 0 {
		return Envelope{}, fmt.Errorf("%w: payload, keyId and signature are required", ErrContent)
	}
	return env, nil
}

// Canonical returns the RFC 8785 canonical JSON of v, which encoding/json
// encodes first: members sorted by UTF-16 code units, the ECMAScript form
// of every number, minimal escaping and no whitespace.
func Canonical(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrContent, err)
	}
	tree, _, err := jsonval.Decode(raw, jsonval.Options{MaxDepth: maxDepth})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrContent, err)
	}
	out, err := jsonval.AppendCanonical(nil, tree)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrContent, err)
	}
	return out, nil
}

// PublicKeyDER returns the DER SubjectPublicKeyInfo of a P-256 key.
func PublicKeyDER(pub *ecdsa.PublicKey) ([]byte, error) {
	if pub == nil || pub.Curve != elliptic.P256() {
		return nil, ErrKey
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKey, err)
	}
	return der, nil
}

// KeyID returns the ID of a P-256 key: sha256: and the lower-case hex
// SHA-256 of its DER SubjectPublicKeyInfo, as trust policies name keys.
func KeyID(pub *ecdsa.PublicKey) (string, error) {
	der, err := PublicKeyDER(pub)
	if err != nil {
		return "", err
	}
	return digestOf(der), nil
}

// digestOf returns sha256: and the lower-case hex SHA-256 of b.
func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ParsePublicKey parses a DER SubjectPublicKeyInfo holding a P-256 key.
func ParsePublicKey(der []byte) (*ecdsa.PublicKey, error) {
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKey, err)
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, ErrKey
	}
	return pub, nil
}

// ParsePublicKeyPEM parses one PEM PUBLIC KEY block holding a P-256 key.
func ParsePublicKeyPEM(b []byte) (*ecdsa.PublicKey, error) {
	block, rest := pem.Decode(b)
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("%w: want exactly one PEM PUBLIC KEY block", ErrKey)
	}
	return ParsePublicKey(block.Bytes)
}

// Signer signs digests with one ECDSA P-256 key: the online key, held in
// the Control Store or by an external signer, or the trust root.
type Signer interface {
	// Public returns the key's public half.
	Public() *ecdsa.PublicKey
	// SignDigest returns the ASN.1 DER ECDSA signature of a SHA-256
	// digest.
	SignDigest(ctx context.Context, digest []byte) ([]byte, error)
}

// KeySigner is a Signer over a private key in memory.
type KeySigner struct{ Key *ecdsa.PrivateKey }

// Public returns the key's public half.
func (s KeySigner) Public() *ecdsa.PublicKey { return &s.Key.PublicKey }

// SignDigest signs digest.
func (s KeySigner) SignDigest(_ context.Context, digest []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, s.Key, digest)
}

// Sign signs content with s. The payload is content's canonical JSON, and
// the signature is verified against s's public half before Sign returns,
// so an external signer answering for another key fails here.
func Sign(ctx context.Context, s Signer, content any) (Envelope, error) {
	payload, err := Canonical(content)
	if err != nil {
		return Envelope{}, err
	}
	if len(payload) > MaxPayload {
		return Envelope{}, fmt.Errorf("%w: a payload of %d bytes, above the %d a Signed object holds", ErrContent, len(payload), MaxPayload)
	}
	pub := s.Public()
	id, err := KeyID(pub)
	if err != nil {
		return Envelope{}, err
	}
	digest := sha256.Sum256(payload)
	sig, err := s.SignDigest(ctx, digest[:])
	if err != nil {
		return Envelope{}, fmt.Errorf("signed: sign: %w", err)
	}
	env := Envelope{Payload: payload, KeyID: id, Signature: sig}
	if err := Verify(env, pub); err != nil {
		return Envelope{}, fmt.Errorf("signed: the signer's answer does not verify against its key: %w", err)
	}
	return env, nil
}

// Verify checks that env names pub's key ID and that pub signed it.
func Verify(env Envelope, pub *ecdsa.PublicKey) error {
	id, err := KeyID(pub)
	if err != nil {
		return err
	}
	if env.KeyID != id {
		return fmt.Errorf("%w: signed by %s, not %s", ErrSignature, env.KeyID, id)
	}
	digest := sha256.Sum256(env.Payload)
	if !ecdsa.VerifyASN1(pub, digest[:], env.Signature) {
		return ErrSignature
	}
	return nil
}

// Open verifies env with the key its key ID names in keys, then decodes
// the payload into v. Members v does not hold are ignored, since a newer
// signer may add some; a duplicate member fails.
func Open(env Envelope, keys map[string]*ecdsa.PublicKey, v any) error {
	pub, ok := keys[env.KeyID]
	if !ok {
		return fmt.Errorf("%w: key %s is not trusted", ErrSignature, env.KeyID)
	}
	if err := Verify(env, pub); err != nil {
		return err
	}
	return decode(env.Payload, v)
}

// decode decodes a verified payload into v.
func decode(payload []byte, v any) error {
	if err := jsonval.Validate(payload, jsonval.ScanOptions{MaxDepth: maxDepth}); err != nil {
		return fmt.Errorf("%w: %w", ErrContent, err)
	}
	if err := json.Unmarshal(payload, v); err != nil {
		return fmt.Errorf("%w: %w", ErrContent, err)
	}
	return nil
}
