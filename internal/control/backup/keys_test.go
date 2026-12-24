// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

// TestRecipientKeys reads both key types backup.recipientFiles[] allows
// and their private keys: each selects its RFC 9180 KEM, and the two
// halves share the SHA-256 of the DER SubjectPublicKeyInfo as their ID.
func TestRecipientKeys(t *testing.T) {
	x, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := newECKey(t)
	for name, tt := range map[string]struct {
		pub, priv any
		kem       uint16
	}{
		"X25519": {x.PublicKey(), x, 0x0020},
		"P-256":  {&p.PublicKey, p, 0x0010},
	} {
		r, err := ParseRecipient(publicPEM(t, tt.pub))
		if err != nil {
			t.Fatalf("ParseRecipient of a %s key: %v", name, err)
		}
		k, err := ParseKey(privatePEM(t, tt.priv))
		if err != nil {
			t.Fatalf("ParseKey of a %s key: %v", name, err)
		}
		der, err := x509.MarshalPKIXPublicKey(tt.pub)
		if err != nil {
			t.Fatal(err)
		}
		if id := digestText(sum(der)); r.KeyID != id || k.KeyID != id {
			t.Errorf("%s: the recipient's ID is %s, the key's %s, want %s", name, r.KeyID, k.KeyID, id)
		}
		if r.KEM() != tt.kem || k.kem != tt.kem {
			t.Errorf("%s: the KEM is %#04x and %#04x, want %#04x", name, r.KEM(), k.kem, tt.kem)
		}
	}
}

// TestKeyRefusals refuses every file that holds no X25519 or P-256 key of
// the right half: a private key among the recipients, or a public key as
// the backup's.
func TestKeyRefusals(t *testing.T) {
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p256 := newECKey(t)
	sec1, err := x509.MarshalECPrivateKey(p256)
	if err != nil {
		t.Fatal(err)
	}
	block := func(kind string, der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}) }
	for _, tt := range []struct {
		name string
		file []byte
		// public and private are the refusals of ParseRecipient and
		// ParseKey.
		public, private string
	}{
		{"an empty file", nil, "not a PEM PUBLIC KEY", "not a PEM PRIVATE KEY"},
		{"no PEM", []byte("key"), "not a PEM PUBLIC KEY", "not a PEM PRIVATE KEY"},
		{"a SEC 1 EC PRIVATE KEY", block("EC PRIVATE KEY", sec1), "not a PEM PUBLIC KEY", "not a PEM PRIVATE KEY"},
		{"a malformed PUBLIC KEY", block("PUBLIC KEY", []byte("der")), "asn1: ", "not a PEM PRIVATE KEY"},
		{"a malformed PRIVATE KEY", block("PRIVATE KEY", []byte("der")), "not a PEM PUBLIC KEY", "asn1: "},
		{"a P-256 PUBLIC KEY", publicPEM(t, &p256.PublicKey), "", "not a PEM PRIVATE KEY"},
		{"a P-256 PRIVATE KEY", privatePEM(t, p256), "not a PEM PUBLIC KEY", ""},
		{"a P-384 PUBLIC KEY", publicPEM(t, &p384.PublicKey), "an EC public key that is not P-256", "not a PEM PRIVATE KEY"},
		{"a P-384 PRIVATE KEY", privatePEM(t, p384), "not a PEM PUBLIC KEY", "an EC private key that is not P-256"},
		{"an Ed25519 PUBLIC KEY", publicPEM(t, edPub), "a ed25519.PublicKey public key, not X25519 or P-256", "not a PEM PRIVATE KEY"},
		{"an Ed25519 PRIVATE KEY", privatePEM(t, ed), "not a PEM PUBLIC KEY", "a ed25519.PrivateKey private key, not X25519 or P-256"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseRecipient(tt.file); !refused(err, tt.public) {
				t.Errorf("ParseRecipient = %v, want %q", err, tt.public)
			}
			if _, err := ParseKey(tt.file); !refused(err, tt.private) {
				t.Errorf("ParseKey = %v, want %q", err, tt.private)
			}
		})
	}
}

// TestKeyFiles reads the recipient files in their order and the backup
// key file, and names the setting's entry or the file it refuses.
func TestKeyFiles(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, b []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	x, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := newECKey(t)
	first, second := file("x.pub", publicPEM(t, x.PublicKey())), file("p.pub", publicPEM(t, &p.PublicKey))
	key := file("x.key", privatePEM(t, x))
	copied := file("copy.pub", publicPEM(t, x.PublicKey()))
	large := file("large", bytes.Repeat([]byte("a"), maxKeyFile+1))
	missing := filepath.Join(dir, "missing")

	got, err := LoadRecipients([]string{first, second})
	if err != nil || len(got) != 2 || got[0].KEM() != KEMX25519 || got[1].KEM() != KEMP256 {
		t.Errorf("LoadRecipients = %+v, %v, want both keys in order", got, err)
	}
	if got, err := LoadRecipients(nil); err != nil || len(got) != 0 {
		t.Errorf("LoadRecipients of none = %+v, %v", got, err)
	}
	for _, tt := range []struct {
		name  string
		files []string
		want  string
	}{
		{"a missing file", []string{first, missing}, "backup.recipientFiles[1]: open " + missing},
		{"a private key", []string{key}, "backup.recipientFiles[0] " + key + ": not a PEM PUBLIC KEY"},
		{"a file over the limit", []string{large}, "backup.recipientFiles[0]: " + large + " is over 65536 bytes"},
		{"a key listed twice", []string{first, second, copied}, "backup.recipientFiles[2] " + copied + ": key " + keyIDOf(t, x.PublicKey()) + " is listed twice"},
	} {
		if _, err := LoadRecipients(tt.files); !refused(err, tt.want) {
			t.Errorf("LoadRecipients with %s = %v, want %q", tt.name, err, tt.want)
		}
	}

	if k, err := LoadKey(key); err != nil || k.KeyID != keyIDOf(t, x.PublicKey()) {
		t.Errorf("LoadKey = %s, %v, want the recipient's ID", k.KeyID, err)
	}
	for name, tt := range map[string]struct{ file, want string }{
		"a missing file":        {missing, "open " + missing},
		"a public key":          {first, first + ": not a PEM PRIVATE KEY"},
		"a file over the limit": {large, large + " is over 65536 bytes"},
	} {
		if _, err := LoadKey(tt.file); !refused(err, tt.want) {
			t.Errorf("LoadKey of %s = %v, want %q", name, err, tt.want)
		}
	}
}

// keyIDOf returns the key ID of a public key.
func keyIDOf(t *testing.T, pub any) string {
	t.Helper()
	id, err := keyID(pub)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
