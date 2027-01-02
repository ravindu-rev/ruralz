// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	pgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// Types of an OpenPGP packet (RFC 9580 section 5). A reader ignores markers,
// trust packets and padding, and any packet of a type it does not know from
// packetNonCritical on.
const (
	packetSignature     = 2
	packetPrivateKey    = 5
	packetPublicKey     = 6
	packetPrivateSubkey = 7
	packetMarker        = 10
	packetTrust         = 12
	packetUserID        = 13
	packetPublicSubkey  = 14
	packetUserAttribute = 17
	packetPadding       = 21
	packetNonCritical   = 40
)

// Types of a signature's subpacket (RFC 9580 section 5.2.3.7):
// subpacketSignature holds another signature, and subpacketCritical is the
// flag beside any type.
const (
	subpacketSignature = 32
	subpacketCritical  = 0x80
)

var (
	// errMalformed reports text that is not whole OpenPGP data of its kind.
	errMalformed = errors.New("malformed OpenPGP data")
	// errPanicked reports OpenPGP data the library panicked on.
	errPanicked = errors.New("the OpenPGP library failed")
)

// parseOpenPGP parses an ASCII-armored public key block of one key.
func parseOpenPGP(text string) (Key, *openpgp.Entity, error) {
	if strings.Count(text, "-----BEGIN PGP") != 1 {
		return Key{}, nil, fmt.Errorf("%w: it holds more than one block", ErrKey)
	}
	var list openpgp.EntityList
	if err := contain(func() error {
		// The signature that binds a signing subkey to its key holds one
		// the subkey made (RFC 9580 section 5.2.1.9).
		b, err := readBlock([]byte(text), openpgp.PublicKeyType, 1, packetPublicKey, packetSignature, packetUserID, packetPublicSubkey, packetUserAttribute)
		if err != nil {
			return err
		}
		list, err = openpgp.ReadKeyRing(b)
		return err
	}); err != nil {
		return Key{}, nil, fmt.Errorf("%w: %w", ErrKey, err)
	}
	if len(list) != 1 {
		return Key{}, nil, fmt.Errorf("%w: the block holds %d keys, want one", ErrKey, len(list))
	}
	e := list[0]
	return Key{Kind: KindOpenPGP, Fingerprint: openPGPFingerprint(e), Public: strings.TrimSpace(text) + "\n"}, e, nil
}

// openPGPFingerprint returns the fingerprint of e's primary key.
func openPGPFingerprint(e *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
}

// verifyOpenPGP returns the key of the ring that signed c.
func (r *Keyring) verifyOpenPGP(c *Commit) (signer *openpgp.Entity, err error) {
	if len(r.pgp) == 0 {
		return nil, errors.New("no OpenPGP key is registered")
	}
	err = contain(func() error {
		b, err := readBlock(c.signature, openpgp.SignatureType, 0, packetSignature)
		if err != nil {
			return err
		}
		signer, err = openpgp.CheckDetachedSignature(r.pgp, bytes.NewReader(c.payload), b, &packet.Config{Time: r.now})
		return err
	})
	return signer, err
}

// contain runs fn, which has the library read what anyone who may push a
// commit wrote, and returns a panic as an error matching errPanicked. It is a
// backstop for a fault of the library not yet known: the leader reads the
// commits of a tracked branch, so one it panics on would end each replica in
// turn. The error has the value of the panic: fn reads a commit or a public key,
// and nothing of a secret or a request.
func contain(fn func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: %v", errPanicked, v)
		}
	}()
	return fn()
}

// readBlock returns the packets of the armored block that text begins with,
// for the library to read in time and memory proportional to their size. The
// block is of the armor type typ and made of packets of the given types,
// whose signatures hold others at most nested deep.
//
// The library alone gives no such bound. It parses a signature that another
// one holds before it knows the key, and copies it at every level, which for
// signatures nested in a commit of 1 MiB comes to gigabytes. And it takes
// what a packet holds beyond its fields for the next packet, so none is known
// by its length alone. Here each packet is checked, written with its length
// and read by itself, which has to consume it whole.
func readBlock(text []byte, typ string, nested int, types ...uint8) (io.Reader, error) {
	body, err := unarmor(text, typ)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for packets := packet.NewOpaqueReader(body); ; {
		p, err := packets.Next()
		switch {
		case errors.Is(err, io.EOF):
			return &out, nil
		case err != nil:
			return nil, fmt.Errorf("%w: %w", errMalformed, err)
		case p.Tag == packetMarker, p.Tag == packetTrust, p.Tag == packetPadding, p.Tag >= packetNonCritical:
			continue
		case p.Tag == packetPrivateKey, p.Tag == packetPrivateSubkey:
			return nil, errors.New("it holds a private key")
		case !slices.Contains(types, p.Tag):
			return nil, fmt.Errorf("%w: a packet of type %d in a %s", errMalformed, p.Tag, typ)
		case p.Tag == packetSignature:
			if err := checkNested(p.Contents, nested); err != nil {
				return nil, err
			}
		}
		start := out.Len()
		if err := p.Serialize(&out); err != nil {
			return nil, fmt.Errorf("%w: %w", errMalformed, err)
		}
		alone := bytes.NewReader(out.Bytes()[start:])
		_, err = packet.Read(alone)
		switch {
		case errors.As(err, new(pgperrors.UnsupportedError)):
			// Such as a signature of version 3 or of an algorithm the
			// library does not know. It skips these too.
			out.Truncate(start)
		case err != nil:
			return nil, fmt.Errorf("%w: %w", errMalformed, err)
		case alone.Len() != 0:
			return nil, fmt.Errorf("%w: a packet of type %d goes on after its last field", errMalformed, p.Tag)
		}
	}
}

// unarmor returns the data of the armored block that text begins with, which
// is of the armor type typ. It leaves out the block's header lines, such as
// Version and Comment: nothing reads them, and the library copies a long one
// again for every 100 bytes of it.
func unarmor(text []byte, typ string) (io.Reader, error) {
	begin := "-----BEGIN " + typ + "-----"
	line, rest, _ := bytes.Cut(text, []byte("\n"))
	if string(bytes.TrimSpace(line)) != begin {
		return nil, fmt.Errorf("%w: it does not begin with %s", errMalformed, begin)
	}
	for len(bytes.TrimSpace(line)) != 0 {
		if len(rest) == 0 {
			return nil, fmt.Errorf("%w: nothing follows its header lines", errMalformed)
		}
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
	}
	block, err := armor.Decode(io.MultiReader(strings.NewReader(begin+"\n\n"), bytes.NewReader(rest)))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errMalformed, err)
	}
	return block.Body, nil
}

// checkNested checks that a signature, of whose packet b is the contents,
// holds others at most depth deep.
func checkNested(b []byte, depth int) error {
	// After four octets, the version first, come the hashed and the unhashed
	// subpackets, each behind their length of two octets, or four in version
	// 6 (RFC 9580 section 5.2.3).
	size := 2
	switch {
	case len(b) == 0 || b[0] < 4 || b[0] > 6:
		return nil // The library reads the version of any other one, no more.
	case b[0] == 6:
		size = 4
	}
	b = b[min(4, len(b)):]
	for range 2 {
		var n uint64
		for _, c := range b[:min(size, len(b))] {
			n = n<<8 | uint64(c)
		}
		b = b[min(size, len(b)):]
		if n > uint64(len(b)) {
			return fmt.Errorf("%w: a signature is cut short", errMalformed)
		}
		subpackets, err := packet.OpaqueSubpackets(b[:n])
		if err != nil {
			return fmt.Errorf("%w: %w", errMalformed, err)
		}
		b = b[n:]
		for _, s := range subpackets {
			if s.SubType&^subpacketCritical != subpacketSignature {
				continue
			}
			if depth == 0 {
				return errors.New("a signature holds another one where none does")
			}
			if err := checkNested(s.Contents, depth-1); err != nil {
				return err
			}
		}
	}
	return nil
}
