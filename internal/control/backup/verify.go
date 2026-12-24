// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"bufio"
	"crypto/hpke"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Checked is a backup whose header and signature check out without its
// private key: what ruralz control backup verifies at creation, as the
// private keys that decrypt backups stay offline.
type Checked struct {
	Header       Header
	HeaderDigest string
	// AnchorSet is the header's anchor set, verified against the newest
	// root of the header's chain.
	AnchorSet signed.AnchorSet
	Manifest  signed.BackupManifest
	// Signer is the key ID of the online key that signed the manifest.
	Signer string
}

// Check reads a whole backup without opening its chunks: the header, the
// chunk frames through the last, and the trailer, whose manifest an
// online key of the header's anchor set signed over the header's digest,
// index and storeEpoch.
func Check(r io.Reader) (Checked, error) {
	br := bufio.NewReaderSize(r, ChunkSize+tagSize+5)
	h, d, err := readHeader(br)
	if err != nil {
		return Checked{}, err
	}
	env, err := skipChunks(br)
	if err != nil {
		return Checked{}, err
	}
	digest := digestText(d[:])
	set, m, err := verifyManifest(h, digest, env)
	if err != nil {
		return Checked{}, err
	}
	return Checked{Header: h, HeaderDigest: digest, AnchorSet: set, Manifest: m, Signer: env.KeyID}, nil
}

// Opened is a backup verified with a backup private key: every chunk
// opened, the plaintext's digest and the header's matching the manifest
// an online key of the header's anchor set signed. The header's trust is
// self-consistent; a restore anchors it in the root that signed its new
// anchor set.
type Opened struct {
	Checked
	dataKey []byte
	digest  [sha256.Size]byte
}

// Open verifies a backup with a private key matching one of its
// recipients, reading it whole.
func Open(r io.Reader, k Key) (*Opened, error) {
	br := bufio.NewReaderSize(r, ChunkSize+tagSize+5)
	h, d, err := readHeader(br)
	if err != nil {
		return nil, err
	}
	dataKey, err := openDataKey(h, k)
	if err != nil {
		return nil, err
	}
	op, err := newOpener(br, dataKey, d[:])
	if err != nil {
		return nil, err
	}
	plain, env, err := op.finish()
	if err != nil {
		return nil, err
	}
	digest := digestText(d[:])
	set, m, err := verifyManifest(h, digest, env)
	if err != nil {
		return nil, err
	}
	if m.PlaintextDigest != plain {
		return nil, errors.New("the backup's plaintext is not the stream its manifest signs")
	}
	return &Opened{Checked: Checked{Header: h, HeaderDigest: digest, AnchorSet: set, Manifest: m, Signer: env.KeyID}, dataKey: dataKey, digest: d}, nil
}

// openDataKey opens the data key sealed to k's recipient entry.
func openDataKey(h Header, k Key) ([]byte, error) {
	for _, e := range h.Recipients {
		if e.KeyID != k.KeyID {
			continue
		}
		if e.KEM != k.kem {
			return nil, fmt.Errorf("%w: recipient %s names KEM %#04x, the key is %#04x", ErrFormat, e.KeyID, e.KEM, k.kem)
		}
		kdf, aead := suite()
		rcpt, err := hpke.NewRecipient(e.Enc, k.priv, kdf, aead, []byte(hpkeInfo))
		if err != nil {
			return nil, fmt.Errorf("%w: the data key sealed to %s: %w", ErrFormat, e.KeyID, err)
		}
		key, err := rcpt.Open(nil, e.SealedKey)
		if err != nil || len(key) != dataKeySize {
			return nil, fmt.Errorf("%w: the data key sealed to %s does not open", ErrFormat, e.KeyID)
		}
		return key, nil
	}
	return nil, fmt.Errorf("the backup is not encrypted to key %s", k.KeyID)
}

// plaintext is the decrypted stream of an opened backup, read again for
// a restore: its header must be the one Open verified, and finish checks
// the plaintext against the verified digest.
type plaintext struct {
	o  *Opened
	op *opener
}

// reopen reads the backup again from r, yielding its plaintext stream.
func (o *Opened) reopen(r io.Reader) (*plaintext, error) {
	br := bufio.NewReaderSize(r, ChunkSize+tagSize+5)
	_, d, err := readHeader(br)
	if err != nil {
		return nil, err
	}
	if d != o.digest {
		return nil, errors.New("the backup changed after it was verified")
	}
	op, err := newOpener(br, o.dataKey, d[:])
	if err != nil {
		return nil, err
	}
	return &plaintext{o: o, op: op}, nil
}

// Read yields plaintext.
func (p *plaintext) Read(b []byte) (int, error) { return p.op.Read(b) }

// finish reads the rest and checks the plaintext is the verified stream.
func (p *plaintext) finish() error {
	plain, env, err := p.op.finish()
	if err != nil {
		return err
	}
	if plain != p.o.Manifest.PlaintextDigest || env.KeyID != p.o.Signer {
		return errors.New("the backup changed after it was verified")
	}
	return nil
}

// CheckRevocationList verifies a Node revocation list against a backup:
// an online key of the backup's anchor set signed it, at the backup's
// storeEpoch and at or after its index, so it lists every revocation the
// backup holds.
func CheckRevocationList(c Checked, env signed.Envelope) (signed.RevocationList, error) {
	keys, err := c.AnchorSet.Keys()
	if err != nil {
		return signed.RevocationList{}, err
	}
	var l signed.RevocationList
	if err := signed.Open(env, keys, &l); err != nil {
		return signed.RevocationList{}, fmt.Errorf("the revocation list: %w", err)
	}
	if err := l.Validate(); err != nil {
		return signed.RevocationList{}, fmt.Errorf("the revocation list: %w", err)
	}
	if !l.StoreEpoch.Equal(c.Header.StoreEpoch.Time) {
		return signed.RevocationList{}, errors.New("the revocation list is of another storeEpoch than the backup")
	}
	if l.Index < c.Header.Index {
		return signed.RevocationList{}, fmt.Errorf("the revocation list is at index %d, before the backup's %d", l.Index, c.Header.Index)
	}
	return l, nil
}
