// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"testing"
)

// TestAppendPrefixed encodes the examples of RFC 7541 appendix C.1, and the
// first length that needs each further byte.
func TestAppendPrefixed(t *testing.T) {
	for _, tt := range []struct {
		pattern byte
		bits, n int
		want    []byte
	}{
		{0, 5, 10, []byte{0x0a}},
		{0, 5, 1337, []byte{0x1f, 0x9a, 0x0a}},
		{0, 8, 42, []byte{0x2a}},
		{0x20, 3, 6, []byte{0x26}},
		{0x20, 3, 7, []byte{0x27, 0x00}},
		{0x20, 3, 134, []byte{0x27, 0x7f}},
		{0x20, 3, 135, []byte{0x27, 0x80, 0x01}},
		{0, 7, 126, []byte{0x7e}},
		{0, 7, 127, []byte{0x7f, 0x00}},
	} {
		if got := appendPrefixed(nil, tt.pattern, tt.bits, tt.n); !bytes.Equal(got, tt.want) {
			t.Errorf("appendPrefixed(%#x, %d bits, %d) = %x, want %x", tt.pattern, tt.bits, tt.n, got, tt.want)
		}
	}
}
