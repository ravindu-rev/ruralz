// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
)

// KEKSize is the length of a key-encryption key: 32 bytes, an AES-256
// key, such as openssl rand -out kek 32 writes.
const KEKSize = 32

// KEK is a key-encryption key, read from the file the process setting
// keyEncryptionKeyFile names and shared by every replica. It wraps the
// online key and the CA keys in the Control Store with AES-256-GCM; its ID,
// the SHA-256 of its bytes, tells which key wrapped a record.
type KEK struct {
	aead cipher.AEAD
	id   string
}

// LoadKEK reads a key-encryption key file, which holds exactly KEKSize
// bytes.
func LoadKEK(path string) (*KEK, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path process configuration names.
	if err != nil {
		return nil, fmt.Errorf("key-encryption key: %w", err)
	}
	if len(b) != KEKSize {
		return nil, fmt.Errorf("key-encryption key %s: %d bytes, want exactly %d random bytes", path, len(b), KEKSize)
	}
	return NewKEK(b)
}

// NewKEK returns the KEK of KEKSize key bytes.
func NewKEK(key []byte) (*KEK, error) {
	if len(key) != KEKSize {
		return nil, fmt.Errorf("key-encryption key: %d bytes, want %d", len(key), KEKSize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("key-encryption key: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("key-encryption key: %w", err)
	}
	sum := sha256.Sum256(key)
	return &KEK{aead: aead, id: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

// ID returns the key's ID: sha256: and the hex SHA-256 of its bytes.
func (k *KEK) ID() string { return k.id }

// errUnwrap reports a wrapped key that does not open under its KEK.
var errUnwrap = errors.New("the wrapped key does not open under its key-encryption key")

// additional is the additional data binding a wrapped key to its purpose
// and ID, so a wrapped key copied into another record fails to open.
func additional(purpose, id string) []byte {
	return []byte("ruralz.key.v1\x00" + purpose + "\x00" + id)
}

// seal wraps plaintext: a random 96-bit nonce, then the AES-256-GCM
// ciphertext and tag.
func (k *KEK) seal(purpose, id string, plaintext []byte) ([]byte, error) {
	nonce := make([]byte, k.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("key-encryption key: nonce: %w", err)
	}
	return k.aead.Seal(nonce, nonce, plaintext, additional(purpose, id)), nil
}

// open unwraps what seal wrapped for the same purpose and ID.
func (k *KEK) open(purpose, id string, wrapped []byte) ([]byte, error) {
	n := k.aead.NonceSize()
	if len(wrapped) < n+k.aead.Overhead() {
		return nil, errUnwrap
	}
	out, err := k.aead.Open(nil, wrapped[:n], wrapped[n:], additional(purpose, id))
	if err != nil {
		return nil, errUnwrap
	}
	return out, nil
}
