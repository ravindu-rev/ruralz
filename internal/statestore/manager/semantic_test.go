// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package manager

import (
	"context"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The Semantic Cache of a Revision reaches the driver of the connection that
// holds it as the list of its indexes
// (docs/architecture/11-scalability-and-distributed-state.md "Semantic Cache
// layout"): the union over the live snapshots.

// use returns the use of the index of AIModel model with ttl.
func use(model string, ttl time.Duration) statestore.SemanticUse {
	return statestore.SemanticUse{Index: statestore.SemanticIndex{AIModel: model, Provider: "embed", Model: "text", Dimensions: 8}, TTL: ttl}
}

// semanticSpec returns a Spec on mainURL whose Semantic Cache uses uses.
func semanticSpec(uses ...statestore.SemanticUse) Spec {
	s := redisSpec(mainURL)
	s.Semantic = uses
	return s
}

// semanticStore returns a Semantic Cache store named id.
func semanticStore(id string) *statestore.Write {
	return &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: time.Second, Semantic: &statestore.SemanticStore{
		Entry: statestore.SemanticEntry{Completion: []byte(id)},
	}}
}

// wantHanded checks every list of indexes d was handed so far.
func wantHanded(t *testing.T, what string, d *driver, want ...[]statestore.SemanticUse) {
	t.Helper()
	got := d.handed()
	if len(got) != len(want) {
		t.Fatalf("%s: the driver was handed %d lists, %v; want %d, %v", what, len(got), got, len(want), want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("%s: list %d is %v, want %v", what, i, got[i], want[i])
		}
	}
}

// TestIndexesFollowTheSnapshots checks what the driver is handed as snapshots
// come and go: the union of what the live ones use, each index once with its
// longest TTL, at each change of it and at no other time; none once no live
// snapshot uses the Semantic Cache.
func TestIndexesFollowTheSnapshots(t *testing.T) {
	o := &opener{}
	f := newFixture(t, o.openers())
	plain := f.acquire(t, semanticSpec())
	d := o.drivers()[0]
	wantHanded(t, "without a Semantic Cache", d)

	a, b := use("a", time.Hour), use("b", time.Minute)
	first := f.acquire(t, semanticSpec(b, a))
	want := [][]statestore.SemanticUse{{a, b}}
	wantHanded(t, "the first snapshot that uses it", d, want...)
	same := f.acquire(t, semanticSpec(a, b, a))
	wantHanded(t, "a Hot Reload that keeps its indexes", d, want...)

	longer, c := use("a", 2*time.Hour), use("c", time.Hour)
	second := f.acquire(t, semanticSpec(longer, c))
	want = append(want, []statestore.SemanticUse{longer, b, c})
	wantHanded(t, "a Hot Reload to other indexes", d, want...)
	first.Release()
	wantHanded(t, "one of two snapshots with one list released", d, want...)
	same.Release()
	want = append(want, []statestore.SemanticUse{longer, c})
	wantHanded(t, "both released", d, want...)
	second.Release()
	want = append(want, nil)
	wantHanded(t, "the last snapshot that uses it released", d, want...)
	second.Release()
	plain.Release()
	wantHanded(t, "every snapshot released", d, want...)
}

// TestIndexesOnTheCacheConnection checks that the Semantic Cache is on
// stateStore.cache when that is set, which alone gets the indexes and answers
// its questions, and that both handles share the main one without it.
func TestIndexesOnTheCacheConnection(t *testing.T) {
	o := &opener{setup: func(d *driver) { d.status.SemanticSearch = statestore.Yes }}
	f := newFixture(t, o.openers())
	spec := semanticSpec(use("a", time.Hour))
	spec.Cache = cacheConfig(cacheURL)
	f.acquire(t, spec)
	ds := o.drivers()
	wantHanded(t, "the main connection", ds[0])
	wantHanded(t, "the cache connection", ds[1], []statestore.SemanticUse{use("a", time.Hour)})
	ds[0].setStatus(statestore.Status{SemanticSearch: statestore.No})
	f.m.refresh()
	if f.status.on(catalog.ReasonSemanticCacheUnsupported) {
		t.Error("the main connection offers no vector search and holds no Semantic Cache, yet the reason is raised")
	}
	ds[1].setStatus(statestore.Status{SemanticSearch: statestore.No})
	f.m.refresh()
	if !f.status.on(catalog.ReasonSemanticCacheUnsupported) {
		t.Error("the cache connection offers no vector search, and nothing says so")
	}
}

// TestLastSnapshotLeavesTheIndexes checks a Hot Reload to another State
// Store: the stores queued for the old driver still find its indexes, as
// those that a Token Budget settles find its counters, and the driver closes
// after them.
func TestLastSnapshotLeavesTheIndexes(t *testing.T) {
	ev := &events{}
	o := &opener{events: ev, setup: func(d *driver) {
		if d.cfg.URL == mainURL {
			d.blockWrite, d.writeEntered = make(chan struct{}), make(chan struct{}, 4)
		}
	}}
	f := newFixture(t, o.openers())
	old := f.acquire(t, semanticSpec(use("a", time.Hour)))
	d := o.drivers()[0]
	if !old.Cache.Enqueuer().Enqueue(statestore.ClassSemantic, semanticStore("one")) {
		t.Fatal("Enqueue refused")
	}
	<-d.writeEntered
	if !old.Cache.Enqueuer().Enqueue(statestore.ClassSemantic, semanticStore("two")) {
		t.Fatal("Enqueue refused")
	}
	next := semanticSpec(use("a", time.Hour))
	next.Main.URL = "redis://127.0.0.2:6379"
	f.acquire(t, next)
	old.Release()
	close(d.blockWrite)
	waitFor(t, "the old driver to close", func() bool { return d.closed.Load() })
	want := []string{
		"1 indexes for " + mainURL, "1 indexes for redis://127.0.0.2:6379",
		"write one to " + mainURL, "write two to " + mainURL, "close " + mainURL,
	}
	if got := ev.list(); !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// TestSnapshotAfterTheLast checks the race the case above leaves open: a
// connection whose last snapshot is being released while a new one that uses
// no Semantic Cache takes it over gives the indexes up.
func TestSnapshotAfterTheLast(t *testing.T) {
	o := &opener{}
	f := newFixture(t, o.openers())
	old := f.acquire(t, semanticSpec(use("a", time.Hour)))
	d := o.drivers()[0]
	f.m.mu.Lock()
	f.m.countLocked(old.Main, -1) // what Release does before it drops its reference
	f.m.mu.Unlock()
	wantHanded(t, "the last snapshot on its way out", d, []statestore.SemanticUse{use("a", time.Hour)})
	f.acquire(t, semanticSpec())
	wantHanded(t, "another snapshot without a Semantic Cache", d, []statestore.SemanticUse{use("a", time.Hour)}, nil)
}

// TestRotationHandsTheIndexes checks that the driver a rotated URL secret
// opens has the indexes of the live snapshots before a call reaches it, and
// that later changes reach that driver alone.
func TestRotationHandsTheIndexes(t *testing.T) {
	secrets := newWatchedSecrets(map[secret.Ref]string{urlRef: mainURL})
	o := &opener{}
	f := newFixture(t, o.openers())
	spec := fileSpec(mainURL, secrets)
	spec.Semantic = []statestore.SemanticUse{use("a", time.Hour)}
	f.acquire(t, spec)
	if err := secrets.rotate(urlRef, cacheURL); err != nil {
		t.Fatalf("rotate = %v", err)
	}
	ds := o.drivers()
	if len(ds) != 2 {
		t.Fatalf("%d drivers opened, want 2", len(ds))
	}
	wantHanded(t, "the new driver", ds[1], []statestore.SemanticUse{use("a", time.Hour)})
	wantHanded(t, "the old driver", ds[0], []statestore.SemanticUse{use("a", time.Hour)})

	spec = fileSpec(cacheURL, secrets)
	spec.Semantic = []statestore.SemanticUse{use("b", time.Hour)}
	f.acquire(t, spec)
	wantHanded(t, "the new driver after a Hot Reload", ds[1], []statestore.SemanticUse{use("a", time.Hour)},
		[]statestore.SemanticUse{use("a", time.Hour), use("b", time.Hour)})
	wantHanded(t, "the old driver after a Hot Reload", ds[0], []statestore.SemanticUse{use("a", time.Hour)})
}

// TestRotationWithoutASemanticCache checks that a rotation tells the new
// driver of no index when no live snapshot uses one.
func TestRotationWithoutASemanticCache(t *testing.T) {
	secrets := newWatchedSecrets(map[secret.Ref]string{urlRef: mainURL})
	o := &opener{}
	f := newFixture(t, o.openers())
	f.acquire(t, fileSpec(mainURL, secrets))
	if err := secrets.rotate(urlRef, cacheURL); err != nil {
		t.Fatalf("rotate = %v", err)
	}
	wantHanded(t, "the new driver", o.drivers()[1])
}

// TestSemanticUnsupportedReason checks semantic_cache_unsupported: raised
// while a live snapshot uses the Semantic Cache and its deployment was found
// to offer no vector search, not while that is unknown, and gone with the
// snapshot, with a server that offers it, as after a failover, and at Close.
func TestSemanticUnsupportedReason(t *testing.T) {
	r := catalog.ReasonSemanticCacheUnsupported
	o := &opener{setup: func(d *driver) { d.status.SemanticSearch = statestore.No }}
	f := newFixture(t, o.openers())
	f.acquire(t, semanticSpec())
	if f.status.on(r) {
		t.Fatal("raised without a Semantic Cache")
	}
	hs := f.acquire(t, semanticSpec(use("a", time.Hour)))
	d := o.drivers()[0]
	for _, step := range []struct {
		found statestore.Tristate
		want  bool
	}{{statestore.No, true}, {statestore.Yes, false}, {statestore.No, true}, {statestore.Unknown, false}, {statestore.No, true}} {
		d.setStatus(statestore.Status{SemanticSearch: step.found})
		calls := d.statusCalls.Load()
		waitFor(t, "the status poll's timer", func() bool { return f.clk.Pending() >= 1 })
		f.clk.Advance(DefaultStatusInterval)
		waitFor(t, "a status poll", func() bool { return d.statusCalls.Load() > calls && f.status.on(r) == step.want })
	}
	hs.Release()
	if f.status.on(r) {
		t.Fatal("still raised after the snapshot that uses it was released")
	}
	f.acquire(t, semanticSpec(use("a", time.Hour)))
	if !f.status.on(r) {
		t.Fatal("not raised for the next snapshot")
	}
	if err := f.m.Close(context.Background()); err != nil {
		t.Fatalf("Close = %v", err)
	}
	if f.status.on(r) {
		t.Error("still raised after Close")
	}
}

// TestSemanticCacheOnMemory checks a Semantic Cache on the memory driver: no
// reason is raised, a store is admitted by no memory rule, and its entry
// serves the next snapshot of the connection, too.
func TestSemanticCacheOnMemory(t *testing.T) {
	f := newFixture(t, Openers{Memory: memory.Open})
	spec := memorySpec(statestore.SourceFallback)
	spec.Semantic = []statestore.SemanticUse{use("a", time.Hour)}
	hs := f.acquire(t, spec)
	if f.status.on(catalog.ReasonSemanticCacheUnsupported) {
		t.Error("semantic_cache_unsupported is raised")
	}
	w := semanticStore("one")
	w.Semantic.Key.Index, w.Semantic.Vector, w.Semantic.TTL = use("a", time.Hour).Index, []float32{1, 0, 0, 0, 0, 0, 0, 0}, time.Hour
	if !statestore.AdmitSemantic(hs.Cache.Store(), w.Semantic) {
		t.Error("the memory driver has no rule to refuse a store with")
	}
	hs.Cache.Store().Write(t.Context(), []*statestore.Write{w})
	if w.Err != nil || !w.Applied {
		t.Fatalf("store on the memory driver: Err %v, Applied %v", w.Err, w.Applied)
	}
	next := f.acquire(t, spec)
	hs.Release()
	c := &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: time.Second, Semantic: &statestore.SemanticLookup{
		Key: w.Semantic.Key, Vector: w.Semantic.Vector, MinSimilarity: 1, MaxAge: time.Hour,
	}}
	if err := statestore.CheckSemantic(t.Context(), next.Cache.Store(), nil, c); err != nil {
		t.Fatalf("CheckSemantic after a Hot Reload: %v", err)
	}
	next.Cache.Store().Read(t.Context(), nil, []*statestore.Call{c})
	if c.Err != nil || !c.Semantic.Found || string(c.Semantic.Entry.Completion) != string(w.Semantic.Entry.Completion) {
		t.Errorf("lookup after a Hot Reload: Err %v, found %v, %q", c.Err, c.Semantic.Found, c.Semantic.Entry.Completion)
	}
}

// TestEvictionReasonForTheSemanticCache checks that a connection that holds a
// Semantic Cache raises state_store_eviction_policy for every policy but
// noeviction, volatile-ttl included, which suits the Response Cache beside
// it.
func TestEvictionReasonForTheSemanticCache(t *testing.T) {
	r := catalog.ReasonStateStoreEvictionPolicy
	for _, dedicated := range []bool{false, true} {
		t.Run("dedicated="+strconv.FormatBool(dedicated), func(t *testing.T) {
			// volatile-ttl: fit for the Response Cache alone.
			o := &opener{setup: func(d *driver) {
				d.status = statestore.Status{EvictionPolicy: statestore.No, CacheEvictionPolicy: statestore.Yes}
			}}
			f := newFixture(t, o.openers())
			spec := semanticSpec()
			spec.Caches = true
			if dedicated {
				spec.Cache = cacheConfig(cacheURL)
			}
			f.acquire(t, spec)
			if f.status.on(r) {
				t.Fatal("raised for a Response Cache on volatile-ttl")
			}
			spec.Semantic = []statestore.SemanticUse{use("a", time.Hour)}
			hs := f.acquire(t, spec)
			if !f.status.on(r) {
				t.Fatal("not raised for a Semantic Cache on volatile-ttl")
			}
			hs.Release()
			if f.status.on(r) {
				t.Fatal("still raised after its snapshot was released")
			}
			hs = f.acquire(t, spec)
			for _, d := range o.drivers() {
				d.setStatus(statestore.Status{EvictionPolicy: statestore.Yes, CacheEvictionPolicy: statestore.Yes})
			}
			f.m.refresh()
			if f.status.on(r) {
				t.Error("raised for a Semantic Cache on noeviction")
			}
			hs.Release()
		})
	}
}

// TestViewAdmitsSemanticStores checks that the memory rules of the driver
// that serves a connection reach a Filter through its snapshot's Store, also
// after a rotation.
func TestViewAdmitsSemanticStores(t *testing.T) {
	st := semanticStore("one").Semantic
	secrets := newWatchedSecrets(map[secret.Ref]string{urlRef: mainURL})
	o := &opener{setup: func(d *driver) {
		if d.cfg.URL == mainURL {
			d.refuse = st.Size()
		}
	}}
	f := newFixture(t, o.openers())
	hs := f.acquire(t, fileSpec(mainURL, secrets))
	if _, plain := hs.Cache.Store().(*driver); plain {
		t.Fatal("the connection has no view")
	}
	if statestore.AdmitSemantic(hs.Cache.Store(), st) {
		t.Error("a store that the memory rules skip was admitted")
	}
	st.Entry.Completion = append(st.Entry.Completion, make([]byte, 100)...)
	if !statestore.AdmitSemantic(hs.Cache.Store(), st) {
		t.Error("another store was refused")
	}
	st.Entry.Completion = st.Entry.Completion[:3]
	if err := secrets.rotate(urlRef, cacheURL); err != nil {
		t.Fatalf("rotate = %v", err)
	}
	if !statestore.AdmitSemantic(hs.Cache.Store(), st) {
		t.Error("the rotated connection still answers by the old driver's memory")
	}
}

// TestViewChecksSemanticLookups checks that a Filter learns through its
// snapshot's Store what the driver that serves the connection says of a lookup
// before it is made, also after a rotation.
func TestViewChecksSemanticLookups(t *testing.T) {
	secrets := newWatchedSecrets(map[secret.Ref]string{urlRef: mainURL})
	o := &opener{setup: func(d *driver) {
		if d.cfg.URL == mainURL {
			d.hopeless = statestore.ErrBreakerOpen
		}
	}}
	f := newFixture(t, o.openers())
	hs := f.acquire(t, fileSpec(mainURL, secrets))
	c := &statestore.Call{Kind: statestore.OpSemanticGet, Semantic: &statestore.SemanticLookup{}}
	if err := statestore.CheckSemantic(t.Context(), hs.Cache.Store(), nil, c); err != statestore.ErrBreakerOpen {
		t.Errorf("CheckSemantic = %v, want what the driver says", err)
	}
	if err := secrets.rotate(urlRef, cacheURL); err != nil {
		t.Fatalf("rotate = %v", err)
	}
	if err := statestore.CheckSemantic(t.Context(), hs.Cache.Store(), nil, c); err != nil {
		t.Errorf("CheckSemantic = %v, want the word of the new driver", err)
	}
}

// TestConcurrentSemanticSnapshots checks, under the race detector, that a
// driver ends with the indexes of the snapshots that are left, in whatever
// order the others came and went.
func TestConcurrentSemanticSnapshots(t *testing.T) {
	o := &opener{}
	f := newFixture(t, o.openers())
	keep := f.acquire(t, semanticSpec(use("kept", time.Hour)))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 50 {
				hs, err := f.m.Acquire(context.Background(), semanticSpec(use(strconv.Itoa((g+i)%5), time.Duration(1+i)*time.Minute)))
				if err != nil {
					t.Errorf("Acquire = %v", err)
					return
				}
				hs.Release()
			}
		})
	}
	wg.Wait()
	d := o.drivers()[0]
	lists := d.handed()
	if want := []statestore.SemanticUse{use("kept", time.Hour)}; !reflect.DeepEqual(lists[len(lists)-1], want) {
		t.Errorf("the driver ends with %v, want %v", lists[len(lists)-1], want)
	}
	keep.Release()
	if len(o.drivers()) != 1 {
		t.Errorf("%d drivers opened, want 1", len(o.drivers()))
	}
}
