// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"crypto/sha256"
	"fmt"
	"hash"
	"io"
)

// ObjectHeader describes a stored content object apart from its bytes: its
// kind, its format marker and its size.
type ObjectHeader struct {
	Kind   Kind   `json:"kind"`
	Format string `json:"format"`
	Size   int64  `json:"size"`
}

// Header returns the object's header.
func (o Object) Header() ObjectHeader {
	return ObjectHeader{Kind: o.Kind, Format: o.Format, Size: int64(len(o.Data))}
}

// Validate checks a header that came with bytes still to read, as
// Object.Validate checks a whole object.
func (h ObjectHeader) Validate() error {
	if h.Size < 0 {
		return fmt.Errorf("%w: an object of %d bytes", ErrInvalid, h.Size)
	}
	if h.Kind == KindAuditSegment && h.Size > MaxAuditSegmentBytes {
		return fmt.Errorf("%w: audit segment of %d bytes exceeds %d", ErrInvalid, h.Size, MaxAuditSegmentBytes)
	}
	return Object{Kind: h.Kind, Format: h.Format}.Validate()
}

// DigestReader hashes what is read through it, so a streamed object verifies
// itself without a second pass.
type DigestReader struct {
	r io.Reader
	h hash.Hash
}

// NewDigestReader wraps r.
func NewDigestReader(r io.Reader) *DigestReader { return &DigestReader{r: r, h: sha256.New()} }

// Read reads and hashes.
func (d *DigestReader) Read(p []byte) (int, error) {
	n, err := d.r.Read(p)
	d.h.Write(p[:n])
	return n, err
}

// Digest returns the digest of everything read.
func (d *DigestReader) Digest() Digest {
	var out Digest
	copy(out[:], d.h.Sum(nil))
	return out
}
