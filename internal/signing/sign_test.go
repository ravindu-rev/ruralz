// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sigstore/sigstore/pkg/cryptoutils"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
)

// writeKey writes a PEM block of type and der to a file and returns its
// path.
func writeKey(t *testing.T, typ string, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// pkcs8 returns key's PKCS #8 DER.
func pkcs8(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// TestKeySigner signs with an unencrypted PKCS #8 key and with cosign's
// encrypted key file, and the bundle verifies under a policy trusting the
// key and no other.
func TestKeySigner(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cryptoutils.MarshalPrivateKeyToEncryptedDER(key, func(bool) ([]byte, error) { return []byte("hunter2"), nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		path     string
		password string
		set      bool
	}{
		{name: "PKCS #8", path: writeKey(t, pemPKCS8, pkcs8(t, key))},
		{name: "cosign's encrypted key file", path: writeKey(t, pemEncryptedSigstore, encrypted), password: "hunter2", set: true},
		{name: "cosign's earlier encrypted key file", path: writeKey(t, pemEncryptedCosign, encrypted), password: "hunter2", set: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := LoadKeySigner(tc.path, []byte(tc.password), tc.set)
			if err != nil {
				t.Fatal(err)
			}
			subject := revision.Sum([]byte("manifest"))
			st, err := SignatureStatement(subject, map[string]string{"k": "v"})
			if err != nil {
				t.Fatal(err)
			}
			b, err := s.Sign(t.Context(), st)
			if err != nil {
				t.Fatal(err)
			}
			pubPEM, err := s.PublicKeyPEM()
			if err != nil {
				t.Fatal(err)
			}
			pub, err := ParsePublicKey(pubPEM)
			if err != nil {
				t.Fatal(err)
			}
			v, err := NewSigstoreVerifier(Policy{Mode: ModeEnforce, Keys: []*PublicKey{pub}})
			if err != nil {
				t.Fatal(err)
			}
			sig, err := v.VerifyBundle(b, subject)
			if err != nil {
				t.Fatalf("the bundle does not verify under its key: %v", err)
			}
			if sig.Signer != "key "+pub.ID() || sig.Annotations["k"] != "v" {
				t.Errorf("the signature names %q with annotations %v", sig.Signer, sig.Annotations)
			}
			other, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			otherSigner, err := newKeySigner(other)
			if err != nil {
				t.Fatal(err)
			}
			otherPEM, err := otherSigner.PublicKeyPEM()
			if err != nil {
				t.Fatal(err)
			}
			otherPub, err := ParsePublicKey(otherPEM)
			if err != nil {
				t.Fatal(err)
			}
			ov, err := NewSigstoreVerifier(Policy{Mode: ModeEnforce, Keys: []*PublicKey{otherPub}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ov.VerifyBundle(b, subject); err == nil {
				t.Error("the bundle verifies under another key")
			}
		})
	}
}

// TestLoadKeySignerRefuses refuses what cannot sign as --key defines it:
// an encrypted key without its password or with a wrong one, a key of
// another type or curve, another PEM type and no PEM; no error quotes the
// password.
func TestLoadKeySignerRefuses(t *testing.T) {
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cryptoutils.MarshalPrivateKeyToEncryptedDER(p256, func(bool) ([]byte, error) { return []byte("correct-horse"), nil })
	if err != nil {
		t.Fatal(err)
	}
	sec1, err := x509.MarshalECPrivateKey(p256)
	if err != nil {
		t.Fatal(err)
	}
	garbage := filepath.Join(t.TempDir(), "garbage")
	if err := os.WriteFile(garbage, []byte("no key here"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path, password, want string
		set                        bool
	}{
		{name: "an encrypted key without COSIGN_PASSWORD", path: writeKey(t, pemEncryptedSigstore, encrypted), want: "COSIGN_PASSWORD"},
		{name: "a wrong password", path: writeKey(t, pemEncryptedSigstore, encrypted), password: "wrong-pass", set: true, want: "does not decrypt"},
		{name: "a P-384 key", path: writeKey(t, pemPKCS8, pkcs8(t, p384)), want: "no ECDSA P-256 key"},
		{name: "an RSA key", path: writeKey(t, pemPKCS8, pkcs8(t, rsaKey)), want: "no ECDSA P-256 key"},
		{name: "a SEC 1 key", path: writeKey(t, "EC PRIVATE KEY", sec1), want: "unencrypted PKCS #8"},
		{name: "no PEM", path: garbage, want: "no PEM block"},
		{name: "a missing file", path: filepath.Join(t.TempDir(), "absent"), want: "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadKeySigner(tc.path, []byte(tc.password), tc.set)
			if !errors.Is(err, ErrSigningKey) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadKeySigner = %v, want ErrSigningKey naming %q", err, tc.want)
			}
			if tc.password != "" && strings.Contains(err.Error(), tc.password) {
				t.Errorf("the error quotes the password: %v", err)
			}
		})
	}
}
