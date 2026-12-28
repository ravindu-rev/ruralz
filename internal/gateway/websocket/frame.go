// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import "encoding/binary"

// Opcodes of a frame (RFC 6455 section 5.2).
const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xa
)

// Bits and values of a frame's first two bytes.
const (
	finBit = 0x80
	// zipBit is RSV1, which marks a message permessage-deflate compressed.
	zipBit = 0x40
	// rsvBits are the reserved bits without a meaning on any session.
	rsvBits    = 0x30
	opBits     = 0x0f
	controlBit = 0x08

	maskBit    = 0x80
	lengthBits = 0x7f
	// length16 and length64 say that the length follows in 2 or 8 bytes.
	length16 = 126
	length64 = 127
)

const (
	keySize = 4
	// headerSize is the most a header of a frame takes whose length fits in
	// 16 bits, as that of every frame the Node writes does.
	headerSize = 2 + 2 + keySize
)

// putHeader writes the header of a frame of n payload bytes, which fit in 16
// bits, at the end of room, whose length is headerSize, and returns the
// header. first is the frame's first byte, and key its masking key, nil for a
// frame that has none.
func putHeader(room []byte, first byte, n int, key *[keySize]byte) []byte {
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(n)) //nolint:gosec // G115: n fits, by the contract
	at := headerSize
	var second byte
	if key != nil {
		at -= keySize
		copy(room[at:], key[:])
		second = maskBit
	}
	if n > maxControl {
		at -= len(length)
		copy(room[at:], length[:])
		second |= length16
	} else {
		second |= length[1]
	}
	at -= 2
	room[at], room[at+1] = first, second
	return room[at:headerSize]
}

// mask applies key to b, the payload of a frame from its first byte on; doing
// it twice changes nothing.
func mask(b []byte, key [keySize]byte) {
	k := uint64(binary.LittleEndian.Uint32(key[:]))
	k |= k << 32
	for len(b) >= 8 {
		binary.LittleEndian.PutUint64(b, binary.LittleEndian.Uint64(b)^k)
		b = b[8:]
	}
	for i := range b {
		b[i] ^= key[i%keySize]
	}
}

// opcode returns the opcode a message's first frame has.
func opcode(text bool) byte {
	if text {
		return opText
	}
	return opBinary
}
