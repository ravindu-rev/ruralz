// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

import (
	"encoding/binary"
	"errors"
)

// Header is one request header field: a lowercased name and one value.
type Header struct {
	Name, Value string
}

// errHeaderList reports a header list the host encoded wrongly.
var errHeaderList = errors.New("ruralz: malformed header list")

// decodeHeaders reads the header list encoding: repeated little-endian
// u32 name length, name, u32 value length, value.
func decodeHeaders(b []byte) ([]Header, error) {
	var out []Header
	for len(b) > 0 {
		name, rest, ok := lengthPrefixed(b)
		if !ok {
			return nil, errHeaderList
		}
		value, rest, ok := lengthPrefixed(rest)
		if !ok {
			return nil, errHeaderList
		}
		out = append(out, Header{Name: string(name), Value: string(value)})
		b = rest
	}
	return out, nil
}

// lengthPrefixed splits a little-endian u32 length and that many bytes off
// b.
func lengthPrefixed(b []byte) (field, rest []byte, ok bool) {
	if len(b) < 4 {
		return nil, nil, false
	}
	n := binary.LittleEndian.Uint32(b)
	b = b[4:]
	if uint64(n) > uint64(len(b)) {
		return nil, nil, false
	}
	return b[:n], b[n:], true
}
