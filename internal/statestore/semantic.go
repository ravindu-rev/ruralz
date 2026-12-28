// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

const (
	// MaxSemanticDimensions is the most values a vector of the Semantic
	// Cache has (docs/architecture/06-ai-llm-gateway.md "Semantic Cache",
	// Storage).
	MaxSemanticDimensions = 4096
	// MaxSemanticCompletion is the largest completion an entry holds, in
	// bytes. A larger one is not stored.
	MaxSemanticCompletion = 32 << 10
	// semanticOverhead is what SemanticStore.Size counts for an entry
	// besides its vector and its completion: its key or element, the links
	// of the vector's graph node, its places in the partition's order and
	// what the rest of the entry takes.
	semanticOverhead = 1 << 10
	// semanticPrecision is the steps a similarity of 1 has: both engines
	// compute in 32-bit floats, whose error on the largest vectors stays
	// below a fifth of one step.
	semanticPrecision = 1e5
	// SemanticClockSkew is how far apart the clocks of a Node and of the
	// State Store may be where the entry MAC is in use, 60 s (target), as for
	// the times of a token. A Node whose clock is further off neither serves
	// an entry nor stores one, and an entry whose sealed time is further from
	// the time beside it is a miss
	// (docs/architecture/08-security-and-identity.md "Secrets" rule 9).
	SemanticClockSkew = time.Minute
)

// SemanticIndex names the vectors the Semantic Cache may compare with each
// other: those that one model of one embedding AIProvider made, with one
// number of dimensions, for the requests of one AIModel. A change of any
// part names other vectors and so starts an empty cache. valkey-search holds
// one index for each (docs/architecture/11-scalability-and-distributed-state.md
// "Semantic Cache layout").
type SemanticIndex struct {
	// AIModel and Provider are the names of the AIModel the requests asked
	// for and of the AIProvider that embeds them; Model is the embedding
	// model.
	AIModel, Provider, Model string
	// Dimensions is the length of every vector, 1 to MaxSemanticDimensions.
	Dimensions int
}

// Valid reports whether a driver can hold vectors of x.
func (x SemanticIndex) Valid() bool {
	return x.Dimensions >= 1 && x.Dimensions <= MaxSemanticDimensions
}

// LookupSize returns the most memory that a lookup of x takes, beside the
// vector that it asks for: that vector in the form which the engines take, two
// times, the reply of the State Store, which has the entry in base64 on one
// engine and the vector of the entry on the other, what the driver takes out of
// the reply, and the completion. A Filter reserves so much before the lookup
// and keeps of it what SemanticLookup.Entry has.
func (x SemanticIndex) LookupSize() int64 {
	// With an entry MAC the stored form has a copy of the vector at 8 bits a value.
	form := int64(MaxSemanticCompletion + max(x.Dimensions, 0) + semanticOverhead)
	return 4*jsonval.AllocSize(4*int64(max(x.Dimensions, 0)), false) +
		jsonval.AllocSize((form+2)/3*4, false) + jsonval.AllocSize(form, false) + jsonval.AllocSize(MaxSemanticCompletion, false)
}

// SemanticIndexID is the 128-bit name of a SemanticIndex in State Store
// keys: the start of the SHA-256 of its parts, each behind its length, so no
// two indexes run together, whatever characters their parts hold.
type SemanticIndexID [16]byte

// ID returns the name of x in keys.
func (x SemanticIndex) ID() SemanticIndexID {
	b := make([]byte, 0, 4*8+len(x.AIModel)+len(x.Provider)+len(x.Model))
	for _, s := range [...]string{x.AIModel, x.Provider, x.Model} {
		b = binary.BigEndian.AppendUint64(b, uint64(len(s)))
		b = append(b, s...)
	}
	b = binary.BigEndian.AppendUint64(b, uint64(max(x.Dimensions, 0)))
	sum := sha256.Sum256(b)
	return SemanticIndexID(sum[:len(SemanticIndexID{})])
}

// SemanticKey locates one partition of the Semantic Cache. A lookup sees
// the entries of its own partition alone.
type SemanticKey struct {
	Index SemanticIndex
	// Principal is the SHA-256 of the principal the entries belong to: the
	// hash tag of all its keys, so one script holds its caps.
	Principal Digest
	// Partition is the SHA-256 of everything else that splits the cache
	// (docs/architecture/06-ai-llm-gateway.md "Partitions of the Semantic Cache").
	Partition Digest
}

// SemanticEntry is what the Semantic Cache keeps of one request besides its
// vector.
type SemanticEntry struct {
	// Completion is what a hit replays, opaque to the State Store.
	Completion []byte
	// Usage is what the provider reported for the completion.
	Usage ai.Usage
	// Cost is what the completion cost, in millionths of the unit of
	// Currency, an ISO 4217 code; an empty Currency is an entry without a
	// cost.
	Cost     int64
	Currency string
}

// valid reports whether a driver can store e.
func (e *SemanticEntry) valid() bool {
	u := &e.Usage
	return len(e.Completion) <= MaxSemanticCompletion && len(e.Currency) <= maxCurrency && e.Cost >= 0 &&
		min(u.Input, u.CacheRead, u.CacheWrite, u.ExtendedCacheWrite, u.Output, u.Reasoning, u.WebSearches, u.WebFetches) >= 0
}

// maxCurrency is the length of an ISO 4217 code.
const maxCurrency = 3

// reset empties e and keeps the completion's storage.
func (e *SemanticEntry) reset() {
	*e = SemanticEntry{Completion: e.Completion[:0]}
}

// SemanticSimilarity returns the similarity of two vectors whose cosine is
// cos, the one meaning similarity has here and in AIModel
// cache.semantic.similarityThreshold: the cosine from 0 to 1, a negative one
// counting as 0, rounded to five decimals, which are the digits that both
// engines compute alike. Equal vectors have the similarity 1.
func SemanticSimilarity(cos float64) float64 {
	return math.Round(min(max(cos, 0), 1)*semanticPrecision) / semanticPrecision
}

// validVector reports whether v is an embedding of x: one finite value for
// each dimension, and not all of them zero, which has no direction and so no
// similarity to anything.
func validVector(x SemanticIndex, v []float32) bool {
	if !x.Valid() || len(v) != x.Dimensions {
		return false
	}
	zero := true
	for _, f := range v {
		if d := float64(f); math.IsNaN(d) || math.IsInf(d, 0) {
			return false
		}
		zero = zero && f == 0
	}
	return !zero
}

// SemanticLookup asks for the entry of one partition whose vector is
// nearest to Vector, among the entries stored within MaxAge on the State
// Store's clock. On a server it is one threaded read command, never a script
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache", Look up).
//
// With an entry MAC (Deps.MACKey) a server only proposes an entry: the Node
// computes the similarity itself, from the vector that the entry's tag
// covers, and answers a miss when a time that it covers does not bear out the
// entry's age. Without one the server's word stands. The memory driver, whose
// entries never leave the Node, tags none and computes every similarity.
type SemanticLookup struct {
	Key SemanticKey
	// Vector is the embedding of the request; its length need not be 1, as
	// only its direction counts. The driver keeps no reference to it once
	// the call returned.
	Vector []float32
	// MinSimilarity is the least SemanticSimilarity of a hit, 0 to 1, met
	// when equal.
	MinSimilarity float64
	// MaxAge is how old a fresh entry may be, at least 1 ms.
	MaxAge time.Duration

	// Found reports a hit: a fresh entry at or above MinSimilarity.
	Found bool
	// Similarity is the hit's SemanticSimilarity. With an entry MAC a driver
	// may compute it from a copy of the vector at 8 bits a value, within 0.002
	// (target) of the exact one from 0.8 on for vectors of 256 values or more
	// (docs/architecture/11-scalability-and-distributed-state.md "Semantic
	// Cache layout").
	Similarity float64
	// Entry is the hit, valid until the Call is reused.
	Entry SemanticEntry
	// Age is how long ago the hit's completion ended, on the State Store's
	// clock, at most MaxAge.
	Age time.Duration
	// Capped reports a call that was not attempted (RZ-STS-004) because the
	// Node ran as many lookups on the shard as it may.
	Capped bool
}

// Valid reports whether a driver can decide l. A driver answers any other
// lookup, and a nil one, with RZ-STS-002.
func (l *SemanticLookup) Valid() bool {
	return l != nil && validVector(l.Key.Index, l.Vector) && l.MinSimilarity >= 0 && l.MinSimilarity <= 1 &&
		l.MaxAge >= time.Millisecond
}

// Reset clears the outcome. A driver resets every lookup it takes before
// anything can fail, so a failed call never shows an earlier answer.
func (l *SemanticLookup) Reset() {
	l.Found, l.Similarity, l.Age, l.Capped = false, 0, 0, false
	l.Entry.reset()
}

// Meets reports whether an entry of similarity s and age is near and fresh
// enough, and records nothing: what only proposes an entry is judged by it.
func (l *SemanticLookup) Meets(s float64, age time.Duration) bool {
	return s >= l.MinSimilarity && age <= l.MaxAge // a similarity that is no number is not near
}

// Hit records the entry of similarity s and age as the answer when it meets
// l, and reports whether it does.
func (l *SemanticLookup) Hit(s float64, age time.Duration) bool {
	if !l.Meets(s, age) {
		return false
	}
	l.Found, l.Similarity, l.Age = true, s, max(age, 0)
	return true
}

// SemanticOutcome is what a store did.
type SemanticOutcome uint8

// Outcomes of a store. The zero value is a store the State Store did not
// answer.
const (
	// SemanticStored: the entry is in its partition, in place of an older
	// one with the same vector when there was one.
	SemanticStored SemanticOutcome = iota + 1
	// SemanticKept: the partition holds a newer entry with the same vector,
	// which stays.
	SemanticKept
	// SemanticLate: the write reached the State Store after the entry had
	// expired.
	SemanticLate
	// SemanticPartitionFull, SemanticPrincipalFull and
	// SemanticPrincipalBytes: the entry would take the entries of the
	// partition, or the entries or the bytes of the principal, past their
	// caps, so it is not stored.
	SemanticPartitionFull
	SemanticPrincipalFull
	SemanticPrincipalBytes
)

// AtCap reports a store that was skipped at one of the three caps.
func (o SemanticOutcome) AtCap() bool {
	return o == SemanticPartitionFull || o == SemanticPrincipalFull || o == SemanticPrincipalBytes
}

// String names the outcome in logs and tests.
func (o SemanticOutcome) String() string {
	switch o {
	case SemanticStored:
		return "stored"
	case SemanticKept:
		return "kept"
	case SemanticLate:
		return "late"
	case SemanticPartitionFull:
		return "partition entries"
	case SemanticPrincipalFull:
		return "principal entries"
	case SemanticPrincipalBytes:
		return "principal bytes"
	default:
		return "none"
	}
}

// SemanticObserver learns what became of a store that the post-commit queue
// took, which its Filter cannot wait for.
type SemanticObserver interface {
	// SemanticStored reports s, whose Outcome says what the State Store did,
	// or a non-nil err: the store failed, or the queue dropped it. The queue
	// calls it once for each store it took, from its own goroutine, so it
	// MUST NOT block, and it keeps s no longer than the call.
	SemanticStored(s *SemanticStore, err *Error)
}

// SemanticStore stores one entry in its partition
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache", Storage). One
// script adds it, enforces the caps of its partition and its principal
// (Limits.SemanticPartitionEntries and the two after it), trims expired
// entries and refreshes the expiry of the partition's keys. A live entry
// never makes room for another there. The memory driver holds the same caps,
// and bounds what all entries of the Node count for besides: past that bound
// the least recently used entry goes.
type SemanticStore struct {
	Key SemanticKey
	// Vector is the embedding of the request the entry answers. Its
	// direction names the entry: a store with the same one replaces it.
	Vector []float32
	Entry  SemanticEntry
	// TTL is how long the entry is served, AIModel cache.semantic.ttl, at
	// least 1 ms.
	TTL time.Duration
	// Received is when the completion ended, on the Node clock: the entry's
	// age counts from the script's TIME minus the time the write waited
	// since then.
	Received time.Time
	// Observer, when set, learns the outcome.
	Observer SemanticObserver

	Outcome SemanticOutcome
}

// Valid reports whether a driver can store s. A driver answers any other
// store, and a nil one, with RZ-STS-002.
func (s *SemanticStore) Valid() bool {
	return s != nil && validVector(s.Key.Index, s.Vector) && s.Entry.valid() && s.TTL >= time.Millisecond
}

// Size returns the bytes the entry counts for in the principal's cap, in the
// memory rules of either engine and in the bound of the memory driver: 4 for
// each value of the vector, 4 for every 3 of the completion, which Vector Set
// attributes hold in base64, and 1 KiB for everything else. With an entry MAC
// the redis driver adds what the tag takes, and what a Node needs besides to
// check the entry by it.
func (s *SemanticStore) Size() int {
	return 4*len(s.Vector) + (len(s.Entry.Completion)+2)/3*4 + semanticOverhead
}

// SemanticAdmitter is a Store that holds Semantic Cache entries under the
// memory rules of the Response Cache, on the main connection as on
// stateStore.cache (the redis driver and the Manager's view of one). The
// memory driver has none, as it makes room for each store.
type SemanticAdmitter interface {
	// AdmitSemanticBytes applies the memory rules to a store of n bytes
	// (SemanticStore.Size), and what the driver adds to them, on the shard
	// of key.
	AdmitSemanticBytes(key *SemanticKey, n int) bool
}

// AdmitSemantic reports whether st may be stored through s now. False is a
// store the memory or the store-rate rule skips
// (docs/architecture/09-traffic-management-and-resilience.md "Response
// caching", rules 2 and 3); an admitted one counts against the store rate. A
// Store without memory rules admits everything.
func AdmitSemantic(s Store, st *SemanticStore) bool {
	a, ok := s.(SemanticAdmitter)
	return !ok || a.AdmitSemanticBytes(&st.Key, st.Size())
}

// SemanticChecker is a Store that knows of some lookups, before it sends
// anything, that they would fail (the drivers and the Manager's view of one).
type SemanticChecker interface {
	// CheckSemantic returns the failure that Read would give c, a lookup whose
	// vector is still to come, without a round trip: RZ-STS-005 without vector
	// search, RZ-STS-003 behind an open breaker, RZ-STS-004 once the request
	// has no time left for the State Store, and RZ-STS-002 for an index that
	// is not in use or that the server refuses. It counts such a lookup as
	// Read does, since the caller makes none. nil says that Read may answer c.
	CheckSemantic(ctx context.Context, rb *RequestBudget, c *Call) *Error
}

// CheckSemantic returns why the lookup c, whose vector is still to come, would
// fail at once, and nil where s does not know of a reason. A Filter asks before
// it has an AIProvider embed the prompt, which takes time and money for nothing
// where no lookup can follow
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache", Embed).
func CheckSemantic(ctx context.Context, s Store, rb *RequestBudget, c *Call) *Error {
	if k, ok := s.(SemanticChecker); ok {
		return k.CheckSemantic(ctx, rb, c)
	}
	return nil
}

// SemanticUse is an index the live snapshots look entries up in.
type SemanticUse struct {
	Index SemanticIndex
	// TTL is the longest TTL a snapshot stores entries of the index with
	// (SemanticStore.TTL): that long after its last use the index holds
	// none, and a driver removes it.
	TTL time.Duration
}

// SemanticHolder is a Driver that asks its server for the vector search (the
// redis driver). The memory driver searches by itself and takes any index.
type SemanticHolder interface {
	// SetSemantic hands the driver every index the live snapshots that use
	// it need, each once. The first opens the connections of the vector
	// commands, an empty list closes them, and on valkey-search each index
	// is created. A lookup or a store of an index that is not in the list
	// fails with RZ-STS-002. It is safe for concurrent use with calls and
	// does not block.
	SetSemantic(uses []SemanticUse)
}
