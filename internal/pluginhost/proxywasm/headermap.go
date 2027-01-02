// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"encoding/binary"
	"errors"
)

// Field is one entry of a header map.
type Field struct{ Name, Value string }

// RawField is one entry of an encoded header map, in the memory that holds it.
type RawField struct{ Name, Value []byte }

// countBytes and entryBytes are what an encoded map takes for its number of
// entries, and for each entry beside its name and value: two lengths and two
// NUL bytes.
const (
	countBytes = 4
	entryBytes = 4 + 4 + 1 + 1
)

// SizeOf returns the bytes that AppendFields writes for fields.
func SizeOf(fields []Field) int {
	n := countBytes
	for _, f := range fields {
		n += entryBytes + len(f.Name) + len(f.Value)
	}
	return n
}

// AppendFields appends the encoding of a header map to dst: the number of
// entries, the length of each name and value, then each name and value with a
// NUL byte behind it. The numbers are 32 bits, little endian. A map without
// entries is the number 0, which every SDK reads, while some of them cannot read
// no bytes at all.
func AppendFields(dst []byte, fields []Field) []byte {
	dst = binary.LittleEndian.AppendUint32(dst, uint32(len(fields))) //nolint:gosec // G115: a header map has few entries.
	for _, f := range fields {
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(f.Name)))  //nolint:gosec // G115: the header limits bound a name.
		dst = binary.LittleEndian.AppendUint32(dst, uint32(len(f.Value))) //nolint:gosec // G115: the header limits bound a value.
	}
	for _, f := range fields {
		dst = append(append(dst, f.Name...), 0)
		dst = append(append(dst, f.Value...), 0)
	}
	return dst
}

// ErrFields reports bytes that are no header map, or one with too many entries.
var ErrFields = errors.New("malformed header map")

// ReadFields reads an encoded header map of at most most entries. The entries
// point into b. No bytes, and a single NUL byte, are a map without entries.
func ReadFields(b []byte, most int) ([]RawField, error) {
	if len(b) == 0 || (len(b) == 1 && b[0] == 0) {
		return nil, nil
	}
	if len(b) < countBytes {
		return nil, ErrFields
	}
	count := uint64(binary.LittleEndian.Uint32(b))
	lengths := b[countBytes:]
	if count > uint64(max(most, 0)) || count*entryBytes > uint64(len(lengths)) {
		return nil, ErrFields
	}
	n := int(count) //nolint:gosec // G115: most bounds it.
	at := lengths[8*n:]
	take := func(length uint32) ([]byte, bool) {
		if uint64(length)+1 > uint64(len(at)) {
			return nil, false
		}
		v := at[:length:length]
		at = at[length+1:]
		return v, true
	}
	out := make([]RawField, 0, n)
	for i := range n {
		name, ok := take(binary.LittleEndian.Uint32(lengths[8*i:]))
		if !ok {
			return nil, ErrFields
		}
		value, ok := take(binary.LittleEndian.Uint32(lengths[8*i+4:]))
		if !ok {
			return nil, ErrFields
		}
		out = append(out, RawField{Name: name, Value: value})
	}
	return out, nil
}
