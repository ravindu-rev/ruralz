// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"bytes"
	"context"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Unit tests of the Semantic Cache of the memory driver: what the conformance
// suite, which runs on every driver, does not know of. That is the bound on
// what all entries of the Node hold, who goes when it is reached, the sweeper,
// the metrics and searches beside changes.

// semanticDims is the number of values in the vectors of these tests.
const semanticDims = 8

// semanticKey locates a partition of principal.
func semanticKey(principal, partition string) statestore.SemanticKey {
	return statestore.SemanticKey{
		Index:     statestore.SemanticIndex{AIModel: "assistant", Provider: "openai", Model: "small", Dimensions: semanticDims},
		Principal: statestore.DigestOf(principal), Partition: statestore.DigestOf(partition),
	}
}

// semanticStore is the store of text for the question name.
func semanticStore(k statestore.SemanticKey, name, text string) *statestore.SemanticStore {
	return &statestore.SemanticStore{
		Key: k, Vector: statestoretest.Embedding(name, k.Index.Dimensions), TTL: time.Hour,
		Entry: statestore.SemanticEntry{Completion: []byte(text), Usage: ai.Usage{Input: 1, Output: 2}, Cost: 3, Currency: "USD"},
	}
}

// keep runs st and fails unless it is stored.
func (f *fixture) keep(t *testing.T, st *statestore.SemanticStore) {
	t.Helper()
	w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: st}
	f.write(w)
	if w.Err != nil || !w.Applied || st.Outcome != statestore.SemanticStored {
		t.Fatalf("store of %.20q: Err %v, Applied %v, outcome %q", st.Entry.Completion, w.Err, w.Applied, st.Outcome)
	}
}

// ask looks the question name up and returns the completion, "" for a miss.
func (f *fixture) ask(t *testing.T, k statestore.SemanticKey, name string) string {
	t.Helper()
	c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: &statestore.SemanticLookup{
		Key: k, Vector: statestoretest.Embedding(name, k.Index.Dimensions), MinSimilarity: 0.999, MaxAge: time.Hour,
	}}
	f.d.Read(context.Background(), budget(0), []*statestore.Call{c})
	if c.Err != nil || !c.Done {
		t.Fatalf("lookup of %q: Err %v, Done %v", name, c.Err, c.Done)
	}
	return string(c.Semantic.Entry.Completion)
}

// held returns which of names have an entry in k's partition, without using
// any of them.
func (f *fixture) held(k statestore.SemanticKey, names ...string) string {
	c := f.d.semantic
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, name := range names {
		if p := c.partitions[k]; p != nil {
			if _, found := p.find(nameOf(unitOf(statestoretest.Embedding(name, k.Index.Dimensions)))); found {
				out = append(out, name)
			}
		}
	}
	return strings.Join(out, " ")
}

// checkSemantic verifies the accounts of c: every entry stands in its
// partition, in name order, in the order of use and in that of expiry, the
// totals are those of the entries, and nothing without an entry stays.
func checkSemantic(t *testing.T, c *semanticCache) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	n, sum, shares := 0, int64(0), map[statestore.Digest]semanticShare{}
	for k, p := range c.partitions {
		if len(p.entries) == 0 || p.key != k {
			t.Errorf("partition %x of %d entries has the key %x", k.Partition[:4], len(p.entries), p.key.Partition[:4])
		}
		for i, e := range p.entries {
			if e.partition != p || i > 0 && bytes.Compare(p.entries[i-1].name[:], e.name[:]) >= 0 {
				t.Errorf("entry %d of partition %x is out of place", i, k.Partition[:4])
			}
			if e.use.Value != e || c.expiring[e.place] != e {
				t.Errorf("entry %d of partition %x is not found by its use or its expiry", i, k.Partition[:4])
			}
			s := shares[k.Principal]
			shares[k.Principal] = semanticShare{s.entries + 1, s.bytes + e.size}
			n, sum = n+1, sum+e.size
		}
		for _, e := range p.entries[len(p.entries):cap(p.entries)] {
			if e != nil {
				t.Errorf("partition %x keeps a dropped entry past its length", k.Partition[:4])
			}
		}
		if int64(len(p.entries)) > c.caps.SemanticPartitionEntries {
			t.Errorf("partition %x holds %d entries, cap %d", k.Partition[:4], len(p.entries), c.caps.SemanticPartitionEntries)
		}
	}
	if c.used.Len() != n || len(c.expiring) != n {
		t.Errorf("%d entries, %d in the order of use, %d in that of expiry", n, c.used.Len(), len(c.expiring))
	}
	for i, e := range c.expiring {
		if e.expires < c.expiring[(i-1)/2].expires {
			t.Errorf("entry %d of the heap expires before the one above it", i)
		}
	}
	if len(shares) != len(c.principals) {
		t.Errorf("%d principals hold entries, %d have an account", len(shares), len(c.principals))
	}
	for p, s := range shares {
		if got := c.principals[p]; got != s {
			t.Errorf("principal %x: account %+v, holds %+v", p[:4], got, s)
		}
		if s.entries > c.caps.SemanticPrincipalEntries || s.bytes > c.caps.SemanticPrincipalBytes {
			t.Errorf("principal %x holds %+v, past its caps", p[:4], s)
		}
	}
	if c.bytes != sum || sum > c.limit {
		t.Errorf("accounted %d bytes, the entries count for %d, the bound is %d", c.bytes, sum, c.limit)
	}
}

func TestSemanticBound(t *testing.T) {
	// Past the bound the entry that was stored or hit the longest time ago
	// goes, whoever's it is, and nothing else does.
	a, b := semanticKey("alice", "p"), semanticKey("bob", "p")
	size := int64(semanticStore(a, "x", "....").Size())
	fill := func(t *testing.T) *fixture {
		t.Helper()
		f := newFixture(t, Options{MaxSemanticBytes: 4 * size}, nil)
		f.keep(t, semanticStore(a, "one", "1..."))
		f.keep(t, semanticStore(b, "two", "2..."))
		f.keep(t, semanticStore(a, "three", "3..."))
		f.keep(t, semanticStore(b, "four", "4..."))
		if got := f.held(a, "one", "three") + " " + f.held(b, "two", "four"); got != "one three two four" {
			t.Fatalf("at the bound: %s", got)
		}
		return f
	}
	for _, c := range []struct {
		name        string
		do          func(t *testing.T, f *fixture)
		wantA, want string
	}{
		{"the oldest one goes", func(t *testing.T, f *fixture) {
			f.keep(t, semanticStore(b, "five", "5..."))
		}, "three", "two four five"},
		{"a hit is a use", func(t *testing.T, f *fixture) {
			if got := f.ask(t, a, "one"); got != "1..." {
				t.Fatalf("hit = %q", got)
			}
			f.keep(t, semanticStore(b, "five", "5..."))
		}, "one three", "four five"},
		{"a miss is none", func(t *testing.T, f *fixture) {
			c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: &statestore.SemanticLookup{
				Key: a, Vector: statestoretest.Leaning(statestoretest.Embedding("one", semanticDims), 0.9, "near"), MinSimilarity: 0.95, MaxAge: time.Hour,
			}}
			f.d.Read(context.Background(), budget(0), []*statestore.Call{c})
			if c.Err != nil || c.Semantic.Found {
				t.Fatalf("Err %v, found %v; want a miss", c.Err, c.Semantic.Found)
			}
			f.keep(t, semanticStore(b, "five", "5..."))
		}, "three", "two four five"},
		{"a replaced one makes its own room", func(t *testing.T, f *fixture) {
			f.keep(t, semanticStore(a, "one", "new."))
			if got := f.ask(t, a, "one"); got != "new." {
				t.Fatalf("replaced entry = %q", got)
			}
		}, "one three", "two four"},
		{"a replaced one is used", func(t *testing.T, f *fixture) {
			f.keep(t, semanticStore(a, "one", "new."))
			f.keep(t, semanticStore(a, "five", "5..."))
		}, "one three five", "four"},
		{"a larger one takes the room of two", func(t *testing.T, f *fixture) {
			f.keep(t, semanticStore(b, "five", strings.Repeat("5", 10)))
		}, "three", "four five"},
		{"one that grows takes the room of others only", func(t *testing.T, f *fixture) {
			f.keep(t, semanticStore(b, "two", strings.Repeat("2", 10)))
		}, "three", "two four"},
		{"one larger than the bound is refused", func(t *testing.T, f *fixture) {
			st := semanticStore(b, "one", strings.Repeat("5", int(4*size)))
			w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: st}
			f.write(w)
			if w.Err != statestore.ErrFailed || w.Applied || st.Outcome != 0 {
				t.Fatalf("Err %v, Applied %v, outcome %q; want RZ-STS-002", w.Err, w.Applied, st.Outcome)
			}
		}, "one three", "two four"},
		{"one refused at a cap takes no room", func(t *testing.T, f *fixture) {
			f.d.semantic.caps.SemanticPartitionEntries = 2
			st := semanticStore(b, "five", "5...")
			w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: st}
			f.write(w)
			if w.Err != nil || w.Applied || st.Outcome != statestore.SemanticPartitionFull {
				t.Fatalf("Err %v, Applied %v, outcome %q; want the cap of the partition", w.Err, w.Applied, st.Outcome)
			}
		}, "one three", "two four"},
		{"an expired one goes before one that lives", func(t *testing.T, f *fixture) {
			brief := semanticStore(b, "two", "2...")
			brief.TTL = time.Second
			f.keep(t, brief) // the last one used
			f.clk.Advance(time.Second + time.Millisecond)
			f.keep(t, semanticStore(b, "five", "5..."))
		}, "one three", "four five"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fill(t)
			c.do(t, f)
			names := []string{"one", "two", "three", "four", "five"}
			if gotA, got := f.held(a, names...), f.held(b, names...); gotA != c.wantA || got != c.want {
				t.Errorf("alice holds %q, bob %q; want %q and %q", gotA, got, c.wantA, c.want)
			}
			checkSemantic(t, f.d.semantic)
		})
	}
}

func TestSemanticDefaultBound(t *testing.T) {
	// The bound of a Node is 64 MiB, whatever its principals may hold: the
	// largest entries of three principals, 1,100 of 61 KB, take it all.
	f := newFixture(t, Options{}, nil)
	if got := f.d.semantic.limit; got != 64<<20 {
		t.Fatalf("bound %d, want 64 MiB", got)
	}
	vector := statestoretest.Embedding("large", statestore.MaxSemanticDimensions)
	completion := make([]byte, statestore.MaxSemanticCompletion)
	for i := range 1100 {
		k := semanticKey("principal"+strconv.Itoa(i%3), "p")
		k.Index.Dimensions = statestore.MaxSemanticDimensions
		vector[0] = float32(i + 1) // another direction
		f.keep(t, &statestore.SemanticStore{Key: k, Vector: vector, Entry: statestore.SemanticEntry{Completion: completion}, TTL: time.Hour})
	}
	c := f.d.semantic
	size := int64((&statestore.SemanticStore{Vector: vector, Entry: statestore.SemanticEntry{Completion: completion}}).Size())
	if n := int64(c.used.Len()); n != c.limit/size || c.bytes != n*size {
		t.Errorf("%d entries of %d bytes, %d in all; want as many as the bound holds, %d", n, size, c.bytes, c.limit/size)
	}
}

func TestSemanticMemory(t *testing.T) {
	// The bound is one on the memory of the Node: 1,000 entries take no more
	// than they count for, here each in a partition and of a principal of its
	// own, which costs the most.
	heap := func() float64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return float64(m.HeapAlloc)
	}
	f := newFixture(t, Options{}, nil)
	before := heap()
	for i := range 1000 {
		k := semanticKey("principal"+strconv.Itoa(i), "p")
		k.Index.Dimensions = 1536
		f.keep(t, semanticStore(k, strconv.Itoa(i), strings.Repeat("a", 2<<10)))
	}
	took, counted := heap()-before, float64(f.d.semantic.bytes)
	if took > counted || took < counted/2 {
		t.Errorf("the entries take %.0f bytes and count for %.0f", took, counted)
	}
	checkSemantic(t, f.d.semantic)
}

func TestSemanticSweeperReclaims(t *testing.T) {
	// Expired entries leave within 10 s, without a call that needs their
	// room, and take their partitions and principals along.
	f := newFixture(t, Options{}, nil)
	brief, long := semanticStore(semanticKey("alice", "p"), "x", "brief"), semanticStore(semanticKey("bob", "p"), "x", "long")
	brief.TTL, long.TTL = 3*time.Second, 24*time.Hour
	f.keep(t, brief)
	f.keep(t, long)
	holds := func() (partitions int, total int64) {
		c := f.d.semantic
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.partitions) + len(c.principals), c.bytes
	}
	f.clk.Advance(5 * time.Second)
	f.eventually(t, func() bool { n, total := holds(); return n == 2 && total == int64(long.Size()) })
	f.clk.Advance(24 * time.Hour)
	f.eventually(t, func() bool { n, total := holds(); return n == 0 && total == 0 })
}

func TestSemanticMatchesModel(t *testing.T) {
	// Whatever is stored and asked in whatever order, the driver decides as
	// the reference model does, whose search is a plain loop over every
	// entry, and which meets every outcome on the way.
	outcomes, hits, misses := map[statestore.SemanticOutcome]int{}, 0, 0
	for seed := range uint64(40) {
		r := newRand(seed, 1)
		lim := [...]statestore.Limits{
			{SemanticPartitionEntries: 4},
			{SemanticPrincipalEntries: 9},
			{SemanticPrincipalBytes: 12 << 10},
			{SemanticPartitionEntries: 5, SemanticPrincipalEntries: 11, SemanticPrincipalBytes: 20 << 10},
		}[seed%4]
		clk := clocktest.New(start())
		d, err := New(context.Background(), statestore.Config{}, statestore.Deps{Clock: clk, Limits: lim}, Options{SweepInterval: 24 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		model := statestoretest.NewSemanticModel(lim)
		vector := func() []float32 {
			v := statestoretest.Embedding(strconv.Itoa(r.IntN(8)), semanticDims)
			if r.IntN(3) == 0 {
				v = statestoretest.Leaning(v, 0.8+0.19*r.Float64(), strconv.Itoa(r.IntN(3)))
			}
			return v
		}
		for step := range 600 {
			clk.Advance(time.Duration(r.IntN(400)) * time.Millisecond)
			now := clk.Now()
			k := semanticKey(strconv.Itoa(r.IntN(2)), strconv.Itoa(r.IntN(4)))
			if r.IntN(2) == 0 {
				completion := bytes.Repeat([]byte(strconv.Itoa(step%10)), r.IntN(1500))
				got := statestore.SemanticStore{
					Key: k, Vector: vector(), TTL: time.Duration(1+r.IntN(60_000)) * time.Millisecond, Received: now.Add(-time.Duration(r.IntN(3000)) * time.Millisecond),
					Entry: statestore.SemanticEntry{Completion: completion, Usage: ai.Usage{Input: int64(step)}, Cost: int64(step), Currency: "USD"},
				}
				want := got
				w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: &got}
				d.Write(context.Background(), []*statestore.Write{w})
				if !model.Store(nil, now, now, &want) || w.Err != nil || got.Outcome != want.Outcome || w.Applied != (want.Outcome == statestore.SemanticStored) {
					t.Fatalf("seed %d, step %d: store %q, Err %v; the model says %q", seed, step, got.Outcome, w.Err, want.Outcome)
				}
				outcomes[got.Outcome]++
				continue
			}
			got := statestore.SemanticLookup{Key: k, Vector: vector(), MinSimilarity: r.Float64(), MaxAge: time.Duration(1+r.IntN(60_000)) * time.Millisecond}
			want := got
			c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: &got}
			d.Read(context.Background(), budget(0), []*statestore.Call{c})
			if !model.Lookup(nil, now, now, &want) || c.Err != nil || got.Found != want.Found || got.Age != want.Age ||
				math.Abs(got.Similarity-want.Similarity) > 1.5e-5 || !bytes.Equal(got.Entry.Completion, want.Entry.Completion) ||
				got.Entry.Usage != want.Entry.Usage || got.Entry.Cost != want.Entry.Cost || got.Entry.Currency != want.Entry.Currency {
				t.Fatalf("seed %d, step %d: lookup %+v, Err %v; the model says %+v", seed, step, got, c.Err, want)
			}
			if got.Found {
				hits++
			} else {
				misses++
			}
		}
		checkSemantic(t, d.semantic)
		closeDriver(t, d)
	}
	for o := statestore.SemanticStored; o <= statestore.SemanticPrincipalBytes; o++ {
		if outcomes[o] < 20 {
			t.Errorf("%d stores had the outcome %q, too few to show anything", outcomes[o], o)
		}
	}
	if min(hits, misses) < 1000 {
		t.Errorf("%d hits and %d misses, too few of one to show anything", hits, misses)
	}
}

func TestSemanticKeepsNoReference(t *testing.T) {
	// What a caller does with its buffers after a call changes no entry, and a
	// call that is used again shows its own answer.
	f := newFixture(t, Options{}, nil)
	k := semanticKey("alice", "p")
	st := semanticStore(k, "x", "stored")
	f.keep(t, st)
	clear(st.Vector)
	copy(st.Entry.Completion, "broken")
	c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: &statestore.SemanticLookup{
		Key: k, Vector: statestoretest.Embedding("x", semanticDims), MinSimilarity: 1, MaxAge: time.Hour,
	}}
	for range 2 {
		f.d.Read(context.Background(), budget(0), []*statestore.Call{c})
		if c.Err != nil || !c.Semantic.Found || string(c.Semantic.Entry.Completion) != "stored" {
			t.Fatalf("Err %v, found %v, %q; want the entry as it was stored", c.Err, c.Semantic.Found, c.Semantic.Entry.Completion)
		}
		copy(c.Semantic.Entry.Completion, "broken")
	}
	c.Semantic.Vector = statestoretest.Embedding("other", semanticDims)
	f.d.Read(context.Background(), budget(0), []*statestore.Call{c})
	if c.Err != nil || c.Semantic.Found || len(c.Semantic.Entry.Completion) != 0 || c.Semantic.Entry.Currency != "" {
		t.Fatalf("Err %v, %+v; want a miss that shows nothing", c.Err, c.Semantic)
	}
	if got := f.ask(t, k, "x"); got != "stored" {
		t.Fatalf("the entry became %q", got)
	}
}

func TestSemanticSearchBesideChanges(t *testing.T) {
	// Searches, stores that replace, add and evict, and the sweeper run beside
	// one another: every answer is one that was stored for its question.
	k := semanticKey("alice", "p")
	size := int64(semanticStore(k, "x", "00").Size())
	f := newFixture(t, Options{MaxSemanticBytes: 20 * size}, nil)
	f.d.semantic.caps.SemanticPartitionEntries = 30
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Go(func() {
			for i := range 300 {
				name := strconv.Itoa((i*7 + g) % 40)
				st := semanticStore(k, name, name)
				w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: st}
				f.d.Write(context.Background(), []*statestore.Write{w})
				if w.Err != nil {
					t.Errorf("store: %v", w.Err)
				}
			}
		})
		wg.Go(func() {
			c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second}
			for i := range 300 {
				name := strconv.Itoa((i*3 + g) % 40)
				c.Semantic = &statestore.SemanticLookup{Key: k, Vector: statestoretest.Embedding(name, semanticDims), MinSimilarity: 0.9999, MaxAge: time.Hour}
				f.d.Read(context.Background(), budget(0), []*statestore.Call{c})
				if got := string(c.Semantic.Entry.Completion); c.Err != nil || c.Semantic.Found && got != name {
					t.Errorf("lookup of %s: Err %v, %q", name, c.Err, got)
				}
			}
		})
	}
	wg.Go(func() {
		for range 100 {
			f.d.sweep(instantOf(f.clk.Now()).ms)
		}
	})
	wg.Wait()
	checkSemantic(t, f.d.semantic)
}

func TestSemanticCalls(t *testing.T) {
	// A lookup and a store count under their own kinds, a lookup apart from
	// the calls beside it, and a call that cannot be answered shows nothing of
	// an earlier answer.
	f := newFixture(t, Options{}, nil)
	k := semanticKey("alice", "p")
	d := statestore.DigestOf("k")
	st := semanticStore(k, "x", "answer")
	set := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: st}
	f.write(set)
	late := semanticStore(k, "x", "late")
	late.Received = f.clk.Now().Add(-late.TTL)
	invalid, empty := semanticStore(k, "x", "invalid"), &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second}
	invalid.Vector, invalid.Outcome = invalid.Vector[1:], statestore.SemanticStored
	spent := &statestore.Write{Kind: statestore.OpSemanticSet, Semantic: semanticStore(k, "x", "spent")}
	spent.Semantic.Outcome = statestore.SemanticStored
	f.write(&statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: late})
	f.write(&statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: invalid})
	f.write(empty)
	f.write(spent)
	if set.Err != nil || !set.Applied || late.Outcome != statestore.SemanticLate || invalid.Outcome != 0 || empty.Err != statestore.ErrFailed ||
		spent.Err != statestore.ErrNotAttempted || spent.Semantic.Outcome != 0 {
		t.Fatalf("stores: %+v, late %q, invalid %q, empty %v, without time %v %q", *set, late.Outcome, invalid.Outcome, empty.Err, spent.Err, spent.Semantic.Outcome)
	}

	look := func(rb *statestore.RequestBudget, l *statestore.SemanticLookup) *statestore.Call {
		c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: l, Done: true}
		if err := statestore.CheckSemantic(context.Background(), f.d, rb, c); l.Valid() && err != nil && err != statestore.ErrNotAttempted {
			t.Errorf("CheckSemantic = %v", err)
		}
		f.d.Read(context.Background(), rb, []*statestore.Call{c})
		return c
	}
	hit := look(budget(3), &statestore.SemanticLookup{Key: k, Vector: st.Vector, MinSimilarity: 1, MaxAge: time.Hour})
	if hit.Err != nil || !hit.Done || !hit.Semantic.Found || hit.Elapsed != 0 {
		t.Fatalf("hit: %+v", *hit)
	}
	none := budget(3)
	none.Spend(time.Hour)
	stale := *hit.Semantic
	if c := look(none, &stale); c.Err != statestore.ErrNotAttempted || c.Done || c.Semantic.Found || len(c.Semantic.Entry.Completion) != 0 {
		t.Fatalf("without time left: %+v, %+v", *c, *c.Semantic)
	}
	bad := look(budget(3), &statestore.SemanticLookup{Key: k, MaxAge: time.Hour})
	if bad.Err != statestore.ErrFailed || bad.Done {
		t.Fatalf("a lookup without a vector: %+v", *bad)
	}
	beside, other := lookupCall(statestore.CacheKey{URI: d}, d), look(budget(3), &statestore.SemanticLookup{Key: k, Vector: st.Vector, MaxAge: time.Hour})
	f.d.Read(context.Background(), budget(3), []*statestore.Call{other, beside})
	if other.Err != nil || !other.Done || other.Trip != statestore.TripSingle || other.Batch != -1 || beside.Err != nil || !beside.Done || beside.Batch != -1 {
		t.Fatalf("a lookup beside another call: %+v and %+v", *other, *beside)
	}

	for _, c := range []struct {
		name string
		got  uint64
		want uint64
	}{
		{"semantic_get ok", f.m.calls[emit.StateOpSemanticGet][emit.StateResultOK].n[3].Load(), 3},
		{"semantic_get skipped, by the check and the lookup", f.m.calls[emit.StateOpSemanticGet][emit.StateResultSkipped].n[3].Load(), 2},
		{"semantic_get error", f.m.calls[emit.StateOpSemanticGet][emit.StateResultError].n[3].Load(), 1},
		{"semantic_get ops", f.m.ops[emit.StateOpSemanticGet].total(), 3},
		{"pipeline ok of the call beside", f.m.calls[emit.StateOpPipeline][emit.StateResultOK].total(), 1},
		{"semantic_set ok", f.m.calls[emit.StateOpSemanticSet][emit.StateResultOK].total(), 2},
		{"semantic_set error", f.m.calls[emit.StateOpSemanticSet][emit.StateResultError].total(), 2},
		{"semantic_set skipped", f.m.calls[emit.StateOpSemanticSet][emit.StateResultSkipped].total(), 1},
		{"durations", f.m.durations(), 0},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}

	if err := f.d.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: &statestore.SemanticLookup{Key: k}}
	if err := f.d.CheckSemantic(context.Background(), budget(0), c); err != statestore.ErrFailed {
		t.Errorf("CheckSemantic on a closed driver = %v, want RZ-STS-002", err)
	}
}

// BenchmarkSemanticLookup searches a partition of 1,000 entries of 1,536
// values, with completions of 2 KiB.
func BenchmarkSemanticLookup(b *testing.B) {
	d, err := New(context.Background(), statestore.Config{}, statestore.Deps{Clock: clocktest.New(start())}, Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer closeDriver(b, d)
	k := semanticKey("alice", "p")
	k.Index.Dimensions = 1536
	for i := range 1000 {
		w := &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: semanticStore(k, strconv.Itoa(i), strings.Repeat("a", 2<<10))}
		d.Write(context.Background(), []*statestore.Write{w})
	}
	c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: &statestore.SemanticLookup{
		Key: k, Vector: statestoretest.Leaning(statestoretest.Embedding("7", 1536), 0.97, "asked"), MinSimilarity: 0.95, MaxAge: time.Hour,
	}}
	calls := []*statestore.Call{c}
	b.ReportAllocs()
	for b.Loop() {
		d.Read(context.Background(), nil, calls)
	}
	if !c.Semantic.Found {
		b.Fatal("a miss")
	}
}
