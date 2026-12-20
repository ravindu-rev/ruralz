// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pdk

import "unsafe"

// allocations are the buffers rz_alloc handed the host, by address, so the
// garbage collector keeps them until rz_free.
type allocations struct {
	live map[uintptr][]byte
}

// heap is the guest's allocation table.
var heap = allocations{live: map[uintptr][]byte{}}

// alloc returns the address of a new n-byte buffer; a zero-length one
// still gets an address of its own.
func (a *allocations) alloc(n uint32) uintptr {
	b := make([]byte, max(n, 1))
	p := uintptr(unsafe.Pointer(unsafe.SliceData(b))) //nolint:gosec // G103: a guest buffer's address is the ABI pointer the host writes through
	a.live[p] = b
	return p
}

// free zeroes and drops the buffer at p, which held host data; an unknown
// address is ignored.
func (a *allocations) free(p uintptr) {
	if b, ok := a.live[p]; ok {
		clear(b)
		delete(a.live, p)
	}
}

// bytes returns the first n bytes of the buffer at p.
func (a *allocations) bytes(p uintptr, n uint32) ([]byte, bool) {
	b, ok := a.live[p]
	if !ok || uint64(n) > uint64(len(b)) {
		return nil, false
	}
	return b[:n], true
}

// configure is the handler SetConfigure registered.
var configure func(config []byte) error

// SetConfigure registers the handler rz_configure calls with the Policy's
// config: canonical JSON with each x-ruralz-secret field's value and each
// x-ruralz-key field's Key handle in place of its reference. A guest
// registers it from a package initializer, which the host runs before it
// configures; a non-nil error refuses the config, failing the activation.
// Without a handler every config is accepted. The handler owns the bytes
// it gets; the buffer the host wrote them into is zeroed at rz_free.
func SetConfigure(f func(config []byte) error) { configure = f }

// configureAt runs the configure handler on the n bytes of the rz_alloc
// buffer at p: 0 accepts, 1 refuses.
func configureAt(p uintptr, n uint32) int32 {
	b, ok := heap.bytes(p, n)
	if !ok {
		return 1
	}
	if configure == nil {
		return 0
	}
	cfg := make([]byte, len(b))
	copy(cfg, b)
	if err := configure(cfg); err != nil {
		return 1
	}
	return 0
}
