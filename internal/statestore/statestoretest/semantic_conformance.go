// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"bytes"
	"context"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// semanticTTL is the TTL of an entry whose expiry no case waits for.
const semanticTTL = time.Hour

// semanticIndex names an index of the case's own for vectors of dims values.
func (s *suite) semanticIndex(name string, dims int) statestore.SemanticIndex {
	return statestore.SemanticIndex{AIModel: "assistant", Provider: "embeddings", Model: s.name(name), Dimensions: dims}
}

func (s *suite) semanticKey(x statestore.SemanticIndex, principal, partition string) statestore.SemanticKey {
	return statestore.SemanticKey{Index: x, Principal: s.digest("principal-" + principal), Partition: s.digest("partition-" + partition)}
}

// useSemantic hands the case's driver the indexes it uses, as the Manager
// does at the activation of a Revision.
func (s *suite) useSemantic(xs ...statestore.SemanticIndex) {
	h, ok := s.d.(statestore.SemanticHolder)
	if !ok {
		return
	}
	var uses []statestore.SemanticUse
	for _, x := range xs {
		uses = append(uses, statestore.SemanticUse{Index: x, TTL: semanticTTL})
	}
	h.SetSemantic(uses)
}

// oneIndex gives the case one index for vectors of dims values and one key
// in it.
func (s *suite) oneIndex(dims int) statestore.SemanticKey {
	x := s.semanticIndex("index", dims)
	s.useSemantic(x)
	return s.semanticKey(x, "a", "a")
}

// towards returns a vector of dims values whose cosine with the first axis
// is cos and which leans to the axis lean, 1 or above.
func towards(dims int, cos float64, lean int) []float32 {
	v := make([]float32, dims)
	v[0], v[lean] = float32(cos), float32(math.Sqrt(1-cos*cos))
	return v
}

// axis returns the vector of dims values along axis i.
func axis(dims, i int) []float32 {
	v := make([]float32, dims)
	v[i] = 1
	return v
}

// scaled returns v times f.
func scaled(v []float32, f float32) []float32 {
	out := make([]float32, len(v))
	for i := range v {
		out[i] = v[i] * f
	}
	return out
}

// accuracy returns how far the similarity of a hit may be from the cosine of
// the two vectors, besides its rounding: not at all without an entry MAC, and
// SemanticAccuracy with one.
func (s *suite) accuracy() float64 {
	if s.opts.MACKey == nil {
		return 0
	}
	return SemanticAccuracy
}

// answer is an entry whose completion is text.
func answer(text string) statestore.SemanticEntry {
	return statestore.SemanticEntry{Completion: []byte(text), Usage: ai.Usage{Input: 7, Output: 11}, Cost: 123, Currency: "USD"}
}

// entryOf is the store of the completion text for v.
func entryOf(k statestore.SemanticKey, v []float32, text string) *statestore.SemanticStore {
	return &statestore.SemanticStore{Key: k, Vector: v, Entry: answer(text), TTL: semanticTTL}
}

func semanticCall(k statestore.SemanticKey, v []float32, least float64, maxAge time.Duration) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: callTimeout, Semantic: &statestore.SemanticLookup{
		Key: k, Vector: v, MinSimilarity: least, MaxAge: maxAge,
	}}
}

func semanticWrite(st *statestore.SemanticStore) *statestore.Write {
	return &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: callTimeout, Semantic: st}
}

// nearest looks up the entry nearest to v.
func (s *suite) nearest(what string, k statestore.SemanticKey, v []float32, least float64, maxAge time.Duration) *statestore.SemanticLookup {
	s.t.Helper()
	c := semanticCall(k, v, least, maxAge)
	s.read(c)
	s.answered(what, c)
	if c.Trip != statestore.TripSingle || c.Batch != -1 {
		s.t.Fatalf("%s: lookup labeled trip %d batch %d, want a round trip of its own", what, c.Trip, c.Batch)
	}
	return c.Semantic
}

// hit looks up an entry equal to v and wants the completion text.
func (s *suite) hit(what string, k statestore.SemanticKey, v []float32, text string) *statestore.SemanticLookup {
	s.t.Helper()
	l := s.nearest(what, k, v, 0.999, semanticTTL)
	if !l.Found || string(l.Entry.Completion) != text {
		s.t.Fatalf("%s: found %v, completion %q; want %q", what, l.Found, l.Entry.Completion, text)
	}
	return l
}

// miss looks v up and wants nothing, whatever the similarity.
func (s *suite) miss(what string, k statestore.SemanticKey, v []float32) {
	s.t.Helper()
	l := s.nearest(what, k, v, 0, semanticTTL)
	if l.Found || l.Similarity != 0 || l.Age != 0 || len(l.Entry.Completion) != 0 || l.Entry.Currency != "" || l.Entry.Usage != (ai.Usage{}) || l.Entry.Cost != 0 {
		s.t.Fatalf("%s: %+v, want a miss that shows nothing", what, *l)
	}
}

// keepAll stores entries in one batch, after a lookup in the partition of
// each, as every store follows a lookup that missed: the lookup waits for
// what a store does not wait for.
func (s *suite) keepAll(what string, sts ...*statestore.SemanticStore) {
	s.t.Helper()
	seen := map[statestore.SemanticKey]bool{}
	ws := make([]*statestore.Write, len(sts))
	for i, st := range sts {
		if !seen[st.Key] {
			seen[st.Key] = true
			s.nearest(what+": lookup before the store", st.Key, st.Vector, 1, time.Millisecond)
		}
		ws[i] = semanticWrite(st)
	}
	s.write(ws...)
	for i, st := range sts {
		if w := ws[i]; w.Err != nil || w.Applied != (st.Outcome == statestore.SemanticStored) || st.Outcome == 0 {
			s.t.Fatalf("%s: store %d: Err %v, Applied %v, outcome %q", what, i, w.Err, w.Applied, st.Outcome)
		}
	}
}

// keep stores one entry and wants the outcome.
func (s *suite) keep(what string, want statestore.SemanticOutcome, st *statestore.SemanticStore) {
	s.t.Helper()
	s.keepAll(what, st)
	if st.Outcome != want {
		s.t.Fatalf("%s: outcome %q, want %q", what, st.Outcome, want)
	}
}

// nodeNow returns the time of the driver's Node clock, which no case that
// uses it skews.
func (s *suite) nodeNow() time.Time {
	switch {
	case s.h.NodeNow != nil:
		return s.h.NodeNow(s.d)
	case s.h.Exact:
		return s.now()
	default:
		return clock.Real().Now()
	}
}

// needVectors skips the cases of a driver without vector search.
func needVectors(h Harness) string {
	if !h.VectorSearch {
		return "the State Store offers no vector search"
	}
	return ""
}

// needVectorSkew skips the cases that set the Node clock.
func needVectorSkew(h Harness) string {
	if why := needSkew(h); why != "" {
		return why
	}
	return needVectors(h)
}

// needVectorPeer skips the cases that need two Nodes on one store with
// vector search.
func needVectorPeer(h Harness) string {
	if h.OpenPeer == nil {
		return "harness opens no second driver on one store"
	}
	return needVectors(h)
}

// needSemanticRecord skips the cases that write to the store as an attacker
// does.
func needSemanticRecord(h Harness) string {
	if h.ReadSemantic == nil || h.WriteSemantic == nil {
		return "harness cannot rewrite Semantic Cache entries"
	}
	return needVectors(h)
}

// semanticMACKey is the entry MAC key of the cases that have one.
func semanticMACKey() []byte { return bytes.Repeat([]byte{0x5a}, 32) }

// semanticCase is a case that holds with an entry MAC as without one, and so
// runs both ways, unless plain.
type semanticCase struct {
	conformanceCase
	plain bool
}

// semanticCases cover the lookups and stores of the Semantic Cache
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache"). What one driver
// answers the others do, or every call fails with RZ-STS-005.
func semanticCases() []conformanceCase {
	var cs []conformanceCase
	for _, c := range append(semanticLookupCases(), semanticStoreCases()...) {
		name := c.name
		c.name = "semantic/" + name
		cs = append(cs, c.conformanceCase)
		if !c.plain {
			c.name, c.opts.MACKey = "semantic-keyed/"+name, semanticMACKey()
			cs = append(cs, c.conformanceCase)
		}
	}
	cs = append(cs, semanticMACCases()...)
	return append(cs, conformanceCase{name: "semantic/unsupported", skip: func(h Harness) string {
		if h.VectorSearch {
			return "the State Store offers vector search"
		}
		return ""
	}, run: func(s *suite) {
		k := s.oneIndex(4)
		c := semanticCall(k, axis(4, 0), 0, semanticTTL)
		s.read(c)
		if c.Err != statestore.ErrUnsupported || c.Done || c.Semantic.Found {
			s.t.Fatalf("lookup without vector search: Err %v, Done %v; want RZ-STS-005", c.Err, c.Done)
		}
		st := entryOf(k, axis(4, 0), "x")
		w := semanticWrite(st)
		s.write(w)
		if w.Err != statestore.ErrUnsupported || w.Applied || st.Outcome != 0 {
			s.t.Fatalf("store without vector search: Err %v, Applied %v, outcome %q; want RZ-STS-005", w.Err, w.Applied, st.Outcome)
		}
		if s.d.Supports(statestore.CapVectorSets) || s.d.Supports(statestore.CapValkeySearch) {
			s.t.Fatal("Supports reports vector search")
		}
		// The calls and writes beside them are answered, and the round trip
		// they share is named after the first call that took it.
		f := s.fix("")
		second := semanticCall(k, axis(4, 1), 0, semanticTTL)
		a, b := lookupCall(f.k, f.v), lookupCall(statestore.CacheKey{URI: s.digest("u2")}, f.v)
		s.read(c, a, second, b)
		s.answered("beside a lookup without vector search", a)
		s.answered("beside a lookup without vector search", b)
		if c.Err != statestore.ErrUnsupported || second.Err != statestore.ErrUnsupported || c.Batch != -1 || second.Batch != -1 {
			s.t.Fatalf("lookups beside others: %v and %v, round trips of calls %d and %d; want RZ-STS-005 and none", c.Err, second.Err, c.Batch, second.Batch)
		}
		if a.Batch != 1 || b.Batch != 1 || a.Trip != statestore.TripPipeline {
			s.t.Fatalf("the two other lookups name call %d and %d for their round trip, want 1", a.Batch, b.Batch)
		}
		if s.read(second, a); a.Batch != -1 {
			s.t.Fatalf("a lookup alone in its round trip names call %d", a.Batch)
		}
		incr := &statestore.Write{Kind: statestore.OpPluginIncr, Timeout: callTimeout, Plugin: statestore.PluginState{Key: s.pluginKey("beside"), Delta: 1, TTL: time.Hour}}
		s.write(w, incr)
		if w.Err != statestore.ErrUnsupported || incr.Err != nil || !incr.Applied {
			s.t.Fatalf("a store beside another write: %v; the other: %v, applied %v", w.Err, incr.Err, incr.Applied)
		}
	}})
}

// semanticLookupCases cover what a lookup finds: similarity, freshness and
// partitions.
func semanticLookupCases() []semanticCase {
	return []semanticCase{
		{conformanceCase: conformanceCase{name: "roundtrip", skip: needVectors, run: func(s *suite) {
			// A hit returns every part of the entry, bytes of any value in
			// the completion included.
			k := s.oneIndex(3)
			s.miss("empty partition", k, axis(3, 0))
			var all []byte
			for i := range 256 {
				all = append(all, byte(i))
			}
			e := statestore.SemanticEntry{
				Completion: append(all, `","v":"\"{}`...),
				Usage:      ai.Usage{Input: 1, CacheRead: 2, CacheWrite: 3, ExtendedCacheWrite: 4, Output: 5, Reasoning: 6, WebSearches: 7, WebFetches: 1<<53 - 1},
				Cost:       987_654_321_012, Currency: "EUR",
			}
			s.keep("store", statestore.SemanticStored, &statestore.SemanticStore{Key: k, Vector: []float32{1, 2, 3}, Entry: e, TTL: semanticTTL})
			l := s.nearest("equal vector", k, []float32{1, 2, 3}, 1, semanticTTL)
			if !l.Found || l.Similarity != 1 || !bytes.Equal(l.Entry.Completion, e.Completion) || l.Entry.Usage != e.Usage || l.Entry.Cost != e.Cost || l.Entry.Currency != e.Currency {
				s.t.Fatalf("lookup of an equal vector: %+v, want %+v", *l, e)
			}
			if s.h.Exact && l.Age != 0 {
				s.t.Fatalf("age %v right after the store, want 0", l.Age)
			}
			if !s.d.Supports(statestore.CapVectorSets) && !s.d.Supports(statestore.CapValkeySearch) {
				s.t.Fatal("Supports reports no vector search")
			}
		}}},
		{conformanceCase: conformanceCase{name: "empty-entry", skip: needVectors, run: func(s *suite) {
			// An entry may have no completion, usage, cost or currency.
			k := s.oneIndex(3)
			s.keep("store", statestore.SemanticStored, &statestore.SemanticStore{Key: k, Vector: axis(3, 1), TTL: semanticTTL})
			if l := s.nearest("lookup", k, axis(3, 1), 1, semanticTTL); !l.Found || len(l.Entry.Completion) != 0 || l.Entry.Currency != "" || l.Entry.Cost != 0 {
				s.t.Fatalf("empty entry: %+v", *l)
			}
		}}},
		{conformanceCase: conformanceCase{name: "similarity", skip: needVectors, run: func(s *suite) {
			// The similarity is the cosine, 0 for an opposite vector, and
			// neither vector's length counts. A threshold equal to it is met,
			// the next one is not, as far as the similarity is exact, which
			// that of an equal vector is.
			k := s.oneIndex(4)
			for i, c := range []struct {
				stored, asked []float32
				want          float64
			}{
				{[]float32{1, 0, 0, 0}, []float32{1, 0, 0, 0}, 1},
				{[]float32{1, 2, 3, 4}, []float32{2, 4, 6, 8}, 1},
				{[]float32{1, 0, 0, 0}, []float32{0.8, 0.6, 0, 0}, 0.8},
				{[]float32{1000, 0, 0, 0}, []float32{0.001, 0.001, 0.001, 0.001}, 0.5},
				{[]float32{1, 0, 0, 0}, []float32{0.28, 0, 0, 0.96}, 0.28},
				{[]float32{3, 4, 0, 0}, []float32{4, 3, 0, 0}, 0.96},
				{[]float32{1, 0, 0, 0}, []float32{0, 1, 0, 0}, 0},
				{[]float32{1, 0, 0, 0}, []float32{-1, 0, 0, 0}, 0},
				{[]float32{0, 1e-30, 0, 0}, []float32{0, 1e30, 0, 0}, 1},
			} {
				kc := k
				kc.Partition = s.digest("similarity-" + strconv.Itoa(i))
				s.keep("store", statestore.SemanticStored, entryOf(kc, c.stored, "x"))
				off := s.accuracy()
				if c.want == 1 {
					off = 0
				}
				if l := s.nearest("at the threshold", kc, c.asked, max(c.want-off, 0), semanticTTL); !l.Found || math.Abs(l.Similarity-c.want) > off {
					s.t.Fatalf("%v and %v: found %v, similarity %v; want %v, met", c.stored, c.asked, l.Found, l.Similarity, c.want)
				}
				if above := c.want + off + 1e-5; above < 1 {
					if l := s.nearest("above the threshold", kc, c.asked, above, semanticTTL); l.Found {
						s.t.Fatalf("%v and %v: similarity %v meets %v", c.stored, c.asked, l.Similarity, above)
					}
				}
			}
		}}},
		{conformanceCase: conformanceCase{name: "threshold", skip: needVectors, run: func(s *suite) {
			// An entry as near as the threshold is a hit and one that is not
			// is a miss, whatever its vector looks like, also one with a value
			// far above all others, which a copy at few bits a value is hard
			// on. With an entry MAC that holds SemanticAccuracy away from the
			// threshold.
			dims := []int{8, 256, 1536}
			if s.accuracy() > 0 {
				dims = dims[1:]
			}
			var xs []statestore.SemanticIndex
			for _, n := range dims {
				xs = append(xs, s.semanticIndex("index"+strconv.Itoa(n), n))
			}
			s.useSemantic(xs...)
			for i, n := range dims {
				for _, peak := range []float32{0, 3, 40} {
					for _, cos := range []float64{0.8, 0.9, 0.95, 0.99} {
						name := strconv.Itoa(n) + "/" + strconv.Itoa(int(peak)) + "/" + strconv.FormatFloat(cos, 'g', -1, 64)
						k := s.semanticKey(xs[i], "a", name)
						v := Embedding(name, n)
						v[n/2] += peak
						asked := Leaning(v, cos, name+"/asked")
						s.keep(name, statestore.SemanticStored, entryOf(k, v, name))
						l := s.nearest(name, k, asked, 0, semanticTTL)
						at := l.Similarity
						if !l.Found || math.Abs(at-cos) > s.accuracy()+1.5e-5 {
							s.t.Fatalf("%s: found %v, similarity %v", name, l.Found, at)
						}
						met, missed := at, at+1e-5
						if off := s.accuracy(); off > 0 {
							met, missed = cos-off, cos+off
						}
						if l := s.nearest(name, k, asked, met, semanticTTL); !l.Found || l.Similarity != at || string(l.Entry.Completion) != name {
							s.t.Fatalf("%s: a threshold of %v is not met by an entry of similarity %v: %v, %v", name, met, at, l.Found, l.Similarity)
						}
						if l := s.nearest(name, k, asked, missed, semanticTTL); l.Found {
							s.t.Fatalf("%s: similarity %v meets %v", name, l.Similarity, missed)
						}
					}
				}
			}
		}}},
		{conformanceCase: conformanceCase{name: "nearest", skip: needVectors, run: func(s *suite) {
			// Of many entries the nearest one answers, whatever order they
			// came in, and only if it is near enough.
			const dims, n = 64, 40
			k := s.oneIndex(dims)
			sts := []*statestore.SemanticStore{
				entryOf(k, towards(dims, 0.90, 1), "0.90"),
				entryOf(k, towards(dims, 0.97, 2), "0.97"),
				entryOf(k, towards(dims, 0.95, 3), "0.95"),
			}
			for i := range n {
				sts = append(sts, entryOf(k, Embedding("other"+strconv.Itoa(i), dims), "other"+strconv.Itoa(i)))
			}
			s.keepAll("stores", sts...)
			if l := s.nearest("nearest", k, axis(dims, 0), 0.9, semanticTTL); !l.Found || string(l.Entry.Completion) != "0.97" || math.Abs(l.Similarity-0.97) > s.accuracy() {
				s.t.Fatalf("nearest: %q of similarity %v, want 0.97", l.Entry.Completion, l.Similarity)
			}
			if l := s.nearest("none near enough", k, axis(dims, 0), 0.98, semanticTTL); l.Found {
				s.t.Fatalf("an entry of similarity %v met 0.98", l.Similarity)
			}
			for i := range n {
				s.hit("each entry", k, Embedding("other"+strconv.Itoa(i), dims), "other"+strconv.Itoa(i))
			}
		}}},
		{conformanceCase: conformanceCase{name: "partitions", skip: needVectors, run: func(s *suite) {
			// An entry answers its own index, principal and partition alone,
			// whatever the digests are.
			x, other := s.semanticIndex("index", 3), s.semanticIndex("other", 3)
			longer := s.semanticIndex("index", 4)
			s.useSemantic(x, other, longer)
			a, b := s.digest("a"), s.digest("b")
			var zero, ones statestore.Digest
			for i := range ones {
				ones[i] = 0xff
			}
			last := a
			last[len(last)-1] ^= 1
			ks := []statestore.SemanticKey{
				{Index: x, Principal: a, Partition: a},
				{Index: x, Principal: a, Partition: b},
				{Index: x, Principal: b, Partition: a},
				{Index: x, Principal: b, Partition: b},
				{Index: x, Principal: a, Partition: last},
				{Index: x, Principal: last, Partition: a},
				{Index: x, Principal: zero, Partition: ones},
				{Index: x, Principal: ones, Partition: zero},
				{Index: x, Principal: zero, Partition: zero},
				{Index: other, Principal: a, Partition: a},
			}
			v := axis(3, 0)
			for i, k := range ks {
				s.miss("before its own store", k, v)
				s.keep("store", statestore.SemanticStored, entryOf(k, v, strconv.Itoa(i)))
				for j, kept := range ks[:i+1] {
					s.hit("own entry", kept, v, strconv.Itoa(j))
				}
			}
			s.miss("another number of dimensions", statestore.SemanticKey{Index: longer, Principal: a, Partition: a}, axis(4, 0))
		}}},
		{conformanceCase: conformanceCase{name: "age", skip: needVectors, run: func(s *suite) {
			// An entry's age counts on the store's clock from the end of its
			// completion, and an entry as old as MaxAge is fresh.
			k := s.oneIndex(3)
			step, slack := 200*time.Millisecond*s.unit, time.Duration(0)
			if !s.h.Exact {
				slack = 5 * time.Millisecond // three clock readings, each cut to whole milliseconds
			}
			ref := s.serverNow()
			st := entryOf(k, axis(3, 0), "x")
			st.Received = s.nodeNow().Add(-step)
			s.keep("store", statestore.SemanticStored, st)
			l := s.hit("after the store", k, axis(3, 0), "x")
			if l.Age < step || l.Age > step+s.serverNow().Sub(ref)+slack {
				s.t.Fatalf("age %v of a completion that ended %v before its store", l.Age, step)
			}
			if l := s.nearest("older than MaxAge", k, axis(3, 0), 0, step-time.Millisecond); l.Found {
				s.t.Fatalf("an entry of age %v at a MaxAge of %v", l.Age, step-time.Millisecond)
			}
			s.advance(step)
			if s.h.Exact {
				if l := s.nearest("as old as MaxAge", k, axis(3, 0), 0, 2*step); !l.Found || l.Age != 2*step {
					s.t.Fatalf("found %v, age %v; want an entry of age %v at that MaxAge", l.Found, l.Age, 2*step)
				}
			}
			if l := s.nearest("older after a while", k, axis(3, 0), 0, 2*step-time.Millisecond); l.Found {
				s.t.Fatalf("an entry of age %v at a MaxAge of %v", l.Age, 2*step-time.Millisecond)
			}
		}}},
		{conformanceCase: conformanceCase{name: "ttl", skip: needVectors, run: func(s *suite) {
			// An entry is there for its TTL and never after it, however old
			// an entry the lookup takes, and its partition starts anew.
			k := s.oneIndex(3)
			ttl := 200 * time.Millisecond * s.unit
			st := entryOf(k, axis(3, 0), "short")
			st.TTL = ttl
			s.keep("store", statestore.SemanticStored, st)
			if s.h.Exact {
				s.advance(ttl)
				s.hit("at its TTL", k, axis(3, 0), "short")
				s.advance(time.Millisecond)
			} else {
				s.advance(ttl + 10*time.Millisecond)
			}
			s.miss("after its TTL", k, axis(3, 0))
			s.keep("store again", statestore.SemanticStored, entryOf(k, axis(3, 0), "again"))
			s.hit("stored again", k, axis(3, 0), "again")
		}}},
		{conformanceCase: conformanceCase{name: "ttl-beside-longer", skip: needVectors, run: func(s *suite) {
			// An expired entry does not come back when a later one keeps its
			// partition alive.
			k := s.oneIndex(3)
			ttl := 200 * time.Millisecond * s.unit
			short := entryOf(k, axis(3, 0), "short")
			short.TTL = ttl
			s.keepAll("stores", short, entryOf(k, axis(3, 1), "long"))
			s.advance(ttl + 10*time.Millisecond)
			if l := s.nearest("the expired entry", k, axis(3, 0), 0.5, ttl); l.Found {
				s.t.Fatalf("an entry of age %v past its TTL of %v", l.Age, ttl)
			}
			s.hit("the longer entry", k, axis(3, 1), "long")
		}}},
		{plain: true, conformanceCase: conformanceCase{name: "node-clock", skip: needVectorSkew, run: func(s *suite) {
			// Ages and expiries follow the store's clock, not the Node's.
			k := s.oneIndex(3)
			for i, off := range []time.Duration{-48 * time.Hour, 48 * time.Hour, 0} {
				s.h.SkewNode(s.t, s.d, off)
				v := axis(3, i)
				s.keep("store", statestore.SemanticStored, entryOf(k, v, off.String()))
				if l := s.nearest("lookup", k, v, 1, time.Minute); !l.Found || l.Age > time.Minute {
					s.t.Fatalf("Node clock off by %v: found %v, age %v", off, l.Found, l.Age)
				}
			}
		}}},
		{conformanceCase: conformanceCase{name: "largest", skip: needVectors, run: func(s *suite) {
			// The largest vector and the largest completion come back whole.
			k := s.oneIndex(statestore.MaxSemanticDimensions)
			v := Embedding("large", statestore.MaxSemanticDimensions)
			big := make([]byte, 0, statestore.MaxSemanticCompletion)
			for i := 0; len(big) < statestore.MaxSemanticCompletion; i++ {
				d := s.digest("completion" + strconv.Itoa(i))
				big = append(big, d[:]...)
			}
			s.keep("store", statestore.SemanticStored, entryOf(k, v, string(big)))
			if l := s.nearest("lookup", k, v, 1, semanticTTL); !l.Found || l.Similarity != 1 || !bytes.Equal(l.Entry.Completion, big) {
				s.t.Fatalf("largest entry: found %v, similarity %v, %d bytes", l.Found, l.Similarity, len(l.Entry.Completion))
			}
		}}},
		{conformanceCase: conformanceCase{name: "invalid", skip: needVectors, run: func(s *suite) {
			// A vector of another length, without a direction or with a value
			// that is no finite number, and a bound out of range, are errors
			// that store nothing.
			k := s.oneIndex(3)
			nan, inf := float32(math.NaN()), float32(math.Inf(1))
			vectors := map[string][]float32{
				"nil": nil, "short": {1, 2}, "long": {1, 2, 3, 4}, "zero": {0, 0, 0},
				"NaN": {1, nan, 0}, "infinite": {inf, 0, 0}, "negative infinite": {0, 0, -inf},
			}
			check := func(what string, l *statestore.SemanticLookup) {
				c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: callTimeout, Semantic: l}
				s.read(c)
				if c.Err != statestore.ErrFailed || c.Done || l != nil && l.Found {
					s.t.Fatalf("lookup, %s: Err %v, Done %v; want RZ-STS-002", what, c.Err, c.Done)
				}
			}
			s.keep("a valid entry", statestore.SemanticStored, entryOf(k, axis(3, 0), "x"))
			for name, v := range vectors {
				check(name, &statestore.SemanticLookup{Key: k, Vector: v, MaxAge: semanticTTL})
			}
			check("no lookup", nil)
			for _, least := range []float64{-0.1, 1.1, math.NaN()} {
				check("threshold", &statestore.SemanticLookup{Key: k, Vector: axis(3, 0), MinSimilarity: least, MaxAge: semanticTTL})
			}
			check("no age", &statestore.SemanticLookup{Key: k, Vector: axis(3, 0)})

			refuse := func(what string, st *statestore.SemanticStore) {
				w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: callTimeout, Semantic: st}
				s.write(w)
				if w.Err != statestore.ErrFailed || w.Applied || st != nil && st.Outcome != 0 {
					s.t.Fatalf("store, %s: Err %v, Applied %v; want RZ-STS-002", what, w.Err, w.Applied)
				}
			}
			for name, v := range vectors {
				refuse(name, entryOf(k, v, "x"))
			}
			refuse("no store", nil)
			for name, edit := range map[string]func(st *statestore.SemanticStore){
				"completion too large": func(st *statestore.SemanticStore) {
					st.Entry.Completion = make([]byte, statestore.MaxSemanticCompletion+1)
				},
				"no currency code": func(st *statestore.SemanticStore) { st.Entry.Currency = "EURO" },
				"negative cost":    func(st *statestore.SemanticStore) { st.Entry.Cost = -1 },
				"negative count":   func(st *statestore.SemanticStore) { st.Entry.Usage.WebFetches = -1 },
				"no TTL":           func(st *statestore.SemanticStore) { st.TTL = 0 },
				"negative TTL":     func(st *statestore.SemanticStore) { st.TTL = -time.Second },
			} {
				st := entryOf(k, axis(3, 1), "x")
				edit(st)
				refuse(name, st)
			}
			if l := s.nearest("nothing stored", k, axis(3, 1), 0.5, semanticTTL); l.Found {
				s.t.Fatalf("a refused store left %q", l.Entry.Completion)
			}
		}}},
		{plain: true, conformanceCase: conformanceCase{name: "unused-index", skip: func(h Harness) string {
			if why := needExact(h); why != "" {
				return why
			}
			return needVectors(h)
		}, run: func(s *suite) {
			// A driver that is handed the indexes in use refuses any other.
			if _, ok := s.d.(statestore.SemanticHolder); !ok {
				s.t.Skip("the driver takes any index")
			}
			x := s.semanticIndex("index", 3)
			k := s.semanticKey(x, "a", "a")
			refused := func(what string) {
				s.t.Helper()
				c := semanticCall(k, axis(3, 0), 0, semanticTTL)
				s.read(c)
				w := semanticWrite(entryOf(k, axis(3, 0), "x"))
				s.write(w)
				if c.Err != statestore.ErrFailed || w.Err != statestore.ErrFailed {
					s.t.Fatalf("%s: lookup %v, store %v; want RZ-STS-002", what, c.Err, w.Err)
				}
			}
			refused("no index in use")
			s.useSemantic(s.semanticIndex("other", 3))
			refused("another index in use")
			s.useSemantic(x)
			s.keep("the index in use", statestore.SemanticStored, entryOf(k, axis(3, 0), "x"))
			s.useSemantic(s.semanticIndex("other", 3))
			refused("the other alone in use")
			s.useSemantic(x, s.semanticIndex("other", 3))
			s.hit("in use again", k, axis(3, 0), "x")
			s.useSemantic()
			refused("none in use")
		}}},
		{conformanceCase: conformanceCase{name: "deadline", skip: needVectors, run: func(s *suite) {
			// A call without time is not attempted, and one on a closed
			// driver fails.
			k := s.oneIndex(3)
			v := axis(3, 0)
			s.keep("store", statestore.SemanticStored, entryOf(k, v, "x"))
			spent := statestore.NewRequestBudget(time.Second, 0)
			spent.Spend(time.Second)
			ended, cancel := context.WithCancel(context.Background())
			cancel()
			fresh := statestore.NewRequestBudget(callTimeout, 0)
			for name, run := range map[string]func(c *statestore.Call, w *statestore.Write){
				"no timeout": func(c *statestore.Call, w *statestore.Write) {
					c.Timeout, w.Timeout = 0, 0
					s.d.Read(context.Background(), &fresh, []*statestore.Call{c})
					s.d.Write(context.Background(), []*statestore.Write{w})
				},
				"ended context": func(c *statestore.Call, w *statestore.Write) {
					s.d.Read(ended, &fresh, []*statestore.Call{c})
					s.d.Write(ended, []*statestore.Write{w})
				},
				"spent budget": func(c *statestore.Call, w *statestore.Write) {
					w.Err = statestore.ErrNotAttempted // a write has none
					s.d.Read(context.Background(), &spent, []*statestore.Call{c})
				},
			} {
				c, w := semanticCall(k, v, 0, semanticTTL), semanticWrite(entryOf(k, v, "y"))
				run(c, w)
				if c.Err != statestore.ErrNotAttempted || c.Semantic.Found || c.Semantic.Capped || w.Err != statestore.ErrNotAttempted {
					s.t.Fatalf("%s: lookup %v, store %v; want RZ-STS-004", name, c.Err, w.Err)
				}
			}
			s.hit("untouched", k, v, "x")
			if err := s.d.Close(context.Background()); err != nil {
				s.t.Fatal(err)
			}
			c, w := semanticCall(k, v, 0, semanticTTL), semanticWrite(entryOf(k, v, "y"))
			s.read(c)
			s.write(w)
			if c.Err != statestore.ErrFailed || w.Err != statestore.ErrFailed {
				s.t.Fatalf("closed: lookup %v, store %v; want RZ-STS-002", c.Err, w.Err)
			}
		}}},
		{conformanceCase: conformanceCase{name: "beside-other-calls", skip: needVectors, run: func(s *suite) {
			// A lookup beside others in one Read, and a store beside others in
			// one batch, are answered like those that run alone, and the
			// others share their round trip.
			k := s.oneIndex(3)
			s.keep("store", statestore.SemanticStored, entryOf(k, axis(3, 0), "x"))
			f := s.fix("")
			first, second := semanticCall(k, axis(3, 0), 1, semanticTTL), semanticCall(k, axis(3, 1), 1, semanticTTL)
			a, b := lookupCall(f.k, f.v), lookupCall(statestore.CacheKey{URI: s.digest("u2")}, f.v)
			s.read(first, a, second, b)
			for _, c := range []*statestore.Call{first, a, second, b} {
				s.answered("mixed read", c)
			}
			if !first.Semantic.Found || second.Semantic.Found || first.Batch != -1 || second.Batch != -1 || first.Trip != statestore.TripSingle {
				s.t.Fatalf("mixed read: %+v and %+v", first, second)
			}
			if a.Batch != 1 || b.Batch != 1 || a.Trip != statestore.TripPipeline {
				s.t.Fatalf("the two other lookups name call %d and %d for their round trip, want 1", a.Batch, b.Batch)
			}
			s.read(second, a)
			if a.Batch != -1 {
				s.t.Fatalf("a lookup alone in its round trip names call %d", a.Batch)
			}
			incr := &statestore.Write{Kind: statestore.OpPluginIncr, Timeout: callTimeout, Plugin: statestore.PluginState{Key: s.pluginKey("mixed"), Delta: 1, TTL: time.Hour}}
			st := entryOf(k, axis(3, 1), "y")
			w := semanticWrite(st)
			s.write(w, incr)
			if w.Err != nil || !w.Applied || st.Outcome != statestore.SemanticStored || incr.Err != nil || !incr.Applied {
				s.t.Fatalf("mixed batch: store %v %q, increment %v %v", w.Err, st.Outcome, incr.Err, incr.Applied)
			}
			s.hit("stored beside another write", k, axis(3, 1), "y")
		}}},
	}
}

// semanticStoreCases cover what a store does: replacement, the three caps,
// expiry and races.
func semanticStoreCases() []semanticCase {
	// The caps of these cases are small, so that a live server meets them.
	caps := func(partition, principal, size int64) OpenOptions {
		return OpenOptions{Limits: statestore.Limits{SemanticPartitionEntries: partition, SemanticPrincipalEntries: principal, SemanticPrincipalBytes: size}}
	}
	full := func(s *suite, want statestore.SemanticOutcome, st *statestore.SemanticStore) {
		s.t.Helper()
		s.keep("at the cap", want, st)
		if !st.Outcome.AtCap() {
			s.t.Fatalf("outcome %q is not at a cap", st.Outcome)
		}
		if l := s.nearest("at the cap", st.Key, st.Vector, 0.999, semanticTTL); l.Found {
			s.t.Fatalf("a store at the cap left %q", l.Entry.Completion)
		}
	}
	const dims = 8
	size := int64(entryOf(statestore.SemanticKey{}, axis(dims, 0), "x").Size())
	return []semanticCase{
		{conformanceCase: conformanceCase{name: "replace", skip: needVectors, run: func(s *suite) {
			// A store with an equal direction replaces the entry, unless the
			// one there is newer.
			k := s.oneIndex(3)
			v := []float32{0.3, -0.4, 1.2}
			at := s.nodeNow()
			put := func(text string, vector []float32, ago time.Duration, want statestore.SemanticOutcome) {
				s.t.Helper()
				st := entryOf(k, vector, text)
				st.Received = at.Add(-ago)
				s.keep(text, want, st)
			}
			put("first", v, 2*time.Minute, statestore.SemanticStored)
			s.hit("first", k, v, "first")
			put("second", scaled(v, 4), time.Minute, statestore.SemanticStored)
			s.hit("second", k, v, "second")
			put("late", v, 90*time.Second, statestore.SemanticKept)
			s.hit("still the second", k, v, "second")
			put("third", v, 0, statestore.SemanticStored)
			s.hit("third", k, v, "third")
		}}},
		{conformanceCase: conformanceCase{name: "late", skip: needVectors, run: func(s *suite) {
			// A write that waited for the entry's whole TTL stores nothing.
			k := s.oneIndex(3)
			st := entryOf(k, axis(3, 0), "x")
			st.Received = s.nodeNow().Add(-semanticTTL)
			s.keep("as late as its TTL", statestore.SemanticLate, st)
			s.miss("nothing stored", k, axis(3, 0))
			st.Received = s.nodeNow().Add(time.Minute - semanticTTL)
			s.keep("in time", statestore.SemanticStored, st)
			s.hit("in time", k, axis(3, 0), "x")
		}}},
		{conformanceCase: conformanceCase{name: "cap-partition", opts: caps(3, 0, 0), skip: needVectors, run: func(s *suite) {
			// A partition takes its cap of entries and no more; replacing one
			// is no more, and another partition has its own.
			k := s.oneIndex(dims)
			for i := range 3 {
				s.keep("up to the cap", statestore.SemanticStored, entryOf(k, axis(dims, i), strconv.Itoa(i)))
			}
			full(s, statestore.SemanticPartitionFull, entryOf(k, axis(dims, 3), "3"))
			s.keep("replace at the cap", statestore.SemanticStored, entryOf(k, axis(dims, 1), "new"))
			s.hit("replaced", k, axis(dims, 1), "new")
			full(s, statestore.SemanticPartitionFull, entryOf(k, axis(dims, 3), "3"))
			next := k
			next.Partition = s.digest("next")
			s.keep("another partition", statestore.SemanticStored, entryOf(next, axis(dims, 3), "3"))
			for i, text := range []string{"0", "new", "2"} {
				s.hit("kept", k, axis(dims, i), text)
			}
		}}},
		{conformanceCase: conformanceCase{name: "cap-principal-entries", opts: caps(0, 4, 0), skip: needVectors, run: func(s *suite) {
			// A principal's entries count over its partitions and indexes.
			x, y := s.semanticIndex("index", dims), s.semanticIndex("second", dims)
			s.useSemantic(x, y)
			ks := []statestore.SemanticKey{s.semanticKey(x, "a", "a"), s.semanticKey(x, "a", "b"), s.semanticKey(y, "a", "a")}
			for i := range 4 {
				s.keep("up to the cap", statestore.SemanticStored, entryOf(ks[i%3], axis(dims, i), strconv.Itoa(i)))
			}
			for _, k := range ks {
				full(s, statestore.SemanticPrincipalFull, entryOf(k, axis(dims, 5), "5"))
			}
			full(s, statestore.SemanticPrincipalFull, entryOf(s.semanticKey(x, "a", "new"), axis(dims, 5), "5"))
			s.keep("replace at the cap", statestore.SemanticStored, entryOf(ks[2], axis(dims, 2), "new"))
			s.keep("another principal", statestore.SemanticStored, entryOf(s.semanticKey(x, "b", "a"), axis(dims, 5), "5"))
		}}},
		// With an entry MAC a driver counts what the tag takes as well, which
		// differs by engine.
		{plain: true, conformanceCase: conformanceCase{name: "cap-principal-bytes", opts: caps(0, 0, 3*size), skip: needVectors, run: func(s *suite) {
			// The bytes of a principal's entries may reach their cap, and an
			// entry that grows counts for what it grew.
			k := s.oneIndex(dims)
			for i := range 2 {
				s.keep("below the cap", statestore.SemanticStored, entryOf(k, axis(dims, i), "x"))
			}
			larger := entryOf(k, axis(dims, 2), "1234")
			if grown := int64(larger.Size()); grown <= size {
				s.t.Fatalf("a completion of 4 bytes counts %d, one of 1 byte %d", grown, size)
			}
			full(s, statestore.SemanticPrincipalBytes, larger)
			s.keep("at the cap exactly", statestore.SemanticStored, entryOf(k, axis(dims, 2), "x"))
			full(s, statestore.SemanticPrincipalBytes, entryOf(k, axis(dims, 3), "x"))
			s.keep("grows past the cap", statestore.SemanticPrincipalBytes, entryOf(k, axis(dims, 0), "1234"))
			s.hit("the entry it would replace stays", k, axis(dims, 0), "x")
			s.keep("another principal", statestore.SemanticStored, entryOf(s.semanticKey(k.Index, "b", "a"), axis(dims, 3), "x"))
		}}},
		{conformanceCase: conformanceCase{name: "cap-after-expiry", opts: caps(2, 3, 0), skip: needVectors, run: func(s *suite) {
			// Expired entries make room, in their partition and, once their
			// partition is gone, in their principal.
			x := s.semanticIndex("index", dims)
			s.useSemantic(x)
			long, short := s.semanticKey(x, "a", "long"), s.semanticKey(x, "a", "short")
			ttl := 300 * time.Millisecond * s.unit
			brief := func(k statestore.SemanticKey, i int) *statestore.SemanticStore {
				st := entryOf(k, axis(dims, i), strconv.Itoa(i))
				st.TTL = ttl
				return st
			}
			s.timed(func(try int) (func(), bool) {
				ref := s.serverNow()
				if try > 0 {
					long.Principal, short.Principal = s.digest("again"+tryTag(try)), s.digest("again"+tryTag(try))
				}
				first, second, third := brief(short, 0), brief(long, 1), entryOf(long, axis(dims, 2), "2")
				s.keepAll("stores", first, second, third)
				more, elsewhere := entryOf(long, axis(dims, 3), "3"), entryOf(s.semanticKey(x, "a", "other"), axis(dims, 3), "3")
				elsewhere.Key.Principal = long.Principal
				s.keepAll("full", more, elsewhere)
				return func() {
					for i, st := range []*statestore.SemanticStore{first, second, third} {
						if st.Outcome != statestore.SemanticStored {
							s.t.Fatalf("store %d: %q", i, st.Outcome)
						}
					}
					if more.Outcome != statestore.SemanticPartitionFull || elsewhere.Outcome != statestore.SemanticPrincipalFull {
						s.t.Fatalf("at the caps: %q and %q", more.Outcome, elsewhere.Outcome)
					}
				}, s.serverNow().Sub(ref) < ttl
			})
			s.advance(ttl + 10*time.Millisecond)
			s.keep("in place of an expired entry", statestore.SemanticStored, entryOf(long, axis(dims, 3), "3"))
			s.keep("in place of an expired partition", statestore.SemanticStored, entryOf(short, axis(dims, 4), "4"))
			s.keep("full again", statestore.SemanticPrincipalFull, entryOf(short, axis(dims, 5), "5"))
			s.hit("the longer entry", long, axis(dims, 2), "2")
		}}},
		{conformanceCase: conformanceCase{name: "race", opts: caps(5, 0, 0), skip: needVectorPeer, run: func(s *suite) {
			// Stores of two Nodes that race one another leave one entry for
			// equal vectors, and never more than the cap.
			k := s.oneIndex(dims)
			p := s.peer(s.opts)
			p.useSemantic(k.Index)
			nodes := []*suite{s, p}
			for _, n := range nodes {
				n.miss("before the race", k, axis(dims, 0))
			}
			const each = 10
			sts := make([]*statestore.SemanticStore, 2*each)
			ws := make([]*statestore.Write, len(sts))
			for i := range sts {
				// Each Node stores the vectors that the other stores, too.
				sts[i] = entryOf(k, Embedding("race"+strconv.Itoa(i/2), dims), strconv.Itoa(i/2))
				ws[i] = semanticWrite(sts[i])
			}
			var wg sync.WaitGroup
			for i, w := range ws {
				wg.Go(func() { nodes[i%2].write(w) })
			}
			wg.Wait()
			held := map[int]bool{}
			for i, w := range ws {
				if w.Err != nil {
					s.t.Fatalf("store %d: %v", i, w.Err)
				}
				switch sts[i].Outcome {
				case statestore.SemanticStored, statestore.SemanticKept:
					held[i/2] = true
				case statestore.SemanticPartitionFull:
				default:
					s.t.Fatalf("store %d: %q", i, sts[i].Outcome)
				}
			}
			if len(held) != 5 {
				s.t.Fatalf("%d vectors stored, want the cap of 5", len(held))
			}
			for i := range each {
				v := Embedding("race"+strconv.Itoa(i), dims)
				for _, n := range nodes {
					if l := n.nearest("after the race", k, v, 0.999, semanticTTL); l.Found != held[i] || l.Found && string(l.Entry.Completion) != strconv.Itoa(i) {
						s.t.Fatalf("vector %d: found %v, %q; stored %v", i, l.Found, l.Entry.Completion, held[i])
					}
				}
			}
			s.keep("the count is right", statestore.SemanticPartitionFull, entryOf(k, axis(dims, 0), "x"))
		}}},
	}
}

// semanticMACCases cover the entry MAC (docs/architecture/08-security-and-
// identity.md "Secrets" rule 9): whoever can write to the State Store but has
// no key cannot make a Node with one serve an entry for a vector that is not
// near its own, or at another time or in another place than it was stored for.
func semanticMACCases() []conformanceCase {
	keyed := OpenOptions{MACKey: semanticMACKey()}
	// put rewrites a record and writes it.
	put := func(s *suite, r SemanticRecord, edit func(r *SemanticRecord)) {
		edit(&r)
		s.h.WriteSemantic(s.t, s.d, r)
	}
	// own wants the entry whose own vector is at the cosine cos of v served
	// for v at that similarity or not at all, whatever the store says of it.
	own := func(s *suite, what string, k statestore.SemanticKey, v []float32, cos float64) {
		s.t.Helper()
		if l := s.nearest(what, k, v, 0, semanticTTL); l.Found && math.Abs(l.Similarity-max(cos, 0)) > SemanticAccuracy {
			s.t.Fatalf("%s: similarity %v of an entry whose vector is at %v", what, l.Similarity, cos)
		}
		if above := cos + SemanticAccuracy; above < 1 {
			if l := s.nearest(what, k, v, max(above, SemanticAccuracy), semanticTTL); l.Found {
				s.t.Fatalf("%s: an entry whose vector is at %v answers a threshold of %v", what, cos, above)
			}
		}
	}
	// refused wants a miss that shows nothing for v at any similarity.
	refused := func(s *suite, what string, k statestore.SemanticKey, v []float32) {
		s.t.Helper()
		s.miss(what, k, v)
		if l := s.nearest(what, k, v, 0.999, semanticTTL); l.Found {
			s.t.Fatalf("%s: %q served", what, l.Entry.Completion)
		}
	}
	return []conformanceCase{
		{name: "semantic-mac/tampered", opts: keyed, skip: needSemanticRecord, run: func(s *suite) {
			// An entry that was changed or that lost its tag is a miss, never
			// an error.
			k := s.oneIndex(3)
			v, near := axis(3, 0), axis(3, 1)
			s.keepAll("stores", entryOf(k, v, "x"), entryOf(k, near, "near"))
			whole, other := s.h.ReadSemantic(s.t, s.d, k, v), s.h.ReadSemantic(s.t, s.d, k, near)
			n := len(whole.Sealed)
			if n < 2 || whole.Sealed[0] != keys.MarkTagged {
				s.t.Fatalf("stored entry %x not marked tagged", whole.Sealed)
			}
			flip := func(i int) []byte {
				b := bytes.Clone(whole.Sealed)
				b[i] ^= 1
				return b
			}
			relabeled := bytes.Clone(whole.Sealed)
			relabeled[0] = keys.MarkUntagged
			for name, b := range map[string][]byte{
				"first byte": flip(1), "last byte of the tag": flip(n - 1), "relabeled untagged": relabeled,
				"cut": whole.Sealed[:n-1], "mark alone": whole.Sealed[:1], "nothing": {}, "of another entry": other.Sealed,
			} {
				put(s, whole, func(r *SemanticRecord) { r.Sealed = b })
				refused(s, name, k, v)
			}
			put(s, whole, func(*SemanticRecord) {})
			s.hit("restored", k, v, "x")
		}},
		{name: "semantic-mac/another-vector", opts: keyed, skip: needSemanticRecord, run: func(s *suite) {
			// An entry that the store compares by another vector than its own
			// is as near as its own vector is, or a miss, and under another's
			// name a miss.
			const dims = 256
			k := s.oneIndex(dims)
			v := Embedding("asked", dims)
			s.keep("store", statestore.SemanticStored, entryOf(k, v, "x"))
			whole := s.h.ReadSemantic(s.t, s.d, k, v)
			for _, cos := range []float64{0.98, 0.9, 0.5, 0, -1} {
				w := Leaning(v, cos, "victim"+strconv.FormatFloat(cos, 'g', -1, 64))
				unit, name := UnitVector(w)
				put(s, whole, func(r *SemanticRecord) { r.Vector = unit })
				own(s, "for the vector it was given", k, w, cos)
				own(s, "for its own vector", k, v, 1)
				put(s, whole, func(*SemanticRecord) {})
				s.hit("restored", k, v, "x")

				moved := k
				moved.Partition = s.digest("moved" + strconv.FormatFloat(cos, 'g', -1, 64))
				s.keep("an entry to replace", statestore.SemanticStored, entryOf(moved, w, "victim"))
				source := entryOf(moved, v, "x")
				s.keep("its source", statestore.SemanticStored, source)
				r := s.h.ReadSemantic(s.t, s.d, moved, v)
				put(s, r, func(r *SemanticRecord) { r.Name, r.Vector = name, unit })
				if l := s.nearest("under the other's name", moved, w, 0.999, semanticTTL); l.Found {
					s.t.Fatalf("cosine %v: %q served under another's name", cos, l.Entry.Completion)
				}
				s.hit("the source", moved, v, "x")
			}
		}},
		{name: "semantic-mac/nearer-vector", opts: keyed, skip: needSemanticRecord, run: func(s *suite) {
			// A vector in the store that is only a little nearer to the one
			// asked for than the entry's own does not bring the entry over a
			// threshold that it does not reach, also not one with a value far
			// above all others, which few bits describe worst.
			const dims, cos = 1536, 0.9
			k := s.oneIndex(dims)
			for _, peak := range []float32{0, 13, 40} {
				name := strconv.Itoa(int(peak))
				v := Embedding("own"+name, dims)
				v[7] += peak
				asked := Leaning(v, cos, "asked"+name)
				s.keep("store", statestore.SemanticStored, entryOf(k, v, name))
				whole := s.h.ReadSemantic(s.t, s.d, k, v)
				for _, by := range []float64{0.003, 0.005, 0.01, 0.02} {
					nearer, _ := UnitVector(Leaning(asked, cos+by, "nearer"+name))
					put(s, whole, func(r *SemanticRecord) { r.Vector = nearer })
					if l := s.nearest("nearer by "+strconv.FormatFloat(by, 'g', -1, 64), k, asked, cos+by-1e-4, semanticTTL); l.Found {
						s.t.Fatalf("an entry at %v whose vector was moved to %v answers at %v", cos, cos+by, l.Similarity)
					}
					own(s, "moved nearer", k, asked, cos)
				}
				put(s, whole, func(*SemanticRecord) {})
				if l := s.nearest("restored", k, asked, cos-SemanticAccuracy, semanticTTL); !l.Found || string(l.Entry.Completion) != name {
					s.t.Fatalf("the restored entry: found %v, %q", l.Found, l.Entry.Completion)
				}
			}
		}},
		{name: "semantic-mac/another-time", opts: keyed, skip: needSemanticRecord, run: func(s *suite) {
			// The time beside an entry holds only as far as the time its tag
			// covers bears it out: at most SemanticClockSkew from it.
			k := s.oneIndex(3)
			v := axis(3, 0)
			s.keep("store", statestore.SemanticStored, entryOf(k, v, "x"))
			whole := s.h.ReadSemantic(s.t, s.d, k, v)
			within, beyond := statestore.SemanticClockSkew, statestore.SemanticClockSkew+time.Millisecond
			if !s.h.Exact {
				within, beyond = within/2, 2*within
			}
			for _, sign := range []time.Duration{1, -1} {
				put(s, whole, func(r *SemanticRecord) { r.At += (sign * within).Milliseconds() })
				l := s.hit("within the allowance", k, v, "x")
				if want := max(-sign*within, 0); l.Age < want || s.h.Exact && l.Age != want {
					s.t.Fatalf("time moved by %v: age %v, want %v", sign*within, l.Age, want)
				}
				put(s, whole, func(r *SemanticRecord) { r.At += (sign * beyond).Milliseconds() })
				refused(s, "beyond the allowance", k, v)
			}
			for name, at := range map[string]int64{"in the year 5138": 100_000_000_000_000, "zero": 0} {
				put(s, whole, func(r *SemanticRecord) { r.At = at })
				refused(s, name, k, v)
			}
			put(s, whole, func(*SemanticRecord) {})
			s.hit("restored", k, v, "x")
		}},
		{name: "semantic-mac/kept-alive", opts: keyed, skip: func(h Harness) string {
			if why := needExact(h); why != "" {
				return why
			}
			return needSemanticRecord(h)
		}, run: func(s *suite) {
			// No time beside an entry keeps it longer than its age may be and
			// the allowance, however often it is written again.
			k := s.oneIndex(3)
			v := axis(3, 0)
			const ttl = 10 * time.Second
			st := entryOf(k, v, "x")
			st.TTL = ttl
			s.keep("store", statestore.SemanticStored, st)
			whole := s.h.ReadSemantic(s.t, s.d, k, v)
			stored := s.now()
			found := func(at time.Time) bool {
				put(s, whole, func(r *SemanticRecord) { r.At = at.UnixMilli() })
				return s.nearest("written again", k, v, 1, ttl).Found
			}
			s.advance(ttl + time.Millisecond)
			s.miss("past its TTL", k, v)
			if found(stored) {
				s.t.Fatal("an entry past its TTL is served at its own time")
			}
			s.advance(statestore.SemanticClockSkew - ttl - time.Millisecond)
			if !found(s.now()) {
				s.t.Fatal("an entry whose time is off by the allowance is refused")
			}
			s.advance(time.Millisecond)
			if found(s.now()) {
				s.t.Fatal("an entry whose time is off by more than the allowance is served")
			}
			s.advance(ttl - time.Millisecond)
			if !found(stored.Add(statestore.SemanticClockSkew)) {
				s.t.Fatal("an entry as old as it may be, given the allowance, is refused")
			}
			s.advance(time.Millisecond)
			for by := time.Duration(0); by <= ttl; by += ttl / 100 {
				if found(s.now().Add(-by)) {
					s.t.Fatalf("an entry of %v is served at the age of %v", s.now().Sub(stored), by)
				}
			}
		}},
		{name: "semantic-mac/another-place", opts: keyed, skip: needSemanticRecord, run: func(s *suite) {
			// An entry copied to another partition, principal or index is a
			// miss there.
			x, y := s.semanticIndex("index", 3), s.semanticIndex("second", 3)
			s.useSemantic(x, y)
			k, v := s.semanticKey(x, "a", "a"), axis(3, 0)
			s.keep("store", statestore.SemanticStored, entryOf(k, v, "x"))
			whole := s.h.ReadSemantic(s.t, s.d, k, v)
			for name, to := range map[string]statestore.SemanticKey{
				"partition": s.semanticKey(x, "a", "b"), "principal": s.semanticKey(x, "b", "a"), "index": s.semanticKey(y, "a", "a"),
			} {
				s.miss("before the copy", to, v)
				put(s, whole, func(r *SemanticRecord) { r.Key = to })
				refused(s, name, to, v)
			}
			s.hit("where it was stored", k, v, "x")
		}},
		{name: "semantic-mac/mixed-nodes", opts: keyed, skip: needVectorPeer, run: func(s *suite) {
			// Nodes with one key share their entries, and never serve those of
			// a Node with another key or without one, nor the reverse.
			x := s.semanticIndex("index", 3)
			k, v := s.semanticKey(x, "a", "a"), axis(3, 0)
			nodes := []*suite{s, s.peer(keyed), s.peer(OpenOptions{MACKey: bytes.Repeat([]byte{0xa5}, 32)}), s.peer(OpenOptions{})}
			group := []int{0, 0, 1, 2}
			for _, n := range nodes {
				n.useSemantic(x)
			}
			for i, n := range nodes {
				n.keep("store", statestore.SemanticStored, entryOf(k, v, strconv.Itoa(i)))
				for j, reader := range nodes {
					l := reader.nearest("lookup", k, v, 1, semanticTTL)
					if want := group[i] == group[j]; l.Found != want || want && string(l.Entry.Completion) != strconv.Itoa(i) {
						s.t.Fatalf("entry of Node %d on Node %d: found %v, want %v", i, j, l.Found, want)
					}
				}
			}
		}},
		{name: "semantic-mac/node-clock", opts: keyed, skip: func(h Harness) string {
			if why := needVectorSkew(h); why != "" {
				return why
			}
			return needVectorPeer(h)
		}, run: func(s *suite) {
			// A Node whose clock is at most SemanticClockSkew off the store's
			// shares its entries with the others. One whose clock is further
			// off serves none and stores none.
			k := s.oneIndex(8)
			p := s.peer(s.opts)
			p.useSemantic(k.Index)
			within, beyond := statestore.SemanticClockSkew, statestore.SemanticClockSkew+time.Millisecond
			if !s.h.Exact {
				within, beyond = within/2, 2*within
			}
			for i, sign := range []time.Duration{1, -1} {
				v, w := axis(8, 2*i), axis(8, 2*i+1)
				s.h.SkewNode(s.t, s.d, sign*within)
				s.keep("within the allowance", statestore.SemanticStored, entryOf(k, v, "x"))
				for _, n := range []*suite{s, p} {
					if l := n.hit("within the allowance", k, v, "x"); l.Age > time.Minute {
						s.t.Fatalf("Node clock off by %v: age %v", sign*within, l.Age)
					}
				}
				s.h.SkewNode(s.t, s.d, sign*beyond)
				refused(s, "on a Node whose clock is off", k, v)
				st := semanticWrite(entryOf(k, w, "y"))
				s.write(st)
				if st.Err != statestore.ErrFailed || st.Applied {
					s.t.Fatalf("store of a Node whose clock is off: Err %v, Applied %v; want RZ-STS-002", st.Err, st.Applied)
				}
				if l := p.nearest("nothing stored", k, w, 0.5, semanticTTL); l.Found {
					s.t.Fatalf("a Node whose clock is off stored %q", l.Entry.Completion)
				}
				p.hit("on a Node whose clock is right", k, v, "x")
			}
		}},
	}
}
