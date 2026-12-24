// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gitsig

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// parseOpenPGP parses an ASCII-armored public key block of one key.
func parseOpenPGP(text string) (Key, *openpgp.Entity, error) {
	if strings.Count(text, "-----BEGIN PGP") != 1 {
		return Key{}, nil, fmt.Errorf("%w: it holds more than one block", ErrKey)
	}
	list, err := openpgp.ReadArmoredKeyRing(strings.NewReader(text))
	if err != nil {
		return Key{}, nil, fmt.Errorf("%w: %w", ErrKey, err)
	}
	if len(list) != 1 {
		return Key{}, nil, fmt.Errorf("%w: the block holds %d keys, want one", ErrKey, len(list))
	}
	e := list[0]
	if e.PrivateKey != nil {
		return Key{}, nil, fmt.Errorf("%w: it is a private key", ErrKey)
	}
	return Key{Kind: KindOpenPGP, Fingerprint: openPGPFingerprint(e), Public: strings.TrimSpace(text) + "\n"}, e, nil
}

// openPGPFingerprint returns the fingerprint of e's primary key.
func openPGPFingerprint(e *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
}

// verifyOpenPGP returns the key of the ring that signed c.
func (r *Keyring) verifyOpenPGP(c *Commit) (*openpgp.Entity, error) {
	if len(r.pgp) == 0 {
		return nil, errors.New("no OpenPGP key is registered")
	}
	return openpgp.CheckArmoredDetachedSignature(r.pgp, bytes.NewReader(c.payload), bytes.NewReader(c.signature), &packet.Config{Time: r.now})
}
