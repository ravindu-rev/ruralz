// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package wire walks the records of an encoded protobuf message without a
// schema, for the packages under internal/grpc, which give the records their
// meaning from a descriptor set
// (docs/architecture/07-multi-protocol.md "HTTP/JSON transcoding and
// reflection"). It allocates nothing and never reads past its input.
package wire

import (
	"errors"
	"io"

	"google.golang.org/protobuf/encoding/protowire"
)

// ErrMalformed reports bytes that are no encoded protobuf message.
var ErrMalformed = errors.New("malformed protobuf message")

// ErrTruncated reports a message that ends inside a record. It matches
// ErrMalformed too.
var ErrTruncated = &truncated{}

// truncated is the type of ErrTruncated.
type truncated struct{}

// Error returns the message of ErrTruncated.
func (*truncated) Error() string { return "truncated protobuf message" }

// Is reports whether target is ErrMalformed.
func (*truncated) Is(target error) bool { return target == ErrMalformed }

// Record is one record of a message: a field number, a wire type and a
// value.
type Record struct {
	// Number is the field number, from 1 to protowire.MaxValidNumber.
	Number protowire.Number
	// Type is the wire type. It is never protowire.EndGroupType.
	Type protowire.Type
	// Value is the value of a varint, fixed32 or fixed64 record.
	Value uint64
	// Data is the payload of a length-delimited record, or what a group holds
	// between its two tags. It shares the memory of the message.
	Data []byte
	// Start and End bound the whole record, tag included, in the message, and
	// At is where Data begins in it.
	Start, End, At int
}

// Reader walks the records of one message.
type Reader struct {
	b   []byte
	off int
}

// NewReader returns a Reader over the message b.
func NewReader(b []byte) Reader { return Reader{b: b} }

// Offset returns the offset of the next record.
func (r *Reader) Offset() int { return r.off }

// Next reads the next record into rec. It returns false at the end of the
// message, with a nil error, and at bytes that are no record, with
// [ErrMalformed] or [ErrTruncated].
func (r *Reader) Next(rec *Record) (bool, error) {
	b := r.b[r.off:]
	if len(b) == 0 {
		return false, nil
	}
	num, typ, n := protowire.ConsumeTag(b)
	if n < 0 {
		return false, failure(n)
	}
	if num > protowire.MaxValidNumber {
		return false, ErrMalformed
	}
	rec.Number, rec.Type, rec.Value, rec.Data, rec.At = num, typ, 0, nil, 0
	m := 0
	switch typ {
	case protowire.VarintType:
		rec.Value, m = protowire.ConsumeVarint(b[n:])
	case protowire.Fixed32Type:
		var v uint32
		v, m = protowire.ConsumeFixed32(b[n:])
		rec.Value = uint64(v)
	case protowire.Fixed64Type:
		rec.Value, m = protowire.ConsumeFixed64(b[n:])
	case protowire.BytesType:
		rec.Data, m = protowire.ConsumeBytes(b[n:])
		rec.At = r.off + n + m - len(rec.Data)
	case protowire.StartGroupType:
		rec.Data, m = protowire.ConsumeGroup(num, b[n:])
		rec.At = r.off + n
	case protowire.EndGroupType:
		return false, ErrMalformed
	default:
		return false, ErrMalformed
	}
	if m < 0 {
		return false, failure(m)
	}
	rec.Start = r.off
	r.off += n + m
	rec.End = r.off
	return true, nil
}

// failure returns the error of the negative length n that protowire gives
// instead of a value.
func failure(n int) error {
	if errors.Is(protowire.ParseError(n), io.ErrUnexpectedEOF) {
		return ErrTruncated
	}
	return ErrMalformed
}

// Int32 returns the value of an int32 or enum record: protobuf keeps the low
// 32 bits of the varint.
func Int32(v uint64) int32 {
	return int32(uint32(v)) //nolint:gosec // G115: the low 32 bits, read as a signed number.
}

// Int64 returns the value of an int64 record.
func Int64(v uint64) int64 {
	return int64(v) //nolint:gosec // G115: the 64 bits, read as a signed number.
}

// Uint32 returns the value of a uint32 record: the low 32 bits.
func Uint32(v uint64) uint32 {
	return uint32(v) //nolint:gosec // G115: the low 32 bits.
}
