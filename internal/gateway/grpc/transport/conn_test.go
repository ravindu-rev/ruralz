// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"encoding/binary"
	"slices"
	"testing"
)

// encode returns the bytes of a frame.
func encode(kind byte, payload []byte) []byte {
	size := binary.BigEndian.AppendUint32(nil, uint32(len(payload))) //nolint:gosec // G115: the payloads of tests are small.
	return append(append(size[1:], kind, 0, 0, 0, 0, 0), payload...)
}

// setting returns one setting.
func setting(id uint16, v uint32) []byte {
	return binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint16(nil, id), v)
}

func TestFramesLimit(t *testing.T) {
	initial, frameSize := setting(4, 65535), setting(5, 16384)
	tests := []struct {
		name string
		in   []byte
		want uint32
	}{
		{"nothing", nil, unstatedStreams},
		{"empty settings", encode(typeSettings, nil), unstatedStreams},
		{"other settings", encode(typeSettings, slices.Concat(initial, frameSize)), unstatedStreams},
		{"a limit", encode(typeSettings, setting(maxConcurrentStreams, 7)), 7},
		{"a limit among others", encode(typeSettings, slices.Concat(initial, setting(maxConcurrentStreams, 8), frameSize)), 8},
		{"the last of two in a frame", encode(typeSettings, slices.Concat(setting(maxConcurrentStreams, 7), setting(maxConcurrentStreams, 6))), 6},
		{
			"the last frame",
			slices.Concat(encode(typeSettings, setting(maxConcurrentStreams, 7)), encode(0, make([]byte, 100)), encode(typeSettings, setting(maxConcurrentStreams, 0))),
			0,
		},
		{"a DATA frame that looks like settings", encode(0, encode(typeSettings, setting(maxConcurrentStreams, 7))), unstatedStreams},
		{"a frame of a broken length", slices.Concat(encode(typeSettings, setting(maxConcurrentStreams, 7)[:5]), encode(typeSettings, setting(maxConcurrentStreams, 9))), 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for size := 1; size <= len(tt.in)+1; size++ {
				var f frames
				f.limit.Store(unstatedStreams)
				for part := range slices.Chunk(tt.in, size) {
					f.scan(part)
				}
				if got := f.limit.Load(); got != tt.want {
					t.Errorf("in parts of %d bytes the limit is %d, want %d", size, got, tt.want)
				}
			}
		})
	}
}

func TestFramesRaised(t *testing.T) {
	var f frames
	raised := 0
	f.raised = func() { raised++ }
	f.limit.Store(unstatedStreams)
	for i, limit := range []uint32{10, 5, 5, 6, 0, 1} {
		f.scan(encode(typeSettings, setting(maxConcurrentStreams, limit)))
		if want := []int{0, 0, 0, 1, 1, 2}[i]; raised != want {
			t.Errorf("after limit %d raised was called %d times, want %d", limit, raised, want)
		}
	}
}

// limitOf reads the limit from whole frames, for a comparison with frames.
func limitOf(b []byte) uint32 {
	limit := uint32(unstatedStreams)
	for len(b) >= frameHeader {
		n := int(b[0])<<16 | int(b[1])<<8 | int(b[2])
		kind := b[3]
		b = b[frameHeader:]
		payload := b[:min(n, len(b))]
		b = b[len(payload):]
		if kind != typeSettings {
			continue
		}
		for ; len(payload) >= settingSize; payload = payload[settingSize:] {
			if binary.BigEndian.Uint16(payload) == maxConcurrentStreams {
				limit = binary.BigEndian.Uint32(payload[2:])
			}
		}
	}
	return limit
}

// FuzzFrames checks that the limit does not depend on how a server's bytes are
// cut into reads.
func FuzzFrames(f *testing.F) {
	f.Add([]byte{}, uint8(1))
	f.Add(encode(typeSettings, setting(maxConcurrentStreams, 7)), uint8(3))
	f.Add(slices.Concat(encode(typeSettings, setting(maxConcurrentStreams, 7)[:4]), encode(1, []byte("x")), encode(typeSettings, setting(maxConcurrentStreams, 9))), uint8(5))
	f.Fuzz(func(t *testing.T, in []byte, size uint8) {
		var s frames
		s.limit.Store(unstatedStreams)
		for part := range slices.Chunk(in, int(size)+1) {
			s.scan(part)
		}
		if got, want := s.limit.Load(), limitOf(in); got != want {
			t.Errorf("in parts of %d bytes the limit is %d, want %d", int(size)+1, got, want)
		}
	})
}
