// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestChainCoversEveryField: the digest of the log changes with every field of
// an entry and with the log before it, and no two entries share one because a
// byte moved from one field to the next.
func TestChainCoversEveryField(t *testing.T) {
	base := entry{Index: 7, Term: 3, TermID: "0a1b", Kind: kindCommand, Data: []byte("data")}
	prev := chainStart("store")
	seen := map[controlstore.Digest]string{chained(prev, base): "the entry"}
	for name, tc := range map[string]struct {
		prev  controlstore.Digest
		entry entry
	}{
		"another log before it": {chainStart("other"), base},
		"another index":         {prev, entry{Index: 8, Term: 3, TermID: "0a1b", Kind: kindCommand, Data: []byte("data")}},
		"another term":          {prev, entry{Index: 7, Term: 4, TermID: "0a1b", Kind: kindCommand, Data: []byte("data")}},
		"another term ID":       {prev, entry{Index: 7, Term: 3, TermID: "0a1c", Kind: kindCommand, Data: []byte("data")}},
		"another kind":          {prev, entry{Index: 7, Term: 3, TermID: "0a1b", Kind: kindMembers, Data: []byte("data")}},
		"other data":            {prev, entry{Index: 7, Term: 3, TermID: "0a1b", Kind: kindCommand, Data: []byte("date")}},
		"a byte moved":          {prev, entry{Index: 7, Term: 3, TermID: "0a1", Kind: kindCommand, Data: []byte("bdata")}},
	} {
		d := chained(tc.prev, tc.entry)
		if other, ok := seen[d]; ok {
			t.Errorf("%s has the digest of %s", name, other)
		}
		seen[d] = name
	}
}

// TestNextEntry: an entry follows the position before it.
func TestNextEntry(t *testing.T) {
	at := position{Index: 4, Digest: chainStart("store")}
	e := at.next(2, "id", kindCommand, []byte("data"))
	if e.Index != 5 || e.Term != 2 || e.TermID != "id" || e.Digest != chained(at.Digest, e) || e.at() != (position{Index: 5, Digest: e.Digest}) {
		t.Errorf("next = %+v", e)
	}
}

// TestMembersEntry: the list of the replicas survives its entry, and a damaged
// one is an error.
func TestMembersEntry(t *testing.T) {
	want := []controlstore.Member{{ServerID: "a", Address: "a.test:8090", Voter: true}, {ServerID: "b", Address: "b.test:8090", Voter: true}}
	data, err := encodeMembers(want)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decodeMembers(data); err != nil || !slices.Equal(got, want) {
		t.Errorf("decodeMembers = %+v, %v, want %+v", got, err, want)
	}
	if _, err := decodeMembers([]byte("{")); err == nil {
		t.Error("a damaged list decodes")
	}
}
