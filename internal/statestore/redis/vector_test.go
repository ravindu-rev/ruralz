// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/breaker"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// searchOf returns the command of a lookup on a server of identity id.
func searchOf(id fakeIdentity) string {
	if id.vsim {
		return "VSIM"
	}
	return "FT.SEARCH"
}

// storeOf returns the operation of a store on a server of identity id.
func storeOf(id fakeIdentity) string {
	if id.vsim {
		return "EVALSHA " + opVectorSet
	}
	return "EVALSHA " + opSearchHash
}

// vectorsOf returns what the vector client knows of its first shard.
func (f *fixture) vectorsOf() *vectors {
	f.t.Helper()
	d := f.d.semantic.Load()
	if d == nil {
		f.t.Fatal("no vector client")
	}
	return d.shardOfSlot(0).vec
}

// openLanes returns how many lanes are open on the vector client's first
// shard.
func (f *fixture) openLanes() int {
	f.t.Helper()
	return f.vectorsOf().open()
}

// allLanes waits, while time passes, until every lane of the shard is open
// and free. From then on no new connection asks the server what it is with
// the command of a lookup.
func (f *fixture) allLanes() {
	f.t.Helper()
	want := f.d.lanes()
	f.advanceWhile("every lane", func() bool { return f.openLanes() == want && len(f.vectorsOf().free) == want }, time.Second)
}

// holdUpkeep keeps an upkeep pass of the vector client's first shard from
// running until the test calls what it returns, which starts one.
func (f *fixture) holdUpkeep() (release func()) {
	f.t.Helper()
	d, v := f.d.semantic.Load(), f.vectorsOf()
	waitFor(f.t, "the upkeep pass that runs", func() bool { return v.passes.CompareAndSwap(0, 1) })
	return func() {
		v.passes.Store(0)
		d.kick()
	}
}

// awaitLanesGone waits, while the test holds the upkeep and no lookup runs,
// until the driver sees that every lane ended and has open connections left.
func (f *fixture) awaitLanesGone(open int) {
	f.t.Helper()
	d, v := f.d.semantic.Load(), f.vectorsOf()
	waitFor(f.t, "the lanes to end", func() bool {
		for range len(v.free) {
			ln := <-v.free
			v.free <- ln
			if !ln.ended() {
				return false
			}
		}
		return d.conns.len() == open
	})
}

// TestSemanticConnectionsAreTheirOwn: no connection that carries a limit
// script, a Response Cache read or any other command of the State client
// carries a search or a store of the Semantic Cache, and a lookup is one
// search with a TIME behind it, never a script.
func TestSemanticConnectionsAreTheirOwn(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v, d := statestoretest.Embedding("v", 8), statestore.DigestOf("k")
		f.keep(v, "x")
		f.allLanes()
		search, evals, times := f.srv.count(searchOf(id)), f.srv.count("EVALSHA"), f.srv.count("TIME")
		if l := f.look(v, 0.9); !l.Found {
			t.Fatal("no hit")
		}
		if got := f.srv.count(searchOf(id)) - search; got != 1 {
			t.Errorf("a lookup sent %d searches, want one", got)
		}
		if f.srv.count("EVALSHA") != evals {
			t.Error("a lookup ran a script")
		}
		if got := f.srv.count("TIME") - times; got != 1 {
			t.Errorf("a lookup read the server's clock %d times, want once", got)
		}
		f.consume(gcraCall(d, oneLimit()))
		f.consume(quotaCall(time.Hour, 5, d))
		f.read(lookupCall(statestore.CacheKey{URI: d, Partition: d}, d))
		f.write(&statestore.Write{Kind: statestore.OpCacheInvalidate, Timeout: callTO, Invalidate: d})
		semantic := func(op string) bool { return op == storeOf(id) || op == searchOf(id) || op == "FT.CREATE" }
		other := func(op string) bool {
			return op == "GET" || op == "HMGET" || strings.HasPrefix(op, "EVALSHA") && op != storeOf(id)
		}
		searched, others := 0, 0
		for i, ops := range f.srv.carriedBy() {
			if slices.ContainsFunc(ops, other) {
				others++
				if slices.ContainsFunc(ops, semantic) {
					t.Errorf("connection %d carried %q", i, ops)
				}
			}
			if n := len(ops); n > 1 && ops[n-2] == searchOf(id) && ops[n-1] == "TIME" {
				searched++
				if slices.Contains(ops, storeOf(id)) {
					t.Errorf("connection %d carried searches and stores: %q", i, ops)
				}
			}
		}
		if searched == 0 || others == 0 {
			t.Errorf("%d connections carried lookups, %d the calls of the State client", searched, others)
		}
	})
}

// TestLateSeedsAreNotTheStores: the vector client does not take the
// connection to a seed that answers after another one for the one its stores
// use. That one opens before the lanes spend the dials of the second, so a
// store succeeds on every primary while the clock stands still.
func TestLateSeedsAreNotTheStores(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		var seeds *lateSeeds
		f := newFixture(t, fixtureOptions{
			fake: fakeOptions{identity: id}, cluster: 3,
			setupCluster: func(primaries []*fakeServer) { seeds = holdSeeds(t, primaries) },
		})
		seeds.answerFirst()
		f.ready()
		f.awaitIdle()
		seeds.answerLate()
		waitFor(t, "the State client's late connections to close", func() bool { return f.dropped.Load() == int64(len(f.nodes)-1) })

		seeds = holdSeeds(t, f.nodes)
		x := semanticIndex("assistant", 8)
		f.d.SetSemantic(useOf(x))
		seeds.answerFirst()
		d, dials := f.d.semantic.Load(), statestore.DefaultLimits().ConnectsPerSecond
		hold := func(late int) func() bool {
			return func() bool {
				for i, s := range f.nodes {
					want := dials
					if i > 0 {
						want += late - 1
					}
					if d.conns.countOf(d.shardAt(s.addr)) != want {
						return false
					}
				}
				return true
			}
		}
		waitFor(t, "every primary to be dialed as often as a second allows", hold(1))
		seeds.answerLate()
		waitFor(t, "the vector client's late connections to close", hold(0))
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: x, Partition: statestore.DigestOf("partition")}}
		for i := range f.nodes {
			s.semanticOn(i).keep(statestoretest.Embedding("v", 8), "of "+strconv.Itoa(i))
		}
	})
}

// TestLookupCommand checks the search of each engine word by word: the key
// or index of the partition alone, one result with its time and its payload,
// nothing stored before the oldest time that counts, the effort of the walk
// bounded, the caller's timeout for valkey-search, its vector only for a
// Node with a MAC key, and one shard searched of a cluster.
func TestLookupCommand(t *testing.T) {
	const dims = 8
	v := statestoretest.Embedding("v", dims)
	unit := string(unitVector(v))
	for _, tc := range []struct {
		name    string
		o       fixtureOptions
		least   float64
		timeout time.Duration
		want    func(k *statestore.SemanticKey, since string) []string
	}{
		{"vector sets", fixtureOptions{fake: fakeOptions{identity: vectorSets()}}, 0.75, callTO, func(k *statestore.SemanticKey, since string) []string {
			return []string{
				"VSIM", string(keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, k.Partition)), "FP32", unit,
				"WITHSCORES", "WITHATTRIBS", "COUNT", "1", "EF", "100", "FILTER", ".t >= " + since, "FILTER-EF", "200", "EPSILON", "0.12501",
			}
		}},
		{"vector sets, any similarity", fixtureOptions{fake: fakeOptions{identity: vectorSets()}, mac: macKey()}, 0, callTO, func(k *statestore.SemanticKey, since string) []string {
			return []string{
				"VSIM", string(keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, k.Partition)), "FP32", unit,
				"WITHSCORES", "WITHATTRIBS", "COUNT", "1", "EF", "100", "FILTER", ".t >= " + since, "FILTER-EF", "200",
			}
		}},
		{"valkey-search", fixtureOptions{fake: fakeOptions{identity: valkeySearch()}}, 0.75, callTO, func(k *statestore.SemanticKey, since string) []string {
			return []string{
				"FT.SEARCH", string(keys.AppendSemanticIndex(nil, k.Index.ID())),
				"@p:{" + string(keys.AppendSemanticTag(nil, k.Principal, k.Partition)) + "} @t:[" + since + " +inf]=>[KNN 1 @v $q AS d]",
				"PARAMS", "2", "q", unit, "LIMIT", "0", "1", "DIALECT", "2", "TIMEOUT", "50", "RETURN", "3", "d", "t", "e",
			}
		}},
		{"valkey-search with a MAC key", fixtureOptions{fake: fakeOptions{identity: valkeySearch()}, mac: macKey()}, 0, time.Hour, func(k *statestore.SemanticKey, since string) []string {
			return []string{
				"FT.SEARCH", string(keys.AppendSemanticIndex(nil, k.Index.ID())),
				"@p:{" + string(keys.AppendSemanticTag(nil, k.Principal, k.Partition)) + "} @t:[" + since + " +inf]=>[KNN 1 @v $q AS d]",
				"PARAMS", "2", "q", unit, "LIMIT", "0", "1", "DIALECT", "2", "TIMEOUT", "60000", "RETURN", "4", "d", "t", "e", "v",
			}
		}},
		{"a cluster of valkey-search", fixtureOptions{fake: fakeOptions{identity: valkeySearch()}, cluster: 1}, 0, time.Microsecond, func(k *statestore.SemanticKey, since string) []string {
			return []string{
				"FT.SEARCH", string(keys.AppendSemanticIndex(nil, k.Index.ID())),
				"@p:{" + string(keys.AppendSemanticTag(nil, k.Principal, k.Partition)) + "} @t:[" + since + " +inf]=>[KNN 1 @v $q AS d]",
				"PARAMS", "2", "q", unit, "LIMIT", "0", "1", "DIALECT", "2", "TIMEOUT", "1", "RETURN", "3", "d", "t", "e", "LOCALONLY",
			}
		}},
		{"a cluster of vector sets", fixtureOptions{fake: fakeOptions{identity: vectorSets()}, cluster: 1}, 0, callTO, func(k *statestore.SemanticKey, since string) []string {
			return []string{
				"VSIM", string(keys.AppendSemanticPartition(nil, k.Index.ID(), k.Principal, k.Partition)), "FP32", unit,
				"WITHSCORES", "WITHATTRIBS", "COUNT", "1", "EF", "100", "FILTER", ".t >= " + since, "FILTER-EF", "200",
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSemantic(t, dims, tc.o)
			f.allLanes()
			f.look(v, 1) // reads the server's clock while no time passes
			c := f.lookup(v, tc.least)
			c.Timeout = tc.timeout
			f.read(c)
			if c.Err != nil {
				t.Fatal(c.Err)
			}
			want := tc.want(&f.key, strconv.FormatInt(f.clk.Now().Add(-time.Hour).UnixMilli(), 10))
			if got := f.srv.lastArgs(want[0]); !slices.Equal(got, want) {
				t.Errorf("sent\n%q\nwant\n%q", got, want)
			}
		})
	}
}

// TestSinceFollowsTheServer: the oldest time that counts moves on with the
// server's clock between two readings of it, and with the lifetime that the
// lookup asks for.
func TestSinceFollowsTheServer(t *testing.T) {
	f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
	v := statestoretest.Embedding("v", 8)
	f.allLanes()
	f.look(v, 0) // reads the server's clock while no time passes
	f.clk.Advance(700 * time.Millisecond)
	c := f.lookup(v, 0)
	c.Semantic.MaxAge = 90 * time.Second
	f.read(c)
	if c.Err != nil {
		t.Fatal(c.Err)
	}
	want := ".t >= " + strconv.FormatInt(f.clk.Now().Add(-90*time.Second).UnixMilli(), 10)
	if got := f.srv.lastArgs("VSIM"); !slices.Contains(got, want) {
		t.Errorf("sent %q, want the filter %q", got, want)
	}
}

// TestStuckSearchDelaysNothing: with every place of a shard taken by
// searches that do not end, limit calls, Response Cache lookups and stores
// of the Semantic Cache answer while the clock stands still, and a lookup
// that finds no place bypasses the cache at once.
func TestStuckSearchDelaysNothing(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v, d := statestoretest.Embedding("v", 8), statestore.DigestOf("k")
		f.keep(v, "x")
		f.allLanes()
		places := f.d.lanes()
		if places != 7 {
			t.Fatalf("%d places per shard, want the 8 dedicated connections but the one for stores", places)
		}
		before := f.srv.count(searchOf(id))
		stuck := f.srv.inject(&fault{cmd: searchOf(id), hold: make(chan struct{})})
		held := make([]*statestore.Call, places)
		done := make([]<-chan struct{}, places)
		for i := range held {
			held[i] = f.lookup(v, 0.9)
			done[i] = background(func() { f.read(held[i]) })
		}
		waitFor(t, "every place to be taken", func() bool { return f.srv.count(searchOf(id))-before == places })

		over := f.lookup(v, 0.9)
		f.read(over)
		if over.Err != statestore.ErrNotAttempted || !over.Semantic.Capped || over.Elapsed != 0 {
			t.Errorf("a lookup beyond the places: Err %v, Capped %v after %v; want RZ-STS-004 at once", over.Err, over.Semantic.Capped, over.Elapsed)
		}
		gcra, quota := gcraCall(d, oneLimit()), quotaCall(time.Hour, 5, d)
		cached := lookupCall(statestore.CacheKey{URI: d, Partition: d}, d)
		f.consume(gcra)
		f.consume(quota)
		f.read(cached)
		w := f.store(statestoretest.Embedding("w", 8), "y")
		f.write(w)
		for name, err := range map[string]*statestore.Error{"rate limit": gcra.Err, "quota": quota.Err, "Response Cache": cached.Err, "store": w.Err} {
			if err != nil {
				t.Errorf("%s beside stuck searches: %v", name, err)
			}
		}
		if f.srv.count(searchOf(id))-before != places {
			t.Error("the lookup beyond the places reached the server")
		}

		close(stuck.hold)
		for i := range done {
			<-done[i]
			if held[i].Err != nil || !held[i].Semantic.Found || held[i].Semantic.Capped {
				t.Errorf("lookup %d after its search ended: Err %v, Found %v", i, held[i].Err, held[i].Semantic.Found)
			}
		}
		waitFor(t, "every slot in flight to come back", func() bool { return f.gate.Len() == 0 })
		f.srv.clearFaults()
		if again := f.look(v, 0.9); !again.Found {
			t.Error("no hit once the places are free")
		}
	})
}

// TestLookupTimeoutReplacesTheLane: a caller waits for a search at most its
// timeout (RZ-STS-001, a failure of the shard); the search keeps its slot in
// flight and its lane until the client's own bound, and the connection, on
// which a late reply would answer the next lookup, is replaced.
func TestLookupTimeoutReplacesTheLane(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v := statestoretest.Embedding("v", 8)
		f.keep(v, "x")
		f.allLanes()
		conns, before := f.srv.connections(), f.srv.count(searchOf(id))
		f.srv.inject(&fault{cmd: searchOf(id), hold: make(chan struct{}), times: 1})
		c := f.lookup(v, 0.9)
		done := background(func() { f.read(c) })
		waitFor(t, "the search to be sent", func() bool { return f.srv.count(searchOf(id)) > before })
		f.advanceUntil(done, 10*time.Millisecond)
		if c.Err != statestore.ErrTimeout || c.Done || c.Elapsed != callTO || !empty(c.Semantic) || c.Semantic.Capped {
			t.Fatalf("held search: Done %v, Err %v after %v, want RZ-STS-001 after %v", c.Done, c.Err, c.Elapsed, callTO)
		}
		if f.m.call(emit.StateOpSemanticGet, statestore.ResultTimeout) != 1 {
			t.Error("the timeout is not counted")
		}
		if f.gate.Len() != 1 || f.openLanes() != f.d.lanes() {
			t.Errorf("%d in flight on %d lanes after the caller left, want the search to keep its slot and its lane", f.gate.Len(), f.openLanes())
		}
		f.clk.Advance(statestore.DefaultLimits().SemanticTimeout)
		waitFor(t, "the client to give the search up", func() bool { return f.gate.Len() == 0 })
		f.srv.clearFaults()
		f.advanceWhile("a connection in its place", func() bool {
			return f.srv.connections() == conns+1 && f.openLanes() == f.d.lanes() && len(f.vectorsOf().free) == f.d.lanes()
		}, time.Second)
		if again := f.look(v, 0.9); !again.Found || string(again.Entry.Completion) != "x" {
			t.Errorf("the next lookup: %+v", *again)
		}
	})
}

// TestRoundTripsOfTheRequest checks how much time the clock of a request is
// told of, for each kind of round trip: up to the reply however late it comes,
// and up to the timeout when none comes before it
// (docs/architecture/10-observability.md "Gateway-added time").
func TestRoundTripsOfTheRequest(t *testing.T) {
	f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
	v := statestoretest.Embedding("v", 8)
	f.keep(v, "x")
	f.allLanes()
	consume := func(rb *statestore.RequestBudget, c *statestore.Call) {
		f.d.Consume(context.Background(), rb, []*statestore.Call{c})
	}
	read := func(rb *statestore.RequestBudget, c *statestore.Call) {
		f.d.Read(context.Background(), rb, []*statestore.Call{c})
	}
	for _, x := range []struct {
		name, cmd string
		call      func() *statestore.Call
		run       func(rb *statestore.RequestBudget, c *statestore.Call)
	}{
		{"limit", "EVALSHA", func() *statestore.Call { return gcraCall(statestore.DigestOf("k"), oneLimit()) }, consume},
		{"Response Cache", "HMGET", func() *statestore.Call { return lookupCall(cacheKey(), statestore.DigestOf("v")) }, read},
		{"Semantic Cache", "VSIM", func() *statestore.Call { return f.lookup(v, 0.9) }, read},
	} {
		for _, late := range []time.Duration{3 * time.Millisecond, callTO} {
			clock := &statestoretest.Trips{}
			rb := budget()
			rb.Measure(clock)
			hold := f.srv.inject(&fault{cmd: x.cmd, hold: make(chan struct{}), times: 1})
			before, c := f.srv.count(x.cmd), x.call()
			done := background(func() { x.run(rb, c) })
			waitFor(t, "the command to be sent", func() bool { return f.srv.count(x.cmd) > before })
			if late < callTO {
				f.clk.Advance(late)
				close(hold.hold)
				<-done
			} else {
				f.advanceUntil(done, 10*time.Millisecond)
				close(hold.hold)
			}
			if timedOut := c.Err == statestore.ErrTimeout; timedOut != (late == callTO) || c.Elapsed != late {
				t.Fatalf("%s after %v: Err %v, Elapsed %v", x.name, late, c.Err, c.Elapsed)
			}
			if !slices.Equal(clock.Took, []time.Duration{late}) || clock.Open != 0 {
				t.Errorf("%s: marked %v with %d open, want one round trip of %v", x.name, clock.Took, clock.Open, late)
			}
			waitFor(t, "the slot of the call", func() bool { return f.gate.Len() == 0 })
			f.srv.clearFaults()
		}
	}

	// A lookup that gets no lane waited all the same.
	for range f.d.lanes() {
		<-f.vectorsOf().free
	}
	clock := &statestoretest.Trips{}
	rb, c := budget(), f.lookup(v, 0.9)
	rb.Measure(clock)
	f.advanceUntil(background(func() { read(rb, c) }), 10*time.Millisecond)
	if !slices.Equal(clock.Took, []time.Duration{c.Elapsed}) || c.Elapsed != callTO || clock.Open != 0 {
		t.Errorf("without a lane: marked %v with %d open after %v (%v), want the timeout", clock.Took, clock.Open, c.Elapsed, c.Err)
	}
}

// TestUnreadableSearchReplies checks that every reply that is no answer of
// the server's search or clock is RZ-STS-002 with nothing in the lookup.
func TestUnreadableSearchReplies(t *testing.T) {
	const score = ",0.9\r\n"
	name := strings.Repeat("0", 32)
	pair := func(items ...string) string {
		return "%" + strconv.Itoa(len(items)/2) + "\r\n" + strings.Join(items, "")
	}
	sets, search := vectorSets(), valkeySearch()
	for _, tc := range []struct {
		name string
		id   fakeIdentity
		f    fault
	}{
		{"an error", sets, fault{cmd: "VSIM", err: "ERR injected"}},
		{"another dimension", sets, fault{cmd: "VSIM", err: "ERR Vector dimension mismatch - got 8 but set has 9"}},
		{"a number", sets, fault{cmd: "VSIM", raw: integer(1)}},
		{"names without scores", sets, fault{cmd: "VSIM", raw: array(bulk(name))}},
		{"two elements", sets, fault{cmd: "VSIM", raw: pair(bulk(name), array(score, bulk("")), bulk("x"), array(score, bulk("")))}},
		{"a score alone", sets, fault{cmd: "VSIM", raw: pair(bulk(name), score)}},
		{"a score that is no number", sets, fault{cmd: "VSIM", raw: pair(bulk(name), array(bulk("near"), bulk("")))}},
		{"no attributes beside the score", sets, fault{cmd: "VSIM", raw: pair(bulk(name), array(score))}},
		{"a connection that ends", sets, fault{cmd: "VSIM", drop: true}},

		{"an error", search, fault{cmd: "FT.SEARCH", err: "OOM command not allowed when used memory > 'maxmemory'."}},
		{"an empty array", search, fault{cmd: "FT.SEARCH", raw: array()}},
		{"a number alone", search, fault{cmd: "FT.SEARCH", raw: integer(1)}},
		{"a count that is no number", search, fault{cmd: "FT.SEARCH", raw: array(bulk("one"))}},
		{"a negative count", search, fault{cmd: "FT.SEARCH", raw: array(integer(-1))}},
		{"a key that is no text", search, fault{cmd: "FT.SEARCH", raw: array(integer(1), array(), array())}},
		{"fields that are no pairs", search, fault{cmd: "FT.SEARCH", raw: array(integer(1), bulk("k"), integer(1))}},
		{"a connection that ends", search, fault{cmd: "FT.SEARCH", drop: true}},

		{"a clock that fails", sets, fault{cmd: "TIME", err: "ERR injected"}},
		{"a clock without microseconds", search, fault{cmd: "TIME", raw: array(bulk("1790000000"))}},
		{"a clock before 1970", sets, fault{cmd: "TIME", raw: array(bulk("-5"), bulk("0"))}},
		{"a clock past every time", search, fault{cmd: "TIME", raw: array(bulk(strconv.FormatInt(maxTime/1000+1, 10)), bulk("0"))}},
		{"a clock that overflows", sets, fault{cmd: "TIME", raw: array(bulk(strconv.FormatInt(math.MaxInt64, 10)), bulk("0"))}},
	} {
		t.Run(searchOf(tc.id)+"/"+tc.name, func(t *testing.T) {
			f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: tc.id}})
			v := statestoretest.Embedding("v", 8)
			f.keep(v, "x")
			f.allLanes()
			tc.f.times = 1
			f.srv.inject(&tc.f)
			c := f.lookup(v, 0.9)
			f.read(c)
			if c.Err != statestore.ErrFailed || c.Done || !empty(c.Semantic) {
				t.Fatalf("Err %v, Done %v, %+v; want RZ-STS-002 and nothing else", c.Err, c.Done, *c.Semantic)
			}
			if f.m.call(emit.StateOpSemanticGet, statestore.ResultError) != 1 {
				t.Error("the failure is not counted")
			}
			f.moving("the next lookup", func() bool {
				next := f.lookup(v, 0.9)
				next.Timeout = time.Minute
				f.read(next)
				return next.Err == nil && next.Semantic.Found
			})
		})
	}
}

// TestVectorBreakerIsItsOwn: a search that keeps failing opens the breaker
// of the vector client alone. Lookups and stores of the Semantic Cache then
// fail at once (RZ-STS-003), limit calls go on, Status names the breaker,
// and PING probes close it again.
func TestVectorBreakerIsItsOwn(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		v, d := statestoretest.Embedding("v", 8), statestore.DigestOf("k")
		f.look(v, 0)
		f.allLanes()
		f.srv.inject(&fault{cmd: searchOf(id), err: "ERR injected"})
		brk := f.d.semantic.Load().single.brk
		for i := 0; brk.State() != breaker.Open; i++ {
			if i > 40 {
				t.Fatal("the breaker did not open")
			}
			c := f.lookup(v, 0)
			f.read(c)
			if c.Err != statestore.ErrFailed {
				t.Fatalf("lookup %d: %v, want RZ-STS-002", i, c.Err)
			}
		}
		before, evals := f.srv.count(searchOf(id)), f.srv.count("EVALSHA")
		c, w := f.lookup(v, 0), f.store(v, "x")
		f.read(c)
		f.write(w)
		if c.Err != statestore.ErrBreakerOpen || w.Err != statestore.ErrBreakerOpen || c.Semantic.Capped {
			t.Errorf("behind the open breaker: lookup %v, store %v; want RZ-STS-003", c.Err, w.Err)
		}
		if f.srv.count(searchOf(id)) != before || f.srv.count("EVALSHA") != evals {
			t.Error("a skipped call reached the server")
		}
		if f.d.single.brk.State() != breaker.Closed || !f.d.Status().BreakerNotClosed {
			t.Error("the State client's breaker is not closed, or Status does not report the vector client's")
		}
		limit := gcraCall(d, oneLimit())
		if f.consume(limit); limit.Err != nil {
			t.Errorf("limit call beside the open breaker: %v", limit.Err)
		}
		f.srv.clearFaults()
		f.advanceWhile("the breaker to close", func() bool { return brk.State() == breaker.Closed }, 250*time.Millisecond)
		f.look(v, 0)
		if f.d.Status().BreakerNotClosed {
			t.Error("Status reports a breaker that closed")
		}
	})
}

// TestWaitInVain: a lookup that waits for a server which does not answer
// ends with its timeout (RZ-STS-001), and waits that end so open the
// breaker, behind which the next one waits for nothing (RZ-STS-003). A
// lookup that its request ends counts against nobody.
func TestWaitInVain(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
	f.ready()
	f.awaitIdle()
	f.srv.inject(&fault{cmd: "INFO", hold: make(chan struct{})})
	s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
	f.d.SetSemantic(useOf(s.key.Index))
	v := statestoretest.Embedding("v", 8)
	brk := f.d.semantic.Load().single.brk

	for range 30 {
		ctx, cancel := context.WithCancel(t.Context())
		c := s.lookup(v, 0)
		done := background(func() { f.d.Read(ctx, budget(), []*statestore.Call{c}) })
		waitFor(t, "the lookup to wait", func() bool { return f.vectorsOf().running.Load() == 1 })
		cancel()
		<-done
		if c.Err != statestore.ErrTimeout || c.Semantic.Capped {
			t.Fatalf("a lookup whose request ended: %v, want RZ-STS-001", c.Err)
		}
	}
	if brk.State() != breaker.Closed {
		t.Fatal("lookups whose requests ended opened the breaker")
	}

	for i := 0; brk.State() != breaker.Open; i++ {
		if i > 60 {
			t.Fatal("waits in vain do not open the breaker")
		}
		c := s.lookup(v, 0)
		rb := statestore.NewRequestBudget(time.Second, 0)
		f.advanceUntil(background(func() { f.d.Read(t.Context(), &rb, []*statestore.Call{c}) }), 10*time.Millisecond)
		if c.Err == statestore.ErrBreakerOpen {
			continue // it opened while this one waited
		}
		if c.Err != statestore.ErrTimeout || c.Elapsed != callTO {
			t.Fatalf("lookup %d: %v after %v, want RZ-STS-001 after %v", i, c.Err, c.Elapsed, callTO)
		}
		if left, _ := rb.CallTimeout(t.Context(), f.clk.Now(), time.Hour); left != time.Second-callTO {
			t.Fatalf("%v left of a 1 s deadline, want the wait taken from it", left)
		}
	}
	c := s.lookup(v, 0)
	f.read(c)
	if c.Err != statestore.ErrBreakerOpen || c.Elapsed != 0 {
		t.Errorf("behind the open breaker: %v after %v, want RZ-STS-003 at once", c.Err, c.Elapsed)
	}
	if n := f.vectorsOf().running.Load(); n != 0 {
		t.Errorf("%d places still taken", n)
	}
	if f.d.single.brk.State() != breaker.Closed {
		t.Error("the State client's breaker is not closed")
	}
}

// TestLookupCanceled: a request that ends while its search runs takes no
// failure to the breaker, and its lane is used again once the server
// answered.
func TestLookupCanceled(t *testing.T) {
	f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
	v := statestoretest.Embedding("v", 8)
	f.keep(v, "x")
	f.allLanes()
	conns, before := f.srv.connections(), f.srv.count("VSIM")
	held := f.srv.inject(&fault{cmd: "VSIM", hold: make(chan struct{}), times: 1})
	ctx, cancel := context.WithCancel(t.Context())
	c := f.lookup(v, 0.9)
	done := background(func() { f.d.Read(ctx, budget(), []*statestore.Call{c}) })
	waitFor(t, "the search to be sent", func() bool { return f.srv.count("VSIM") > before })
	cancel()
	<-done
	if c.Err != statestore.ErrTimeout || c.Done || !empty(c.Semantic) {
		t.Fatalf("Err %v, Done %v, %+v; want RZ-STS-001", c.Err, c.Done, *c.Semantic)
	}
	close(held.hold)
	waitFor(t, "the lane to come back", func() bool { return f.gate.Len() == 0 && len(f.vectorsOf().free) == f.d.lanes() })
	if f.srv.connections() != conns {
		t.Error("the lane of an answered search was replaced")
	}
	ended, stop := context.WithCancel(t.Context())
	stop()
	late := f.lookup(v, 0.9)
	f.d.Read(ended, budget(), []*statestore.Call{late})
	if late.Err != statestore.ErrNotAttempted || late.Semantic.Capped || f.srv.count("VSIM") != before+1 {
		t.Errorf("a lookup of a request that had ended: %v, want RZ-STS-004 without a call", late.Err)
	}
}

// TestSemanticInFlightCeiling: lookups and stores of the Semantic Cache
// count in the Node's calls in flight like every other: beyond the ceiling
// they are RZ-STS-004, which is not the cap of a shard's lookups, and the
// place and lane they had taken come back.
func TestSemanticInFlightCeiling(t *testing.T) {
	lim := statestore.DefaultLimits()
	lim.InFlight = 1
	f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}, limits: lim})
	v := statestoretest.Embedding("v", 8)
	f.keep(v, "x")
	f.allLanes()
	held := f.srv.inject(&fault{cmd: "EVALSHA", hold: make(chan struct{}), times: 1})
	evals := f.srv.count("EVALSHA")
	first := gcraCall(statestore.DigestOf("k"), oneLimit())
	done := background(func() { f.consume(first) })
	waitFor(t, "a call to fill the ceiling", func() bool { return f.srv.count("EVALSHA") > evals })
	c, w := f.lookup(v, 0.9), f.store(v, "y")
	f.read(c)
	f.write(w)
	if c.Err != statestore.ErrNotAttempted || c.Semantic.Capped || w.Err != statestore.ErrNotAttempted {
		t.Errorf("beyond the ceiling: lookup %v, Capped %v, store %v; want RZ-STS-004", c.Err, c.Semantic.Capped, w.Err)
	}
	if n, free := f.vectorsOf().running.Load(), len(f.vectorsOf().free); n != 0 || free != f.d.lanes() {
		t.Errorf("%d places taken and %d lanes free after a skipped lookup", n, free)
	}
	close(held.hold)
	<-done
	if l := f.look(v, 0.9); !l.Found {
		t.Error("no hit below the ceiling")
	}
}

// TestVectorConnectionCount: a shard has one connection for the stores of
// the Semantic Cache and seven for its lookups, no more, dialed at most four
// in a second, and none before a snapshot uses a Semantic Cache.
func TestVectorConnectionCount(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: id}})
		f.ready()
		f.awaitIdle()
		state := f.srv.connections()
		if state != pipelinedConns(statestore.DefaultLimits().PipelinedPerShard) {
			t.Fatalf("%d connections without a Semantic Cache", state)
		}
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		f.d.SetSemantic(useOf(s.key.Index))
		v := statestoretest.Embedding("v", 8)
		s.look(v, 0)
		perSecond := statestore.DefaultLimits().ConnectsPerSecond
		if got := f.srv.connections() - state; got > perSecond {
			t.Errorf("%d connections in the first second, want at most %d", got, perSecond)
		}
		f.allLanes()
		for range 20 {
			f.clk.Advance(time.Second)
			s.look(v, 0)
		}
		if got, want := f.srv.open()-state, statestore.DefaultLimits().DedicatedPerShard; got != want {
			t.Errorf("%d connections of the Semantic Cache, want %d", got, want)
		}
	})
}

// TestVectorClientTimeouts: a connection of the vector client waits for its
// server no longer than a search may take and proves an idle one alive every
// 10 s, whatever stateStore.url sets for the connections of the State client,
// which stay as they are.
func TestVectorClientTimeouts(t *testing.T) {
	for _, c := range []struct {
		url           string
		state, vector time.Duration
	}{
		{"redis://127.0.0.1", 0, time.Second},
		{"redis://127.0.0.1?write_timeout=1h", time.Hour, time.Second},
		{"redis://127.0.0.1?write_timeout=200ms", 200 * time.Millisecond, 200 * time.Millisecond},
	} {
		ep, err := parseURL(c.url, statestore.TopologyStandalone, false)
		if err != nil {
			t.Fatal(err)
		}
		state := &Driver{lim: statestore.DefaultLimits(), ep: ep}
		vector := &Driver{lim: statestore.DefaultLimits(), ep: ep, parent: state}
		if opt := vector.options(); opt.ConnWriteTimeout != c.vector || opt.Dialer.KeepAlive != 10*time.Second {
			t.Errorf("%s: the vector client waits %v and asks an idle server every %v", c.url, opt.ConnWriteTimeout, opt.Dialer.KeepAlive)
		}
		if opt := state.options(); opt.ConnWriteTimeout != c.state || opt.Dialer.KeepAlive != ep.opt.Dialer.KeepAlive {
			t.Errorf("%s: the State client waits %v and asks an idle server every %v", c.url, opt.ConnWriteTimeout, opt.Dialer.KeepAlive)
		}
	}
}

// TestStoreAfterConnectionLoss: once every connection is lost, the dials of
// the first second bring back the connection of the stores beside the first
// lanes, so that a store which follows is not refused for a dial that has to
// wait. So they do when the lanes ended first and the connection of the
// stores ends under the pass that opens them again: as the pass asks for it, or
// once it answered and the pass dials the next lane.
func TestStoreAfterConnectionLoss(t *testing.T) {
	for _, c := range []struct {
		name string
		// gone counts the dials of that second whose connections are lost, too.
		gone int
		// lose loses every connection, some of them under the pass that it starts.
		lose func(f *semanticFixture, pass func())
	}{
		{"all at once", 0, func(f *semanticFixture, pass func()) {
			f.srv.dropConns()
			f.awaitLanesGone(0)
			pass()
		}},
		{"that of the stores last", 0, func(f *semanticFixture, pass func()) {
			f.srv.dropLanes()
			f.awaitLanesGone(1)
			f.srv.inject(&fault{cmd: "HELLO ID", drop: true, times: 1})
			pass()
		}},
		{"that of the stores and the first lane under the dial of the second", 1, func(f *semanticFixture, pass func()) {
			f.srv.dropLanes()
			f.awaitLanesGone(1)
			asked, answer := f.srv.count("HELLO ID"), f.srv.inject(&fault{cmd: "HELLO ID", hold: make(chan struct{}), times: 1})
			pass()
			waitFor(f.t, "the pass to ask for the connection of the stores", func() bool { return f.srv.count("HELLO ID") > asked })
			dialed, dial := f.srv.count("SCRIPT LOAD"), f.srv.inject(&fault{cmd: "SCRIPT LOAD", hold: make(chan struct{}), times: 1})
			close(answer.hold)
			waitFor(f.t, "the dial of the second lane", func() bool { return f.srv.count("SCRIPT LOAD") > dialed })
			f.srv.dropOpen()
			f.awaitLanesGone(0)
			close(dial.hold)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			onEngines(t, func(t *testing.T, id fakeIdentity) {
				f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
				v := statestoretest.Embedding("v", 8)
				f.allLanes()
				d, dials := f.d.semantic.Load(), statestore.DefaultLimits().ConnectsPerSecond
				waitFor(t, "every connection", func() bool { return d.conns.len() == f.d.lanes()+1 })
				release := f.holdUpkeep()  // a pass would open the first anew while the last still end
				f.clk.Advance(time.Second) // the dials before no longer count
				c.lose(f, release)
				waitFor(t, "the connection of the stores and the first lanes", func() bool {
					d.kick() // no time passes, so no more dials than those of one second start
					return d.conns.len() == dials-c.gone && f.openLanes() == dials-c.gone-1
				})
				f.keep(v, "x")
				if l := f.look(v, 0.9); !l.Found {
					t.Error("no hit for the entry stored after the loss")
				}
			})
		})
	}
}

// TestSetSemanticLifecycle: the first use of a Semantic Cache opens the
// vector client, another list of indexes keeps its connections, the last use
// closes them, and a later one opens them again. Without a use lookups and
// stores are RZ-STS-002; an index that no snapshot uses is, too.
func TestSetSemanticLifecycle(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: id}})
		f.ready()
		f.awaitIdle()
		state := f.srv.open()
		a := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		b := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("b", 8)}}
		v := statestoretest.Embedding("v", 8)
		refused := func(what string, s *semanticFixture) {
			t.Helper()
			c, w := s.lookup(v, 0), s.store(v, "x")
			f.read(c)
			f.write(w)
			if c.Err != statestore.ErrFailed || w.Err != statestore.ErrFailed || c.Elapsed != 0 {
				t.Errorf("%s: lookup %v, store %v; want RZ-STS-002 at once", what, c.Err, w.Err)
			}
		}

		f.d.SetSemantic(nil)
		refused("before any use", a)
		if f.srv.open() != state || f.d.semantic.Load() != nil {
			t.Fatal("no use opened connections")
		}
		f.d.SetSemantic(useOf(a.key.Index))
		a.keep(v, "of a")
		refused("an index that nothing uses", b)
		first := f.d.semantic.Load()

		f.d.SetSemantic(useOf(b.key.Index))
		b.keep(v, "of b")
		if f.d.semantic.Load() != first {
			t.Error("another list of indexes opened another client")
		}
		refused("the index no longer in use", a)

		f.d.SetSemantic(nil)
		refused("after the last use", b)
		waitFor(t, "the connections to close", func() bool { return f.srv.open() == state })
		if st := f.d.Status(); st.SemanticSearch != statestore.Unknown {
			t.Errorf("Status: vector search %v without a use", st.SemanticSearch)
		}

		f.d.SetSemantic(useOf(a.key.Index, b.key.Index))
		if l := a.look(v, 0.9); string(l.Entry.Completion) != "of a" {
			t.Errorf("in use again: %q", l.Entry.Completion)
		}
		if l := b.look(v, 0.9); string(l.Entry.Completion) != "of b" {
			t.Errorf("in use again: %q", l.Entry.Completion)
		}
	})
}

// TestCloseEndsLookups: Close ends a lookup that waits for its server and
// one whose search runs with RZ-STS-002, closes the vector connections, and
// leaves later calls and uses without effect.
func TestCloseEndsLookups(t *testing.T) {
	t.Run("a search that runs", func(t *testing.T) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
		v := statestoretest.Embedding("v", 8)
		f.look(v, 0)
		f.allLanes()
		before := f.srv.count("VSIM")
		f.srv.inject(&fault{cmd: "VSIM", hold: make(chan struct{})})
		c := f.lookup(v, 0)
		done := background(func() { f.read(c) })
		waitFor(t, "the search to be sent", func() bool { return f.srv.count("VSIM") > before })
		closed := background(func() {
			if err := f.d.Close(context.Background()); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		<-done
		<-closed
		if c.Err != statestore.ErrFailed || c.Done {
			t.Errorf("the lookup: %v, want RZ-STS-002", c.Err)
		}
		late, w := f.lookup(v, 0), f.store(v, "x")
		f.read(late)
		f.write(w)
		if late.Err != statestore.ErrFailed || w.Err != statestore.ErrFailed {
			t.Errorf("after Close: lookup %v, store %v; want RZ-STS-002", late.Err, w.Err)
		}
		conns := f.srv.connections()
		f.d.SetSemantic(useOf(f.key.Index))
		f.d.SetSemantic(nil)
		if f.srv.connections() != conns {
			t.Error("a closed driver dials")
		}
	})
	t.Run("a lookup that waits", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
		f.ready()
		f.awaitIdle()
		f.srv.inject(&fault{cmd: "INFO", hold: make(chan struct{})})
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		f.d.SetSemantic(useOf(s.key.Index))
		c := s.lookup(statestoretest.Embedding("v", 8), 0)
		done := background(func() { f.read(c) })
		waitFor(t, "the lookup to wait", func() bool { return f.vectorsOf().running.Load() == 1 })
		if err := f.d.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
		<-done
		if c.Err != statestore.ErrFailed || c.Done {
			t.Errorf("the lookup: %v, want RZ-STS-002", c.Err)
		}
	})
}

// TestCheckSemantic: whoever is about to pay for an embedding learns of a lookup
// that is bound to fail what the lookup itself would say, at once, and it counts
// as one, while a lookup that may be answered counts only once it is made.
func TestCheckSemantic(t *testing.T) {
	v := statestoretest.Embedding("v", 8)
	// agree checks that the check and the lookup it stands for end with want.
	agree := func(t *testing.T, f *semanticFixture, rb func() *statestore.RequestBudget, want *statestore.Error) {
		t.Helper()
		c := f.lookup(nil, 0)
		counted := func() uint64 {
			n := uint64(0)
			for _, r := range []statestore.Result{statestore.ResultOK, statestore.ResultError, statestore.ResultTimeout, statestore.ResultSkipped} {
				n += f.m.call(emit.StateOpSemanticGet, r)
			}
			return n
		}
		before := counted()
		if err := f.d.CheckSemantic(t.Context(), rb(), c); err != want {
			t.Errorf("CheckSemantic = %v, want %v", err, want)
		}
		if n := counted() - before; (n == 1) != (want != nil) {
			t.Errorf("the check counted %d calls", n)
		}
		if c = f.lookup(v, 0); want == nil {
			f.look(v, 0)
			return
		}
		if f.d.Read(t.Context(), rb(), []*statestore.Call{c}); c.Err != want || c.Elapsed != 0 {
			t.Errorf("the lookup ends with %v after %v, want %v at once", c.Err, c.Elapsed, want)
		}
	}
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: id}})
		f.look(v, 0)
		f.allLanes()
		t.Run("a server that answers", func(t *testing.T) { agree(t, f, budget, nil) })
		t.Run("no time left", func(t *testing.T) {
			agree(t, f, func() *statestore.RequestBudget {
				rb := statestore.NewRequestBudget(time.Second, 0)
				rb.Spend(time.Second)
				return &rb
			}, statestore.ErrNotAttempted)
		})
		t.Run("an index that no snapshot uses", func(t *testing.T) {
			other := &semanticFixture{fixture: f.fixture, key: f.key}
			other.key.Index = semanticIndex("other", 8)
			agree(t, other, budget, statestore.ErrFailed)
		})
		t.Run("an open breaker", func(t *testing.T) {
			f.srv.inject(&fault{cmd: searchOf(id), err: "ERR injected"})
			for i := 0; f.d.semantic.Load().single.brk.State() != breaker.Open; i++ {
				if i > 40 {
					t.Fatal("the breaker did not open")
				}
				f.read(f.lookup(v, 0))
			}
			agree(t, f, budget, statestore.ErrBreakerOpen)
		})
		t.Run("a closed driver", func(t *testing.T) {
			if err := f.d.Close(context.Background()); err != nil {
				t.Fatal(err)
			}
			agree(t, f, budget, statestore.ErrFailed)
		})
	})
	t.Run("a server without vector search", func(t *testing.T) {
		f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: dragonflyIdentity()}})
		waitFor(t, "the server to say so", func() bool { return f.vectorsOf().kind() == engineNone })
		agree(t, f, budget, statestore.ErrUnsupported)
	})
	t.Run("a server that has not said what it offers", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
		f.ready()
		f.awaitIdle()
		held := f.srv.inject(&fault{cmd: "INFO", hold: make(chan struct{})})
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		f.d.SetSemantic(useOf(s.key.Index))
		if err := f.d.CheckSemantic(t.Context(), budget(), s.lookup(nil, 0)); err != nil {
			t.Errorf("CheckSemantic = %v, want nil: the lookup waits for the answer", err)
		}
		close(held.hold)
	})
	t.Run("an index that the server refuses", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
		f.ready()
		f.srv.inject(&fault{cmd: "FT.CREATE", err: "ERR the maximum number of indexes is reached", times: 1})
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
		f.d.SetSemantic(useOf(s.key.Index))
		waitFor(t, "the refusal", func() bool {
			_, state := f.vectorsOf().view(s.key.Index.ID())
			return state.refused
		})
		agree(t, s, budget, statestore.ErrFailed)
	})
	t.Run("no Semantic Cache in use", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
		f.ready()
		agree(t, &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}, budget, statestore.ErrFailed)
	})
}

// TestSemanticZones: lookups and stores of the Semantic Cache are labeled
// with the zone of their server like every other call, also after the zone
// map changed.
func TestSemanticZones(t *testing.T) {
	onEngines(t, func(t *testing.T, id fakeIdentity) {
		f := newSemantic(t, 8, fixtureOptions{
			fake: fakeOptions{identity: id}, zone: "a", zones: statestore.Zones{"127.0.0.1": "b"},
		})
		v := statestoretest.Embedding("v", 8)
		f.keep(v, "x")
		f.onlyZone(emit.StateOpSemanticGet, emit.StateZoneCross)
		f.onlyZone(emit.StateOpSemanticSet, emit.StateZoneCross)
		f.d.SetZones(statestore.Zones{"127.0.0.1": "a"})
		f.look(v, 0.9)
		w := f.store(v, "y")
		f.write(w)
		if w.Err != nil {
			t.Fatal(w.Err)
		}
		for _, op := range []int{emit.StateOpSemanticGet, emit.StateOpSemanticSet} {
			if f.m.zoned(op, emit.StateZoneSame) != 1 || f.m.zoned(op, emit.StateZoneCross) != 1 {
				t.Errorf("op %d after SetZones: %d same, %d cross; want 1 and 1", op, f.m.zoned(op, emit.StateZoneSame), f.m.zoned(op, emit.StateZoneCross))
			}
		}
	})
}

// TestSemanticOverTLS: the vector client's connections verify the server,
// present the client certificate and authenticate as the State client's do.
func TestSemanticOverTLS(t *testing.T) {
	m := newMTLS(t)
	f := newSemantic(t, 8, fixtureOptions{
		fake: fakeOptions{tls: m.server, password: "pw", identity: valkeySearch()}, tls: m.tls,
		urlFor: func(s *fakeServer) string { return "rediss://:pw@" + s.addr },
	})
	v := statestoretest.Embedding("v", 8)
	f.keep(v, "x")
	if l := f.look(v, 0.9); !l.Found {
		t.Error("no hit over mutual TLS")
	}
	if err := f.d.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := m.watches.Load(); n != 0 {
		t.Errorf("%d watches open after Close", n)
	}
}
