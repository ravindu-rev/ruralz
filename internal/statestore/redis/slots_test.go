// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// The slot map of a cluster is replaced while round trips are on their way:
// the first map while the State client connects, another after a failover or
// a resharding (docs/architecture/11-scalability-and-distributed-state.md
// "State client and RZ-STS error codes").

// TestJoinedPrimaryAnswersWithoutADial: a primary that joined the cluster has
// its pipelined connections open and its memory read with the first reading of
// the slot map that names it. rueidis alone would learn of it from the first
// call redirected there, whose caller would wait for the dial, or from its
// own reading of the map up to 10 s later.
func TestJoinedPrimaryAnswersWithoutADial(t *testing.T) {
	f := newFixture(t, fixtureOptions{cluster: 2})
	f.ready()
	joined := newFakeServer(t, f.clk, fakeOptions{cluster: f.cl})
	f.cl.split(joined, f.nodes[1])
	f.steps("the memory reading of the primary that joined", func() bool {
		m := &f.shardFor(joined).mem
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.read
	}, MaintenanceTick, f.d.lim.ShardsRefresh+MaintenanceTick)
	if got, want := joined.warmedUp(), pipelinedConns(f.d.lim.PipelinedPerShard); got != want {
		t.Errorf("%d connections opened before the memory reading, want the %d pipelined ones", got, want)
	}
	joined.setReject(true)
	for n := range 20 {
		c := gcraCall(f.digestOn(0, "joined"+strconv.Itoa(n)), oneLimit())
		if f.consume(c); c.Err != nil || !c.Done {
			t.Fatalf("call %d with new connections refused: Done %v Err %v, want an answer on an open connection", n, c.Done, c.Err)
		}
	}
}

// TestUnknownPrimaryIsSoughtOncePerSecond: while the slot map names a primary
// that the client does not know and the server it takes for the owner of the
// slots does not name either, the maintenance goroutine sends a command for
// one of the slots once per minRefreshGap, and none while the breaker of that
// primary is open.
func TestUnknownPrimaryIsSoughtOncePerSecond(t *testing.T) {
	// The connection of a second seed that answers late closes, and the
	// driver would read the slot map of the servers in place of the test's.
	f := newFixture(t, fixtureOptions{cluster: 2, seeds: 1})
	f.ready()
	f.awaitIdle()
	const unknown = "127.0.0.9:1"
	f.d.publishSlots([]slotRange{
		{first: 0, last: 99, addr: unknown},
		{first: 100, last: keys.Slots/2 - 1, addr: f.nodes[0].addr},
		{first: keys.Slots / 2, last: keys.Slots - 1, addr: f.nodes[1].addr},
	})
	sent := func(ticks int) int {
		before := f.nodes[0].count("EVALSHA")
		for range ticks {
			f.step(MaintenanceTick)
		}
		return f.nodes[0].count("EVALSHA") - before
	}
	perGap := int(minRefreshGap / MaintenanceTick)
	if got := sent(5 * perGap); got != 5 {
		t.Errorf("%d commands in %v, want 5", got, 5*minRefreshGap)
	}
	brk := f.d.shardAt(unknown).brk
	for brk.State() != breaker.Open {
		brk.ConnectFailed()
	}
	if got := sent(perGap - 1); got != 0 {
		t.Errorf("%d commands while the breaker is open, want none", got)
	}
	if got := sent(1); got != 1 {
		t.Errorf("%d commands once the breaker is half-open, want 1", got)
	}
}

// TestEverySlotHasAKey: each slot is that of a number below slotTags, so that
// even a primary of one slot has a key to be found by, and the overflow
// shard, which stands for several servers, has none.
func TestEverySlotHasAKey(t *testing.T) {
	seen := map[uint16]bool{}
	var last int64
	for n := range slotTags {
		if s := keys.SlotString(strconv.Itoa(n)); !seen[s] {
			seen[s], last = true, int64(s)
		}
	}
	if len(seen) != keys.Slots {
		t.Fatalf("the numbers below %d have %d slots, want all %d", slotTags, len(seen), keys.Slots)
	}
	f := newFixture(t, fixtureOptions{cluster: 2})
	f.ready()
	f.awaitIdle()
	const single = "127.0.0.9:1"
	f.d.publishSlots([]slotRange{
		{first: 0, last: last - 1, addr: f.nodes[0].addr},
		{first: last + 1, last: keys.Slots - 1, addr: f.nodes[1].addr},
		{first: last, last: last, addr: single},
	})
	if key, ok := f.d.keyOn(f.d.shardAt(single)); !ok || int64(keys.SlotString(key)) != last {
		t.Errorf("the key of the primary of slot %d is %q, %v, of slot %d", last, key, ok, keys.SlotString(key))
	}
	if key, ok := f.d.keyOn(f.d.newShard("overflow")); ok {
		t.Errorf("the overflow shard has the key %q", key)
	}
}

// slotGauge is a gauge of the calls in flight that runs taken whenever a call
// takes its slot. A round trip takes it after the driver chose the shards of
// its keys and before the driver writes its commands.
type slotGauge struct{ taken func() }

func (g slotGauge) Add(_ emit.Stripe, n int64) {
	if n > 0 {
		g.taken()
	}
}

func (slotGauge) Set(int64) {}

// midTrip runs a step of its choice in the middle of each round trip.
type midTrip struct{ step atomic.Pointer[func()] }

// gate returns an in-flight ceiling that runs the step.
func (m *midTrip) gate() *statestore.InFlight {
	return statestore.NewInFlight(0, &emit.StateMetrics{InFlight: slotGauge{taken: func() {
		if step := m.step.Load(); step != nil {
			(*step)()
		}
	}}})
}

// with runs trips, in the middle of each of which step runs.
func (m *midTrip) with(t *testing.T, step func(), trips func()) {
	t.Helper()
	ran := 0
	counted := func() { ran++; step() }
	m.step.Store(&counted)
	trips()
	m.step.Store(nil)
	if ran == 0 {
		t.Fatal("no round trip took an in-flight slot")
	}
}

// TestSlotMapReplacedDuringARoundTrip: a round trip is answered though the
// slot map it began with is replaced before its commands are written, by the
// first map of a client that connects or by one that gives every slot another
// owner. It returns its in-flight slot like any other.
func TestSlotMapReplacedDuringARoundTrip(t *testing.T) {
	d, v, tok := statestore.DigestOf("k"), statestore.DigestOf("v"), statestore.Token{1}
	k := statestore.CacheKey{URI: d, Partition: statestore.DigestOf("p")}
	vector := statestoretest.Embedding("v", 8)
	store := func() *statestore.Write {
		return &statestore.Write{Kind: statestore.OpCacheSet, Timeout: callTO, Cache: &statestore.CacheStore{
			Key: k, Names: "n", Variant: v, TTL: time.Hour, Entry: []byte("e"), Token: 1, Generation: tok, Create: true,
		}}
	}
	lease := func(mode statestore.LeaseMode) *statestore.Write {
		return &statestore.Write{Kind: statestore.OpCacheSet, Timeout: callTO, Lease: &statestore.CacheLease{
			Key: k, Variant: v, Mode: mode, Token: 9, Generation: tok, Entry: []byte("x"), TTL: time.Hour,
		}}
	}
	plugin := statestore.PluginState{Key: "rzplg:{p}:n", Delta: 3, TTL: time.Hour}
	incr := func() *statestore.Write {
		return &statestore.Write{Kind: statestore.OpPluginIncr, Timeout: callTO, Plugin: plugin}
	}
	applied := func(t *testing.T, ws ...*statestore.Write) {
		t.Helper()
		for _, w := range ws {
			if w.Err != nil || !w.Applied {
				t.Errorf("%s: Err %v, Applied %v", w.Kind, w.Err, w.Applied)
			}
		}
	}
	found := func(t *testing.T, c *statestore.Call) {
		t.Helper()
		if c.Err != nil || !c.Done || !c.Lookup.Found || string(c.Lookup.Entry) != "e" {
			t.Errorf("lookup: Err %v, Done %v, %+v", c.Err, c.Done, c.Lookup)
		}
	}
	type trips struct {
		name string
		// semantic marks a trip of the vector client, which makes none
		// before it has a slot map.
		semantic bool
		run      func(t *testing.T, f *semanticFixture, midway func(func()))
	}
	cases := []trips{
		{"lookup", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			f.write(store())
			c := lookupCall(k, v)
			midway(func() { f.read(c) })
			found(t, c)
		}},
		{"lookup without its token", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			f.write(store())
			c := lookupCall(k, v)
			c.Lookup.SkipToken = true
			midway(func() { f.read(c) })
			found(t, c)
		}},
		{"Plugin read", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			f.write(incr())
			c := &statestore.Call{Kind: statestore.OpPluginGet, Timeout: callTO, Plugin: statestore.PluginState{Key: plugin.Key}}
			midway(func() { f.read(c) })
			if c.Err != nil || !c.Plugin.Found || string(c.Plugin.Value) != "3" {
				t.Errorf("Plugin read: Err %v, %+v", c.Err, c.Plugin)
			}
		}},
		{"batch of reads", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			f.write(store(), incr())
			a, b := lookupCall(k, v), lookupCall(statestore.CacheKey{URI: statestore.DigestOf("other")}, v)
			c := &statestore.Call{Kind: statestore.OpPluginGet, Timeout: callTO, Plugin: statestore.PluginState{Key: plugin.Key}}
			midway(func() { f.read(a, c, b) })
			found(t, a)
			if b.Err != nil || !b.Done || b.Lookup.Found || c.Err != nil || !c.Plugin.Found {
				t.Errorf("the others: %v %+v, %v %+v", b.Err, b.Lookup, c.Err, c.Plugin)
			}
		}},
		{"limit", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			c := gcraCall(d, oneLimit())
			midway(func() { f.consume(c) })
			if c.Err != nil || !c.Done || !c.GCRA.Allowed {
				t.Errorf("limit: Err %v, Done %v, %+v", c.Err, c.Done, c.GCRA)
			}
		}},
		{"refund", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			q := quotaCall(time.Hour, 5, d)
			f.consume(q)
			w := &statestore.Write{Kind: statestore.OpRefund, Timeout: callTO, Refund: statestore.Refund{
				Name: "q", Window: time.Hour, WindowStart: q.Quota.WindowStart, Digest: d,
			}}
			midway(func() { f.write(w) })
			applied(t, w)
		}},
		{"settlement", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			c := budgetCall(1, 10, d)
			f.consume(c)
			w := settleWrite(c.Budget.Release())
			midway(func() { f.write(w) })
			applied(t, w)
		}},
		{"invalidation", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			w := &statestore.Write{Kind: statestore.OpCacheInvalidate, Timeout: callTO, Invalidate: d, Bump: tok}
			midway(func() { f.write(w) })
			applied(t, w)
		}},
		{"Plugin increment", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			w := incr()
			midway(func() { f.write(w) })
			applied(t, w)
		}},
		{"store", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			w := store()
			midway(func() { f.write(w) })
			applied(t, w)
		}},
		{"lease", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			f.write(store())
			f.clk.Advance(1100 * time.Millisecond) // the store's own lease ends
			take, refresh, end := lease(statestore.LeaseTake), lease(statestore.LeaseRefresh), lease(statestore.LeaseEndStale)
			midway(func() { f.write(take); f.write(refresh); f.write(end) })
			applied(t, take, refresh, end)
		}},
		{"batch of writes", false, func(t *testing.T, f *semanticFixture, midway func(func())) {
			bump := &statestore.Write{Kind: statestore.OpCacheInvalidate, Timeout: callTO, Invalidate: statestore.DigestOf("other"), Bump: tok}
			a, b := store(), incr()
			midway(func() { f.write(a, bump, b) })
			applied(t, a, bump, b)
		}},
		{"Semantic Cache store", true, func(t *testing.T, f *semanticFixture, midway func(func())) {
			f.keep(vector, "before")
			f.clk.Advance(time.Millisecond)
			w := f.store(vector, "after")
			midway(func() { f.write(w) })
			applied(t, w)
		}},
		{"Semantic Cache lookup", true, func(t *testing.T, f *semanticFixture, midway func(func())) {
			f.keep(vector, "kept")
			c := f.lookup(vector, 0.99)
			midway(func() { f.read(c) })
			if c.Err != nil || !c.Semantic.Found || string(c.Semantic.Entry.Completion) != "kept" {
				t.Errorf("lookup: Err %v, %+v", c.Err, c.Semantic)
			}
		}},
	}
	for _, tc := range cases {
		for _, m := range []struct {
			name  string
			first bool
		}{{"the first map", true}, {"another owner", false}} {
			if tc.semantic && m.first {
				continue
			}
			t.Run(tc.name+"/"+m.name, func(t *testing.T) {
				mid := &midTrip{}
				gate := mid.gate()
				f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}, cluster: 2, gate: gate})
				client := f.d
				if tc.semantic {
					client = f.d.semantic.Load()
				}
				tc.run(t, f, func(trip func()) {
					t.Helper()
					known, n := client.slots.Load(), 0
					replace := func() {
						// Each map names a primary that no map named before.
						n++
						client.publishSlots([]slotRange{{first: 0, last: keys.Slots - 1, addr: "127.0.0.1:" + strconv.Itoa(n)}})
					}
					if m.first {
						client.slots.Store(nil)
						replace = func() { client.slots.Store(known) }
					}
					mid.with(t, replace, trip)
					client.slots.Store(known)
				})
				if n := gate.Len(); n != 0 {
					t.Errorf("%d in-flight slots are still taken", n)
				}
			})
		}
	}
}

// TestSlotMapReplacedKeepsTheCharge: the breaker of the shard that a failed
// command went to counts the failure, and that of the round trip's other
// shard does not, though a new slot map exchanges the two before the commands
// are written.
func TestSlotMapReplacedKeepsTheCharge(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  string
		// trip runs a round trip to both primaries and returns the error of
		// what went to the first.
		trip func(f *fixture) *statestore.Error
	}{
		{"lookup", "GET", func(f *fixture) *statestore.Error {
			c := lookupCall(f.splitKey(1), statestore.DigestOf("v"))
			f.read(c)
			return c.Err
		}},
		{"batch of writes", "EVALSHA", func(f *fixture) *statestore.Error {
			a := &statestore.Write{Kind: statestore.OpCacheInvalidate, Timeout: callTO, Invalidate: f.digestOn(0, "a")}
			b := &statestore.Write{Kind: statestore.OpCacheInvalidate, Timeout: callTO, Invalidate: f.digestOn(1, "b")}
			f.write(a, b)
			if b.Err != nil {
				f.t.Errorf("the write to the healthy primary: %v", b.Err)
			}
			return a.Err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mid := &midTrip{}
			f := newFixture(t, fixtureOptions{cluster: 2, gate: mid.gate()})
			f.ready()
			known := f.d.slots.Load()
			failing := known.shards[known.owner[keys.DigestSlot(f.digestOn(0, "x"))]]
			healthy := known.shards[known.owner[keys.DigestSlot(f.digestOn(1, "x"))]]
			exchanged := &slotMap{owner: known.owner, shards: []*shard{known.shards[0], known.shards[2], known.shards[1]}, full: true, at: known.at}
			f.nodes[0].inject(&fault{cmd: tc.cmd, err: "ERR injected"})
			for i := range 20 {
				mid.with(t, func() { f.d.slots.Store(exchanged) }, func() {
					if err := tc.trip(f); err != statestore.ErrFailed {
						t.Fatalf("round trip %d: Err %v, want RZ-STS-002", i, err)
					}
				})
				f.d.slots.Store(known)
			}
			if failing.brk.State() != breaker.Open || healthy.brk.State() != breaker.Closed {
				t.Errorf("breakers of the failing and the healthy primary: %v and %v, want open and closed", failing.brk.State(), healthy.brk.State())
			}
		})
	}
}
