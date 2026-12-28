// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestore

import (
	"context"
	"encoding/hex"
	"math"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
)

// Tests for the Semantic Cache contract: which vectors, lookups and stores
// a driver can run, the one meaning of similarity, what is a hit, and what
// an entry counts for.

// testIndex is an index of n dimensions.
func testIndex(n int) SemanticIndex {
	return SemanticIndex{AIModel: "chat", Provider: "openai", Model: "text-embedding-3-small", Dimensions: n}
}

// TestSemanticIndexID checks the name of an index in State Store keys: it
// changes with every part, no two indexes run together when a character
// moves from one part to the next, and it never changes between releases,
// since entries stored by an older Node are found by it.
func TestSemanticIndexID(t *testing.T) {
	base := testIndex(1536)
	id := base.ID()
	if got, want := hex.EncodeToString(id[:]), "28985a3a2980a9f041d1602cc8f2b61e"; got != want {
		t.Errorf("ID() = %s, want %s: entries of an earlier release would be lost", got, want)
	}
	if base.ID() != id {
		t.Error("ID is not a function of the index")
	}
	for name, x := range map[string]SemanticIndex{
		"AIModel":                 {"chat2", "openai", "text-embedding-3-small", 1536},
		"provider":                {"chat", "azure", "text-embedding-3-small", 1536},
		"model":                   {"chat", "openai", "text-embedding-3-large", 1536},
		"dimensions":              {"chat", "openai", "text-embedding-3-small", 1537},
		"no parts":                {},
		"AIModel and provider":    {"chato", "penai", "text-embedding-3-small", 1536},
		"provider and model":      {"chat", "openaitext", "-embedding-3-small", 1536},
		"a part with a separator": {"chat:openai", "", "text-embedding-3-small", 1536},
	} {
		if x.ID() == id {
			t.Errorf("%s: another index has the same ID", name)
		}
	}
}

// TestSemanticIndexValid checks the dimensions a driver holds.
func TestSemanticIndexValid(t *testing.T) {
	for n, want := range map[int]bool{-1: false, 0: false, 1: true, MaxSemanticDimensions: true, MaxSemanticDimensions + 1: false} {
		if got := testIndex(n).Valid(); got != want {
			t.Errorf("%d dimensions: Valid() = %v, want %v", n, got, want)
		}
	}
}

// TestSemanticVectors checks that lookups and stores refuse the same
// vectors: one of another length, one with a value that is no finite
// number, and one without a direction.
func TestSemanticVectors(t *testing.T) {
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	for _, tc := range []struct {
		name string
		dims int
		v    []float32
		want bool
	}{
		{"unit", 3, []float32{0, 1, 0}, true},
		{"any length", 3, []float32{10, -20, 1e30}, true},
		{"the smallest value", 3, []float32{0, math.SmallestNonzeroFloat32, 0}, true},
		{"the largest values", 3, []float32{math.MaxFloat32, -math.MaxFloat32, math.MaxFloat32}, true},
		{"none", 3, nil, false},
		{"a value short", 3, []float32{1, 1}, false},
		{"a value too many", 3, []float32{1, 1, 1, 1}, false},
		{"zero", 3, []float32{0, 0, 0}, false},
		{"negative zero", 3, []float32{0, float32(math.Copysign(0, -1)), 0}, false},
		{"NaN", 3, []float32{1, nan, 0}, false},
		{"infinite", 3, []float32{1, 0, inf}, false},
		{"negative infinite", 3, []float32{-inf, 0, 1}, false},
		{"no dimensions", 0, nil, false},
		{"the most dimensions", MaxSemanticDimensions, ones(MaxSemanticDimensions), true},
		{"too many dimensions", MaxSemanticDimensions + 1, ones(MaxSemanticDimensions + 1), false},
	} {
		key := SemanticKey{Index: testIndex(tc.dims)}
		l := SemanticLookup{Key: key, Vector: tc.v, MaxAge: time.Hour}
		s := SemanticStore{Key: key, Vector: tc.v, TTL: time.Hour}
		if l.Valid() != tc.want || s.Valid() != tc.want {
			t.Errorf("%s: lookup Valid() = %v, store Valid() = %v, want %v", tc.name, l.Valid(), s.Valid(), tc.want)
		}
	}
}

func ones(n int) []float32 {
	v := make([]float32, n)
	for i := range v {
		v[i] = 1
	}
	return v
}

// TestSemanticLookupValid checks a lookup's threshold and age.
func TestSemanticLookupValid(t *testing.T) {
	for _, tc := range []struct {
		name string
		min  float64
		age  time.Duration
		want bool
	}{
		{"any similarity", 0, time.Hour, true},
		{"equal vectors only", 1, time.Hour, true},
		{"below 0", -0.01, time.Hour, false},
		{"above 1", 1.01, time.Hour, false},
		{"no number", math.NaN(), time.Hour, false},
		{"the shortest age", 0.9, time.Millisecond, true},
		{"an age below the State Store's clock", 0.9, time.Millisecond - 1, false},
		{"no age", 0.9, 0, false},
	} {
		l := SemanticLookup{Key: SemanticKey{Index: testIndex(1)}, Vector: []float32{1}, MinSimilarity: tc.min, MaxAge: tc.age}
		if got := l.Valid(); got != tc.want {
			t.Errorf("%s: Valid() = %v, want %v", tc.name, got, tc.want)
		}
	}
	var none *SemanticLookup
	if none.Valid() {
		t.Error("a missing lookup is valid")
	}
}

// TestSemanticStoreValid checks what an entry may hold: a completion of at
// most 32 KiB, counts and a cost that are not negative, a currency code of
// at most three letters, and a TTL the State Store's clock can hold.
func TestSemanticStoreValid(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*SemanticStore)
		want   bool
	}{
		{"an entry", func(*SemanticStore) {}, true},
		{"no completion", func(s *SemanticStore) { s.Entry.Completion = nil }, true},
		{"the largest completion", func(s *SemanticStore) { s.Entry.Completion = make([]byte, 32<<10) }, true},
		{"a completion above it", func(s *SemanticStore) { s.Entry.Completion = make([]byte, 32<<10+1) }, false},
		{"no cost", func(s *SemanticStore) { s.Entry.Cost, s.Entry.Currency = 0, "" }, true},
		{"a negative cost", func(s *SemanticStore) { s.Entry.Cost = -1 }, false},
		{"a long currency", func(s *SemanticStore) { s.Entry.Currency = "USDT" }, false},
		{"the shortest TTL", func(s *SemanticStore) { s.TTL = time.Millisecond }, true},
		{"a shorter TTL", func(s *SemanticStore) { s.TTL = time.Millisecond - 1 }, false},
		{"no TTL", func(s *SemanticStore) { s.TTL = 0 }, false},
		{"negative input", func(s *SemanticStore) { s.Entry.Usage.Input = -1 }, false},
		{"negative cache reads", func(s *SemanticStore) { s.Entry.Usage.CacheRead = -1 }, false},
		{"negative cache writes", func(s *SemanticStore) { s.Entry.Usage.CacheWrite = -1 }, false},
		{"negative extended cache writes", func(s *SemanticStore) { s.Entry.Usage.ExtendedCacheWrite = -1 }, false},
		{"negative output", func(s *SemanticStore) { s.Entry.Usage.Output = -1 }, false},
		{"negative reasoning", func(s *SemanticStore) { s.Entry.Usage.Reasoning = -1 }, false},
		{"negative searches", func(s *SemanticStore) { s.Entry.Usage.WebSearches = -1 }, false},
		{"negative fetches", func(s *SemanticStore) { s.Entry.Usage.WebFetches = -1 }, false},
	} {
		s := SemanticStore{
			Key: SemanticKey{Index: testIndex(1)}, Vector: []float32{1}, TTL: time.Hour,
			Entry: SemanticEntry{Completion: []byte("hello"), Usage: ai.Usage{Input: 3, Output: 5}, Cost: 12, Currency: "USD"},
		}
		tc.change(&s)
		if got := s.Valid(); got != tc.want {
			t.Errorf("%s: Valid() = %v, want %v", tc.name, got, tc.want)
		}
	}
	var none *SemanticStore
	if none.Valid() {
		t.Error("a missing store is valid")
	}
}

// TestSemanticSimilarity checks the one meaning of similarity: the cosine
// from 0 to 1 at five decimals, so that equal vectors have exactly 1 and a
// threshold written with up to five decimals is met exactly, whatever the
// engine's 32-bit floats left over.
func TestSemanticSimilarity(t *testing.T) {
	for _, tc := range []struct{ cos, want float64 }{
		{1, 1},
		{0.99999988, 1},
		{1.00000012, 1},
		{0.95, 0.95},
		{0.9500011, 0.95},
		{0.9499989, 0.95},
		{0.94999, 0.94999},
		{0.123456, 0.12346},
		{0, 0},
		{-0.2, 0},
		{-1, 0},
		{0.000004, 0},
	} {
		if got := SemanticSimilarity(tc.cos); got != tc.want {
			t.Errorf("SemanticSimilarity(%v) = %v, want %v", tc.cos, got, tc.want)
		}
	}
}

// TestSemanticHit checks both edges of a hit: a similarity equal to the
// threshold and an age equal to the largest one are a hit, anything beyond
// either is not, and what is no number never is.
func TestSemanticHit(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    float64
		age  time.Duration
		want bool
	}{
		{"near and fresh", 0.97, time.Minute, true},
		{"the threshold met exactly", 0.95, time.Minute, true},
		{"a step below it", 0.94999, time.Minute, false},
		{"no number", math.NaN(), time.Minute, false},
		{"as old as an entry may be", 0.97, time.Hour, true},
		{"older", 0.97, time.Hour + time.Millisecond, false},
		{"stored by a clock ahead", 0.97, -time.Second, true},
	} {
		l := SemanticLookup{MinSimilarity: 0.95, MaxAge: time.Hour}
		if got := l.Hit(tc.s, tc.age); got != tc.want || l.Found != tc.want {
			t.Errorf("%s: Hit() = %v, Found = %v, want %v", tc.name, got, l.Found, tc.want)
			continue
		}
		wantAge := max(tc.age, 0)
		if tc.want && (l.Similarity != tc.s || l.Age != wantAge) || !tc.want && (l.Similarity != 0 || l.Age != 0) {
			t.Errorf("%s: Similarity %v, Age %v", tc.name, l.Similarity, l.Age)
		}
	}
}

// TestSemanticReset checks that a reused lookup shows nothing of its last
// answer and keeps the storage of the completion.
func TestSemanticReset(t *testing.T) {
	l := SemanticLookup{Capped: true, MaxAge: time.Hour}
	l.Hit(1, time.Second)
	l.Entry = SemanticEntry{Completion: make([]byte, 5, 64), Usage: ai.Usage{Output: 3}, Cost: 4, Currency: "USD"}
	l.Reset()
	if l.Found || l.Capped || l.Similarity != 0 || l.Age != 0 || l.Entry.Usage != (ai.Usage{}) || l.Entry.Cost != 0 || l.Entry.Currency != "" {
		t.Errorf("Reset left %+v", l)
	}
	if len(l.Entry.Completion) != 0 || cap(l.Entry.Completion) != 64 {
		t.Errorf("the completion has length %d and capacity %d, want empty storage of 64", len(l.Entry.Completion), cap(l.Entry.Completion))
	}
	if l.MaxAge != time.Hour {
		t.Error("Reset changed the question")
	}
}

// TestSemanticStoreSize checks what an entry counts for: 4 bytes for each
// dimension, the completion in base64, and 1 KiB.
func TestSemanticStoreSize(t *testing.T) {
	for _, tc := range []struct{ dims, completion, want int }{
		{1536, 2048, 6144 + 2732 + 1024}, {1, 0, 4 + 1024}, {1, 1, 4 + 4 + 1024}, {1, 3, 4 + 4 + 1024}, {1, 4, 4 + 8 + 1024},
	} {
		s := SemanticStore{Vector: make([]float32, tc.dims), Entry: SemanticEntry{Completion: make([]byte, tc.completion)}}
		if got := s.Size(); got != tc.want {
			t.Errorf("%d dimensions and %d bytes: Size() = %d, want %d", tc.dims, tc.completion, got, tc.want)
		}
	}
}

// TestSemanticOutcomes checks which outcomes count as a store skipped at a
// cap, and that each has a name of its own.
func TestSemanticOutcomes(t *testing.T) {
	seen := map[string]bool{}
	for o, atCap := range map[SemanticOutcome]bool{
		0: false, SemanticStored: false, SemanticKept: false, SemanticLate: false,
		SemanticPartitionFull: true, SemanticPrincipalFull: true, SemanticPrincipalBytes: true,
	} {
		if o.AtCap() != atCap {
			t.Errorf("%s.AtCap() = %v, want %v", o, o.AtCap(), atCap)
		}
		if seen[o.String()] {
			t.Errorf("two outcomes are named %q", o)
		}
		seen[o.String()] = true
	}
}

// plainStore is a Store without memory rules.
type plainStore struct{ Store }

// admitter records what a store asked the memory rules for.
type admitter struct {
	Store
	key   *SemanticKey
	n     int
	admit bool
}

func (a *admitter) AdmitSemanticBytes(key *SemanticKey, n int) bool {
	a.key, a.n = key, n
	return a.admit
}

// TestAdmitSemantic checks that a store asks the memory rules of its Store
// for its own partition and size, and that a Store without them admits it.
func TestAdmitSemantic(t *testing.T) {
	st := &SemanticStore{Key: SemanticKey{Index: testIndex(2)}, Vector: []float32{1, 2}, Entry: SemanticEntry{Completion: []byte("abc")}}
	if !AdmitSemantic(plainStore{}, st) {
		t.Error("a Store without memory rules refused a store")
	}
	for _, admit := range []bool{true, false} {
		a := &admitter{admit: admit}
		if got := AdmitSemantic(a, st); got != admit || a.key != &st.Key || a.n != st.Size() {
			t.Errorf("AdmitSemantic() = %v for %d bytes, want %v for %d", got, a.n, admit, st.Size())
		}
	}
}

// checker is a Store that knows what becomes of a lookup.
type checker struct {
	Store
	c   *Call
	err *Error
}

func (k *checker) CheckSemantic(_ context.Context, _ *RequestBudget, c *Call) *Error {
	k.c = c
	return k.err
}

// TestCheckSemantic checks that a Store is asked about the lookup itself, and
// that one that knows nothing of it beforehand stands in no lookup's way.
func TestCheckSemantic(t *testing.T) {
	c := &Call{Kind: OpSemanticGet, Semantic: &SemanticLookup{Key: SemanticKey{Index: testIndex(2)}}}
	if err := CheckSemantic(t.Context(), plainStore{}, nil, c); err != nil {
		t.Errorf("CheckSemantic() = %v of a Store that cannot tell", err)
	}
	for _, want := range []*Error{nil, ErrUnsupported} {
		k := &checker{err: want}
		if err := CheckSemantic(t.Context(), k, nil, c); err != want || k.c != c {
			t.Errorf("CheckSemantic() = %v for %p, want %v for %p", err, k.c, want, c)
		}
	}
}
