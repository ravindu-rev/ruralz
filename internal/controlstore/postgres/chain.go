// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// entryKind is what an entry of the log holds.
type entryKind int16

// Entry kinds. A replica that meets another one halts.
const (
	// kindCommand is a controlstore.Command.
	kindCommand entryKind = 1
	// kindMembers is the list of the deployment's replicas, which Raft keeps
	// in its configuration entries.
	kindMembers entryKind = 2
)

// position is a place in the log: an index, and the digest of every entry up
// to it. Two replicas at one index hold the same history only when their
// digests are equal too.
type position struct {
	Index  uint64
	Digest controlstore.Digest
}

// entry is one entry of the log.
type entry struct {
	Index uint64
	// Term is the term of the leader that wrote the entry, and TermID its
	// random ID: two databases may count the same term, but never with one ID.
	Term   uint64
	TermID string
	Kind   entryKind
	// Digest is the chain's digest up to and including the entry.
	Digest controlstore.Digest
	Data   []byte
}

// at returns the entry's position.
func (e entry) at() position { return position{Index: e.Index, Digest: e.Digest} }

// chainStart is the digest of the log of store before its first entry, so
// the logs of two deployments never agree on one.
func chainStart(store string) controlstore.Digest {
	return controlstore.Sum([]byte("ruralz.controlstore.log.v1\x00" + store))
}

// chained returns the digest of the log that had the digest prev before
// entry e.
func chained(prev controlstore.Digest, e entry) controlstore.Digest {
	h := sha256.New()
	h.Write(prev[:])
	var n [8 + 8 + 2 + 2]byte
	binary.BigEndian.PutUint64(n[0:], e.Index)
	binary.BigEndian.PutUint64(n[8:], e.Term)
	binary.BigEndian.PutUint16(n[16:], uint16(e.Kind))        //nolint:gosec // G115: the bits of a small constant.
	binary.BigEndian.PutUint16(n[18:], uint16(len(e.TermID))) //nolint:gosec // G115: the length of an ID.
	h.Write(n[:])
	h.Write([]byte(e.TermID))
	h.Write(e.Data)
	var out controlstore.Digest
	copy(out[:], h.Sum(nil))
	return out
}

// next returns the entry of kind and data that the term writes after p.
func (p position) next(term uint64, termID string, kind entryKind, data []byte) entry {
	e := entry{Index: p.Index + 1, Term: term, TermID: termID, Kind: kind, Data: data}
	e.Digest = chained(p.Digest, e)
	return e
}

// encodeMembers encodes the data of a kindMembers entry.
func encodeMembers(ms []controlstore.Member) ([]byte, error) {
	b, err := json.Marshal(ms)
	if err != nil {
		return nil, fmt.Errorf("controlstore: encode the members: %w", err)
	}
	return b, nil
}

// decodeMembers decodes the data of a kindMembers entry.
func decodeMembers(data []byte) ([]controlstore.Member, error) {
	var ms []controlstore.Member
	if err := json.Unmarshal(data, &ms); err != nil {
		return nil, fmt.Errorf("controlstore: decode the members: %w", err)
	}
	return ms, nil
}
