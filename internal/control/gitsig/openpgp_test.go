// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"errors"
	"runtime"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

// TestOpenPGPRefusesMalformedSignatures refuses a commit whose signature is
// not whole, without a panic and without memory for what it only announces:
// the leader reads every commit of a tracked branch before it knows who made
// it.
func TestOpenPGPRefusesMalformedSignatures(t *testing.T) {
	const signature = 0xC0 | 2 // The type of the packet (RFC 9580 section 4.2).
	key := parse(t, string(fixture(t, "openpgp-ed25519.asc")))
	for name, packet := range map[string][]byte{
		// Behind its type and length, a packet has the version, a document as
		// what is signed, RSA, SHA-256, the length of the hashed subpackets
		// and these, as far as it goes.
		"a subpacket without its value":   {signature, 8, 4, 0, 1, 8, 0, 2, 1, 4},
		"4 GiB of subpackets announced":   {signature, 8, 6, 0, 1, 8, 0xFF, 0xFF, 0xFF, 0xFF},
		"an end within its subpackets":    {signature, 8, 4, 0, 1, 8, 0, 200, 5, 2},
		"a packet longer than its block":  {signature, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		"a packet without a version":      {signature, 0},
		"nothing after its hashed octets": {signature, 6, 4, 0, 1, 8, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			w, err := armor.Encode(&b, openpgp.SignatureType, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(packet); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			raw := withSignature(unsigned, b.String())
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			if _, err := verify(t, raw, key); !errors.Is(err, ErrUnverified) {
				t.Errorf("Verify = %v, want ErrUnverified", err)
			}
			runtime.ReadMemStats(&after)
			if got := after.TotalAlloc - before.TotalAlloc; got > 4<<20 {
				t.Errorf("Verify took %d MiB of memory for a commit of %d octets, want at most 4", got>>20, len(raw))
			}
		})
	}
}
