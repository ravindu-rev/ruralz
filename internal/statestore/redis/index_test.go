// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
)

// indexName is the name of x's index on valkey-search.
func indexName(x statestore.SemanticIndex) string {
	return string(keys.AppendSemanticIndex(nil, x.ID()))
}

// registered returns until when the registry on s keeps the index of x.
func (s *fakeServer) registered(x statestore.SemanticIndex) (until time.Time, ok bool) {
	score, ok := s.scoreOf(keys.SemanticIndexes, string(keys.AppendIndexID(nil, x.ID())))
	return time.UnixMilli(int64(score)), ok
}

// indexesReady reports whether every shard of the vector client has each of
// xs.
func (f *fixture) indexesReady(xs ...statestore.SemanticIndex) bool {
	d := f.d.semantic.Load()
	return d != nil && !slices.ContainsFunc(xs, func(x statestore.SemanticIndex) bool { return !d.everywhere(x.ID()) })
}

// peer opens another Node on the fixture's server.
func (f *fixture) peer() *Driver {
	f.t.Helper()
	d, err := New(f.t.Context(), statestore.Config{Driver: statestore.DriverRedis, URL: f.srv.url()},
		statestore.Deps{Clock: f.clk, Logger: slog.New(slog.DiscardHandler)}, Options{Rand: lowRand})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := d.Close(ctx); err != nil {
			f.t.Errorf("Close: %v", err)
		}
	})
	return d
}

// TestIndexCreation: a Node creates the index of every AIModel, embedding
// model and dimension in use as soon as a Revision uses it, without waiting
// for a lookup, on valkey-search alone, and without reading the keyspace for
// entries, as none can be there.
func TestIndexCreation(t *testing.T) {
	a, b, c := semanticIndex("a", 8), semanticIndex("b", 8), semanticIndex("a", 16)
	t.Run("valkey-search", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
		f.ready()
		f.d.SetSemantic(useOf(a, b))
		waitFor(t, "the first two indexes", func() bool { return f.indexesReady(a, b) })
		for _, x := range []statestore.SemanticIndex{a, b} {
			ix, ok := f.srv.index(indexName(x))
			if !ok || ix.prefix != indexName(x)+":" || ix.dims != x.Dimensions || ix.metric != "COSINE" {
				t.Errorf("index of %+v: %+v, %v", x, ix, ok)
			}
		}
		// Another Revision adds a dimension: the others are not touched.
		creates := f.srv.count("FT.CREATE")
		f.d.SetSemantic(useOf(a, b, c))
		waitFor(t, "the third index", func() bool { return f.indexesReady(a, b, c) })
		if got := f.srv.count("FT.CREATE") - creates; got != 1 {
			t.Errorf("%d FT.CREATE for one more index", got)
		}
		if got := f.srv.lastArgs("FT.CREATE"); !slices.Contains(got, "SKIPINITIALSCAN") || got[1] != indexName(c) {
			t.Errorf("sent %q, want a new index without a scan", got)
		}
	})
	t.Run("vector sets", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: vectorSets()}})
		f.ready()
		f.d.SetSemantic(useOf(a, b))
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: b}}
		s.keep(statestoretest.Embedding("v", 8), "x")
		if slices.ContainsFunc(f.srv.commands(), func(c string) bool { return strings.HasPrefix(c, "FT.") || strings.HasPrefix(c, "Z") }) {
			t.Errorf("sent %q to a server of Vector Sets, which need no index", f.srv.commands())
		}
	})
}

// TestIndexCreationRaced: two Nodes that create the same index at once both
// use the one that the first made, and each finds what the other stores.
func TestIndexCreationRaced(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
	f.ready()
	x := semanticIndex("a", 8)
	other := f.peer()
	held := f.srv.inject(&fault{cmd: "FT.CREATE", hold: make(chan struct{}), times: 2})
	f.d.SetSemantic(useOf(x))
	other.SetSemantic(useOf(x))
	waitFor(t, "both to create it", func() bool { return f.srv.count("FT.CREATE") == 2 })
	close(held.hold)
	mine := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: x}}
	theirs := &semanticFixture{fixture: &fixture{t: t, clk: f.clk, d: other}, key: mine.key}
	v, w := statestoretest.Embedding("v", 8), statestoretest.Embedding("w", 8)
	mine.keep(v, "mine")
	theirs.keep(w, "theirs")
	if l := theirs.look(v, 0.99); string(l.Entry.Completion) != "mine" {
		t.Errorf("the other Node finds %q", l.Entry.Completion)
	}
	if l := mine.look(w, 0.99); string(l.Entry.Completion) != "theirs" {
		t.Errorf("this Node finds %q", l.Entry.Completion)
	}
	if n := f.srv.count("FT.DROPINDEX"); n != 0 {
		t.Errorf("%d FT.DROPINDEX in a race for the same index", n)
	}
}

// TestForeignIndexIsReplaced: an index of the name but another definition,
// whose searches would all fail or find nothing, is dropped and made anew
// with a scan of the entries that are there.
func TestForeignIndexIsReplaced(t *testing.T) {
	x := semanticIndex("a", 8)
	name := indexName(x)
	for what, foreign := range map[string]findex{
		"another dimension": {prefix: name + ":", metric: "COSINE", dims: 9},
		"another prefix":    {prefix: "elsewhere:", metric: "COSINE", dims: 8},
		"another metric":    {prefix: name + ":", metric: "L2", dims: 8},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}, setup: func(s *fakeServer) { s.setIndex(name, foreign) }})
			f.ready()
			f.d.SetSemantic(useOf(x))
			s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: x}}
			s.keep(statestoretest.Embedding("v", 8), "x")
			if ix, _ := f.srv.index(name); ix.dims != 8 || ix.metric != "COSINE" || ix.prefix != name+":" {
				t.Errorf("the index is %+v", ix)
			}
			if got := f.srv.lastArgs("FT.CREATE"); slices.Contains(got, "SKIPINITIALSCAN") {
				t.Errorf("sent %q, want a scan for the entries of the index it replaces", got)
			}
			if n := f.srv.count("FT.DROPINDEX"); n != 1 {
				t.Errorf("%d FT.DROPINDEX, want 1", n)
			}
		})
	}
	t.Run("its own", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}, setup: func(s *fakeServer) {
			s.setIndex(name, findex{prefix: name + ":", metric: "COSINE", dims: 8})
		}})
		f.ready()
		f.d.SetSemantic(useOf(x))
		s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: x}}
		s.keep(statestoretest.Embedding("v", 8), "x")
		if n := f.srv.count("FT.DROPINDEX"); n != 0 {
			t.Errorf("%d FT.DROPINDEX of an index as it should be", n)
		}
	})
}

// loadingReply is the answer of a server that still reads its data from the disk.
const loadingReply = "LOADING Redis is loading the dataset in memory"

// TestLostIndexIsMadeAnew: a server that comes back without its index, or
// loses it while it runs, gets it again with a scan of the keyspace, after
// which the entries that survived are found, also when the registry could
// not say whether the server had it.
func TestLostIndexIsMadeAnew(t *testing.T) {
	restart := func(s *fakeServer) { s.loseIndexes(); s.setIdentity(valkeySearch()) }
	for what, lose := range map[string]func(s *fakeServer){
		"while it runs":  (*fakeServer).loseIndexes,
		"with a restart": restart,
		"with a restart and a registry that is not loaded yet": func(s *fakeServer) {
			s.inject(&fault{cmd: "ZMSCORE", err: loadingReply, times: 1})
			restart(s)
		},
	} {
		t.Run(what, func(t *testing.T) {
			f := newSemantic(t, 8, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
			v := statestoretest.Embedding("v", 8)
			f.keep(v, "x")
			f.allLanes()
			waitFor(t, "the registry to hold the index", func() bool { _, ok := f.srv.registered(f.key.Index); return ok })
			lose(f.srv)
			failed := 0
			f.moving("the entry to be found again", func() bool {
				c := f.lookup(v, 0.9)
				c.Timeout = time.Minute
				f.read(c)
				if c.Err != nil {
					failed++
				}
				return c.Err == nil && c.Semantic.Found
			})
			if failed == 0 && what == "while it runs" {
				t.Error("no lookup met the server without its index")
			}
			if got := f.srv.lastArgs("FT.CREATE"); slices.Contains(got, "SKIPINITIALSCAN") {
				t.Errorf("sent %q, want a scan for the entries that are there", got)
			}
		})
	}
}

// TestLostIndexWithoutTheRegistry: a primary of a cluster that comes back
// without its index while the registry's primary still loads its data gets
// it with a scan, and its entries are found before the registry answers.
func TestLostIndexWithoutTheRegistry(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}, cluster: 2})
	f.ready()
	registry, other := f.nodes[0], 1
	if f.cl.owner(int(keys.SlotString(keys.SemanticIndexes))) != registry {
		registry, other = f.nodes[1], 0
	}
	x, v := semanticIndex("a", 8), statestoretest.Embedding("v", 8)
	f.d.SetSemantic(useOf(x))
	s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: x, Principal: f.digestOn(other, "principal")}}
	s.keep(v, "x")
	f.allLanes()
	registry.inject(&fault{cmd: "ZMSCORE", err: loadingReply})
	lost := f.nodes[other]
	lost.loseIndexes()
	lost.setIdentity(valkeySearch())
	f.moving("the entry to be found again", func() bool {
		c := s.lookup(v, 0.9)
		c.Timeout = time.Minute
		f.read(c)
		return c.Err == nil && c.Semantic.Found
	})
	if got := lost.lastArgs("FT.CREATE"); slices.Contains(got, "SKIPINITIALSCAN") {
		t.Errorf("sent %q, want a scan for the entries that may be there", got)
	}
}

// TestRefusedIndex: while the server refuses an index, its lookups and
// stores fail at once with RZ-STS-002 and one WARN says so; the index is
// tried again every 10 s and used once the server takes it. The other
// indexes are not held up.
func TestRefusedIndex(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
	f.ready()
	a, b := semanticIndex("a", 8), semanticIndex("b", 8)
	first := a
	if x, y := a.ID(), b.ID(); strings.Compare(string(x[:]), string(y[:])) > 0 {
		first = b
	}
	other := a
	if first == a {
		other = b
	}
	// The indexes are created in the order of their names.
	f.srv.inject(&fault{cmd: "FT.CREATE", err: "ERR the maximum number of indexes is reached", times: 1})
	f.d.SetSemantic(useOf(a, b))
	refused := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: first}}
	good := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: other}}
	v := statestoretest.Embedding("v", 8)
	good.keep(v, "x")
	for range 3 {
		c, w := refused.lookup(v, 0), refused.store(v, "y")
		f.read(c)
		f.write(w)
		if c.Err != statestore.ErrFailed || c.Elapsed != 0 || w.Err != statestore.ErrFailed {
			t.Fatalf("lookup %v after %v, store %v; want RZ-STS-002 at once", c.Err, c.Elapsed, w.Err)
		}
	}
	const warning = "state store refuses a Semantic Cache index; its calls fail with RZ-STS-002"
	if n := f.logs.count(warning); n != 1 {
		t.Errorf("%q logged %d times, want once", warning, n)
	}
	creates := f.srv.count("FT.CREATE")
	if waited := f.steps("another try", func() bool { return f.srv.count("FT.CREATE") > creates }, MaintenanceTick, 2*recheckEvery); waited != recheckEvery {
		t.Errorf("tried again after %v, want %v", waited, recheckEvery)
	}
	waitFor(t, "the index", func() bool { return f.indexesReady(a, b) })
	refused.keep(v, "y")
}

// TestPassingRefusal: a server that loads its data, fails over or runs a
// script refuses an index only for a while: the lookup keeps waiting and the
// next pass creates the index, without a warning.
func TestPassingRefusal(t *testing.T) {
	for _, reply := range []string{
		loadingReply, "CLUSTERDOWN The cluster is down",
		"MASTERDOWN Link with MASTER is down", "TRYAGAIN Multiple keys request during rehashing of slot", "BUSY Redis is busy running a script",
	} {
		word, _, _ := strings.Cut(reply, " ")
		t.Run(word, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
			f.ready()
			f.srv.inject(&fault{cmd: "FT.CREATE", err: reply, times: 2})
			s := &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: semanticIndex("a", 8)}}
			f.d.SetSemantic(useOf(s.key.Index))
			c := s.lookup(statestoretest.Embedding("v", 8), 0)
			c.Timeout = time.Minute
			done := background(func() { f.read(c) })
			for tries := 1; tries <= 2; tries++ {
				// The lookup has a timer beside those of the maintenance.
				waitFor(t, "a refusal", func() bool {
					return f.clk.Pending() == 3 && f.vectorsOf().passes.Load() == 0 && f.srv.count("FT.CREATE") == tries
				})
				f.clk.Advance(MaintenanceTick)
			}
			f.advanceUntil(done, 0)
			if c.Err != nil || c.Elapsed != 2*MaintenanceTick {
				t.Errorf("the lookup that waited: %v after %v, want an answer after two more passes", c.Err, c.Elapsed)
			}
			if n := f.logs.count("state store refuses a Semantic Cache index; its calls fail with RZ-STS-002"); n != 0 {
				t.Error("a refusal that passes was logged as one that stays")
			}
		})
	}
}

// TestRegistry: an index enters the registry once it is there, for as long
// as an entry stored until the next renewals may live; each Node that uses
// it renews that time every hour and never shortens it.
func TestRegistry(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
	f.ready()
	x := semanticIndex("a", 8)
	use := []statestore.SemanticUse{{Index: x, TTL: 10 * time.Minute}}
	f.d.SetSemantic(use)
	waitFor(t, "the registry", func() bool { _, ok := f.srv.registered(x); return ok })
	at := func() time.Duration {
		until, _ := f.srv.registered(x)
		return until.Sub(f.clk.Now()).Round(time.Second)
	}
	if got, want := at(), 10*time.Minute+registryMargin; got != want {
		t.Errorf("kept for %v, want the TTL and two renewals: %v", got, want)
	}
	was, _ := f.srv.registered(x)
	renewed := func() bool { until, _ := f.srv.registered(x); return until.After(was) }
	if waited := f.steps("a renewal", renewed, time.Minute, 2*registryBeat); waited != registryBeat {
		t.Errorf("renewed after %v, want %v", waited, registryBeat)
	}
	// A Revision with a shorter TTL: older entries live as long as before.
	waitFor(t, "the renewal to end", func() bool { return f.vectorsOf().passes.Load() == 0 })
	long, _ := f.srv.registered(x)
	beats := f.srv.count("ZRANGEBYSCORE")
	f.d.SetSemantic([]statestore.SemanticUse{{Index: x, TTL: time.Second}})
	waitFor(t, "a pass over the registry", func() bool { return f.srv.count("ZRANGEBYSCORE") > beats && f.vectorsOf().passes.Load() == 0 })
	if until, _ := f.srv.registered(x); until.Before(long) {
		t.Errorf("a shorter TTL took the index from %v to %v", long, until)
	}
	// And one with a longer TTL renews at once.
	f.d.SetSemantic([]statestore.SemanticUse{{Index: x, TTL: 24 * time.Hour}})
	waitFor(t, "a longer time", func() bool { return at() >= 24*time.Hour+registryMargin-time.Minute })
}

// TestLongerTTLDuringARenewal: a Revision that keeps its entries longer has
// the time of its index in the registry renewed at once, even when it comes
// while a renewal for the one before it runs, and not an hour later.
func TestLongerTTLDuringARenewal(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
	f.ready()
	x := semanticIndex("a", 8)
	f.d.SetSemantic([]statestore.SemanticUse{{Index: x, TTL: time.Minute}})
	idle := func() bool { return f.vectorsOf().passes.Load() == 0 }
	waitFor(t, "the registry", func() bool { _, ok := f.srv.registered(x); return ok && idle() })
	renewal := f.srv.inject(&fault{cmd: "ZRANGEBYSCORE", hold: make(chan struct{}), times: 1})
	beats := f.srv.count("ZRANGEBYSCORE")
	f.d.SetSemantic([]statestore.SemanticUse{{Index: x, TTL: 2 * time.Minute}})
	waitFor(t, "a renewal", func() bool { return f.srv.count("ZRANGEBYSCORE") > beats })
	f.d.SetSemantic([]statestore.SemanticUse{{Index: x, TTL: 24 * time.Hour}})
	close(renewal.hold)
	want := f.clk.Now().Add(24*time.Hour + registryMargin).Truncate(time.Second)
	waitFor(t, "the time of the longer TTL", func() bool { until, _ := f.srv.registered(x); return !until.Before(want) })
}

// TestRegistryAfterTheLastPrimary: an index enters the registry with the
// next pass once the last primary has it, even when it got it while the
// others were being renewed, and not an hour later with the next renewal.
func TestRegistryAfterTheLastPrimary(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}, cluster: 2})
	f.ready()
	registry, last := f.nodes[0], f.nodes[1]
	if f.cl.owner(int(keys.SlotString(keys.SemanticIndexes))) != registry {
		registry, last = last, registry
	}
	x := semanticIndex("a", 8)
	create := last.inject(&fault{cmd: "FT.CREATE", hold: make(chan struct{}), times: 1})
	f.d.SetSemantic(useOf(x))
	d := f.d.semantic.Load()
	idle := func(s *fakeServer) bool { return d.shardAt(s.addr).vec.passes.Load() == 0 }
	waitFor(t, "a renewal while the last primary makes the index", func() bool {
		return last.count("FT.CREATE") == 1 && registry.count("ZRANGEBYSCORE") == 1 && idle(registry)
	})
	renewal := registry.inject(&fault{cmd: "ZRANGEBYSCORE", hold: make(chan struct{}), times: 1})
	f.d.SetSemantic(useOf(x))
	waitFor(t, "another renewal", func() bool { return registry.count("ZRANGEBYSCORE") == 2 })
	if _, ok := registry.registered(x); ok {
		t.Error("registered before every primary has it")
	}
	close(create.hold)
	waitFor(t, "the index on the last primary", func() bool { return f.indexesReady(x) && idle(last) })
	close(renewal.hold)
	f.step(MaintenanceTick)
	if _, ok := registry.registered(x); !ok {
		t.Error("not registered with the next pass after the last primary had it")
	}
}

// TestUnusedIndexIsDropped: an index that no Node uses goes once no entry
// can be in it, two hours past the TTL of the last one that may have been
// stored, on every primary; one that a Node still uses never does.
func TestUnusedIndexIsDropped(t *testing.T) {
	for name, o := range map[string]fixtureOptions{
		"standalone": {fake: fakeOptions{identity: valkeySearch()}},
		"cluster":    {fake: fakeOptions{identity: valkeySearch()}, cluster: 3},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, o)
			f.ready()
			servers := f.nodes
			if o.cluster == 0 {
				servers = []*fakeServer{f.srv}
			}
			registry := servers[0]
			for _, s := range servers {
				if o.cluster > 0 && f.cl.owner(int(keys.SlotString(keys.SemanticIndexes))) == s {
					registry = s
				}
			}
			has := func(x statestore.SemanticIndex) int {
				n := 0
				for _, s := range servers {
					if _, ok := s.index(indexName(x)); ok {
						n++
					}
				}
				return n
			}
			old, kept := semanticIndex("old", 8), semanticIndex("kept", 8)
			f.d.SetSemantic(useOf(old, kept))
			// The last primary of a cluster to have an index may be ready after
			// the pass that keeps the registry.
			waitFor(t, "both indexes on every primary", func() bool { return f.indexesReady(old, kept) })
			f.step(MaintenanceTick)
			until, listed := registry.registered(old)
			if _, ok := registry.registered(kept); !ok || !listed || has(old) != len(servers) || has(kept) != len(servers) {
				t.Fatal("an index in use is not on every primary and in the registry")
			}
			f.d.SetSemantic(useOf(kept))
			f.steps("the unused index is gone", func() bool {
				if has(old) != len(servers) && f.clk.Now().Before(until) {
					t.Fatal("dropped while an entry may be in it")
				}
				_, listed := registry.registered(old)
				return has(old) == 0 && !listed
			}, time.Minute, 24*time.Hour)
			if late := f.clk.Now().Sub(until); late > registryBeat+time.Minute {
				t.Errorf("dropped %v after its time, want at most an hour", late)
			}
			for range 24 * 6 {
				f.step(10 * time.Minute)
			}
			if _, listed := registry.registered(kept); !listed || has(kept) != len(servers) {
				t.Error("an index in use was dropped")
			}
		})
	}
}

// TestIndexOfAnotherNodeStays: the indexes of a Node's peers, as of an older
// or a newer Revision, are theirs to renew: this Node drops one only after
// its time.
func TestIndexOfAnotherNodeStays(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
	f.ready()
	mine, theirs := semanticIndex("mine", 8), semanticIndex("theirs", 8)
	other := f.peer()
	f.d.SetSemantic(useOf(mine))
	other.SetSemantic(useOf(theirs))
	waitFor(t, "both in the registry", func() bool {
		_, a := f.srv.registered(mine)
		_, b := f.srv.registered(theirs)
		return a && b
	})
	for range 24 * 6 {
		f.step(10*time.Minute, other)
	}
	for _, x := range []statestore.SemanticIndex{mine, theirs} {
		if _, ok := f.srv.index(indexName(x)); !ok {
			t.Errorf("the index of %s was dropped while a Node uses it", x.AIModel)
		}
	}
}

// TestIndexOnAPartOfACluster: while a primary of a cluster refuses an
// index, the others use theirs, but it does not enter the registry, so that
// the one that lacks it is given a new one and not one it lost.
func TestIndexOnAPartOfACluster(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}, cluster: 3})
	f.ready()
	x := semanticIndex("a", 8)
	f.nodes[1].inject(&fault{cmd: "FT.CREATE", err: "ERR injected"})
	f.d.SetSemantic(useOf(x))
	v := statestoretest.Embedding("v", 8)
	on := func(i int) *semanticFixture {
		return &semanticFixture{fixture: f, key: statestore.SemanticKey{Index: x, Principal: f.digestOn(i, "principal")}}
	}
	on(0).keep(v, "0")
	on(2).keep(v, "2")
	f.moving("the refusal", func() bool {
		c := on(1).lookup(v, 0)
		c.Timeout = time.Minute
		f.read(c)
		return c.Err == statestore.ErrFailed
	})
	registry := f.cl.owner(int(keys.SlotString(keys.SemanticIndexes)))
	tries := f.nodes[1].count("FT.CREATE")
	f.steps("three more tries", func() bool { return f.nodes[1].count("FT.CREATE") >= tries+3 }, time.Second, 4*recheckEvery)
	if _, ok := registry.registered(x); ok {
		t.Error("the registry holds an index that a primary lacks")
	}
	f.nodes[1].clearFaults()
	f.steps("the last index", func() bool { return f.indexesReady(x) }, time.Second, 2*recheckEvery)
	if got := f.nodes[1].lastArgs("FT.CREATE"); !slices.Contains(got, "SKIPINITIALSCAN") {
		t.Errorf("sent %q, want an index of a server that never had it", got)
	}
	f.step(MaintenanceTick)
	if _, ok := registry.registered(x); !ok {
		t.Error("the registry lacks an index that every primary has")
	}
	on(1).keep(v, "1")
}

// TestIndexOnAReplica: a server that answers READONLY was demoted by a
// failover: the Node reconnects, which brings it to the new primary.
func TestIndexOnAReplica(t *testing.T) {
	f := newFixture(t, fixtureOptions{fake: fakeOptions{identity: valkeySearch()}})
	f.ready()
	f.awaitIdle()
	f.srv.setReplica(true)
	x := semanticIndex("a", 8)
	f.d.SetSemantic(useOf(x))
	conns := f.srv.connections()
	f.advanceWhile("a reconnect", func() bool { return f.srv.count("FT.CREATE") > 0 && f.srv.connections() > conns+4 }, 250*time.Millisecond)
	f.srv.setReplica(false)
	f.advanceWhile("the index", func() bool { return f.indexesReady(x) }, 250*time.Millisecond)
	if n := f.logs.count("state store refuses a Semantic Cache index; its calls fail with RZ-STS-002"); n != 0 {
		t.Error("a replica's answer was taken as a refusal of the index")
	}
}
