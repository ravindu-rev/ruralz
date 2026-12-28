// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// TestPutHeader checks the header of a frame against that of the tests: its
// length in the shortest form, and the masking key behind it.
func TestPutHeader(t *testing.T) {
	key := wspeer.Key()
	for _, n := range []int{0, 1, 125, 126, 127, 255, 256, 32 << 10, 65535} {
		for _, masked := range []bool{false, true} {
			k := &key
			if !masked {
				k = nil
			}
			var room [headerSize]byte
			whole := wspeer.Encode(0x81, make([]byte, n), masked)
			if got, want := putHeader(room[:], 0x81, n, k), whole[:len(whole)-n]; !bytes.Equal(got, want) {
				t.Errorf("the header of %d bytes, masked %t = %x, want %x", n, masked, got, want)
			}
		}
	}
}

// TestMask checks the masking of every length and offset against that of the
// tests, and that doing it twice changes nothing.
func TestMask(t *testing.T) {
	payload := noise(1, 64)
	for from := range 8 {
		for to := from; to <= len(payload); to++ {
			p := payload[from:to]
			whole := wspeer.Encode(0x82, p, true)
			got := bytes.Clone(p)
			mask(got, wspeer.Key())
			if want := whole[len(whole)-len(p):]; !bytes.Equal(got, want) {
				t.Fatalf("mask(%x) = %x, want %x", p, got, want)
			}
			if mask(got, wspeer.Key()); !bytes.Equal(got, p) {
				t.Fatalf("masked twice, %x is %x", p, got)
			}
		}
	}
}
