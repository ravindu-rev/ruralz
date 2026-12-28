// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"strconv"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// digestOn returns a digest whose tag hashes into the slots of node i.
func (f *fixture) digestOn(i int, salt string) statestore.Digest {
	f.t.Helper()
	r := f.cl.ranges[i]
	for n := 0; n < 1_000_000; n++ {
		d := statestore.DigestOf(salt + strconv.Itoa(n))
		if s := int(keys.DigestSlot(d)); s >= r.first && s <= r.last {
			return d
		}
	}
	f.t.Fatal("no digest for the node")
	return statestore.Digest{}
}

// TestClusterRoutesBySlot checks the cluster topology: calls go to the
// primary owning their slot, each primary loads the library on connect,
// and the driver's slot map names one shard per primary.
func TestClusterRoutesBySlot(t *testing.T) {
	f := newFixture(t, fixtureOptions{cluster: 2})
	f.ready()
	for i, n := range f.nodes {
		before := n.count("EVALSHA")
		c := gcraCall(f.digestOn(i, "route"), oneLimit())
		if f.consume(c); c.Err != nil || !c.Done {
			t.Fatalf("call to node %d: Done %v Err %v", i, c.Done, c.Err)
		}
		if n.count("EVALSHA") != before+1 {
			t.Fatalf("node %d did not run its slot's script", i)
		}
		if n.count("SCRIPT LOAD") == 0 {
			t.Fatalf("node %d never loaded the library", i)
		}
	}
	m := f.d.slots.Load()
	if m == nil || !m.full || len(m.shards) != 3 {
		t.Fatalf("slot map %+v, want both primaries and every slot mapped", m)
	}
	var buf [8]*shard
	if got := f.d.active(buf[:0]); len(got) != 2 {
		t.Fatalf("%d active shards, want the 2 primaries", len(got))
	}
}

// TestClusterBreakerPerShard checks that breakers are per shard: one
// primary failing opens its breaker only, and the other keeps serving.
func TestClusterBreakerPerShard(t *testing.T) {
	f := newFixture(t, fixtureOptions{cluster: 2})
	f.ready()
	f.nodes[0].inject(&fault{cmd: "EVALSHA", err: "ERR injected"})
	for i := range 20 {
		c := gcraCall(f.digestOn(0, "bad"+strconv.Itoa(i)), oneLimit())
		f.consume(c)
	}
	bad := f.d.shardOfSlot(keys.DigestSlot(f.digestOn(0, "x")))
	good := f.d.shardOfSlot(keys.DigestSlot(f.digestOn(1, "x")))
	if bad.brk.State() != breaker.Open || good.brk.State() != breaker.Closed {
		t.Fatalf("breakers %v and %v, want open and closed", bad.brk.State(), good.brk.State())
	}
	c := gcraCall(f.digestOn(1, "ok"), oneLimit())
	if f.consume(c); c.Err != nil {
		t.Fatalf("call to the healthy primary: Err %v", c.Err)
	}
	c = gcraCall(f.digestOn(0, "skip"), oneLimit())
	if f.consume(c); c.Err != statestore.ErrBreakerOpen {
		t.Fatalf("call to the failing primary: Err %v, want RZ-STS-003", c.Err)
	}
	if !f.d.Status().BreakerNotClosed {
		t.Fatal("Status does not report the open shard breaker")
	}
}

// TestClusterFollowsMovedAndRefreshes checks resharding: after every slot
// moves to the second primary, a call to a moved slot follows MOVED and
// succeeds, and the driver's slot map follows within the 10 s refresh.
func TestClusterFollowsMovedAndRefreshes(t *testing.T) {
	f := newFixture(t, fixtureOptions{cluster: 2})
	f.ready()
	d := f.digestOn(0, "moved")
	f.cl.mu.Lock()
	f.cl.ranges = []fakeRange{{first: 0, last: keys.Slots - 1, srv: f.nodes[1]}}
	f.cl.mu.Unlock()
	before := f.nodes[1].count("EVALSHA")
	c := gcraCall(d, oneLimit())
	if f.consume(c); c.Err != nil || !c.Done {
		t.Fatalf("call to a moved slot: Done %v Err %v", c.Done, c.Err)
	}
	if f.nodes[1].count("EVALSHA") <= before {
		t.Fatal("the call did not reach the slot's new owner")
	}
	want := f.d.shardAt(f.nodes[1].addr)
	f.advanceWhile("the slot map refresh", func() bool { return f.d.shardOfSlot(keys.DigestSlot(d)) == want }, time.Second)
}

// TestClusterReadAcrossShards checks a lookup whose generation key and
// partition live on different primaries: one Read, each command at its
// owner.
func TestClusterReadAcrossShards(t *testing.T) {
	f := newFixture(t, fixtureOptions{cluster: 2})
	f.ready()
	var k statestore.CacheKey
	found := false
	for i := 0; i < 100_000 && !found; i++ {
		k = statestore.CacheKey{URI: statestore.DigestOf("u" + strconv.Itoa(i)), Partition: statestore.DigestOf("p")}
		found = f.cl.owner(int(keys.DigestSlot(k.URI))) == f.nodes[0] && f.cl.owner(int(keys.PartitionSlot(k))) == f.nodes[1]
	}
	if !found {
		t.Fatal("no key split across the primaries")
	}
	l := lookupCall(k, statestore.DigestOf("v"))
	f.read(l)
	if l.Err != nil || !l.Done {
		t.Fatalf("lookup: Done %v Err %v", l.Done, l.Err)
	}
	if f.nodes[0].count("GET") != 1 || f.nodes[1].count("HMGET") != 1 {
		t.Fatalf("GET at node 0: %d, HMGET at node 1: %d; want 1 and 1", f.nodes[0].count("GET"), f.nodes[1].count("HMGET"))
	}
}

// TestClusterSeedNotCluster checks that a cluster topology never falls
// back to a single client: a seed answering as a standalone server
// publishes no client, so calls wait for one and time out.
func TestClusterSeedNotCluster(t *testing.T) {
	f := newFixture(t, fixtureOptions{topology: statestore.TopologyCluster})
	waitFor(t, "the refused seed", func() bool {
		return f.logs.count("state store cluster seed answered as a standalone server; retrying") == 1
	})
	select {
	case <-f.d.ready:
		t.Fatal("a standalone server became a cluster client")
	default:
	}
	c := gcraCall(statestore.DigestOf("k"), oneLimit())
	f.advanceUntil(background(func() { f.consume(c) }), 10*time.Millisecond)
	if c.Err != statestore.ErrTimeout {
		t.Fatalf("call without a cluster client: Err %v, want RZ-STS-001", c.Err)
	}
}

// TestClusterUnmappedBreaker checks the unmapped shard: with every seed
// unreachable, calls wait for the client and its connect failures open
// the unmapped breaker, which Status reports and calls then skip.
func TestClusterUnmappedBreaker(t *testing.T) {
	f := newFixture(t, fixtureOptions{cluster: 2, fake: fakeOptions{reject: true}})
	f.advanceWhile("the unmapped breaker to open", func() bool { return f.d.unmapped.brk.State() == breaker.Open }, 300*time.Millisecond)
	if !f.d.Status().BreakerNotClosed {
		t.Fatal("Status does not report the unmapped breaker")
	}
	c := gcraCall(statestore.DigestOf("k"), oneLimit())
	if f.consume(c); c.Err != statestore.ErrBreakerOpen {
		t.Fatalf("call with the unmapped breaker open: Err %v, want RZ-STS-003", c.Err)
	}
	for _, n := range f.nodes {
		n.setReject(false)
	}
	f.advanceWhile("the client", func() bool {
		select {
		case <-f.d.ready:
			return f.d.slots.Load() != nil && f.d.slots.Load().full
		default:
			return false
		}
	}, 300*time.Millisecond)
	// The client's creation attempts spent this second's 4 dials per
	// shard; the second pipelined connection dials in the next.
	f.clk.Advance(time.Second)
	c = gcraCall(f.digestOn(1, "after"), oneLimit())
	if f.consume(c); c.Err != nil {
		t.Fatalf("call once the cluster answers: Err %v", c.Err)
	}
}

// semanticOn returns the fixture with a principal whose entries primary i
// of the cluster holds.
func (f *semanticFixture) semanticOn(i int) *semanticFixture {
	k := f.key
	k.Principal = f.digestOn(i, "principal")
	return &semanticFixture{fixture: f.fixture, key: k}
}

// split gives the slots of the cluster to its primaries in even parts.
func (c *fakeCluster) split(primaries ...*fakeServer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ranges = nil
	for i, s := range primaries {
		n := len(primaries)
		c.ranges = append(c.ranges, fakeRange{first: i * keys.Slots / n, last: (i+1)*keys.Slots/n - 1, srv: s})
	}
}

// TestClusterSemantic: every principal's Semantic Cache is on the primary
// that owns its hash tag, whose lanes its lookups take, and every primary
// serves its own.
func TestClusterSemantic(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}, cluster: 3})
		v := statestoretest.Embedding("v", 8)
		for i := range f.nodes {
			f.semanticOn(i).keep(v, "of "+strconv.Itoa(i))
		}
		for i, n := range f.nodes {
			s := f.semanticOn(i)
			if l := s.look(v, 0.99); string(l.Entry.Completion) != "of "+strconv.Itoa(i) {
				t.Errorf("the principal of primary %d finds %q", i, l.Entry.Completion)
			}
			for j, other := range f.nodes {
				if held := len(other.keysLike(s.partitionKey())) > 0; held != (i == j) {
					t.Errorf("primary %d holds the partition of primary %d: %v", j, i, held)
				}
			}
			if n.count("CROSSSLOT") != 0 {
				t.Errorf("primary %d met keys of several slots", i)
			}
		}
		if st := f.d.Status(); st.SemanticSearch != statestore.Yes {
			t.Errorf("Status: vector search %v", st.SemanticSearch)
		}
	})
}

// TestClusterSemanticPerShard: a primary without vector search, or one whose
// searches fail, takes the Semantic Cache of its own principals only.
// Status then reports none, since a snapshot needs it on every shard.
func TestClusterSemanticPerShard(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}, cluster: 3})
		v := statestoretest.Embedding("v", 8)
		for i := range f.nodes {
			f.semanticOn(i).keep(v, "x")
		}
		f.nodes[1].setIdentity(redisIdentity("7.4.0"))
		f.moving("RZ-STS-005 of the primary without vector search", func() bool {
			c := f.semanticOn(1).lookup(v, 0)
			c.Timeout = time.Minute
			f.read(c)
			return c.Err == statestore.ErrUnsupported
		})
		if st := f.d.Status(); st.SemanticSearch != statestore.No {
			t.Errorf("Status: vector search %v with a primary that has none", st.SemanticSearch)
		}
		f.nodes[2].inject(&fault{cmd: searchOf(id), err: "ERR injected"})
		s := f.semanticOn(2)
		brk := f.d.semantic.Load().shardOfSlot(keys.DigestSlot(s.key.Principal)).brk
		for i := 0; brk.State() != breaker.Open; i++ {
			if i > 40 {
				t.Fatal("the breaker did not open")
			}
			c := s.lookup(v, 0)
			c.Timeout = time.Minute
			f.read(c)
		}
		skipped := s.lookup(v, 0)
		if f.read(skipped); skipped.Err != statestore.ErrBreakerOpen {
			t.Errorf("lookup on the failing primary: %v, want RZ-STS-003", skipped.Err)
		}
		if l := f.semanticOn(0).look(v, 0.99); !l.Found {
			t.Error("the healthy primary lost its hits")
		}
	})
}

// TestClusterSemanticFollowsSlots: once slots move to another primary, one
// that joined later among them, its lanes and its index are there and the
// lookups of those principals go to it. Vector Sets answer MOVED, which
// reads the slot map at once and is no failure of the shard; a search of
// valkey-search names no key and misses until the next reading of the map.
func TestClusterSemanticFollowsSlots(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}, cluster: 2})
		v := statestoretest.Embedding("v", 8)
		s := f.semanticOn(0)
		s.keep(v, "before")
		f.allLanes()
		if !id.vsim {
			f.advanceWhile("the registry", func() bool {
				_, ok := f.cl.owner(int(keys.SlotString(keys.SemanticIndexes))).registered(f.key.Index)
				return ok
			}, time.Second)
		}
		sem := f.d.semantic.Load()
		from := sem.shardOfSlot(keys.DigestSlot(s.key.Principal))
		joined := newFakeServer(t, f.clk, fakeOptions{identity: id, cluster: f.cl})
		f.cl.split(joined, f.nodes[1])

		c := s.lookup(v, 0)
		f.read(c)
		if id.vsim && c.Err != statestore.ErrFailed || !id.vsim && c.Err != nil {
			t.Errorf("the first lookup after the move: %v", c.Err)
		}
		if n := f.m.call(emit.StateOpSemanticGet, statestore.ResultError); id.vsim && n != 1 {
			t.Errorf("%d failed lookups, want the one that met MOVED", n)
		}
		// No command of the driver has been redirected to the new primary: a
		// search is not, and a store would be the first.
		within := sem.lim.ShardsRefresh
		if id.vsim {
			within = minRefreshGap
		}
		f.steps("a lane on the new primary", func() bool { return sem.shardAt(joined.addr).vec.open() > 0 },
			MaintenanceTick, within+2*MaintenanceTick)
		s.keep(v, "after")
		if l := s.look(v, 0.99); string(l.Entry.Completion) != "after" {
			t.Errorf("the lookup after the move finds %q", l.Entry.Completion)
		}
		if len(joined.keysLike(s.partitionKey())) == 0 || joined.count(searchOf(id)) < 2 {
			t.Error("the new primary holds no entry or answered no lookup")
		}
		if from.brk.State() != breaker.Closed {
			t.Error("slots that moved opened the breaker of the primary they left")
		}
		if !id.vsim {
			if _, ok := joined.index(indexName(f.key.Index)); !ok {
				t.Error("the new primary has no index")
			}
		}
	})
}
