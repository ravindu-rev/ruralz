// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"sync"
	"testing"
)

// TestLinearMemory: grows up to the reservation succeed and expose zeroed
// bytes; a grow past it fails, leaves the memory as it was and is recorded
// until taken.
func TestLinearMemory(t *testing.T) {
	m := newLinearMemory(4 * pageBytes)
	b := m.Reallocate(pageBytes)
	if len(b) != pageBytes {
		t.Fatalf("Reallocate(one page) = %d bytes", len(b))
	}
	b[0] = 7
	if b = m.Reallocate(4 * pageBytes); len(b) != 4*pageBytes || b[0] != 7 || b[pageBytes] != 0 {
		t.Fatalf("Reallocate(four pages) = %d bytes, first %d, new %d", len(b), b[0], b[pageBytes])
	}
	if m.takeRefused() {
		t.Fatal("a grow within the reservation was recorded as refused")
	}
	if b = m.Reallocate(5 * pageBytes); b != nil {
		t.Fatalf("Reallocate past the reservation = %d bytes, want nil", len(b))
	}
	if len(m.buf) != 4*pageBytes {
		t.Errorf("a refused grow left %d bytes, want %d", len(m.buf), 4*pageBytes)
	}
	if !m.takeRefused() || m.takeRefused() {
		t.Error("a refused grow is not recorded once until taken")
	}
}

// TestLinearMemoryFreeDuringCall: wazero frees a module's memory when a
// runtime close closes it, which can happen while a call on the instance,
// such as rz_configure in a pool fill, still grows it; Free must leave
// that call a valid buffer.
func TestLinearMemoryFreeDuringCall(t *testing.T) {
	m := newLinearMemory(64 * pageBytes)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range uint64(64) {
			if b := m.Reallocate((i + 1) * pageBytes); len(b) != int((i+1)*pageBytes) {
				t.Errorf("Reallocate(%d pages) = %d bytes", i+1, len(b))
				return
			}
		}
	})
	m.Free()
	wg.Wait()
}
