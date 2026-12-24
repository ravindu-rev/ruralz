// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// The packets here are built octet by octet (RFC 9580), as a hostile author
// builds them and the library writes none.

// newPacket returns a packet of the type typ.
func newPacket(typ byte, body []byte) []byte {
	b := binary.BigEndian.AppendUint32([]byte{0xC0 | typ, 0xFF}, uint32(len(body))) //nolint:gosec // G115: no body has 4 GiB.
	return append(b, body...)
}

// newSubpacket returns a subpacket of the type typ.
func newSubpacket(typ byte, body ...byte) []byte {
	b := binary.BigEndian.AppendUint32([]byte{0xFF}, uint32(len(body)+1)) //nolint:gosec // G115: no body has 4 GiB.
	return append(append(b, typ), body...)
}

// signatureHead returns a signature up to its hashed subpackets, whose
// length is n: of a document, by an RSA key over SHA-256.
func signatureHead(version byte, n int) []byte {
	b := []byte{version, 0, 1, 8}
	if version == 6 {
		return binary.BigEndian.AppendUint32(b, uint32(n)) //nolint:gosec // G115: no signature has 4 GiB.
	}
	return binary.BigEndian.AppendUint16(b, uint16(n)) //nolint:gosec // G115: the tests keep below 64 KiB.
}

// newSignature returns a whole signature of version 4 with the given hashed
// subpackets beside its time and its issuer, a key nobody has.
func newSignature(subpackets ...byte) []byte {
	hashed, unhashed := append(newSubpacket(2, 0x68, 0, 0, 0), subpackets...), newSubpacket(16, 1, 2, 3, 4, 5, 6, 7, 8)
	b := append(signatureHead(4, len(hashed)), hashed...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(unhashed))) //nolint:gosec // G115: the tests keep below 64 KiB.
	// Two octets of the hash and an RSA signature of one bit.
	return append(append(b, unhashed...), 0, 0, 0, 1, 1)
}

// nestedSignature returns a signature that holds another one, which holds
// another one, and so on, of size octets or a little less.
func nestedSignature(version byte, size int) []byte {
	head := len(signatureHead(version, 0))
	// A signature is its head, then the header of a subpacket and the next.
	step := head + len(newSubpacket(subpacketSignature))
	b := make([]byte, 0, size)
	for n := (size - head) / step; n > 0; n-- {
		b = append(b, signatureHead(version, n*step)...)
		b = append(b, 0xFF)
		b = binary.BigEndian.AppendUint32(b, uint32(n*step-5)) //nolint:gosec // G115: size is below 4 GiB.
		b = append(b, subpacketSignature)
	}
	return append(b, signatureHead(version, 0)...)
}

// armored returns packets as an armored block of the type typ, with the
// given header lines.
func armored(t testing.TB, typ string, packets []byte, headers ...string) string {
	t.Helper()
	var b bytes.Buffer
	w, err := armor.Encode(&b, typ, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(packets); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	begin, rest, ok := strings.Cut(b.String(), "\n\n")
	if !ok {
		t.Fatalf("the armor has no blank line: %.80q", b.String())
	}
	return begin + "\n" + strings.Join(append(headers, ""), "\n") + "\n" + rest
}

// unarmored returns the packets of the armored block text, one by one.
func unarmored(t testing.TB, text string) [][]byte {
	t.Helper()
	block, err := armor.Decode(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for packets := packet.NewOpaqueReader(block.Body); ; {
		p, err := packets.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, newPacket(p.Tag, p.Contents))
	}
}

// bounded runs fn, which reads size octets of what may be hostile, and checks
// that it allocates in proportion to them: at most 2 KiB for each, twice what
// the smallest packets take, and 1 MiB.
func bounded(t testing.TB, size int, fn func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	if got, most := after.TotalAlloc-before.TotalAlloc, uint64(1<<20+2<<10*size); got > most { //nolint:gosec // G115: size is not negative.
		t.Errorf("%d octets took %d MiB of memory, want at most %d MiB", size, got>>20, most>>20)
	}
}

// partialPadding returns a padding packet of partial lengths over the given
// packets, which it hides from a reader that knows the packet's length only.
func partialPadding(t testing.TB, packets []byte) []byte {
	t.Helper()
	size := 0
	for 1<<size < len(packets) {
		size++
	}
	if size > 30 {
		t.Fatalf("%d octets are more than one part holds", len(packets))
	}
	b := append([]byte{0xC0 | packetPadding, 224 + byte(size)}, packets...)
	return append(b, make([]byte, 1<<size-len(packets)+1)...)
}

// hostileSignatures returns the packets of signatures that crash the library
// or have it take memory out of proportion, by what they do.
func hostileSignatures(t testing.TB) map[string][]byte {
	nested := nestedSignature(6, 128<<10)
	return map[string][]byte{
		"a subpacket without its value":           newPacket(packetSignature, append(signatureHead(4, 2), 1, 4)),
		"4 GiB of subpackets announced":           newPacket(packetSignature, []byte{6, 0, 1, 8, 0xFF, 0xFF, 0xFF, 0xFF}),
		"nested in version 4":                     newPacket(packetSignature, nestedSignature(4, 64<<10-1)),
		"nested in version 6":                     newPacket(packetSignature, nested),
		"nested in the unhashed subpackets":       newPacket(packetSignature, slices.Concat(signatureHead(6, 6), []byte{5, 2, 0x68, 0, 0, 0}, binary.BigEndian.AppendUint32(nil, uint32(len(nested)+6)), newSubpacket(subpacketSignature, nested...))), //nolint:gosec // G115: 128 KiB.
		"nested in a critical subpacket":          newPacket(packetSignature, slices.Concat(signatureHead(6, len(nested)+6), newSubpacket(subpacketSignature|subpacketCritical, nested...))),
		"nested after the end of a signature":     newPacket(packetSignature, append(newSignature(), newPacket(packetSignature, nested)...)),
		"nested in padding of partial lengths":    partialPadding(t, newPacket(packetSignature, nested)),
		"nested in the second of two signatures":  append(newPacket(packetSignature, newSignature()), newPacket(packetSignature, nested)...),
		"a signature that holds one of its kind":  newPacket(packetSignature, newSignature(newSubpacket(subpacketSignature, newSignature()...)...)),
		"thousands of signatures by a stranger":   bytes.Repeat(newPacket(packetSignature, newSignature()), 10_000),
		"thousands of signatures of an old kind":  bytes.Repeat([]byte{0xC0 | packetSignature, 1, 3}, 200_000),
		"thousands of notations":                  newPacket(packetSignature, newSignature(bytes.Repeat(newSubpacket(20, 0x80, 0, 0, 0, 0, 1, 0, 0, 'a'), 4_000)...)),
		"data that expands":                       newPacket(8, append([]byte{1}, make([]byte, 1<<10)...)),
		"a packet longer than the block":          {0xC0 | packetSignature, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		"a signature that ends in its subpackets": newPacket(packetSignature, append(signatureHead(4, 200), 5, 2)),
	}
}

// TestOpenPGPRefusesHostileSignatures refuses a commit whose signature is
// made to crash its reader or to exhaust the memory of the leader, which
// reads every commit of a tracked branch before it knows who made it.
func TestOpenPGPRefusesHostileSignatures(t *testing.T) {
	key := parse(t, string(fixture(t, "openpgp-ed25519.asc")))
	signatures := map[string]string{}
	for name, packets := range hostileSignatures(t) {
		signatures[name] = armored(t, openpgp.SignatureType, packets)
	}
	stranger := newPacket(packetSignature, newSignature())
	long := "Comment: " + strings.Repeat("x", 700<<10)
	signatures["a header line of 700 KiB"] = armored(t, openpgp.SignatureType, stranger, long)
	signatures["a header line of 700 KiB in a second block"] = "-----BEGIN PGP" + strings.Repeat("x", 200) + "\n\n" + armored(t, openpgp.SignatureType, stranger, long)
	signatures["70,000 header lines"] = armored(t, openpgp.SignatureType, stranger, slices.Repeat([]string{"Comment: x"}, 70_000)...)
	for name, signature := range signatures {
		t.Run(name, func(t *testing.T) {
			raw := withSignature(unsigned, signature)
			bounded(t, len(raw), func() {
				if _, err := verify(t, raw, key); !errors.Is(err, ErrUnverified) || errors.Is(err, errPanicked) {
					t.Errorf("Verify = %.200v, want ErrUnverified", err)
				}
			})
		})
	}
}

// TestOpenPGPRefusesHostileKeys refuses a public key block made the same
// ways, and one with the private part of a key or of a subkey.
func TestOpenPGPRefusesHostileKeys(t *testing.T) {
	good := unarmored(t, string(fixture(t, "openpgp-ed25519.asc")))
	made := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cfg := &packet.Config{Time: func() time.Time { return made }, Algorithm: packet.PubKeyAlgoEdDSA}
	e, err := openpgp.NewEntity("Dana Author", "", "dana@example.test", cfg)
	if err != nil {
		t.Fatal(err)
	}
	var private bytes.Buffer
	if err := e.SerializePrivate(&private, cfg); err != nil {
		t.Fatal(err)
	}
	privates := unarmored(t, armored(t, openpgp.PublicKeyType, private.Bytes()))
	if len(good) != 5 || len(privates) != 5 {
		t.Fatalf("the keys have %d and %d packets, want a key, its user, a subkey and a signature after each of the last two", len(good), len(privates))
	}
	for name, tt := range map[string]struct {
		packets [][]byte
		want    string
	}{
		"nested in the binding of its subkey":  {append(slices.Clone(good[:4]), newPacket(packetSignature, nestedSignature(6, 40<<10))), "holds another one where none does"},
		"nested in the certification":          {slices.Concat(good[:2], [][]byte{newPacket(packetSignature, nestedSignature(4, 40<<10))}, good[3:]), "holds another one where none does"},
		"nested in padding of partial lengths": {slices.Concat(good[:1], [][]byte{partialPadding(t, newPacket(packetSignature, nestedSignature(6, 30<<10)))}, good[4:]), "without any identities"},
		"data after a user ID's signature":     {slices.Concat(good[:2], [][]byte{newPacket(packetSignature, append(newSignature(), 0))}, good[3:]), "goes on after its last field"},
		"compressed packets":                   {append(slices.Clone(good), newPacket(8, []byte{0})), "a packet of type 8"},
		"thousands of user IDs":                {append([][]byte{good[0]}, bytes.Repeat([]byte{0xC0 | packetUserID, 0}, 20_000)), "without any identities"},
		"no key":                               {good[1:], "not a public/private key"},
		"nothing but padding":                  {[][]byte{newPacket(packetPadding, make([]byte, 10))}, "holds 0 keys"},
		"two keys":                             {append(slices.Clone(good), unarmored(t, string(fixture(t, "openpgp-rsa.asc")))...), "holds 2 keys"},
		"a private key":                        {privates, "private key"},
		"a private subkey":                     {append(slices.Clone(good[:3]), privates[3:]...), "private key"},
	} {
		t.Run(name, func(t *testing.T) {
			text := armored(t, openpgp.PublicKeyType, bytes.Join(tt.packets, nil))
			bounded(t, len(text), func() {
				if _, err := ParseKey(text); !errors.Is(err, ErrKey) || errors.Is(err, errPanicked) || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("ParseKey = %.200v, want ErrKey naming %q", err, tt.want)
				}
			})
		})
	}
}

// TestOpenPGPReadsEveryForm verifies a commit whatever harmless its signature
// and the key block hold beside what they need: other packets that a reader
// has to ignore, signatures of others and of kinds the library does not know,
// header lines and the line ends of Windows.
func TestOpenPGPReadsEveryForm(t *testing.T) {
	block := string(fixture(t, "openpgp-ed25519.asc"))
	dana := parse(t, block)
	c, err := ParseCommit(fixture(t, "openpgp-ed25519.commit"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := ParseCommit(fixture(t, "openpgp-rsa.commit"))
	if err != nil {
		t.Fatal(err)
	}
	mine, theirs := unarmored(t, string(c.signature)), unarmored(t, string(other.signature))
	ignored := [][]byte{newPacket(packetMarker, []byte("PGP")), newPacket(packetTrust, []byte{1}), newPacket(packetPadding, make([]byte, 7)), newPacket(63, []byte("private use"))}
	unknown := [][]byte{newPacket(packetSignature, append([]byte{3, 5, 0x10}, make([]byte, 16)...)), newPacket(packetSignature, append([]byte{4, 0x10, 99, 8}, make([]byte, 16)...))}
	for name, packets := range map[string][][]byte{
		"alone":                     mine,
		"behind another's":          append(slices.Clone(theirs), mine...),
		"among packets to ignore":   slices.Concat(ignored, mine, ignored),
		"among signatures unknown":  slices.Concat(unknown, mine, unknown),
		"before one that is broken": append(slices.Clone(mine), newPacket(packetSignature, newSignature())),
	} {
		raw := withSignature(string(c.payload), armored(t, openpgp.SignatureType, bytes.Join(packets, nil), "Version: GnuPG v2", "Comment: a: b", "no header line"))
		if got, err := verify(t, raw, dana); err != nil || got != dana {
			t.Errorf("a signature %s: Verify = %+v, %v", name, got, err)
		}
	}
	good := unarmored(t, block)
	for name, text := range map[string]string{
		"with header lines":                    armored(t, openpgp.PublicKeyType, bytes.Join(good, nil), "Version: GnuPG v2", "Comment: "+strings.Repeat("x", 300)),
		"with the line ends of Windows":        strings.ReplaceAll(block, "\n", "\r\n"),
		"among packets to ignore":              armored(t, openpgp.PublicKeyType, bytes.Join(slices.Concat(ignored, good[:1], ignored, good[1:4], ignored, good[4:], ignored), nil)),
		"with certifications of kinds unknown": armored(t, openpgp.PublicKeyType, bytes.Join(slices.Concat(good[:3], unknown, good[3:]), nil)),
		"with a stranger's certification":      armored(t, openpgp.PublicKeyType, bytes.Join(slices.Concat(good[:3], [][]byte{newPacket(packetSignature, certification())}, good[3:]), nil)),
	} {
		key, err := ParseKey(text)
		if err != nil || key.Fingerprint != dana.Fingerprint {
			t.Errorf("a key %s: ParseKey = %s, %v, want %s", name, key.Fingerprint, err, dana.Fingerprint)
			continue
		}
		if got, err := verify(t, fixture(t, "openpgp-ed25519.commit"), key); err != nil || got != key {
			t.Errorf("a key %s: Verify = %+v, %v", name, got, err)
		}
	}
}

// certification returns a stranger's signature over a user ID.
func certification() []byte {
	b := newSignature()
	b[1] = 0x10
	return b
}

// TestOpenPGPContainsPanics reports a panic of the library as an error, for
// a commit and for a key, so that no commit ends the leader.
func TestOpenPGPContainsPanics(t *testing.T) {
	if err := contain(func() error { panic("index out of range") }); !errors.Is(err, errPanicked) || !strings.Contains(err.Error(), "index out of range") {
		t.Errorf("contain = %v, want errPanicked", err)
	}
	r, err := NewKeyring([]Key{parse(t, string(fixture(t, "openpgp-ed25519.asc")))}, func() time.Time { panic("no time") })
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseCommit(fixture(t, "openpgp-ed25519.commit"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Verify(c); !errors.Is(err, ErrUnverified) || !errors.Is(err, errPanicked) {
		t.Errorf("Verify = %v, want ErrUnverified", err)
	}
}
