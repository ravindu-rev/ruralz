// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import "github.com/tetratelabs/wazero/experimental"

// wasmMaxPages is the wasm32 maximum, 4 GiB in WebAssembly pages: the
// runtime's page limit, so every grow a guest's declared maximum allows
// reaches its instance's linearMemory, which holds limits.memoryBytes
// (ADR-0004 "Memory").
const wasmMaxPages = 65536

// linearMemory backs one instance's linear memory (ADR-0004 "Memory"): the
// whole limit is one Go heap allocation made at instantiation, so
// memory.grow never copies, and a grow past it is refused and recorded, so
// a call that traps after one is RZ-PLG-003 however far below the limit
// the grow started (docs/architecture/05-wasm-plugin-system.md "Default
// limits"). wazero calls Reallocate only from the instance's own calls,
// which never overlap, and Free when it closes the module, which a runtime
// close can do while a call on it is still ending.
type linearMemory struct {
	buf []byte
	// refused records a grow past the limit since it was last cleared.
	refused bool
}

// newLinearMemory reserves limit bytes, zeroed, of which wazero then takes
// the module's declared minimum.
func newLinearMemory(limit uint64) *linearMemory {
	return &linearMemory{buf: make([]byte, 0, limit)}
}

// allocator gives wazero m for the one memory of the module it
// instantiates.
func (m *linearMemory) allocator() experimental.MemoryAllocator {
	return experimental.MemoryAllocatorFunc(func(_, _ uint64) experimental.LinearMemory { return m })
}

// Reallocate implements experimental.LinearMemory: it lengthens the
// reserved buffer to size, whose new bytes no guest has written, or
// refuses a size past the reservation, which wazero reports to the guest
// as a failed memory.grow.
func (m *linearMemory) Reallocate(size uint64) []byte {
	if size > uint64(cap(m.buf)) {
		m.refused = true
		return nil
	}
	m.buf = m.buf[:size]
	return m.buf
}

// Free implements experimental.LinearMemory. The buffer is Go heap, which
// the garbage collector frees with the instance, so Free changes nothing,
// and a call still ending on another goroutine keeps a valid buffer.
func (*linearMemory) Free() {}

// takeRefused reports whether a grow was refused since the last take, and
// clears the record.
func (m *linearMemory) takeRefused() bool {
	r := m.refused
	m.refused = false
	return r
}
