// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
)

// The RFC 9180 KEM identifiers a recipient key selects: DHKEM(P-256,
// HKDF-SHA256) and DHKEM(X25519, HKDF-SHA256).
const (
	KEMP256   uint16 = 0x0010
	KEMX25519 uint16 = 0x0020
)

// maxKeyFile bounds a recipient or backup key file.
const maxKeyFile = 64 << 10

// Recipient is one public key every backup is encrypted to, from a file
// backup.recipientFiles[] names: a PEM PUBLIC KEY, X25519 or P-256.
type Recipient struct {
	// KeyID is sha256: and the hex SHA-256 of the key's DER
	// SubjectPublicKeyInfo.
	KeyID string
	kem   uint16
	pub   hpke.PublicKey
}

// KEM returns the recipient's RFC 9180 KEM identifier.
func (r Recipient) KEM() uint16 { return r.kem }

// ParseRecipient reads a PEM PUBLIC KEY holding an X25519 or P-256 key.
func ParseRecipient(b []byte) (Recipient, error) {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "PUBLIC KEY" {
		return Recipient{}, errors.New("not a PEM PUBLIC KEY")
	}
	k, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return Recipient{}, err
	}
	var pub *ecdh.PublicKey
	var kem uint16
	switch key := k.(type) {
	case *ecdh.PublicKey:
		if key.Curve() != ecdh.X25519() {
			return Recipient{}, errors.New("an ECDH public key that is not X25519")
		}
		pub, kem = key, KEMX25519
	case *ecdsa.PublicKey:
		if key.Curve != elliptic.P256() {
			return Recipient{}, errors.New("an EC public key that is not P-256")
		}
		if pub, err = key.ECDH(); err != nil {
			return Recipient{}, err
		}
		kem = KEMP256
	default:
		return Recipient{}, fmt.Errorf("a %T public key, not X25519 or P-256", k)
	}
	id, err := keyID(k)
	if err != nil {
		return Recipient{}, err
	}
	hp, err := hpke.NewDHKEMPublicKey(pub)
	if err != nil {
		return Recipient{}, err
	}
	return Recipient{KeyID: id, kem: kem, pub: hp}, nil
}

// LoadRecipients reads the recipient files, in order; a file that holds
// no usable key, or a key listed twice, fails.
func LoadRecipients(paths []string) ([]Recipient, error) {
	out := make([]Recipient, 0, len(paths))
	seen := map[string]bool{}
	for i, p := range paths {
		b, err := readKeyFile(p)
		if err != nil {
			return nil, fmt.Errorf("backup.recipientFiles[%d]: %w", i, err)
		}
		r, err := ParseRecipient(b)
		if err != nil {
			return nil, fmt.Errorf("backup.recipientFiles[%d] %s: %w", i, p, err)
		}
		if seen[r.KeyID] {
			return nil, fmt.Errorf("backup.recipientFiles[%d] %s: key %s is listed twice", i, p, r.KeyID)
		}
		seen[r.KeyID] = true
		out = append(out, r)
	}
	return out, nil
}

// Key is a backup private key: the PKCS #8 PRIVATE KEY, X25519 or
// P-256, matching one recipient, as openssl genpkey writes it.
type Key struct {
	// KeyID is the ID of the matching public key.
	KeyID string
	kem   uint16
	priv  hpke.PrivateKey
}

// ParseKey reads a PEM PRIVATE KEY holding an X25519 or P-256 key.
func ParseKey(b []byte) (Key, error) {
	block, _ := pem.Decode(b)
	if block == nil || block.Type != "PRIVATE KEY" {
		return Key{}, errors.New("not a PEM PRIVATE KEY")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return Key{}, err
	}
	var priv *ecdh.PrivateKey
	var pub any
	var kem uint16
	switch key := k.(type) {
	case *ecdh.PrivateKey:
		if key.Curve() != ecdh.X25519() {
			return Key{}, errors.New("an ECDH private key that is not X25519")
		}
		priv, pub, kem = key, key.PublicKey(), KEMX25519
	case *ecdsa.PrivateKey:
		if key.Curve != elliptic.P256() {
			return Key{}, errors.New("an EC private key that is not P-256")
		}
		if priv, err = key.ECDH(); err != nil {
			return Key{}, err
		}
		pub, kem = &key.PublicKey, KEMP256
	default:
		return Key{}, fmt.Errorf("a %T private key, not X25519 or P-256", k)
	}
	id, err := keyID(pub)
	if err != nil {
		return Key{}, err
	}
	hp, err := hpke.NewDHKEMPrivateKey(priv)
	if err != nil {
		return Key{}, err
	}
	return Key{KeyID: id, kem: kem, priv: hp}, nil
}

// LoadKey reads a backup private key file.
func LoadKey(path string) (Key, error) {
	b, err := readKeyFile(path)
	if err != nil {
		return Key{}, err
	}
	k, err := ParseKey(b)
	if err != nil {
		return Key{}, fmt.Errorf("%s: %w", path, err)
	}
	return k, nil
}

// keyID returns sha256: and the hex SHA-256 of a public key's DER
// SubjectPublicKeyInfo.
func keyID(pub any) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// readKeyFile reads a key file of at most maxKeyFile bytes.
func readKeyFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: a key file the operator's configuration or flag names.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxKeyFile {
		return nil, fmt.Errorf("%s is over %d bytes", path, maxKeyFile)
	}
	return b, nil
}

// suite returns the HPKE KDF and AEAD every backup uses.
func suite() (hpke.KDF, hpke.AEAD) { return hpke.HKDFSHA256(), hpke.AES256GCM() }
