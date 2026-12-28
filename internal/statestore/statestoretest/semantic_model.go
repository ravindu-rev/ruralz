// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// SemanticAccuracy is how far the similarity of a driver with an entry MAC
// may be from the model's, 0.002 (target), for vectors of 256 values or more
// and a similarity of 0.8 or more: a driver may compute it from a copy of the
// entry's vector at 8 bits a value
// (docs/architecture/11-scalability-and-distributed-state.md "Semantic Cache
// layout"). An equal vector has the similarity 1 on either, and without an
// entry MAC there is no difference.
const SemanticAccuracy = 0.002

// SemanticModel is the reference of the Semantic Cache's storage
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache", Storage): the
// entries of every partition, each compared with the vector asked for. It is
// written for clarity rather than speed: it seals an entry's own vector where
// a driver may seal a copy that is SemanticAccuracy off, and drops every
// expired entry of a principal before it judges a store, where a driver may
// leave some for the next one. It is not safe for concurrent use.
type SemanticModel struct {
	partition, principal, bytes int64
	parts                       map[statestore.SemanticKey]map[keys.EntryID]*modelEntry
}

// modelEntry is one entry as the store holds it: the vector it compares, of
// length 1, when the completion ended by the store's clock and when the entry
// expires, in Unix milliseconds, what it counts for, and its stored form
// (keys.MAC.Seal over a modelSecret).
type modelEntry struct {
	vector      []float32
	at, expires int64
	size        int64
	sealed      []byte
}

// modelSecret is what an entry's tag covers besides its partition and its
// name: the entry, its vector, and when its completion ended by the clock of
// the Node that stored it.
type modelSecret struct {
	Entry  statestore.SemanticEntry
	Vector []float32
	Ended  int64
}

// SemanticRecord is one Semantic Cache entry as it stands in the State Store.
// Whoever can write to the State Store can change every part of it.
type SemanticRecord struct {
	// Key is the partition that holds the entry, and Name the name it has
	// there.
	Key  statestore.SemanticKey
	Name keys.EntryID
	// Vector is what a search compares, of length 1.
	Vector []float32
	// At is when the completion ended by the State Store's clock, in Unix
	// milliseconds.
	At int64
	// Sealed is the entry behind its mark, with its tag.
	Sealed []byte
}

// NewSemanticModel returns an empty model with the caps of lim, where a cap
// of 0 is that of statestore.DefaultLimits.
func NewSemanticModel(lim statestore.Limits) *SemanticModel {
	def := statestore.DefaultLimits()
	m := &SemanticModel{
		partition: lim.SemanticPartitionEntries, principal: lim.SemanticPrincipalEntries, bytes: lim.SemanticPrincipalBytes,
		parts: map[statestore.SemanticKey]map[keys.EntryID]*modelEntry{},
	}
	if m.partition == 0 {
		m.partition = def.SemanticPartitionEntries
	}
	if m.principal == 0 {
		m.principal = def.SemanticPrincipalEntries
	}
	if m.bytes == 0 {
		m.bytes = def.SemanticPrincipalBytes
	}
	return m
}

// near reports whether two times in Unix milliseconds are at most
// statestore.SemanticClockSkew apart.
func near(a, b int64) bool {
	return max(a-b, b-a) <= statestore.SemanticClockSkew.Milliseconds()
}

// Lookup answers l at now for a Node with the entry MAC mac, nil for none,
// whose clock reads node; false for a lookup no driver decides.
func (m *SemanticModel) Lookup(mac *keys.MAC, now, node time.Time, l *statestore.SemanticLookup) bool {
	if l == nil {
		return false
	}
	l.Reset()
	if !l.Valid() {
		return false
	}
	ms := now.UnixMilli()
	var best *modelEntry
	var bestName keys.EntryID
	bestCos := math.Inf(-1)
	for name, e := range m.parts[l.Key] {
		if e.expires < ms || ms-e.at > l.MaxAge.Milliseconds() || len(e.vector) != len(l.Vector) {
			continue
		}
		cos := Cosine(l.Vector, e.vector)
		if cos > bestCos || cos == bestCos && bytes.Compare(name[:], bestName[:]) < 0 {
			best, bestName, bestCos = e, name, cos
		}
	}
	if best == nil {
		return true
	}
	age := time.Duration(ms-best.at) * time.Millisecond
	if !l.Meets(statestore.SemanticSimilarity(bestCos), age) {
		return true
	}
	var secret modelSecret
	text, ok := mac.Open(modelName(l.Key), bestName[:], best.sealed)
	ok = ok && json.Unmarshal(text, &secret) == nil
	if mac.Enabled() && ok {
		// The store only proposed the entry: how near it is follows from the
		// vector that its tag covers, and its time has to be the one the tag
		// covers.
		ok = near(ms, node.UnixMilli()) && near(secret.Ended, best.at) &&
			max(secret.Ended, best.at) <= ms+statestore.SemanticClockSkew.Milliseconds()
		bestCos = Cosine(l.Vector, secret.Vector)
	}
	if ok && l.Hit(statestore.SemanticSimilarity(bestCos), age) {
		l.Entry = secret.Entry
	}
	return true
}

// Store runs st at now for a Node with the entry MAC mac whose clock reads
// node; false for a store no driver takes.
func (m *SemanticModel) Store(mac *keys.MAC, now, node time.Time, st *statestore.SemanticStore) bool {
	if st == nil {
		return false
	}
	st.Outcome = 0
	ms := now.UnixMilli()
	if !st.Valid() || mac.Enabled() && !near(ms, node.UnixMilli()) {
		return false
	}
	delay := statestore.ReceiptDelay(st.Received, node).Milliseconds()
	ttl := int64(math.Ceil(float64(st.TTL) / float64(time.Millisecond)))
	if delay >= ttl {
		st.Outcome = statestore.SemanticLate
		return true
	}
	u, name := UnitVector(st.Vector)
	e := &modelEntry{vector: u, at: ms - delay, expires: ms - delay + ttl, size: int64(st.Size())}
	old := m.parts[st.Key][name]
	if old != nil && old.expires >= ms && old.at > e.at {
		st.Outcome = statestore.SemanticKept
		return true
	}
	inPartition, held, taken := int64(1), int64(1), e.size
	for k, part := range m.parts {
		if k.Principal != st.Key.Principal {
			continue
		}
		for n, o := range part {
			if o.expires < ms {
				delete(part, n)
				continue
			}
			if o == old {
				continue
			}
			held++
			taken += o.size
			if k == st.Key {
				inPartition++
			}
		}
	}
	switch {
	case inPartition > m.partition:
		st.Outcome = statestore.SemanticPartitionFull
	case held > m.principal:
		st.Outcome = statestore.SemanticPrincipalFull
	case taken > m.bytes:
		st.Outcome = statestore.SemanticPrincipalBytes
	default:
		st.Outcome = statestore.SemanticStored
		text, err := json.Marshal(&modelSecret{Entry: st.Entry, Vector: u, Ended: node.UnixMilli() - delay})
		if err != nil {
			return false
		}
		e.sealed = mac.Seal(nil, modelName(st.Key), name[:], text)
		m.part(st.Key)[name] = e
	}
	return true
}

// part returns the entries of k's partition, which exists from then on.
func (m *SemanticModel) part(k statestore.SemanticKey) map[keys.EntryID]*modelEntry {
	if m.parts[k] == nil {
		m.parts[k] = map[keys.EntryID]*modelEntry{}
	}
	return m.parts[k]
}

// modelName names a partition for the entry MAC.
func modelName(k statestore.SemanticKey) []byte {
	return keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, k.Partition)
}

// Record returns the entry of v in k's partition as it stands; false without
// one.
func (m *SemanticModel) Record(k statestore.SemanticKey, v []float32) (SemanticRecord, bool) {
	_, name := UnitVector(v)
	e := m.parts[k][name]
	if e == nil {
		return SemanticRecord{}, false
	}
	return SemanticRecord{Key: k, Name: name, Vector: slices.Clone(e.vector), At: e.at, Sealed: bytes.Clone(e.sealed)}, true
}

// Put writes r without a time to live, past every check a store makes.
func (m *SemanticModel) Put(r SemanticRecord) {
	m.part(r.Key)[r.Name] = &modelEntry{vector: slices.Clone(r.Vector), at: r.At, expires: math.MaxInt64, sealed: bytes.Clone(r.Sealed)}
}
