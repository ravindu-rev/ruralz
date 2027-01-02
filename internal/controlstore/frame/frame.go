// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package frame reads and writes the length-prefixed JSON headers of the
// Control Store: in the content and status classes of 8092, in the letters of
// the postgres driver and in the backup stream. What follows a header is
// bounded by the size it declares.
package frame

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MaxHeader bounds one header.
const MaxHeader = 64 << 10

// ErrMalformed reports a malformed frame.
var ErrMalformed = errors.New("controlstore: malformed frame")

// WriteHeader writes v as one length-prefixed JSON header.
func WriteHeader(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("controlstore: encode frame: %w", err)
	}
	if len(b) > MaxHeader {
		return fmt.Errorf("%w: header of %d bytes", ErrMalformed, len(b))
	}
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(b))) //nolint:gosec // G115: at most MaxHeader.
	if _, err := w.Write(n[:]); err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// ReadHeader reads one length-prefixed JSON header into v, refusing
// unknown fields.
func ReadHeader(r io.Reader, v any) error {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size == 0 || size > MaxHeader {
		return fmt.Errorf("%w: header of %d bytes", ErrMalformed, size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return Unmarshal(b, v)
}

// Unmarshal decodes the JSON of one header into v, refusing unknown fields.
func Unmarshal(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	return nil
}
