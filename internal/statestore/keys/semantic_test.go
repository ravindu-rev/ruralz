// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Tests for the Semantic Cache's keys: their shape, the lengths of the
// stack buffers, and that no principal's or partition's value can reach the
// keys of another.

// TestSemanticKeyShapes checks each key and name against its parts, and the
// length constants against them.
func TestSemanticKeyShapes(t *testing.T) {
	ix := statestore.SemanticIndexID{0xab, 15: 0x01}
	principal, partition := statestore.DigestOf("team-a"), statestore.DigestOf("route")
	id := EntryID{0x0f, 15: 0xf0}
	hix, hp, hpart := "ab000000000000000000000000000001", string(AppendHex(nil, principal)), string(AppendHex(nil, partition))
	hid := "0f0000000000000000000000000000f0"
	for _, c := range []struct {
		name, got, want string
		length          int
	}{
		{"index ID", string(AppendIndexID(nil, ix)), hix, IndexIDLen},
		{"index", string(AppendSemanticIndex(nil, ix)), "rz:sc:" + hix, SemanticIndexLen},
		{"partition", string(AppendSemanticPartition(nil, ix, principal, partition)), "rz:sc:" + hix + ":{" + hp + "}:" + hpart, SemanticPartitionLen},
		{"order", string(AppendSemanticOrder(nil, ix, principal, partition)), "rz:sc:" + hix + ":{" + hp + "}:" + hpart + ":o", SemanticOrderLen},
		{"entry", string(AppendSemanticEntry(nil, ix, principal, partition, id)), "rz:sc:" + hix + ":{" + hp + "}:" + hpart + ":" + hid, SemanticEntryLen},
		{"entry ID", string(AppendEntryID(nil, id)), hid, EntryIDLen},
		{"ledger", string(AppendSemanticLedger(nil, principal)), "rz:sc:{" + hp + "}:l", SemanticPrincipalLen},
		{"partitions", string(AppendSemanticPartitions(nil, principal)), "rz:sc:{" + hp + "}:p", SemanticPrincipalLen},
		{"ledger field", string(AppendSemanticField(nil, ix, partition)), hix + ":" + hpart, SemanticFieldLen},
		{"tag", string(AppendSemanticTag(nil, principal, partition)), hp + hpart, SemanticTagLen},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
		if len(c.got) != c.length {
			t.Errorf("%s has length %d, want %d", c.name, len(c.got), c.length)
		}
	}
}

// TestSemanticKeysNeverMeet checks that partitions whose digests hold each
// other's bytes, separators and braces, or trade places with the
// principal's, have keys, entries, ledger fields and tags of their own: a
// digest enters a key as hex alone.
func TestSemanticKeysNeverMeet(t *testing.T) {
	fill := func(s string) (d statestore.Digest) {
		copy(d[:], strings.Repeat(s, len(d)))
		return d
	}
	a, b := statestore.DigestOf("a"), statestore.DigestOf("b")
	ix1, ix2 := statestore.SemanticIndexID{1}, statestore.SemanticIndexID{2}
	type place struct {
		ix                   statestore.SemanticIndexID
		principal, partition statestore.Digest
	}
	places := []place{
		{ix1, a, b},
		{ix1, b, a},
		{ix1, a, a},
		{ix2, a, b},
		{ix1, fill("}:"), b},
		{ix1, a, fill("}:")},
		{ix1, fill(":o"), fill("{")},
		{ix1, fill("|@p:*"), fill("\x00")},
		{ix1, statestore.Digest{}, statestore.Digest{}},
	}
	seen := map[string]place{}
	for _, p := range places {
		tag := string(AppendIndexID(nil, p.ix)) + "/" + string(AppendSemanticTag(nil, p.principal, p.partition))
		field := string(AppendSemanticLedger(nil, p.principal)) + "/" + string(AppendSemanticField(nil, p.ix, p.partition))
		for _, k := range []string{
			string(AppendSemanticPartition(nil, p.ix, p.principal, p.partition)),
			string(AppendSemanticOrder(nil, p.ix, p.principal, p.partition)),
			string(AppendSemanticEntry(nil, p.ix, p.principal, p.partition, EntryID{})),
			tag, field,
		} {
			if q, ok := seen[k]; ok {
				t.Errorf("%x/%x and %x/%x share %q", p.principal[:4], p.partition[:4], q.principal[:4], q.partition[:4], k)
			}
			seen[k] = p
		}
		if got, want := Slot(AppendSemanticEntry(nil, p.ix, p.principal, p.partition, EntryID{})), DigestSlot(p.principal); got != want {
			t.Errorf("%x/%x: an entry in slot %d, want its principal's %d", p.principal[:4], p.partition[:4], got, want)
		}
	}
}

// TestEntryIDOf checks that an entry is named by its vector: equal vectors
// have one name, and a change of one value gives another.
func TestEntryIDOf(t *testing.T) {
	one, two := []byte{0, 0, 0x80, 0x3f}, []byte{0, 0, 0x80, 0xbf}
	if EntryIDOf(one) != EntryIDOf([]byte{0, 0, 0x80, 0x3f}) || EntryIDOf(one) == EntryIDOf(two) {
		t.Error("entries are not named by their vectors")
	}
}
