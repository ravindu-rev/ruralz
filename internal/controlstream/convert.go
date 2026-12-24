// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/types/known/timestamppb"

	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// ErrMalformed reports a wire field outside its documented form.
var ErrMalformed = errors.New("controlstream: malformed field")

// Signed returns an envelope's wire form.
func Signed(e signed.Envelope) *controlv1.Signed {
	return &controlv1.Signed{Payload: e.Payload, KeyId: e.KeyID, Signature: e.Signature}
}

// Envelope returns a wire object's envelope, whose payload the caller
// verifies before parsing it. An unset or incomplete object, or a payload
// above signed.MaxPayload, is ErrMalformed.
func Envelope(s *controlv1.Signed) (signed.Envelope, error) {
	switch {
	case s == nil:
		return signed.Envelope{}, fmt.Errorf("%w: no signed object", ErrMalformed)
	case len(s.GetPayload()) == 0 || len(s.GetPayload()) > signed.MaxPayload:
		return signed.Envelope{}, fmt.Errorf("%w: a signed payload of %d bytes", ErrMalformed, len(s.GetPayload()))
	case !signed.IsDigest(s.GetKeyId()) || len(s.GetSignature()) == 0:
		return signed.Envelope{}, fmt.Errorf("%w: a signed object without a key ID or signature", ErrMalformed)
	}
	return signed.Envelope{Payload: s.GetPayload(), KeyID: s.GetKeyId(), Signature: s.GetSignature()}, nil
}

// SignedList returns the wire form of envelopes.
func SignedList(envs []signed.Envelope) []*controlv1.Signed {
	if len(envs) == 0 {
		return nil
	}
	out := make([]*controlv1.Signed, len(envs))
	for i, e := range envs {
		out[i] = Signed(e)
	}
	return out
}

// Envelopes returns the envelopes of a wire list.
func Envelopes(list []*controlv1.Signed) ([]signed.Envelope, error) {
	out := make([]signed.Envelope, len(list))
	for i, s := range list {
		e, err := Envelope(s)
		if err != nil {
			return nil, err
		}
		out[i] = e
	}
	return out, nil
}

// Timestamp returns the wire form of a storeEpoch or an anchor-set
// version, kept as Unix nanoseconds; zero, none, is unset.
func Timestamp(nanos uint64) *timestamppb.Timestamp {
	if nanos == 0 {
		return nil
	}
	return timestamppb.New(signed.TimeOf(nanos).Time)
}

// Nanos returns a wire timestamp as Unix nanoseconds, zero when unset.
func Nanos(ts *timestamppb.Timestamp) (uint64, error) {
	if ts == nil {
		return 0, nil
	}
	if err := ts.CheckValid(); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	n, err := signed.Time{Time: ts.AsTime()}.Nanos()
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	return n, nil
}

// NewNonce returns a random nonce.
func NewNonce() ([]byte, error) {
	b := make([]byte, NonceBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return nil, fmt.Errorf("controlstream: nonce: %w", err)
	}
	return b, nil
}

// TruncateDetail cuts a Nack's detail to MaxNackDetail bytes, at a
// character boundary.
func TruncateDetail(s string) string {
	if len(s) <= MaxNackDetail {
		return s
	}
	cut := MaxNackDetail
	for cut > 0 && s[cut]&0xc0 == 0x80 {
		cut--
	}
	return s[:cut]
}
