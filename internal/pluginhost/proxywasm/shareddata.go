// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import "sync"

// Limits of the data that a Plugin shares on a Node
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Limits;
// targets).
const (
	// SharedDataKeys is the most keys.
	SharedDataKeys = 10_000
	// SharedDataBytes is the most bytes that the keys and values take together.
	SharedDataBytes = 4 << 20
)

// SharedData are the keys and values that the instances of one Plugin share on a
// Node. The zero value is empty and ready for use by several goroutines.
type SharedData struct {
	mu      sync.Mutex
	entries map[string]sharedEntry
	bytes   int
	// version is the number of the newest value: every write gets the next one,
	// so a value that was replaced and put back does not have its old number.
	version uint32
}

// sharedEntry is a value and its compare-and-swap number, which is never 0.
type sharedEntry struct {
	value   []byte
	version uint32
}

// Get returns the value of key, which the caller does not change, and its
// compare-and-swap number.
func (d *SharedData) Get(key []byte) (value []byte, cas uint32, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	e, ok := d.entries[string(key)]
	return e.value, e.version, ok
}

// Set makes value, which the caller does not change any more, that of key and
// returns the status that the filter gets. A cas other than 0 has to be the number of the value that is there, else
// nothing changes and the answer is StatusCASMismatch; a key that is not there
// takes any number. A key or value past the limits changes nothing either and is
// StatusInternalFailure: no other key goes to make room, as a counter that
// disappears would look like one that never counted.
func (d *SharedData) Set(key, value []byte, cas uint32) int32 {
	d.mu.Lock()
	defer d.mu.Unlock()
	old, ok := d.entries[string(key)]
	if ok && cas != 0 && cas != old.version {
		return StatusCASMismatch
	}
	size := d.bytes + len(value) - len(old.value)
	if !ok {
		size += len(key)
	}
	if size > SharedDataBytes || (!ok && len(d.entries) >= SharedDataKeys) {
		return StatusInternalFailure
	}
	if d.entries == nil {
		d.entries = map[string]sharedEntry{}
	}
	if d.version++; d.version == 0 {
		d.version = 1 // 0 asks for a write without a comparison.
	}
	d.entries[string(key)] = sharedEntry{value: value, version: d.version}
	d.bytes = size
	return StatusOK
}

// Len returns the number of keys and the bytes that they and their values take.
func (d *SharedData) Len() (keys, bytes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.entries), d.bytes
}
