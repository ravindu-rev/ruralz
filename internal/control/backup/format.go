// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package backup is Ruralz Control's backup and restore
// (docs/architecture/04-control-plane-and-gitops.md "Backup, restore and
// postgres"). A backup file, ruralz.backup.v1, holds the magic line
// "ruralz.backup.v1", a header in canonical JSON after its 4-byte
// big-endian length, the Control Store's backup stream encrypted in
// chunks, and a trailer: the online key's Signed manifest after its
// 4-byte length. The leader seals a random 256-bit data key to every
// recipient public key backup.recipientFiles[] names with HPKE (RFC 9180)
// in base mode, DHKEM(X25519 or P-256, HKDF-SHA256), HKDF-SHA256 and
// AES-256-GCM, info "ruralz backup v1", and encrypts the stream under the
// data key in 64 KiB AES-256-GCM chunks, each framed as a flag byte, 1 on
// the last chunk, a 4-byte length and the ciphertext. A chunk's nonce is
// its 8-byte big-endian counter, three zero bytes and the last-chunk flag,
// and its additional data the header digest, so a reordered, cut,
// extended or re-headed stream fails to open. The manifest signs the
// SHA-256 digests of the header bytes, magic and length included, and of
// the plaintext stream, the index and the storeEpoch.
package backup

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Format is the backup file format.
const Format = "ruralz.backup.v1"

// Layout of a backup file.
const (
	magic = Format + "\n"
	// ChunkSize is the plaintext of every chunk but the last.
	ChunkSize = 64 << 10
	// tagSize is the AES-256-GCM tag of a chunk.
	tagSize   = 16
	maxHeader = 1 << 20
	// maxTrailer bounds the Signed manifest.
	maxTrailer  = 64 << 10
	dataKeySize = 32
	hpkeInfo    = "ruralz backup v1"
	flagChunk   = 0
	flagLast    = 1
)

// ErrFormat reports a file that is not a well-formed backup: a wrong
// magic line, a malformed header, frame or trailer, a truncated or
// extended file, or a chunk that does not open.
var ErrFormat = errors.New("backup: not a well-formed ruralz.backup.v1 file")

// Header is a backup's header, in the clear: what the backup is, the
// trust it verifies through, and the data key sealed to each recipient.
type Header struct {
	Format string `json:"format"`
	// ID is the backup's ULID.
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	// Index is the Raft index the backup is consistent at. Version is its
	// Control Store version, which no older binary restores, and
	// BinaryVersion the writing binary's.
	Index         uint64 `json:"index"`
	Version       string `json:"version"`
	BinaryVersion string `json:"binaryVersion"`
	// StoreEpoch and ServerCAFingerprint name the backed-up deployment,
	// as a retirement record names it.
	StoreEpoch          signed.Time `json:"storeEpoch"`
	ServerCAFingerprint string      `json:"serverCaFingerprint"`
	// AnchorSet is the accepted anchor set, whose online keys verify the
	// manifest, and RootChain the trust root's chain, whose newest root
	// signed it.
	AnchorSet  signed.Envelope  `json:"anchorSet"`
	RootChain  signed.RootChain `json:"rootChain"`
	Recipients []RecipientEntry `json:"recipients"`
}

// RecipientEntry is the data key sealed to one recipient: the
// recipient's key ID, its KEM, the HPKE encapsulated key and the sealed
// data key.
type RecipientEntry struct {
	KeyID     string `json:"keyId"`
	KEM       uint16 `json:"kem"`
	Enc       []byte `json:"enc"`
	SealedKey []byte `json:"sealedKey"`
}

// validate checks the header's members.
func (h Header) validate() error {
	switch {
	case h.Format != Format:
		return fmt.Errorf("format %q is not %s", h.Format, Format)
	case h.Index == 0:
		return errors.New("index 0")
	case h.Created.IsZero() || h.Version == "" || h.BinaryVersion == "":
		return errors.New("created, version and binaryVersion are required")
	case !signed.IsDigest(h.ServerCAFingerprint):
		return fmt.Errorf("serverCaFingerprint %q is not a SHA-256 digest", h.ServerCAFingerprint)
	case len(h.AnchorSet.Payload) == 0 || len(h.RootChain.Roots) == 0:
		return errors.New("the anchor set and root chain are required")
	case len(h.Recipients) == 0:
		return errors.New("no recipients")
	}
	if _, err := controlstore.ParseVersion(h.Version); err != nil {
		return fmt.Errorf("version: %w", err)
	}
	if _, err := ulid.Parse(h.ID); err != nil {
		return fmt.Errorf("id: %w", err)
	}
	if _, err := h.StoreEpoch.Nanos(); err != nil {
		return fmt.Errorf("storeEpoch: %w", err)
	}
	seen := map[string]bool{}
	for _, r := range h.Recipients {
		if !signed.IsDigest(r.KeyID) || (r.KEM != KEMX25519 && r.KEM != KEMP256) || len(r.Enc) == 0 || len(r.SealedKey) == 0 || seen[r.KeyID] {
			return fmt.Errorf("recipient %q is malformed or listed twice", r.KeyID)
		}
		seen[r.KeyID] = true
	}
	return nil
}

// encodeHeader returns the header's bytes as the file holds them: the
// magic line, the 4-byte length and the canonical JSON.
func encodeHeader(h Header) ([]byte, error) {
	if err := h.validate(); err != nil {
		return nil, fmt.Errorf("backup: header: %w", err)
	}
	js, err := signed.Canonical(h)
	if err != nil {
		return nil, fmt.Errorf("backup: header: %w", err)
	}
	if len(js) > maxHeader {
		return nil, fmt.Errorf("backup: a header of %d bytes", len(js))
	}
	out := make([]byte, 0, len(magic)+4+len(js))
	out = append(out, magic...)
	out = binary.BigEndian.AppendUint32(out, uint32(len(js))) //nolint:gosec // G115: bounded by maxHeader above.
	return append(out, js...), nil
}

// digestText returns sha256: and the hex of a SHA-256 sum.
func digestText(sum []byte) string { return "sha256:" + hex.EncodeToString(sum) }

// readHeader reads the magic line and header, and returns the header
// with the SHA-256 of its bytes.
func readHeader(br *bufio.Reader) (Header, [sha256.Size]byte, error) {
	var zero [sha256.Size]byte
	head := make([]byte, len(magic)+4)
	if _, err := io.ReadFull(br, head); err != nil || string(head[:len(magic)]) != magic {
		return Header{}, zero, fmt.Errorf("%w: no %s magic line", ErrFormat, Format)
	}
	n := binary.BigEndian.Uint32(head[len(magic):])
	if n == 0 || n > maxHeader {
		return Header{}, zero, fmt.Errorf("%w: a header of %d bytes", ErrFormat, n)
	}
	js := make([]byte, n)
	if _, err := io.ReadFull(br, js); err != nil {
		return Header{}, zero, fmt.Errorf("%w: a truncated header", ErrFormat)
	}
	if err := jsonval.Validate(js, jsonval.ScanOptions{}); err != nil {
		return Header{}, zero, fmt.Errorf("%w: header: %w", ErrFormat, err)
	}
	dec := json.NewDecoder(bytes.NewReader(js))
	dec.DisallowUnknownFields()
	var h Header
	if err := dec.Decode(&h); err != nil {
		return Header{}, zero, fmt.Errorf("%w: header: %w", ErrFormat, err)
	}
	if err := h.validate(); err != nil {
		return Header{}, zero, fmt.Errorf("%w: header: %w", ErrFormat, err)
	}
	sum := sha256.New()
	sum.Write(head)
	sum.Write(js)
	var d [sha256.Size]byte
	copy(d[:], sum.Sum(nil))
	return h, d, nil
}

// newAEAD returns the chunk cipher of a data key.
func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != dataKeySize {
		return nil, fmt.Errorf("backup: a data key of %d bytes", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// nonce returns chunk n's nonce: the counter, three zero bytes and the
// last-chunk flag.
func nonce(n uint64, last bool) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint64(b, n)
	if last {
		b[11] = 1
	}
	return b
}

// sealer encrypts the plaintext stream into chunks as it is written,
// keeping one chunk back so the last carries its flag.
type sealer struct {
	w     io.Writer
	aead  cipher.AEAD
	aad   []byte
	buf   []byte
	n     uint64
	plain hash.Hash
	size  int64
}

// newSealer returns a sealer writing chunks to w.
func newSealer(w io.Writer, key, aad []byte) (*sealer, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &sealer{w: w, aead: aead, aad: aad, buf: make([]byte, 0, 2*ChunkSize), plain: sha256.New()}, nil
}

// Write buffers p, sealing every chunk once more plaintext follows it.
func (s *sealer) Write(p []byte) (int, error) {
	s.plain.Write(p)
	s.size += int64(len(p))
	s.buf = append(s.buf, p...)
	for len(s.buf) > ChunkSize {
		if err := s.emit(s.buf[:ChunkSize], false); err != nil {
			return 0, err
		}
		s.buf = append(s.buf[:0], s.buf[ChunkSize:]...)
	}
	return len(p), nil
}

// Close seals the last chunk, which may be empty.
func (s *sealer) Close() error { return s.emit(s.buf, true) }

// emit writes one chunk frame.
func (s *sealer) emit(p []byte, last bool) error {
	ct := s.aead.Seal(nil, nonce(s.n, last), p, s.aad)
	s.n++
	frame := make([]byte, 5, 5+len(ct))
	if last {
		frame[0] = flagLast
	}
	binary.BigEndian.PutUint32(frame[1:], uint32(len(ct))) //nolint:gosec // G115: at most ChunkSize plus the tag.
	if _, err := s.w.Write(append(frame, ct...)); err != nil {
		return err
	}
	return nil
}

// plaintextDigest returns the digest of everything written.
func (s *sealer) plaintextDigest() string { return digestText(s.plain.Sum(nil)) }

// readFrame reads one chunk frame and returns its flag and ciphertext;
// a non-last chunk carries exactly ChunkSize of plaintext.
func readFrame(br *bufio.Reader, buf []byte) (bool, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		return false, nil, fmt.Errorf("%w: a truncated stream", ErrFormat)
	}
	last := head[0] == flagLast
	n := binary.BigEndian.Uint32(head[1:])
	switch {
	case head[0] != flagChunk && head[0] != flagLast:
		return false, nil, fmt.Errorf("%w: chunk flag %d", ErrFormat, head[0])
	case !last && n != ChunkSize+tagSize, last && (n < tagSize || n > ChunkSize+tagSize):
		return false, nil, fmt.Errorf("%w: a chunk of %d bytes", ErrFormat, n)
	}
	if cap(buf) < int(n) {
		buf = make([]byte, n)
	}
	buf = buf[:n]
	if _, err := io.ReadFull(br, buf); err != nil {
		return false, nil, fmt.Errorf("%w: a truncated chunk", ErrFormat)
	}
	return last, buf, nil
}

// opener decrypts the chunks of a stream, yielding the plaintext; after
// the last chunk it reads the trailer and returns io.EOF.
type opener struct {
	br      *bufio.Reader
	aead    cipher.AEAD
	aad     []byte
	n       uint64
	pending []byte
	buf     []byte
	done    bool
	plain   hash.Hash
	trailer signed.Envelope
}

// newOpener returns an opener reading chunks from br.
func newOpener(br *bufio.Reader, key, aad []byte) (*opener, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &opener{br: br, aead: aead, aad: aad, plain: sha256.New()}, nil
}

// Read yields plaintext, opening the next chunk when the last is spent.
func (o *opener) Read(p []byte) (int, error) {
	for len(o.pending) == 0 {
		if o.done {
			return 0, io.EOF
		}
		last, ct, err := readFrame(o.br, o.buf)
		if err != nil {
			return 0, err
		}
		o.buf = ct
		pt, err := o.aead.Open(ct[:0], nonce(o.n, last), ct, o.aad)
		if err != nil {
			return 0, fmt.Errorf("%w: chunk %d does not open", ErrFormat, o.n)
		}
		o.n++
		o.plain.Write(pt)
		o.pending = pt
		if last {
			o.done = true
			if o.trailer, err = readTrailer(o.br); err != nil {
				return 0, err
			}
		}
	}
	n := copy(p, o.pending)
	o.pending = o.pending[n:]
	return n, nil
}

// finish reads the rest of the plaintext and returns its digest, with
// the trailer.
func (o *opener) finish() (string, signed.Envelope, error) {
	if _, err := io.Copy(io.Discard, o); err != nil {
		return "", signed.Envelope{}, err
	}
	return digestText(o.plain.Sum(nil)), o.trailer, nil
}

// skipChunks reads the chunk frames without opening them, through the
// last, then the trailer.
func skipChunks(br *bufio.Reader) (signed.Envelope, error) {
	var buf []byte
	for {
		last, ct, err := readFrame(br, buf)
		if err != nil {
			return signed.Envelope{}, err
		}
		buf = ct
		if last {
			return readTrailer(br)
		}
	}
}

// readTrailer reads the Signed manifest, which ends the file.
func readTrailer(br *bufio.Reader) (signed.Envelope, error) {
	var head [4]byte
	if _, err := io.ReadFull(br, head[:]); err != nil {
		return signed.Envelope{}, fmt.Errorf("%w: no trailer", ErrFormat)
	}
	n := binary.BigEndian.Uint32(head[:])
	if n == 0 || n > maxTrailer {
		return signed.Envelope{}, fmt.Errorf("%w: a trailer of %d bytes", ErrFormat, n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(br, b); err != nil {
		return signed.Envelope{}, fmt.Errorf("%w: a truncated trailer", ErrFormat)
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		return signed.Envelope{}, fmt.Errorf("%w: bytes after the trailer", ErrFormat)
	}
	env, err := signed.ParseEnvelope(b)
	if err != nil {
		return signed.Envelope{}, fmt.Errorf("%w: trailer: %w", ErrFormat, err)
	}
	return env, nil
}

// encodeTrailer returns the trailer frame of a Signed manifest.
func encodeTrailer(env signed.Envelope) ([]byte, error) {
	b, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	if len(b) > maxTrailer {
		return nil, fmt.Errorf("backup: a trailer of %d bytes", len(b))
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...), nil //nolint:gosec // G115: bounded by maxTrailer above.
}

// verifyManifest checks a manifest against its header: the header's
// anchor set verifies against the newest root of its chain and names the
// header's storeEpoch and server CA; an online key it lists signed the
// manifest; and the manifest names the header digest, index and
// storeEpoch. The chain itself is anchored by the caller.
func verifyManifest(h Header, headerDigest string, env signed.Envelope) (signed.AnchorSet, signed.BackupManifest, error) {
	set, err := h.RootChain.OpenAnchorSet(h.AnchorSet)
	if err != nil {
		return signed.AnchorSet{}, signed.BackupManifest{}, fmt.Errorf("the backup's anchor set: %w", err)
	}
	if !set.StoreEpoch.Equal(h.StoreEpoch.Time) || set.ServerCAFingerprint != h.ServerCAFingerprint {
		return signed.AnchorSet{}, signed.BackupManifest{}, errors.New("the backup's anchor set names another storeEpoch or server CA than its header")
	}
	keys, err := set.Keys()
	if err != nil {
		return signed.AnchorSet{}, signed.BackupManifest{}, err
	}
	var m signed.BackupManifest
	if err := signed.Open(env, keys, &m); err != nil {
		return signed.AnchorSet{}, signed.BackupManifest{}, fmt.Errorf("the manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return signed.AnchorSet{}, signed.BackupManifest{}, fmt.Errorf("the manifest: %w", err)
	}
	if m.HeaderDigest != headerDigest || m.Index != h.Index || !m.StoreEpoch.Equal(h.StoreEpoch.Time) {
		return signed.AnchorSet{}, signed.BackupManifest{}, errors.New("the manifest names another header, index or storeEpoch")
	}
	return set, m, nil
}
