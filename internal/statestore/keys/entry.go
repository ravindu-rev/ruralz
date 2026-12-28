// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"encoding/binary"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// The stored form of a Response Cache entry, the field e:<V> of its partition
// (docs/architecture/11-scalability-and-distributed-state.md "Response Cache
// layout"). The time beside it, t:<V>, says how old the answer is, and whoever
// can write to the State Store can change it. A Node with a MAC key therefore
// puts a head before the entry, which the tag covers with it:
//
//   - headFormat, which opens no entry. A Node that knows of no head takes it
//     for the start of an entry in a format that it does not know, a miss;
//   - when the response arrived, on the clock of the Node that stored it, in
//     Unix milliseconds as a big-endian integer.
//
// Without a key there is no tag that could bear a time out, and no head.
const (
	headFormat byte = 2
	headLen         = 1 + 8
)

// ClockWarning is what a Node with a MAC key logs, rate-limited, when it
// refuses an entry or a store because its clock and the State Store's
// disagree (statestore.ClocksAgree).
const ClockWarning = "state store clock is more than 60 s off this Node's; it serves and stores no cache entry"

// EntryLen returns the length of the stored form of a Response Cache entry of
// n bytes.
func (m *MAC) EntryLen(n int) int {
	if m == nil {
		return m.SealedLen(n)
	}
	return m.SealedLen(headLen + n)
}

// SealEntry returns the stored form of entry as variant v of k's partition. at
// is when its response arrived, on the Node's clock in Unix milliseconds.
func (m *MAC) SealEntry(k statestore.CacheKey, v statestore.Digest, at int64, entry []byte) []byte {
	key, field := entryPlace(k, v)
	stored := make([]byte, 0, m.EntryLen(len(entry)))
	if m == nil {
		return m.Seal(stored, key, field, entry)
	}
	stored = append(stored, MarkTagged, headFormat)
	stored = binary.BigEndian.AppendUint64(stored, uint64(at)) //nolint:gosec // G115: OpenEntry reads it back as it was written
	stored = append(stored, entry...)
	return m.AppendTag(stored, key, field, stored[1:])
}

// OpenEntry opens stored, which a lookup found as variant v of k's partition
// beside the time at, when the State Store's clock read server and the Node's
// read node. The entry is a part of stored.
//
// Without ok the lookup is a miss, and warning is what the driver logs of it,
// rate-limited. It is empty for an entry with a right tag that has no head:
// that is no change by another hand, but the entry of a Node that seals no
// time.
func (m *MAC) OpenEntry(k statestore.CacheKey, v statestore.Digest, stored []byte, at, server int64, node time.Time) (entry []byte, warning string, ok bool) {
	if m.Enabled() && !statestore.ClocksAgree(node, server) {
		return nil, ClockWarning, false
	}
	key, field := entryPlace(k, v)
	entry, ok = m.Open(key, field, stored)
	switch {
	case !ok:
		return nil, m.Refusal(stored), false
	case m == nil:
		return entry, "", true
	case len(entry) < headLen || entry[0] != headFormat:
		return nil, "", false
	}
	sealed := int64(binary.BigEndian.Uint64(entry[1:])) //nolint:gosec // G115: SealEntry wrote it from an int64
	if !statestore.Timely(sealed, at, server) {
		return nil, m.Refusal(stored), false
	}
	return entry[headLen:], "", true
}

// entryPlace returns the key and the field that hold variant v of k's
// partition.
func entryPlace(k statestore.CacheKey, v statestore.Digest) (key, field []byte) {
	return AppendCachePartition(make([]byte, 0, CachePartitionLen), k), AppendField(make([]byte, 0, FieldLen), FieldEntry, v)
}
