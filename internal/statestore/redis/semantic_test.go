// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// The tests of the Semantic Cache against the fake server, on both of its
// engines where they differ in nothing else.

// macKey is the entry MAC key of the tests that have one.
func macKey() []byte { return bytes.Repeat([]byte{0x5a}, 32) }

// searchEngines are the servers that offer vector search, each at its floor.
func searchEngines() map[string]fakeIdentity {
	return map[string]fakeIdentity{"vector sets": vectorSets(), "valkey-search": valkeySearch()}
}

// onEngines runs a test on a fake server of each engine.
func onEngines(t *testing.T, run func(t *testing.T, id fakeIdentity)) {
	t.Helper()
	for name, id := range searchEngines() {
		t.Run(name, func(t *testing.T) { run(t, id) })
	}
}

// semanticIndex is the index named name for vectors of dims values.
func semanticIndex(name string, dims int) statestore.SemanticIndex {
	return statestore.SemanticIndex{AIModel: name, Provider: "embeddings", Model: "embed", Dimensions: dims}
}

// useOf is the use of indexes by snapshots that store entries for an hour.
func useOf(xs ...statestore.SemanticIndex) []statestore.SemanticUse {
	uses := make([]statestore.SemanticUse, 0, len(xs))
	for _, x := range xs {
		uses = append(uses, statestore.SemanticUse{Index: x, TTL: time.Hour})
	}
	return uses
}

// semanticFixture is a fixture whose driver has one index in use and a
// partition of it.
type semanticFixture struct {
	*fixture
	key statestore.SemanticKey
}

// newSemantic starts a driver that uses one index for vectors of dims
// values. The State client opened its own connections before, so that what the
// fake server gets from then on is of the vector client.
func newSemantic(t *testing.T, dims int, o fixtureOptions) *semanticFixture {
	t.Helper()
	f := newFixture(t, o)
	f.ready()
	f.awaitIdle()
	x := semanticIndex("assistant", dims)
	f.d.SetSemantic(useOf(x))
	return &semanticFixture{fixture: f, key: statestore.SemanticKey{
		Index: x, Principal: statestore.DigestOf("principal"), Partition: statestore.DigestOf("partition"),
	}}
}

// lookup is a call for the entry nearest to v within an hour.
func (f *semanticFixture) lookup(v []float32, least float64) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: callTO, Semantic: &statestore.SemanticLookup{
		Key: f.key, Vector: v, MinSimilarity: least, MaxAge: time.Hour,
	}}
}

// look runs a lookup that has to be answered, within 10 s of real time: the
// clock stands still, so a lookup whose lane could not be dialed would wait
// for the next upkeep pass without end.
func (f *semanticFixture) look(v []float32, least float64) *statestore.SemanticLookup {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.t.Context())
	defer cancel()
	defer time.AfterFunc(10*time.Second, cancel).Stop()
	c := f.lookup(v, least)
	f.d.Read(ctx, budget(), []*statestore.Call{c})
	if c.Err != nil || !c.Done {
		f.t.Fatalf("lookup: Err %v, Done %v", c.Err, c.Done)
	}
	return c.Semantic
}

// store is a store of the completion text for v, kept for an hour.
func (f *semanticFixture) store(v []float32, text string) *statestore.Write {
	return &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: callTO, Semantic: &statestore.SemanticStore{
		Key: f.key, Vector: v, TTL: time.Hour, Received: f.clk.Now(), Entry: statestore.SemanticEntry{
			Completion: []byte(text), Usage: ai.Usage{Input: 3, Output: 5}, Cost: 7, Currency: "USD",
		},
	}}
}

// keep stores the completion text for v behind a lookup, which waits for the
// lane and the index that a store does not wait for.
func (f *semanticFixture) keep(v []float32, text string) *statestore.SemanticStore {
	f.t.Helper()
	f.look(v, 1)
	w := f.store(v, text)
	f.write(w)
	if w.Err != nil || !w.Applied || w.Semantic.Outcome != statestore.SemanticStored {
		f.t.Fatalf("store: Err %v, Applied %v, outcome %q", w.Err, w.Applied, w.Semantic.Outcome)
	}
	return w.Semantic
}

// empty reports whether l shows nothing of any entry.
func empty(l *statestore.SemanticLookup) bool {
	e := &l.Entry
	return !l.Found && l.Similarity == 0 && l.Age == 0 && len(e.Completion) == 0 && e.Usage == (ai.Usage{}) && e.Cost == 0 && e.Currency == ""
}

// The keys of the fixture's partition and principal.
func (f *semanticFixture) partitionKey() string {
	return string(keys.AppendSemanticPartition(nil, f.key.Index.ID(), f.key.Principal, f.key.Partition))
}

func (f *semanticFixture) orderKey() string {
	return string(keys.AppendSemanticOrder(nil, f.key.Index.ID(), f.key.Principal, f.key.Partition))
}

func (f *semanticFixture) ledgerKey() string {
	return string(keys.AppendSemanticLedger(nil, f.key.Principal))
}

func (f *semanticFixture) partitionsKey() string {
	return string(keys.AppendSemanticPartitions(nil, f.key.Principal))
}

// another returns the fixture with another partition of the same principal.
func (f *semanticFixture) another(partition string) *semanticFixture {
	k := f.key
	k.Partition = statestore.DigestOf(partition)
	return &semanticFixture{fixture: f.fixture, key: k}
}

// put stores the completion text for v, without a lookup before it, to live
// for ttl.
func (f *semanticFixture) put(v []float32, text string, ttl time.Duration) {
	f.t.Helper()
	w := f.store(v, text)
	w.Semantic.TTL = ttl
	f.write(w)
	if w.Err != nil || w.Semantic.Outcome != statestore.SemanticStored {
		f.t.Fatalf("store of %q: %v, outcome %q", text, w.Err, w.Semantic.Outcome)
	}
}

// balance fails unless the ledger of the fixture's principal says of each
// partition, and of all together, what the orders of the partitions hold.
func (f *semanticFixture) balance(what string) {
	f.t.Helper()
	ledger := f.srv.fields(f.ledgerKey())
	entries, size := 0, 0
	named := slices.Sorted(maps.Keys(ledger))
	named = slices.DeleteFunc(named, func(n string) bool { return n == keys.LedgerEntries || n == keys.LedgerBytes })
	for _, n := range named {
		ix, part, _ := strings.Cut(n, ":")
		order := keys.PrefixSemantic + ix + ":{" + string(keys.AppendHex(nil, f.key.Principal)) + "}:" + part + keys.SuffixOrder
		held, bytes := 0, 0
		for _, m := range f.srv.members(order) {
			_, b, _ := libMember(m)
			held++
			bytes += int(b)
		}
		if want := strconv.Itoa(held) + ":" + strconv.Itoa(bytes); ledger[n] != want {
			f.t.Errorf("%s: the ledger says %q of a partition that holds %q", what, ledger[n], want)
		}
		entries, size = entries+held, size+bytes
	}
	if ledger[keys.LedgerEntries] != strconv.Itoa(entries) || ledger[keys.LedgerBytes] != strconv.Itoa(size) {
		f.t.Errorf("%s: the ledger sums up to %s entries and %s bytes, the partitions hold %d and %d",
			what, ledger[keys.LedgerEntries], ledger[keys.LedgerBytes], entries, size)
	}
	if got := f.srv.members(f.partitionsKey()); len(got) != len(named) {
		f.t.Errorf("%s: %d partitions by expiry, %d in the ledger", what, len(got), len(named))
	}
}

// TestUnitVector: the form of a vector, from which its entry has its name, is
// of length 1 and finite for the largest and the smallest numbers a provider
// can send, and the same whatever the sign of a zero and whichever power of
// two the provider scales by.
func TestUnitVector(t *testing.T) {
	least, most, negative := float32(math.SmallestNonzeroFloat32), float32(math.MaxFloat32), float32(math.Copysign(0, -1))
	for _, c := range []struct {
		name string
		v    []float32
		same []float32
	}{
		{"scaled", []float32{3, 0, -4}, []float32{1.5, 0, -2}},
		{"a negative zero", []float32{3, 0, -4}, []float32{3, negative, -4}},
		{"the largest numbers", []float32{most, -most, most}, []float32{1, -1, 1}},
		{"the smallest numbers", []float32{least, 0, -least}, []float32{1, 0, -1}},
		{"a value that vanishes beside another", []float32{most, -least}, []float32{1, 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			unit := unitVector(c.v)
			if !bytes.Equal(unit, unitVector(c.same)) {
				t.Errorf("unitVector(%v) = %x, of %v %x", c.v, unit, c.same, unitVector(c.same))
			}
			sum := 0.0
			for b := range slices.Chunk(unit, 4) {
				f := float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
				sum += f * f
			}
			if math.Abs(sum-1) > 1e-6 {
				t.Errorf("the length of unitVector(%v) is %v", c.v, math.Sqrt(sum))
			}
		})
	}
}

// TestMixedWriteBatch: a batch with stores of the Semantic Cache among other
// writes goes out on the connections of both clients, and each write learns
// what became of it.
func TestMixedWriteBatch(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v, w, d := statestoretest.Embedding("v", 8), statestoretest.Embedding("w", 8), statestore.DigestOf("uri")
		f.look(v, 0)
		full := f.store(w, "refused")
		full.Semantic.Vector = nil
		batch := []*statestore.Write{
			{Kind: statestore.OpCacheInvalidate, Timeout: callTO, Invalidate: d},
			f.store(v, "x"),
			full,
			{Kind: statestore.OpCacheInvalidate, Invalidate: d},
			f.store(w, "y"),
		}
		f.d.Write(t.Context(), batch)
		for i, want := range []*statestore.Error{nil, nil, statestore.ErrFailed, statestore.ErrNotAttempted, nil} {
			if got := batch[i]; got.Err != want || got.Applied != (want == nil) {
				t.Errorf("write %d: Err %v, Applied %v, want %v", i, got.Err, got.Applied, want)
			}
		}
		for text, u := range map[string][]float32{"x": v, "y": w} {
			if l := f.look(u, 1); string(l.Entry.Completion) != text {
				t.Errorf("the store of %q reads %+v", text, l)
			}
		}
	})
}

// TestStoreTrims: a store drops at most Limits.SemanticTrim entries that
// expired, the first to expire first, so that it never holds the server up
// for long, and later stores drop the rest; the ledger always says what is
// there.
func TestStoreTrims(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		lim := statestore.DefaultLimits()
		lim.SemanticTrim = 3
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}, limits: lim})
		f.look(statestoretest.Embedding("v", 8), 0)
		for i := range 10 {
			f.put(statestoretest.Embedding("old"+strconv.Itoa(i), 8), "old", time.Minute+time.Duration(i)*time.Second)
		}
		f.put(statestoretest.Embedding("long", 8), "long", time.Hour)
		f.balance("before anything expired")
		f.clk.Advance(2 * time.Minute)
		for i, want := range []int{9, 7, 5, 5, 6} { // 11, and each store adds one and drops up to three
			f.put(statestoretest.Embedding("new"+strconv.Itoa(i), 8), "new", time.Hour)
			if got := len(f.srv.members(f.orderKey())); got != want {
				t.Errorf("after store %d: %d entries in the order, want %d", i, got, want)
			}
			if id.vsim {
				if got := len(f.srv.elements(f.partitionKey())); got != want {
					t.Errorf("after store %d: %d elements in the set, want %d", i, got, want)
				}
			}
			f.balance("after store " + strconv.Itoa(i))
		}
	})
}

// TestIdlePartitionsVanish: every store refreshes the expiry of its
// partition's keys and of its principal's to the TTL, never to less than an
// entry there still lives, so that what nobody stores in is gone within one
// TTL; what only its ledger remembers goes with later stores.
func TestIdlePartitionsVanish(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		other := f.another("other")
		v := statestoretest.Embedding("v", 8)
		f.keep(v, "x")
		own := func() []string {
			ks := []string{f.orderKey(), f.ledgerKey(), f.partitionsKey()}
			if id.vsim {
				ks = append(ks, f.partitionKey())
			}
			return ks
		}
		for _, k := range own() {
			if got := f.srv.ttlOf(k); got != time.Hour {
				t.Errorf("%s lives for %v after a store, want the TTL", k, got)
			}
		}
		f.clk.Advance(20 * time.Minute)
		f.put(statestoretest.Embedding("short", 8), "y", time.Minute)
		for _, k := range own() {
			if got := f.srv.ttlOf(k); got != 40*time.Minute {
				t.Errorf("%s lives for %v beside an entry that lives for 40 min", k, got)
			}
		}
		other.put(v, "z", time.Hour)
		f.balance("two partitions")
		f.clk.Advance(41 * time.Minute)
		if got := f.srv.keysLike(f.partitionKey()); len(got) != 0 {
			t.Errorf("an idle partition left %q", got)
		}
		if _, held := f.srv.fields(f.ledgerKey())[string(keys.AppendSemanticField(nil, f.key.Index.ID(), f.key.Partition))]; !held {
			t.Fatal("the ledger forgot the partition before a store")
		}
		other.put(v, "z2", time.Hour)
		f.balance("the idle partition gone")
		f.clk.Advance(time.Hour + time.Millisecond)
		if got := f.srv.keysLike(keys.PrefixSemantic); slices.ContainsFunc(got, func(k string) bool { return k != keys.SemanticIndexes }) {
			t.Errorf("an idle principal left %q", got)
		}
	})
}

// TestLostKeysStartAnew: a partition or a principal that lost one of its
// keys, by eviction or by hand, starts anew with the next store, and its
// ledger never counts entries that are not there.
func TestLostKeysStartAnew(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		v, w := statestoretest.Embedding("v", 8), statestoretest.Embedding("w", 8)
		for what, lose := range map[string]func(f *semanticFixture){
			"the order":      func(f *semanticFixture) { f.srv.remove(f.orderKey()) },
			"the ledger":     func(f *semanticFixture) { f.srv.remove(f.ledgerKey()) },
			"the partitions": func(f *semanticFixture) { f.srv.remove(f.partitionsKey()) },
			"the principal": func(f *semanticFixture) {
				f.srv.remove(f.ledgerKey())
				f.srv.remove(f.partitionsKey())
			},
			"the entries": func(f *semanticFixture) {
				for _, k := range f.srv.keysLike(f.partitionKey()) {
					if k != f.orderKey() {
						f.srv.remove(k)
					}
				}
			},
		} {
			t.Run(what, func(t *testing.T) {
				f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
				f.keep(v, "x")
				f.another("other").put(v, "y", time.Hour)
				lose(f)
				f.put(w, "z", time.Hour)
				if l := f.look(w, 0.99); string(l.Entry.Completion) != "z" {
					t.Errorf("the entry stored after the loss: %q", l.Entry.Completion)
				}
				// The other partition joins the ledger again with its own next
				// store.
				f.another("other").put(w, "y2", time.Hour)
				f.put(statestoretest.Embedding("u", 8), "u", time.Hour)
				f.balance("after the loss")
			})
		}
	})
}

// TestFullDeployment: a server at maxmemory refuses the store, and
// valkey-search the lookup, too: each is RZ-STS-002 and nothing is applied,
// and both work again once there is memory.
func TestFullDeployment(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v := statestoretest.Embedding("v", 8)
		f.look(v, 0)
		f.srv.inject(&fault{cmd: "EVALSHA", err: "OOM command not allowed when used memory > 'maxmemory'."})
		w := f.store(v, "x")
		f.write(w)
		if w.Err != statestore.ErrFailed || w.Applied || w.Semantic.Outcome != 0 {
			t.Errorf("store on a full server: %v, applied %v, outcome %q; want RZ-STS-002", w.Err, w.Applied, w.Semantic.Outcome)
		}
		if f.m.call(emit.StateOpSemanticSet, statestore.ResultError) != 1 {
			t.Error("the refused store is not counted")
		}
		f.srv.clearFaults()
		f.keep(v, "x")
	})
}

// TestStoreAfterScriptFlush: a store that meets a server without the
// library fails once, the client loads it again off the request path, and
// the next store is applied.
func TestStoreAfterScriptFlush(t *testing.T) {
	f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
	v := statestoretest.Embedding("v", 8)
	f.look(v, 0)
	f.allLanes()
	f.srv.flushScripts()
	loads := f.srv.count("SCRIPT LOAD")
	w := f.store(v, "x")
	f.write(w)
	if w.Err != statestore.ErrFailed || w.Applied {
		t.Fatalf("store after SCRIPT FLUSH: %v, want RZ-STS-002", w.Err)
	}
	waitFor(t, "the library", func() bool { return f.srv.count("SCRIPT LOAD") > loads })
	f.advanceWhile("a store that is applied", func() bool {
		again := f.store(v, "x")
		f.write(again)
		return again.Err == nil && again.Applied
	}, 250*time.Millisecond)
	if f.srv.count("EVAL") != 0 {
		t.Error("the library was sent with a store")
	}
}

// TestSemanticMetrics: each lookup and each store counts once under its own
// op with its result, with a duration when it reached the server, and once
// in ruralz_state_ops_total.
func TestSemanticMetrics(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v := statestoretest.Embedding("v", 8)
		f.keep(v, "x") // a miss and a store
		f.look(v, 0.9)
		late, unsent := f.lookup(v, 0), f.store(v, "y")
		late.Timeout, unsent.Timeout = 0, 0
		f.read(late)
		f.write(unsent)
		if late.Err != statestore.ErrNotAttempted || late.Semantic.Capped || unsent.Err != statestore.ErrNotAttempted {
			t.Errorf("no time left: lookup %v, store %v; want RZ-STS-004", late.Err, unsent.Err)
		}
		for _, tc := range []struct {
			op            int
			ok, skipped   uint64
			durations, on uint64
		}{
			{emit.StateOpSemanticGet, 2, 1, 2, 2},
			{emit.StateOpSemanticSet, 1, 1, 1, 1},
		} {
			ok, skipped := f.m.call(tc.op, statestore.ResultOK), f.m.call(tc.op, statestore.ResultSkipped)
			if ok != tc.ok || skipped != tc.skipped || f.m.durs(tc.op) != tc.durations || f.m.ops[tc.op].n.Load() != tc.on {
				t.Errorf("op %d: %d ok, %d skipped, %d durations, %d ops; want %d, %d, %d, %d",
					tc.op, ok, skipped, f.m.durs(tc.op), f.m.ops[tc.op].n.Load(), tc.ok, tc.skipped, tc.durations, tc.on)
			}
		}
		for _, op := range []int{emit.StateOpPipeline, emit.StateOpCacheGet, emit.StateOpCacheSet} {
			if n := f.m.call(op, statestore.ResultOK); n != 0 {
				t.Errorf("%d calls counted under op %d", n, op)
			}
		}
	})
}

// TestSemanticMemoryRules: rules 2 and 3 of the Response Cache hold for the
// stores of the Semantic Cache on the main connection as on
// stateStore.cache, and count what the tag and the witness take besides.
func TestSemanticMemoryRules(t *testing.T) {
	const maxMem = 1_000_000_000 // 2% per 10 s of one Node = 20,000,000 bytes
	one := func() int64 { return 1 }
	for _, role := range []statestore.Role{statestore.RoleMain, statestore.RoleCache} {
		t.Run(string(role), func(t *testing.T) {
			f := newSemantic(t, 8, fixtureOptions{
				role: role, nodeCount: one, fake: fakeOptions{identity: vectorSets(), info: memInfo(500_000_000, maxMem, noEviction)},
				setup: func(s *fakeServer) { s.inject(&fault{cmd: "INFO", err: "ERR injected"}) },
			})
			st := f.store(statestoretest.Embedding("v", 8), "x").Semantic
			admit := func(what string, want bool) {
				t.Helper()
				if got := statestore.AdmitSemantic(f.d, st); got != want {
					t.Errorf("%s: admitted %v, want %v", what, got, want)
				}
			}
			admit("before the first reading", false)
			f.srv.clearFaults()
			f.readingOf(500_000_000, time.Second)
			admit("at 50%", true)
			f.srv.setInfo(memInfo(590_000_000, maxMem, noEviction))
			f.readingOf(590_000_000, time.Second)
			admit("after 9% growth", true)
			f.srv.setInfo(memInfo(700_000_000, maxMem, noEviction))
			f.readingOf(700_000_000, time.Second)
			admit("after 11% growth", false)
			f.srv.setInfo(memInfo(700_000_001, maxMem, noEviction))
			f.readingOf(700_000_001, time.Second)
			admit("above 70%", false)
			f.srv.setInfo(memInfo(700_000_000, maxMem, noEviction))
			f.readingOf(700_000_000, time.Second)
			admit("at 70%", true)
			f.srv.setInfo(memInfo(699_000_000, maxMem, "allkeys-lru"))
			f.readingOf(699_000_000, time.Second)
			admit("with a policy that evicts, which only degrades the Node", true)
			f.srv.setInfo(memInfo(698_000_000, 0, noEviction))
			f.readingOf(698_000_000, time.Second)
			admit("without maxmemory", false)
		})
	}
}

// TestSemanticStoreRate: one reading admits so many bytes and no more; the
// sizes of the entries count with what a MAC key adds on the engine, and on
// the main connection both caches draw on the same bytes.
func TestSemanticStoreRate(t *testing.T) {
	const maxMem = 1_000_000_000
	for _, tc := range []struct {
		name  string
		id    fakeIdentity
		mac   []byte
		extra int
	}{
		{"vector sets", vectorSets(), nil, 0},
		{"valkey-search", valkeySearch(), nil, 0},
		// base64 of the time, the sketch of 8 values and the tag.
		{"vector sets with a MAC key", vectorSets(), macKey(), base64.StdEncoding.EncodedLen(8 + 4 + 8 + 32)},
		{"valkey-search with a MAC key", valkeySearch(), macKey(), 8 + 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSemantic(t, 8, fixtureOptions{
				mac: tc.mac, nodeCount: func() int64 { return 1 }, fake: fakeOptions{identity: tc.id, info: memInfo(100_000_000, maxMem, noEviction)},
			})
			st := f.store(statestoretest.Embedding("v", 8), strings.Repeat("x", 3000)).Semantic
			f.look(st.Vector, 0) // the engine is known
			f.readingOf(100_000_000, 0)
			size := st.Size() + tc.extra
			if !f.d.AdmitStoreBytes(cacheKey(), 20_000_000-2*size) {
				t.Fatal("the Response Cache store was refused")
			}
			for i, want := range []bool{true, true, false} {
				if got := statestore.AdmitSemantic(f.d, st); got != want {
					t.Errorf("store %d of %d bytes with room for two: admitted %v", i, size, got)
				}
			}
			if f.d.AdmitStoreBytes(cacheKey(), 1) {
				t.Error("the Response Cache still has room")
			}
		})
	}
	f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
	f.readingOf(1000, time.Second)
	if err := f.d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if statestore.AdmitSemantic(f.d, f.store(statestoretest.Embedding("v", 8), "").Semantic) {
		t.Error("a closed driver admits a store")
	}
}

// TestStoredEntriesOfOthers: what this driver did not write in a form it
// reads is a miss, on a Node without a MAC key as on one with it: other
// attributes, another format, counts that end early or overflow, a currency
// or a completion longer than any.
func TestStoredEntriesOfOthers(t *testing.T) {
	good := entryForm(nil, &statestore.SemanticEntry{Completion: []byte("x"), Usage: ai.Usage{Input: 1}, Cost: 2, Currency: "USD"})
	counts := bytes.Repeat([]byte{0}, 9)
	over := bytes.Repeat([]byte{0xff}, 11)
	for name, entry := range map[string][]byte{
		"nothing":                  {},
		"another format":           append([]byte{entryFormat + 1}, good[1:]...),
		"a format alone":           {entryFormat},
		"counts that end early":    append([]byte{entryFormat}, counts[:5]...),
		"no currency":              append([]byte{entryFormat}, counts...),
		"a count that overflows":   append([]byte{entryFormat}, over...),
		"a count below zero":       append(append([]byte{entryFormat}, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01), counts...),
		"a currency past the end":  append(append([]byte{entryFormat}, counts...), 3, 'U', 'S'),
		"a currency of four":       append(append([]byte{entryFormat}, counts...), 4, 'U', 'S', 'D', 'X'),
		"a completion of 32 KiB+1": append(append(append([]byte{entryFormat}, counts...), 0), bytes.Repeat([]byte("x"), statestore.MaxSemanticCompletion+1)...),
	} {
		var e statestore.SemanticEntry
		if _, ok := readEntry(entry, 0, &e); ok {
			t.Errorf("%s was read as %+v", name, e)
		}
	}
	var e statestore.SemanticEntry
	if _, ok := readEntry(good, 0, &e); !ok || string(e.Completion) != "x" || e.Usage.Input != 1 || e.Cost != 2 || e.Currency != "USD" {
		t.Errorf("a good entry was read as %+v, %v", e, ok)
	}

	onEngines(t, func(t *testing.T, id fakeIdentity) {
		v := statestoretest.Embedding("v", 8)
		for name, mac := range map[string][]byte{"without a key": nil, "with a key": macKey()} {
			for what, sealed := range map[string]string{"an empty payload": "", "an unknown mark": "?x", "another format": string(rune(keys.MarkUntagged)) + "\x07x"} {
				t.Run(name+"/"+what, func(t *testing.T) {
					f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}, mac: mac})
					f.keep(v, "x")
					r, ok := f.srv.record(f.key, v)
					if !ok {
						t.Fatal("no entry")
					}
					r.Sealed = []byte(sealed)
					f.srv.put(r)
					if l := f.look(v, 0); !empty(l) {
						t.Errorf("%+v, want a miss that shows nothing", *l)
					}
					if f.d.semantic.Load().single.brk.State() != breaker.Closed || f.m.call(emit.StateOpSemanticGet, statestore.ResultError) != 0 {
						t.Error("an entry of another form counts as a failure of the State Store")
					}
				})
			}
		}
	})
	t.Run("attributes", func(t *testing.T) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
		v := statestoretest.Embedding("v", 8)
		for _, attr := range []string{"", "{}", `{"t":1}`, `{"t":1790000000000,"s":1,"v":"!"}`, `{"t":9999999999999999,"s":1,"v":""}`, `{"t":1790000000000,"v":""}`} {
			f.keep(v, "x")
			name := f.srv.elements(f.partitionKey())[0]
			f.srv.tamperVector(f.partitionKey(), name, func(string) string { return attr })
			if at, payload, ok := readAttributes(attr); ok {
				t.Errorf("%q was read as %d, %q", attr, at, payload)
			}
			if l := f.look(v, 0); !empty(l) {
				t.Errorf("%q: %+v, want a miss", attr, *l)
			}
			f.srv.remove(f.partitionKey())
		}
	})
}

// FuzzStoredEntry checks what a State Store may hold in place of an entry
// (docs/engineering/03-testing-and-quality-strategy.md "Fuzzing"). Nothing it
// says panics the Node. A Node without a MAC key takes only an entry that a
// store may hold, which reads the same once it is written again. A Node with
// one takes none that no Node sealed for this place, vector and time.
func FuzzStoredEntry(f *testing.F) {
	const at = 1_790_000_000_000
	k := statestore.SemanticKey{Index: semanticIndex("a", 8), Principal: statestore.DigestOf("p"), Partition: statestore.DigestOf("q")}
	mac, err := keys.NewMAC(macKey())
	if err != nil {
		f.Fatal(err)
	}
	unit := unitVector(statestoretest.Embedding("v", 8))
	id := keys.EntryIDOf(unit)
	plain, keyed := &Driver{}, &Driver{mac: mac}

	entry := &statestore.SemanticEntry{Completion: []byte("answer"), Usage: ai.Usage{Input: 20, Output: 300}, Cost: 4_560, Currency: "USD"}
	elsewhere := []byte("elsewhere")
	for _, e := range []engine{engineVectorSets, engineSearch} {
		key, field := place(e, &k, id)
		for _, payload := range [][]byte{
			plain.mac.Seal(nil, key, field, entryForm(nil, entry)),
			mac.Seal(nil, elsewhere, field, entryForm(keyed.witness(e, unit, at), entry)),
			mac.Seal(nil, key, elsewhere, entryForm(keyed.witness(e, unit, at), entry)),
			mac.Seal(nil, key, field, entryForm(keyed.witness(e, unit, at-time.Hour.Milliseconds()), entry)),
			mac.Seal(nil, key, field, nil),
		} {
			f.Add(`{"t":1790000000000,"s":1064,"v":"`+base64.StdEncoding.EncodeToString(payload)+`"}`, payload)
		}
	}
	f.Fuzz(func(t *testing.T, attributes string, payload []byte) {
		stored := [][]byte{payload}
		if when, held, ok := readAttributes(attributes); ok {
			if when < 0 || when > maxTime {
				t.Errorf("%q has the time %d", attributes, when)
			}
			stored = append(stored, held)
		}
		for _, payload := range stored {
			for _, e := range []engine{engineVectorSets, engineSearch} {
				l, n := statestore.SemanticLookup{Key: k}, nearest{id: id, cos: 1, at: at, payload: payload, vector: unit}
				if keyed.open(e, &l, unit, at, &n) {
					t.Errorf("a Node with a MAC key took %q", payload)
				}
				l.Reset()
				if !plain.open(e, &l, unit, at, &n) {
					continue
				}
				again := statestore.SemanticStore{Key: k, Vector: statestoretest.Embedding("v", 8), Entry: l.Entry, TTL: time.Hour}
				if !again.Valid() {
					t.Errorf("%q was read as %+v, which no store holds", payload, l.Entry)
				}
				var got statestore.SemanticEntry
				if _, ok := readEntry(entryForm(nil, &l.Entry), 0, &got); !ok || got.Usage != l.Entry.Usage || got.Cost != l.Entry.Cost ||
					got.Currency != l.Entry.Currency || !bytes.Equal(got.Completion, l.Entry.Completion) {
					t.Errorf("%+v was read again as %+v, %v", l.Entry, got, ok)
				}
			}
		}
	})
}

// TestReadSearch checks what an FT.SEARCH reply that is well formed says:
// a hash that is not of this partition, that names no entry, that has no
// payload or no time a store writes, or that expired while the search ran,
// is no hit, and none is a failure.
func TestReadSearch(t *testing.T) {
	k := statestore.SemanticKey{Index: semanticIndex("a", 8), Principal: statestore.DigestOf("p"), Partition: statestore.DigestOf("q")}
	part := string(keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, k.Partition))
	name := part + ":" + strings.Repeat("0a", 16)
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
	f.ready()
	ask := func(raw string) (nearest, bool, bool) {
		t.Helper()
		f.srv.inject(&fault{cmd: "GET", raw: raw, times: 1})
		c := f.d.loadClient()
		m, err := c.Do(t.Context(), c.B().Arbitrary("GET").Keys("k").Build()).ToMessage()
		if err != nil && !rueidis.IsRedisNil(err) {
			t.Fatal(err)
		}
		return readSearch(m, &k)
	}
	fields := func(kv ...string) string {
		items := make([]string, len(kv))
		for i := range kv {
			items[i] = bulk(kv[i])
		}
		return array(items...)
	}
	good := fields("d", "0.25", "t", "1790000000000", "e", "payload")
	if n, found, ok := ask(array(integer(1), bulk(name), good)); !ok || !found || n.cos != 0.75 || n.at != 1790000000000 || string(n.payload) != "payload" {
		t.Errorf("a hit was read as %+v, found %v, ok %v", n, found, ok)
	}
	for what, raw := range map[string]string{
		"no hit":                      array(integer(0)),
		"a hash that expired":         array(integer(1), bulk(name), array()),
		"another partition":           array(integer(1), bulk(string(keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, statestore.DigestOf("other")))+":"+strings.Repeat("0a", 16)), good),
		"a name that is no entry's":   array(integer(1), bulk(part+":o"), good),
		"a hash without a payload":    array(integer(1), bulk(name), fields("d", "0.25", "t", "1790000000000")),
		"a hash without a time":       array(integer(1), bulk(name), fields("d", "0.25", "e", "payload")),
		"a time that no store writes": array(integer(1), bulk(name), fields("d", "0.25", "t", "99999999999999999999", "e", "payload")),
	} {
		if _, found, ok := ask(raw); !ok || found {
			t.Errorf("%s: found %v, ok %v; want no hit", what, found, ok)
		}
	}
	if _, _, ok := ask(array(integer(1), bulk(name), fields("d", "near", "t", "1790000000000", "e", "payload"))); ok {
		t.Error("a distance that is no number was read")
	}
}

// TestLookupSize: what a Filter reserves for a lookup (SemanticIndex.LookupSize) is not
// less than what the driver takes for one with the longest entry there may be: for the
// command, for the reply of the server and for all that it reads out of that.
func TestLookupSize(t *testing.T) {
	// A command, its lists and the numbers of a reply, whatever the entry has.
	const besides = 6 << 10
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		for _, dims := range []int{8, 1536, statestore.MaxSemanticDimensions} {
			for _, mac := range [][]byte{nil, macKey()} {
				f := newSemantic(t, dims, fixtureOptions{fake: fakeOptions{identity: id}, mac: mac})
				v := statestoretest.Embedding("v", dims)
				f.keep(v, strings.Repeat("a", statestore.MaxSemanticCompletion))

				d := f.d.semantic.Load()
				sh := d.shardOfSlot(keys.DigestSlot(f.key.Principal))
				tr := d.getTrip()
				tr.index = f.key.Index.ID()
				tr.setShards([]*shard{sh})
				var unit []byte
				took := allocs.Least(5, func() {
					tr.words, tr.specs = nil, nil
					unit = unitVector(v)
					d.encodeLookup(tr, sh.vec.kind(), f.lookup(v, 1).Semantic, unit, callTO)
				})
				if !tr.send(t.Context(), d.loadClient()) {
					t.Fatalf("%d dimensions: no reply: %v", dims, tr.res)
				}
				m, _, err := tr.result(0)
				if err != nil {
					t.Fatalf("%d dimensions: %v", dims, err)
				}
				took += replySize(m)
				var c *statestore.Call
				took += allocs.Least(5, func() {
					c = f.lookup(v, 1)
					c.Err = d.parseNearest(t.Context(), tr, sh.vec.kind(), c.Semantic, unit)
				})
				if l := c.Semantic; c.Err != nil || !l.Found || len(l.Entry.Completion) != statestore.MaxSemanticCompletion {
					t.Fatalf("%d dimensions: the lookup finds nothing: %v", dims, c.Err)
				}
				if says := f.key.Index.LookupSize(); took > uint64(says)+besides || uint64(says) > 2*took { //nolint:gosec // G115: a size is not negative.
					t.Errorf("%d dimensions, a MAC key %t: a lookup takes %d bytes, LookupSize says %d", dims, mac != nil, took, says)
				}
			}
		}
	})
}

// replySize returns how much memory the texts of a reply take. The library reads each
// into an array of its own.
func replySize(m rueidis.RedisMessage) uint64 {
	if all, err := m.ToArray(); err == nil {
		n := uint64(0)
		for _, e := range all {
			n += replySize(e)
		}
		return n
	}
	if all, err := m.ToMap(); err == nil {
		n := uint64(0)
		for name, v := range all {
			n += uint64(jsonval.StringSize(int64(len(name)))) + replySize(v) //nolint:gosec // G115: a size is not negative.
		}
		return n
	}
	text, _ := m.ToString()
	return uint64(jsonval.StringSize(int64(len(text)))) //nolint:gosec // G115: a size is not negative.
}
