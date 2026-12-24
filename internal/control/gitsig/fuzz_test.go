// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// maxFuzzed bounds a fuzzed input to what a commit holds at most, 1 MiB.
const maxFuzzed = 1 << 20

// FuzzCommit reads any bytes as a commit and verifies it: a commit that
// verifies has the content that a registered key signed, whatever else it
// holds, and reading one takes memory in proportion to its size.
func FuzzCommit(f *testing.F) {
	pair := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	dana, robin, sam := parse(f, string(fixture(f, "openpgp-ed25519.asc"))), parse(f, string(fixture(f, "openpgp-rsa.asc"))), parse(f, authorizedKey(f, pair.Public()))
	ring, err := NewKeyring([]Key{dana, robin, sam}, at)
	if err != nil {
		f.Fatal(err)
	}
	signed := map[string]Key{}
	for _, seed := range []struct {
		raw []byte
		key Key
	}{
		{fixture(f, "openpgp-ed25519.commit"), dana},
		{fixture(f, "openpgp-rsa.commit"), robin},
		{signSSH(f, pair, "sha512", ""), sam},
	} {
		c, err := ParseCommit(seed.raw)
		if err != nil {
			f.Fatal(err)
		}
		signed[string(c.payload)] = seed.key
		f.Add(seed.raw)
	}
	f.Add([]byte(unsigned))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > maxFuzzed {
			t.Skip("more than a commit holds")
		}
		bounded(t, len(raw), func() {
			c, err := ParseCommit(raw)
			if err != nil {
				if !errors.Is(err, ErrCommit) {
					t.Errorf("ParseCommit = %v, want ErrCommit", err)
				}
				return
			}
			switch key, err := ring.Verify(c); {
			case err == nil && signed[string(c.payload)] != key:
				t.Errorf("Verify = %s for a commit nobody signed: %q", key.Fingerprint, c.payload)
			case err != nil && (!errors.Is(err, ErrUnverified) && !errors.Is(err, ErrUnsigned) || errors.Is(err, errPanicked)):
				t.Errorf("Verify = %v, want ErrUnverified or ErrUnsigned", err)
			}
		})
	})
}

// FuzzSigningKey reads any text as a public key: one that parses parses
// again, from the text that is kept of it, to the same key, which a keyring
// takes.
func FuzzSigningKey(f *testing.F) {
	pair := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	f.Add(authorizedKey(f, pair.Public()) + " sam@example.test")
	f.Add(string(fixture(f, "openpgp-ed25519.asc")))
	f.Add(string(fixture(f, "openpgp-rsa.asc")))
	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > maxFuzzed {
			t.Skip("more than a request holds")
		}
		bounded(t, len(text), func() { checkKey(t, text) })
	})
}

// checkKey checks what holds of the key ParseKey returns for text.
func checkKey(t *testing.T, text string) {
	t.Helper()
	key, err := ParseKey(text)
	if err != nil {
		if !errors.Is(err, ErrKey) || errors.Is(err, errPanicked) {
			t.Errorf("ParseKey = %v, want ErrKey", err)
		}
		return
	}
	if again, err := ParseKey(key.Public); err != nil || again != key {
		t.Errorf("ParseKey of the text kept of %+v = %+v, %v", key, again, err)
	}
	if _, err := NewKeyring([]Key{key}, at); err != nil {
		t.Errorf("NewKeyring of %+v = %v", key, err)
	}
}

// FuzzOpenPGPPackets reads any packets as the signature of a commit that
// nobody signed and as a public key block, past the armor that a mutation of
// the text rarely leaves whole.
func FuzzOpenPGPPackets(f *testing.F) {
	ed, rsa := fixture(f, "openpgp-ed25519.asc"), fixture(f, "openpgp-rsa.asc")
	ring, err := NewKeyring([]Key{parse(f, string(ed)), parse(f, string(rsa))}, at)
	if err != nil {
		f.Fatal(err)
	}
	for _, text := range [][]byte{ed, rsa} {
		f.Add(bytes.Join(unarmored(f, string(text)), nil))
	}
	for _, name := range []string{"openpgp-ed25519.commit", "openpgp-rsa.commit"} {
		c, err := ParseCommit(fixture(f, name))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(bytes.Join(unarmored(f, string(c.signature)), nil))
	}
	for _, packets := range hostileSignatures(f) {
		f.Add(packets)
	}
	f.Fuzz(func(t *testing.T, packets []byte) {
		if len(packets) > maxFuzzed*3/4 {
			t.Skip("more than a commit holds in base64")
		}
		c := &Commit{payload: []byte(unsigned), signature: []byte(armored(t, openpgp.SignatureType, packets))}
		bounded(t, len(c.signature), func() {
			if key, err := ring.Verify(c); !errors.Is(err, ErrUnverified) || errors.Is(err, errPanicked) {
				t.Errorf("Verify = %s, %v for a commit nobody signed", key.Fingerprint, err)
			}
		})
		text := armored(t, openpgp.PublicKeyType, packets)
		bounded(t, len(text), func() { checkKey(t, text) })
	})
}
