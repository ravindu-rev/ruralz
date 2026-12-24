// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

import "unsafe"

// ptr returns the guest address of b's first byte, 0 for an empty b; the
// host reads (ptr, len) and never keeps it.
func ptr(b []byte) uint32 {
	if len(b) == 0 {
		return 0
	}
	return uint32(uintptr(unsafe.Pointer(unsafe.SliceData(b)))) //nolint:gosec // G115: wasm32 addresses are 32 bits.
}

// strPtr returns the guest address of s's first byte, 0 for "".
func strPtr(s string) uint32 {
	if s == "" {
		return 0
	}
	return uint32(uintptr(unsafe.Pointer(unsafe.StringData(s)))) //nolint:gosec // G115: wasm32 addresses are 32 bits.
}

// length returns n as the ABI's u32 length.
func length[T ~[]byte | ~string](v T) uint32 {
	return uint32(len(v)) //nolint:gosec // G115: guest memory is far below 4 GiB.
}
