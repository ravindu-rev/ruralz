// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"math"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// sealed is when the response of entryFixture's entry arrived.
const sealed = int64(1_790_000_000_123)

// entryFixture is a place in the Response Cache, that of macFixture, and an
// entry for it.
func entryFixture() (k statestore.CacheKey, v statestore.Digest, entry []byte) {
	return statestore.CacheKey{URI: statestore.DigestOf("u"), Partition: statestore.DigestOf("p")}, statestore.DigestOf("v"), []byte("\x01entry bytes")
}

// TestEntryLayout pins the stored form of a Response Cache entry, which Nodes
// of two releases share. With a key it is the mark 1, the byte 2, the time as a
// big-endian integer, the entry, then the tag of all behind the mark. Without
// one it is the mark 0, then the entry.
func TestEntryLayout(t *testing.T) {
	k, v, entry := entryFixture()
	key, field := macFixture()
	mk := macKey(7)
	m, err := NewMAC(mk)
	if err != nil {
		t.Fatal(err)
	}
	payload := append([]byte{2, 0, 0, 1, 0xa0, 0xc4, 0x50, 0x6c, 0x7b}, entry...)
	h := hmac.New(sha256.New, mk)
	for _, b := range [][]byte{[]byte("rz1"), key, {0}, field, {0}, payload} {
		h.Write(b)
	}
	want := append(append([]byte{1}, payload...), h.Sum(nil)...)
	if got := m.SealEntry(k, v, sealed, entry); !bytes.Equal(got, want) || cap(got) != len(want) || m.EntryLen(len(entry)) != len(want) {
		t.Errorf("SealEntry = %x with room for %d, EntryLen %d; want %x of %d", got, cap(got), m.EntryLen(len(entry)), want, len(want))
	}
	var none *MAC
	want = append([]byte{0}, entry...)
	if got := none.SealEntry(k, v, sealed, entry); !bytes.Equal(got, want) || none.EntryLen(len(entry)) != len(want) {
		t.Errorf("without a key: SealEntry = %x, EntryLen %d; want %x", got, none.EntryLen(len(entry)), want)
	}
}

// TestOpenEntry: a Node with a key takes the entries that one with the same key
// sealed for the place, beside a time within 60 s of the sealed one, while its
// clock agrees with the State Store's. Everything else is a miss whose warning
// says why. An entry with a right tag and no head is a miss that warns of
// nothing.
func TestOpenEntry(t *testing.T) {
	k, v, entry := entryFixture()
	key, field := macFixture()
	m, err := NewMAC(macKey(1))
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewMAC(macKey(2))
	if err != nil {
		t.Fatal(err)
	}
	var none *MAC
	const failed = "state store cache entry failed its MAC check; served as a miss"
	const keyless = "state store cache entry carries a MAC tag but this Node has no MAC key; served as a miss"
	const skew = 60_000
	now := time.UnixMilli(sealed + 5_000)
	stored := m.SealEntry(k, v, sealed, entry)
	flipped := func(i int) []byte {
		b := bytes.Clone(stored)
		b[i] ^= 1
		return b
	}
	for _, tc := range []struct {
		name        string
		m           *MAC
		k           statestore.CacheKey
		v           statestore.Digest
		stored      []byte
		at, server  int64
		wantWarning string
		ok          bool
	}{
		{"intact", m, k, v, stored, sealed, now.UnixMilli(), "", true},
		{"time 60 s later", m, k, v, stored, sealed + skew, now.UnixMilli(), "", true},
		{"time 60 s earlier", m, k, v, stored, sealed - skew, now.UnixMilli(), "", true},
		{"server 60 s ahead", m, k, v, stored, sealed, now.UnixMilli() + skew, "", true},
		{"server 60 s behind", m, k, v, stored, sealed - skew, now.UnixMilli() - skew, "", true},
		{"time later than that", m, k, v, stored, sealed + skew + 1, now.UnixMilli(), failed, false},
		{"time earlier than that", m, k, v, stored, sealed - skew - 1, now.UnixMilli(), failed, false},
		{"time as far off as numbers go", m, k, v, stored, sealed + math.MinInt64, now.UnixMilli(), failed, false},
		{"server further ahead", m, k, v, stored, sealed, now.UnixMilli() + skew + 1, ClockWarning, false},
		{"server further behind", m, k, v, stored, sealed, now.UnixMilli() - skew - 1, ClockWarning, false},
		{"another mark", m, k, v, flipped(0), sealed, now.UnixMilli(), failed, false},
		{"another format of the head", m, k, v, flipped(1), sealed, now.UnixMilli(), failed, false},
		{"another sealed time", m, k, v, flipped(9), sealed, now.UnixMilli(), failed, false},
		{"another entry", m, k, v, flipped(10), sealed, now.UnixMilli(), failed, false},
		{"another tag", m, k, v, flipped(len(stored) - 1), sealed, now.UnixMilli(), failed, false},
		{"nothing", m, k, v, nil, sealed, now.UnixMilli(), failed, false},
		{"another key", other, k, v, stored, sealed, now.UnixMilli(), failed, false},
		{"another partition", m, statestore.CacheKey{URI: k.URI}, v, stored, sealed, now.UnixMilli(), failed, false},
		{"another variant", m, k, statestore.DigestOf("v2"), stored, sealed, now.UnixMilli(), failed, false},
		{"of a Node without a key", m, k, v, none.SealEntry(k, v, sealed, entry), sealed, now.UnixMilli(), failed, false},
		{"without a head", m, k, v, m.Seal(nil, key, field, entry), sealed, now.UnixMilli(), "", false},
		{"without a head, shorter than one", m, k, v, m.Seal(nil, key, field, []byte{2, 0, 0}), sealed, now.UnixMilli(), "", false},
		{"without a head, empty", m, k, v, m.Seal(nil, key, field, nil), sealed, now.UnixMilli(), "", false},
		{"no key, untagged", none, k, v, none.SealEntry(k, v, sealed, entry), sealed, now.UnixMilli(), "", true},
		{"no key, any times", none, k, v, none.SealEntry(k, v, sealed, entry), 0, 7, "", true},
		{"no key, tagged", none, k, v, stored, sealed, now.UnixMilli(), keyless, false},
		{"no key, another mark", none, k, v, append([]byte{2}, entry...), sealed, now.UnixMilli(), failed, false},
		{"no key, nothing", none, k, v, nil, sealed, now.UnixMilli(), failed, false},
	} {
		got, warning, ok := tc.m.OpenEntry(tc.k, tc.v, tc.stored, tc.at, tc.server, now)
		var want []byte
		if tc.ok {
			want = entry
		}
		if ok != tc.ok || warning != tc.wantWarning || !bytes.Equal(got, want) {
			t.Errorf("%s: OpenEntry = %q, %q, %v; want %q, %q, %v", tc.name, got, warning, ok, want, tc.wantWarning, tc.ok)
		}
	}
	empty := m.SealEntry(k, v, sealed, nil)
	if got, warning, ok := m.OpenEntry(k, v, empty, sealed, now.UnixMilli(), now); !ok || len(got) != 0 {
		t.Errorf("an empty entry: %q, %q, %v", got, warning, ok)
	}
}

// TestHeadIsNoEntry: a Node that knows of no head takes the tag of a headed
// entry for right and what stands behind the mark for the entry, which then
// opens with 2, a format that no entry has.
func TestHeadIsNoEntry(t *testing.T) {
	k, v, entry := entryFixture()
	key, field := macFixture()
	m, err := NewMAC(macKey(3))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := m.Open(key, field, m.SealEntry(k, v, sealed, entry))
	if !ok || got[0] != 2 || !bytes.Equal(got[9:], entry) {
		t.Fatalf("Open = %x, %v; want a right tag, the byte 2, a time and the entry", got, ok)
	}
}
