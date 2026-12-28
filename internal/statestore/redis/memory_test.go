// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// TestParseInfo checks the INFO memory fields the driver reads, through a
// RESP3 verbatim prefix and without the policy field.
func TestParseInfo(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     reading
	}{
		{
			"full", "# Memory\r\nused_memory:1024\r\nused_memory_human:1K\r\nmaxmemory:4096\r\nmaxmemory_policy:noeviction\r\n",
			reading{used: 1024, max: 4096, policy: "noeviction", ok: true},
		},
		{"verbatim prefix", "txt:# Memory\r\nused_memory:1\r\nmaxmemory:0\r\n", reading{used: 1, ok: true}},
		{"no maxmemory", "# Memory\r\nused_memory:1\r\n", reading{used: 1}},
		{"bad number", "used_memory:x\r\nmaxmemory:10\r\n", reading{max: 10}},
		{"negative", "used_memory:-1\r\nmaxmemory:10\r\n", reading{used: -1, max: 10}},
	} {
		if got := parseInfo(tc.in); got != tc.want {
			t.Errorf("parseInfo(%s) = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// memSnapshot is a shard's memory state.
type memSnapshot struct {
	read      bool
	used, max int64
	blocked   bool
	budget    int64
}

func (f *fixture) mem() memSnapshot {
	m := &f.d.single.mem
	m.mu.Lock()
	defer m.mu.Unlock()
	return memSnapshot{read: m.read, used: m.used, max: m.max, blocked: m.blocked, budget: m.budget}
}

// readingOf lets one step after another go by until the shard holds a reading
// of used bytes, the first that finds them: another one would find no growth.
// With a step of 0 no time passes, and it is the reading of the first pass.
func (f *fixture) readingOf(used int64, step time.Duration) {
	f.t.Helper()
	read := func() bool { m := f.mem(); return m.read && m.used == used }
	if step == 0 {
		waitFor(f.t, "the first reading", read)
		return
	}
	f.steps("the reading", read, step, 2*f.d.lim.MemoryPollSlow)
}

// cacheKey is a partition key for the admission tests.
func cacheKey() statestore.CacheKey {
	return statestore.CacheKey{URI: statestore.DigestOf("u"), Partition: statestore.DigestOf("p")}
}

// TestNoStoreBeforeFirstReading checks that a shard admits no store bytes
// until its first INFO memory reading arrives.
func TestNoStoreBeforeFirstReading(t *testing.T) {
	f := newFixture(t, fixtureOptions{setup: func(s *fakeServer) {
		s.inject(&fault{cmd: "INFO", err: "ERR injected"})
	}})
	f.ready()
	waitFor(t, "a reading attempt", func() bool { return f.srv.count("INFO") >= 1 })
	if f.d.AdmitStoreBytes(cacheKey(), 1) {
		t.Fatal("a store was admitted before the first reading")
	}
	if st := f.d.Status(); st.EvictionPolicy != statestore.Unknown {
		t.Fatalf("eviction policy %v before any reading, want unknown", st.EvictionPolicy)
	}
}

// TestCacheConnectionAdmitsEveryStore checks that the memory rules 2 and
// 3, which keep cache stores from filling the shards of limit keys, are
// off on a dedicated stateStore.cache connection: it admits stores before
// any reading and above 70% of maxmemory, filling its deployment.
func TestCacheConnectionAdmitsEveryStore(t *testing.T) {
	f := newFixture(t, fixtureOptions{role: statestore.RoleCache, fake: fakeOptions{info: memInfo(9_000, 10_000, volatileTTL)}, setup: func(s *fakeServer) {
		s.inject(&fault{cmd: "INFO", err: "ERR injected", times: 1})
	}})
	f.ready()
	if !f.d.AdmitStoreBytes(cacheKey(), 1<<20) {
		t.Fatal("the cache connection refused a store before its first reading")
	}
	f.readingOf(9_000, time.Second)
	if !f.d.AdmitStoreBytes(cacheKey(), 1<<20) {
		t.Fatal("the cache connection refused a store above 70% of maxmemory")
	}
	main := newFixture(t, fixtureOptions{fake: fakeOptions{info: memInfo(9_000, 10_000, noEviction)}})
	main.ready()
	main.readingOf(9_000, 0)
	if main.d.AdmitStoreBytes(cacheKey(), 1) {
		t.Fatal("the main connection admitted a store above 70% of maxmemory")
	}
}

// TestFailedReadingRetriedAfterOneSecond checks that a failed reading,
// the first included, is retried after the 1 s fast interval, not at
// every maintenance pass.
func TestFailedReadingRetriedAfterOneSecond(t *testing.T) {
	f := newFixture(t, fixtureOptions{setup: func(s *fakeServer) {
		s.inject(&fault{cmd: "INFO", err: "ERR injected"})
	}})
	f.ready()
	waitFor(t, "the first reading attempt", func() bool { return f.srv.count("INFO") == 1 && !f.d.single.mem.due(f.clk.Now()) })
	if got := f.nextReading(); got != time.Second {
		t.Fatalf("failed reading retried after %v, want 1s", got)
	}
}

// TestStoreBudgetPerReading checks rule 3: between readings a shard
// admits min(2% of maxmemory per 10 s / N_c, 4 MiB per second) bytes, N_c
// being 1,000 without a published Node count, and the next reading
// refills it.
func TestStoreBudgetPerReading(t *testing.T) {
	const maxMem = 10_000_000_000 // 2% per 10 s / 1,000 = 20,000 bytes per second
	f := newFixture(t, fixtureOptions{fake: fakeOptions{info: memInfo(1_000_000_000, maxMem, noEviction)}})
	f.ready()
	f.readingOf(1_000_000_000, 0)
	if !f.d.AdmitStoreBytes(cacheKey(), 200_000) {
		t.Fatal("the 10 s budget of 200,000 bytes was refused")
	}
	if f.d.AdmitStoreBytes(cacheKey(), 1) {
		t.Fatal("a store beyond the budget was admitted")
	}
	f.srv.setInfo(memInfo(1_000_000_001, maxMem, noEviction))
	f.readingOf(1_000_000_001, time.Second)
	if !f.d.AdmitStoreBytes(cacheKey(), 1) {
		t.Fatal("the next reading did not refill the budget")
	}
}

// TestStoreBudgetFollowsTheNodeCount checks rule 3 with a published Node
// count: N_c is the count at each reading, and 1,000 for a published 0.
func TestStoreBudgetFollowsTheNodeCount(t *testing.T) {
	const maxMem = 10_000_000_000 // 2% per 10 s = 200,000,000 bytes
	var nodes atomic.Int64
	nodes.Store(100)
	f := newFixture(t, fixtureOptions{
		nodeCount: nodes.Load, fake: fakeOptions{info: memInfo(1_000_000_000, maxMem, noEviction)},
	})
	f.ready()
	f.readingOf(1_000_000_000, 0)
	if m := f.mem(); m.budget != 2_000_000 {
		t.Fatalf("budget %d with 100 Nodes, want 2,000,000 bytes per reading", m.budget)
	}
	for i, tc := range []struct{ nodes, want int64 }{{400, 500_000}, {0, 200_000}, {50, 4_000_000}} {
		nodes.Store(tc.nodes)
		used := int64(1_000_000_001 + i)
		f.srv.setInfo(memInfo(used, maxMem, noEviction))
		f.readingOf(used, time.Second)
		if m := f.mem(); m.budget != tc.want {
			t.Fatalf("budget %d with a published count of %d, want %d", m.budget, tc.nodes, tc.want)
		}
	}
}

// TestStoreBudgetOfDeclaredNodes checks rule 3 with stateStore.nodes: N_c is
// that number while no count is published, a published 0 included, and a
// published count wins over it. A number that a Hot Reload hands the driver
// applies from the next reading, and without one N_c is 1,000 again.
func TestStoreBudgetOfDeclaredNodes(t *testing.T) {
	const maxMem = 10_000_000_000 // 2% per 10 s = 200,000,000 bytes
	var published atomic.Int64
	f := newFixture(t, fixtureOptions{
		nodeCount: published.Load, declared: 4, fake: fakeOptions{info: memInfo(1_000_000_000, maxMem, noEviction)},
	})
	f.ready()
	f.readingOf(1_000_000_000, 0)
	if m := f.mem(); m.budget != 10*maxStoreRate {
		t.Fatalf("budget %d with 4 declared Nodes, want the 4 MiB per second that the share of each exceeds", m.budget)
	}
	for i, tc := range []struct {
		name                      string
		published, declared, want int64
	}{
		{"another number from a Hot Reload", 0, 200, 1_000_000},
		{"a published count beside it", 50, 200, 4_000_000},
		{"a published 0", 0, 200, 1_000_000},
		{"neither", 0, 0, 200_000},
	} {
		published.Store(tc.published)
		f.d.SetNodes(tc.declared)
		used := int64(1_000_000_001 + i)
		f.srv.setInfo(memInfo(used, maxMem, noEviction))
		f.readingOf(used, time.Second)
		if m := f.mem(); m.budget != tc.want {
			t.Fatalf("%s: budget %d, want %d", tc.name, m.budget, tc.want)
		}
	}
}

// TestSemanticStoresShareTheDeclaredNodes checks that the stores of the
// Semantic Cache keep to the same share on the cache connection, whose
// driver takes stateStore.nodes too.
func TestSemanticStoresShareTheDeclaredNodes(t *testing.T) {
	const maxMem = 1 << 30 // 2% per 10 s = 21,474,836 bytes
	f := newFixture(t, fixtureOptions{
		role: statestore.RoleCache, declared: 10, fake: fakeOptions{info: memInfo(1_000_000, maxMem, noEviction)},
	})
	f.ready()
	f.readingOf(1_000_000, 0)
	k := &statestore.SemanticKey{Principal: statestore.DigestOf("p"), Partition: statestore.DigestOf("x")}
	if !f.d.AdmitSemanticBytes(k, 2_000_000) {
		t.Fatal("a store within a tenth of the bytes of a reading was refused")
	}
	if f.d.AdmitSemanticBytes(k, 200_000) {
		t.Fatal("a store beyond a tenth of the bytes of a reading was admitted")
	}
}

// TestStoreRateCapped checks the 4 MiB per second cap of rule 3.
func TestStoreRateCapped(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{info: memInfo(10_000_000, 1<<50, noEviction)}})
	f.ready()
	f.readingOf(10_000_000, 0)
	if m := f.mem(); m.budget != 10*(4<<20) {
		t.Fatalf("budget %d, want 10 s at 4 MiB per second", m.budget)
	}
}

// TestStoresSkipAbove70Percent checks rule 2: no store above 70% of
// maxmemory, and readings every 1 s above 50%.
func TestStoresSkipAbove70Percent(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{info: memInfo(7_100, 10_000, noEviction)}})
	f.ready()
	f.readingOf(7_100, 0)
	if f.d.AdmitStoreBytes(cacheKey(), 0) {
		t.Fatal("a store was admitted above 70% of maxmemory")
	}
	if got := f.nextReading(); got != time.Second {
		t.Fatalf("next reading after %v above 50%%, want 1s", got)
	}
}

// maxReadingTicks bounds the maintenance ticks nextReading steps through:
// 100 s of fake time, ten slow reading intervals.
const maxReadingTicks = 400

// nextReading steps the fake clock one maintenance tick at a time until
// the next INFO arrives and returns the fake time it took. Each step
// waits until the maintenance goroutine finished its pass and armed its
// next tick, then advances exactly to that tick, so the time measured is
// the reading's interval, never an advance that overtook a pass.
func (f *fixture) nextReading() time.Duration {
	f.t.Helper()
	f.awaitIdle()
	from, infos := f.clk.Now(), f.srv.count("INFO")
	for i := 0; f.srv.count("INFO") == infos; i++ {
		if i == maxReadingTicks {
			f.t.Fatalf("no reading within %d maintenance ticks", maxReadingTicks)
		}
		f.clk.Advance(f.d.opts.Tick)
		f.awaitIdle()
	}
	return f.clk.Now().Sub(from)
}

// TestPollCadence checks that readings come every 10 s at or below 50%
// of maxmemory.
func TestPollCadence(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{info: memInfo(100, 10_000, noEviction)}})
	f.ready()
	f.readingOf(100, 0)
	if got := f.nextReading(); got != 10*time.Second {
		t.Fatalf("next reading after %v at 1%%, want 10s", got)
	}
}

// TestStoresBlockWhileGrowing checks rule 2's growth guard: a shard that
// grew by more than 10% of maxmemory between readings admits no store
// until its growth falls under 2%.
func TestStoresBlockWhileGrowing(t *testing.T) {
	const maxMem = 10_000_000_000
	f := newFixture(t, fixtureOptions{fake: fakeOptions{info: memInfo(1_000_000_000, maxMem, noEviction)}})
	f.ready()
	f.readingOf(1_000_000_000, 0)
	f.srv.setInfo(memInfo(2_500_000_000, maxMem, noEviction))
	f.readingOf(2_500_000_000, time.Second)
	if m := f.mem(); !m.blocked || f.d.AdmitStoreBytes(cacheKey(), 1) {
		t.Fatal("a store was admitted after 15% growth")
	}
	f.srv.setInfo(memInfo(2_900_000_000, maxMem, noEviction))
	f.readingOf(2_900_000_000, time.Second)
	if !f.mem().blocked {
		t.Fatal("4% growth cleared the block")
	}
	f.srv.setInfo(memInfo(2_950_000_000, maxMem, noEviction))
	f.readingOf(2_950_000_000, time.Second)
	if f.mem().blocked || !f.d.AdmitStoreBytes(cacheKey(), 1) {
		t.Fatal("growth under 2% did not clear the block")
	}
}

// TestMaxmemoryZeroAdmitsNothing checks that a shard without maxmemory
// admits no store, which the driver warns about once.
func TestMaxmemoryZeroAdmitsNothing(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{info: memInfo(100, 0, noEviction)}})
	f.ready()
	f.readingOf(100, 0)
	if f.d.AdmitStoreBytes(cacheKey(), 0) {
		t.Fatal("a store was admitted with maxmemory 0")
	}
	f.srv.setInfo(memInfo(101, 0, noEviction))
	f.readingOf(101, time.Second)
	if got := f.logs.count("state store reports maxmemory 0; cache stores under the memory rules skip"); got != 1 {
		t.Fatalf("%d maxmemory warnings, want 1", got)
	}
}
