// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// SigningKey is an SSH key that signs commits, as Git does with gpg.format
// ssh.
type SigningKey struct {
	signer ssh.Signer
}

// NewSigningKey makes an Ed25519 signing key.
func NewSigningKey(t testing.TB) *SigningKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return &SigningKey{signer: signer}
}

// Public returns the public key in the authorized_keys form.
func (k *SigningKey) Public() string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.signer.PublicKey())))
}

// Sign returns the armored SSH signature of payload in the namespace git
// (OpenSSH PROTOCOL.sshsig), for Commit.Sign.
func (k *SigningKey) Sign(payload []byte) string {
	const magic, namespace, hash = "SSHSIG", "git", "sha512"
	sum := sha512.Sum512(payload)
	signed := append([]byte(magic), ssh.Marshal(struct {
		Namespace, Reserved, Hash string
		Sum                       []byte
	}{namespace, "", hash, sum[:]})...)
	sig, err := k.signer.Sign(rand.Reader, signed)
	if err != nil {
		panic(err) // an Ed25519 key signs any bytes.
	}
	blob := append([]byte(magic), ssh.Marshal(struct {
		Version                   uint32
		PublicKey                 []byte
		Namespace, Reserved, Hash string
		Signature                 []byte
	}{1, k.signer.PublicKey().Marshal(), namespace, "", hash, ssh.Marshal(sig)})...)
	text := base64.StdEncoding.EncodeToString(blob)
	var b strings.Builder
	b.WriteString("-----BEGIN SSH SIGNATURE-----\n")
	for len(text) > 70 {
		b.WriteString(text[:70] + "\n")
		text = text[70:]
	}
	b.WriteString(text + "\n-----END SSH SIGNATURE-----\n")
	return b.String()
}
