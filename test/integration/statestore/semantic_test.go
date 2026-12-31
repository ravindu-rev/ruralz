// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"context"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/redis"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/respproxy"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
)

// The storage of the Semantic Cache
// (docs/architecture/11-scalability-and-distributed-state.md "Semantic Cache
// layout") on real servers, called in process as a Filter calls it: through
// the Manager, which hands the driver the indexes of a snapshot, raises the
// degraded reasons and writes stores from the post-commit queue. The
// conformance suite of the drivers checks what one lookup and one store
// answer on every kind; these are the scenarios around them.

const (
	// semanticDims is the length of the scenarios' vectors.
	semanticDims = 256
	// semanticTTL is the cache.semantic.ttl of their AIModel.
	semanticTTL = time.Hour
	// semanticTimeout is the stateStoreTimeout of a lookup and a store, in
	// Node time.
	semanticTimeout = time.Second
	// roomy is a maxmemory that no scenario fills.
	roomy = "256mb"
)

// vectorKinds returns the container kinds of topology topo whose servers
// offer vector search: Vector Sets on Redis, valkey-search on Valkey.
func vectorKinds(topo statestore.Topology) []redisserver.Kind {
	switch topo {
	case statestore.TopologyCluster:
		return []redisserver.Kind{redisserver.Redis8Cluster, redisserver.Valkey9SearchCluster}
	case statestore.TopologySentinel:
		return []redisserver.Kind{redisserver.Redis8Sentinel, redisserver.Valkey9SearchSentinel}
	default:
		return []redisserver.Kind{redisserver.Redis8, redisserver.Valkey9Search}
	}
}

// searchCommand is the command of a lookup on a deployment of kind k, which
// offers vector search.
func searchCommand(k redisserver.Kind) string {
	if k.Image() == redisserver.ImageValkeySearch {
		return "FT.SEARCH"
	}
	return "VSIM"
}

// semanticNode is the State Store of one Node with a snapshot whose Semantic
// Cache uses one index, and a partition of it. Its Node clock moves only in
// until and eventually, so no call times out on a loaded machine.
type semanticNode struct {
	t       *testing.T
	clk     *clocktest.Fake
	reasons *reasons
	store   statestore.Store
	queue   statestore.Enqueuer
	key     statestore.SemanticKey
}

// semanticIndex is the index of the scenarios.
func semanticIndex() statestore.SemanticIndex {
	return statestore.SemanticIndex{AIModel: "assistant", Provider: "embeddings", Model: "embed", Dimensions: semanticDims}
}

// startSemantic starts a Node's State Store on dep, reached at storeURL, its
// clock at the server's TIME.
func startSemantic(t *testing.T, dep *redisserver.Deployment, storeURL string) *semanticNode {
	t.Helper()
	x := semanticIndex()
	n := &semanticNode{t: t, clk: clocktest.New(serverTime(t, dep.Primary()).Truncate(time.Second)), reasons: &reasons{on: map[catalog.Reason]bool{}}}
	n.key = statestore.SemanticKey{Index: x, Principal: statestore.DigestOf("acme"), Partition: statestore.DigestOf("support")}
	m := manager.New(context.Background(), manager.Config{
		Deps:    statestore.Deps{Clock: n.clk, Status: n.reasons, NodeCount: func() int64 { return 1 }},
		Openers: manager.Openers{Redis: redis.Open},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Errorf("close the State Store: %v", err)
		}
	})
	hs, err := m.Acquire(t.Context(), manager.Spec{
		Main:   statestore.Config{Driver: statestore.DriverRedis, Topology: dep.Topology(), URL: storeURL},
		Limits: true, Semantic: []statestore.SemanticUse{{Index: x, TTL: semanticTTL}},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.store, n.queue = hs.Cache.Store(), hs.Cache.Enqueuer()
	return n
}

// reasons records the degraded reasons a Manager raises.
type reasons struct {
	mu sync.Mutex
	on map[catalog.Reason]bool
}

// SetDegraded implements emit.NodeStatus.
func (r *reasons) SetDegraded(reason catalog.Reason, _ string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on[reason] = on
}

// SetCleartextHops implements emit.NodeStatus.
func (*reasons) SetCleartextHops(catalog.Hop, int) {}

// raised reports whether reason is up.
func (n *semanticNode) raised(reason catalog.Reason) bool {
	n.reasons.mu.Lock()
	defer n.reasons.mu.Unlock()
	return n.reasons.on[reason]
}

// until waits for cond, the Node clock a second further at each poll.
func (n *semanticNode) until(what string, cond func() bool) {
	n.t.Helper()
	waitFor(n.t, what, func() bool {
		if cond() {
			return true
		}
		n.clk.Advance(time.Second)
		return false
	})
}

// lookup is a call for the entry nearest to v, at 0.9 or above.
func (n *semanticNode) lookup(v []float32) *statestore.Call {
	return &statestore.Call{Kind: statestore.OpSemanticGet, Timeout: semanticTimeout, Semantic: &statestore.SemanticLookup{
		Key: n.key, Vector: v, MinSimilarity: 0.9, MaxAge: semanticTTL,
	}}
}

// bounded returns a context that ends after the real time given. It has no
// deadline, which the driver would read on the Node clock.
func (n *semanticNode) bounded(atMost time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(n.t.Context())
	stop := time.AfterFunc(atMost, cancel)
	return ctx, func() { stop.Stop(); cancel() }
}

// read runs c, for at most the real time given.
func (n *semanticNode) read(c *statestore.Call, atMost time.Duration) {
	ctx, cancel := n.bounded(atMost)
	defer cancel()
	rb := statestore.NewRequestBudget(semanticTimeout, 0)
	n.store.Read(ctx, &rb, []*statestore.Call{c})
}

// look runs a lookup of v that has to be answered.
func (n *semanticNode) look(v []float32) *statestore.SemanticLookup {
	n.t.Helper()
	c := n.lookup(v)
	n.read(c, requestTimeout)
	if c.Err != nil || !c.Done {
		n.t.Fatalf("a lookup: Err %v, Done %v", c.Err, c.Done)
	}
	return c.Semantic
}

// eventually looks v up again and again, the Node clock a second further
// each time, until done takes an answer.
func (n *semanticNode) eventually(what string, v []float32, done func(c *statestore.Call) bool) {
	n.t.Helper()
	var c *statestore.Call
	met := false
	defer func() {
		if !met {
			n.t.Logf("the last lookup: Err %v, %+v", c.Err, c.Semantic)
		}
	}()
	n.until(what, func() bool {
		c = n.lookup(v)
		n.read(c, time.Second)
		return done(c)
	})
	met = true
}

// answers reports a lookup that the State Store answered.
func answers(c *statestore.Call) bool { return c.Err == nil }

// hits returns a condition on a lookup: a hit with the completion text.
func hits(text string) func(c *statestore.Call) bool {
	return func(c *statestore.Call) bool { return c.Err == nil && holds(c.Semantic, text) }
}

// holds reports whether l is a hit with the completion text.
func holds(l *statestore.SemanticLookup, text string) bool {
	return l.Found && string(l.Entry.Completion) == text
}

// kept is what a store's observer learned.
type kept struct {
	outcome statestore.SemanticOutcome
	err     *statestore.Error
}

// observer hands on what became of one store.
type observer chan kept

// SemanticStored implements statestore.SemanticObserver.
func (o observer) SemanticStored(s *statestore.SemanticStore, err *statestore.Error) {
	o <- kept{s.Outcome, err}
}

// entry is a store of the completion text for v.
func (n *semanticNode) entry(v []float32, text string) *statestore.SemanticStore {
	return &statestore.SemanticStore{Key: n.key, Vector: v, TTL: semanticTTL, Received: n.clk.Now(), Entry: statestore.SemanticEntry{
		Completion: []byte(text), Usage: ai.Usage{Input: 20, Output: 300}, Cost: 4_560, Currency: "USD",
	}}
}

// put writes an entry through the post-commit queue and returns what became
// of it.
func (n *semanticNode) put(v []float32, text string) kept {
	n.t.Helper()
	o := make(observer, 1)
	s := n.entry(v, text)
	s.Observer = o
	if !n.queue.Enqueue(statestore.ClassSemantic, &statestore.Write{Kind: statestore.OpSemanticSet, Timeout: semanticTimeout, Semantic: s}) {
		n.t.Fatalf("the queue dropped the store of %q", text)
	}
	select {
	case k := <-o:
		return k
	case <-time.After(waitTimeout):
		n.t.Fatalf("nothing became of the store of %q", text)
		return kept{}
	}
}

// keep puts an entry that has to be stored.
func (n *semanticNode) keep(v []float32, text string) {
	n.t.Helper()
	if k := n.put(v, text); k.err != nil || k.outcome != statestore.SemanticStored {
		n.t.Fatalf("the store of %q: outcome %q, Err %v", text, k.outcome, k.err)
	}
}

// refill puts an entry until it is stored, the Node clock a second further each
// time. Where the server was another one, the connection of the stores may have to
// wait for a dial of the next second, after the first of the lookups', and a store
// fails until then.
func (n *semanticNode) refill(v []float32, text string) {
	n.t.Helper()
	n.until("a store of "+text, func() bool {
		k := n.put(v, text)
		if k.err != nil {
			n.t.Logf("a store of %q: %v", text, k.err)
		}
		return k.err == nil && k.outcome == statestore.SemanticStored
	})
}

// admitted reports whether the memory rules let an entry of the size of v's
// be stored.
func (n *semanticNode) admitted(v []float32) bool {
	return statestore.AdmitSemantic(n.store, n.entry(v, "x"))
}

// limit runs one Rate Limit script and returns its failure.
func (n *semanticNode) limit() *statestore.Error {
	ctx, cancel := n.bounded(requestTimeout)
	defer cancel()
	c := &statestore.Call{Kind: statestore.OpGCRA, Timeout: callTimeout, GCRA: statestore.GCRA{
		Policy: "rl", Digest: statestore.DigestOf("acme"), Limits: []statestore.GCRALimit{{Requests: 1e6, Window: time.Second, Burst: 1e6}},
		Out: make([]statestore.GCRAOutcome, 1),
	}}
	rb := statestore.NewRequestBudget(callTimeout, 0)
	n.store.Consume(ctx, &rb, []*statestore.Call{c})
	return c.Err
}

// onOwner runs a command on the primary that holds its key.
func onOwner(t *testing.T, dep *redisserver.Deployment, args ...string) redisserver.Value {
	t.Helper()
	for _, srv := range dep.Nodes() {
		v, err := srv.Do(t.Context(), args...)
		if err == nil {
			return v
		}
		if !strings.Contains(err.Error(), "MOVED") {
			t.Fatalf("%s on %s: %v", args[0], srv.Name(), err)
		}
	}
	t.Fatalf("%s: no primary holds the key", args[0])
	return redisserver.Value{}
}

// on runs a command on srv.
func on(t *testing.T, srv *redisserver.Server, args ...string) redisserver.Value {
	t.Helper()
	v, err := srv.Do(t.Context(), args...)
	if err != nil {
		t.Fatalf("%s on %s: %v", args[0], srv.Name(), err)
	}
	return v
}

// onEvery runs a command on every primary.
func onEvery(t *testing.T, dep *redisserver.Deployment, args ...string) {
	t.Helper()
	for _, srv := range dep.Nodes() {
		on(t, srv, args...)
	}
}

// ledger returns what the ledger of n's principal says.
func (n *semanticNode) ledger(dep *redisserver.Deployment) map[string]string {
	n.t.Helper()
	v := onOwner(n.t, dep, "HGETALL", string(keys.AppendSemanticLedger(nil, n.key.Principal)))
	out := map[string]string{}
	for i := 0; i+1 < len(v.Elems); i += 2 {
		out[v.Elems[i].Str] = v.Elems[i+1].Str
	}
	return out
}

// TestSemanticCacheOnEveryKind checks what a Node finds on each kind of State
// Store. One with vector search keeps an entry that the post-commit queue
// wrote, and gives it to its own principal and partition alone. One without
// answers a lookup and a store with RZ-STS-005 and gets no vector command, the
// Node reports semantic_cache_unsupported, and its Rate Limits go on.
func TestSemanticCacheOnEveryKind(t *testing.T) {
	for _, k := range allKinds() {
		t.Run(string(k), func(t *testing.T) {
			dep := redisserver.Start(t, k, redisserver.Options{})
			offered, err := dep.VectorSearch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			n, v := startSemantic(t, dep, dep.URL()), statestoretest.Embedding("question", semanticDims)
			if !offered {
				unsupported(n, dep, v)
				return
			}
			n.eventually("an answer", v, answers)
			if l := n.look(v); l.Found {
				t.Fatalf("a hit in an empty cache: %+v", l)
			}
			n.keep(v, "answer")
			l := n.look(v)
			if !holds(l, "answer") || l.Similarity != 1 || l.Entry.Usage != (ai.Usage{Input: 20, Output: 300}) || l.Entry.Cost != 4_560 || l.Entry.Currency != "USD" {
				t.Errorf("the entry reads %+v", l)
			}
			for what, key := range map[string]statestore.SemanticKey{
				"another principal": {Index: n.key.Index, Principal: statestore.DigestOf("other"), Partition: n.key.Partition},
				"another partition": {Index: n.key.Index, Principal: n.key.Principal, Partition: statestore.DigestOf("other")},
			} {
				other := *n
				other.key = key
				if l := other.look(v); l.Found {
					t.Errorf("%s sees the entry: %+v", what, l)
				}
			}
			// Each shard's server tells for itself, some after the answers above.
			n.until("vector search on every shard", func() bool {
				return n.store.Supports(statestore.CapVectorSets) || n.store.Supports(statestore.CapValkeySearch)
			})
			n.clk.Advance(manager.DefaultStatusInterval)
			if n.raised(catalog.ReasonSemanticCacheUnsupported) {
				t.Error("semantic_cache_unsupported on a server with vector search")
			}
			if err := n.limit(); err != nil {
				t.Errorf("a Rate Limit beside the Semantic Cache: %v", err)
			}
		})
	}
}

// unsupported checks n on dep, whose servers offer no vector search.
func unsupported(n *semanticNode, dep *redisserver.Deployment, v []float32) {
	n.t.Helper()
	n.eventually("RZ-STS-005", v, func(c *statestore.Call) bool { return c.Err == statestore.ErrUnsupported })
	if k := n.put(v, "answer"); k.err != statestore.ErrUnsupported || k.outcome != 0 {
		n.t.Errorf("a store: outcome %q, Err %v, want RZ-STS-005", k.outcome, k.err)
	}
	n.until("semantic_cache_unsupported", func() bool { return n.raised(catalog.ReasonSemanticCacheUnsupported) })
	if n.store.Supports(statestore.CapVectorSets) || n.store.Supports(statestore.CapValkeySearch) {
		n.t.Error("the driver names vector search that no server offers")
	}
	if err := n.limit(); err != nil {
		n.t.Errorf("a Rate Limit on a server without vector search: %v", err)
	}
	for _, srv := range dep.Nodes() {
		for name := range commandStats(n.t, srv) {
			if strings.HasPrefix(name, "V") || strings.HasPrefix(name, "FT.") {
				n.t.Errorf("%s ran %s", srv.Name(), name)
			}
		}
	}
}

// TestSemanticCacheMemory checks the memory rules and a full deployment on
// both engines. Stores wait for the first reading of the server's memory, and
// none is admitted above 70% of maxmemory. A server at its maxmemory refuses a
// store that comes all the same, which leaves nothing behind; Vector Sets then
// go on answering lookups, while valkey-search refuses them with RZ-STS-002.
// Once there is room, everything works again. Any other maxmemory-policy than
// noeviction raises state_store_eviction_policy, volatile-ttl included.
func TestSemanticCacheMemory(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			dep := redisserver.Start(t, k, redisserver.Options{})
			onEvery(t, dep, "CONFIG", "SET", "maxmemory", roomy)
			n, v, w := startSemantic(t, dep, dep.URL()), statestoretest.Embedding("v", semanticDims), statestoretest.Embedding("w", semanticDims)
			n.eventually("an answer", v, answers)
			n.until("the memory rules to admit a store", func() bool { return n.admitted(v) })
			n.keep(v, "kept")
			before := n.ledger(dep)

			onEvery(t, dep, "CONFIG", "SET", "maxmemory", "1mb")
			n.until("the memory rules to skip a store", func() bool { return !n.admitted(w) })
			if got := n.put(w, "refused"); got.err != statestore.ErrFailed || got.outcome != 0 {
				t.Errorf("a store on a full server: outcome %q, Err %v, want RZ-STS-002", got.outcome, got.err)
			}
			if after := n.ledger(dep); !maps.Equal(after, before) {
				t.Errorf("the refused store changed the ledger from %v to %v", before, after)
			}
			c := n.lookup(v)
			n.read(c, requestTimeout)
			if searchCommand(k) == "VSIM" {
				if !hits("kept")(c) {
					t.Errorf("a lookup on a full server: Err %v, %+v, want the entry", c.Err, c.Semantic)
				}
			} else if c.Err != statestore.ErrFailed {
				t.Errorf("a lookup on a full server: Err %v, want RZ-STS-002", c.Err)
			}

			onEvery(t, dep, "CONFIG", "SET", "maxmemory", roomy)
			n.until("the memory rules to admit a store again", func() bool { return n.admitted(w) })
			n.keep(w, "stored")
			for text, u := range map[string][]float32{"kept": v, "stored": w} {
				if l := n.look(u); !holds(l, text) {
					t.Errorf("with room again: %+v, want %q", l, text)
				}
			}

			if n.raised(catalog.ReasonStateStoreEvictionPolicy) {
				t.Error("state_store_eviction_policy with noeviction")
			}
			for _, policy := range []string{"volatile-ttl", "allkeys-lru"} {
				onEvery(t, dep, "CONFIG", "SET", "maxmemory-policy", policy)
				n.until("state_store_eviction_policy", func() bool { return n.raised(catalog.ReasonStateStoreEvictionPolicy) })
				onEvery(t, dep, "CONFIG", "SET", "maxmemory-policy", "noeviction")
				n.until("no state_store_eviction_policy", func() bool { return !n.raised(catalog.ReasonStateStoreEvictionPolicy) })
			}
		})
	}
}

// indexes returns the valkey-search indexes of srv.
func indexes(t *testing.T, srv *redisserver.Server) []string {
	t.Helper()
	v, err := srv.Do(t.Context(), "FT._LIST")
	if err != nil {
		t.Fatalf("FT._LIST on %s: %v", srv.Name(), err)
	}
	var out []string
	for _, e := range v.Elems {
		out = append(out, e.Str)
	}
	return out
}

// TestSemanticCacheIndexes checks the valkey-search indexes on real servers:
// four Nodes that start together leave one index on every primary, and an
// index whose time in the registry has passed is gone from all of them.
func TestSemanticCacheIndexes(t *testing.T) {
	for _, k := range []redisserver.Kind{redisserver.Valkey9Search, redisserver.Valkey9SearchCluster} {
		t.Run(string(k), func(t *testing.T) {
			dep := redisserver.Start(t, k, redisserver.Options{})
			unused := semanticIndex()
			unused.Model = "retired"
			name := string(keys.AppendSemanticIndex(nil, unused.ID()))
			onEvery(t, dep, "FT.CREATE", name, "ON", "HASH", "PREFIX", "1", name+":", "SCHEMA", "v", "VECTOR", "FLAT", "6",
				"TYPE", "FLOAT32", "DIM", strconv.Itoa(semanticDims), "DISTANCE_METRIC", "COSINE", "p", "TAG", "t", "NUMERIC")
			onOwner(t, dep, "ZADD", keys.SemanticIndexes, "1", string(keys.AppendIndexID(nil, unused.ID())))

			v := statestoretest.Embedding("v", semanticDims)
			var nodes []*semanticNode
			for range 4 {
				nodes = append(nodes, startSemantic(t, dep, dep.URL()))
			}
			for _, n := range nodes {
				n.eventually("an answer", v, answers)
			}
			nodes[0].keep(v, "answer")
			for i, n := range nodes {
				if l := n.look(v); !holds(l, "answer") {
					t.Errorf("Node %d reads %+v", i, l)
				}
			}
			want := []string{string(keys.AppendSemanticIndex(nil, semanticIndex().ID()))}
			for _, srv := range dep.Nodes() {
				nodes[0].until("the index in use alone on "+srv.Name(), func() bool { return slices.Equal(indexes(t, srv), want) })
			}
			// The registry follows the servers: a Node enters an index once
			// every primary has it, and takes one out once none has it.
			nodes[0].until("the registry to name the index in use alone", func() bool {
				names := onOwner(t, dep, "ZRANGE", keys.SemanticIndexes, "0", "-1").Elems
				return len(names) == 1 && names[0].Str == string(keys.AppendIndexID(nil, semanticIndex().ID()))
			})
		})
	}
}

// TestSemanticCacheLostIndex checks a server whose valkey-search index is
// gone while the entries are there, as a restored data set has none: the
// lookup that meets it fails with RZ-STS-002, the Node creates the index
// again, and the entries answer again. After FLUSHALL, which takes index and
// entries, the cache starts anew.
func TestSemanticCacheLostIndex(t *testing.T) {
	for _, k := range []redisserver.Kind{redisserver.Valkey9Search, redisserver.Valkey9SearchCluster} {
		t.Run(string(k), func(t *testing.T) {
			dep := redisserver.Start(t, k, redisserver.Options{})
			n, v := startSemantic(t, dep, dep.URL()), statestoretest.Embedding("v", semanticDims)
			n.eventually("an answer", v, answers)
			n.keep(v, "kept")
			// The index is in the registry once every primary has it.
			n.until("the registry", func() bool {
				return onOwner(t, dep, "ZCARD", keys.SemanticIndexes).Int == 1
			})

			name := string(keys.AppendSemanticIndex(nil, n.key.Index.ID()))
			onEvery(t, dep, "FT.DROPINDEX", name)
			c := n.lookup(v)
			n.read(c, requestTimeout)
			if c.Err != statestore.ErrFailed {
				t.Errorf("a lookup without the index: Err %v, want RZ-STS-002", c.Err)
			}
			n.eventually("the entry in the new index", v, hits("kept"))

			onEvery(t, dep, "FLUSHALL")
			n.eventually("an empty cache", v, func(c *statestore.Call) bool { return c.Err == nil && !c.Semantic.Found })
			n.keep(v, "anew")
			if l := n.look(v); !holds(l, "anew") {
				t.Errorf("after FLUSHALL: %+v", l)
			}
		})
	}
}

// moveTo makes the proxy lead to dep, as a restarted or a promoted server
// behind one address does, and ends the connections to the server before.
func moveTo(t *testing.T, p *respproxy.Proxy, dep *redisserver.Deployment) {
	t.Helper()
	p.SetUpstream(dep.Primary().Addr())
	for _, m := range []faultproxy.Mode{faultproxy.Reset{}, faultproxy.Pass{}} {
		if err := p.SetMode(m); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSemanticCacheRestart checks a server that comes back without its data,
// and so without its index: the cache is empty, and fills again.
func TestSemanticCacheRestart(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			before, after := redisserver.Start(t, k, redisserver.Options{}), redisserver.Start(t, k, redisserver.Options{})
			p, storeURL := proxied(t, before)
			n, v := startSemantic(t, before, storeURL), statestoretest.Embedding("v", semanticDims)
			n.eventually("an answer", v, answers)
			n.keep(v, "lost")
			moveTo(t, p, after)
			n.eventually("an empty cache", v, func(c *statestore.Call) bool { return c.Err == nil && !c.Semantic.Found })
			n.refill(v, "anew")
			if l := n.look(v); !holds(l, "anew") {
				t.Errorf("after the restart: %+v", l)
			}
		})
	}
}

// TestSemanticCacheServerWithout checks a failover to a server that offers no
// vector search, and back: lookups and stores fail with RZ-STS-005 there, the
// Node reports semantic_cache_unsupported until it is back, and then finds the
// entries it stored before.
func TestSemanticCacheServerWithout(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			with, without := redisserver.Start(t, k, redisserver.Options{}), redisserver.Start(t, redisserver.Valkey9, redisserver.Options{})
			p, storeURL := proxied(t, with)
			n, v := startSemantic(t, with, storeURL), statestoretest.Embedding("v", semanticDims)
			n.eventually("an answer", v, answers)
			n.keep(v, "kept")

			moveTo(t, p, without)
			n.eventually("RZ-STS-005", v, func(c *statestore.Call) bool { return c.Err == statestore.ErrUnsupported })
			if got := n.put(v, "refused"); got.err != statestore.ErrUnsupported {
				t.Errorf("a store on the server without: %v", got.err)
			}
			n.until("semantic_cache_unsupported", func() bool { return n.raised(catalog.ReasonSemanticCacheUnsupported) })

			moveTo(t, p, with)
			n.eventually("the entry", v, hits("kept"))
			n.until("no semantic_cache_unsupported", func() bool { return !n.raised(catalog.ReasonSemanticCacheUnsupported) })
		})
	}
}

// TestSemanticCacheFailover checks a sentinel failover on both engines: the
// Node follows the promoted replica within 15 s (target) of Node time, finds
// there the entries that were replicated, creating the index of valkey-search
// where the replica has none, and stores there.
func TestSemanticCacheFailover(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologySentinel) {
		t.Run(string(k), func(t *testing.T) {
			dep := redisserver.Start(t, k, redisserver.Options{})
			n, v := startSemantic(t, dep, dep.URL()), statestoretest.Embedding("v", semanticDims)
			n.eventually("an answer", v, answers)
			n.keep(v, "kept")
			ledger, demoted := string(keys.AppendSemanticLedger(nil, n.key.Principal)), dep.Primary()
			waitFor(t, "the replica to hold the entry", func() bool {
				held, err := dep.Replica().Do(t.Context(), "EXISTS", ledger)
				return err == nil && held.Int == 1
			})
			if err := dep.Failover(t.Context()); err != nil {
				t.Fatal(err)
			}
			// The demoted server goes on answering searches until the Node
			// leaves it: a hit while it ran none came from the promoted one.
			ran := int64(-1)
			n.eventually("the entry on the promoted server", v, func(c *statestore.Call) bool {
				before := ran
				ran = commandStats(t, demoted)[searchCommand(k)]
				return ran == before && hits("kept")(c)
			})
			w := statestoretest.Embedding("w", semanticDims)
			n.refill(w, "stored")
			if l := n.look(w); !holds(l, "stored") {
				t.Errorf("a store after the failover: %+v", l)
			}
		})
	}
}

// whole waits until each of members knows them all and no other server, and
// every slot has an owner.
func whole(t *testing.T, members ...*redisserver.Server) {
	t.Helper()
	for _, srv := range members {
		waitFor(t, "the cluster to be whole for "+srv.Name(), func() bool {
			info := on(t, srv, "CLUSTER", "INFO").Str
			for _, line := range []string{"cluster_state:ok", "cluster_slots_ok:16384", "cluster_known_nodes:" + strconv.Itoa(len(members))} {
				if !strings.Contains(info, line+"\r\n") {
					return false
				}
			}
			return true
		})
	}
}

// leave takes srv, which holds no key, out of the cluster of the others, the
// first of which takes over its slots.
func leave(t *testing.T, srv *redisserver.Server, others ...*redisserver.Server) {
	t.Helper()
	var id, first, last string
	for line := range strings.Lines(on(t, srv, "CLUSTER", "NODES").Str) {
		if f := strings.Fields(line); strings.Contains(f[2], "myself") {
			id = f[0]
			first, last, _ = strings.Cut(f[8], "-")
		}
	}
	on(t, srv, "CLUSTER", "RESET", "HARD")
	for _, other := range others {
		// One may have heard from another that the server is forgotten.
		if _, err := other.Do(t.Context(), "CLUSTER", "FORGET", id); err != nil && !strings.Contains(err.Error(), "Unknown node") {
			t.Fatalf("CLUSTER FORGET on %s: %v", other.Name(), err)
		}
	}
	on(t, others[0], "CLUSTER", "ADDSLOTSRANGE", first, last)
	whole(t, others...)
}

// moveSlot moves slot with its keys from one primary of dep to another, as
// redis-cli --cluster reshard does.
func moveSlot(t *testing.T, dep *redisserver.Deployment, slot uint16, from, to *redisserver.Server) {
	t.Helper()
	s, id := strconv.Itoa(int(slot)), on(t, to, "CLUSTER", "MYID").Str
	on(t, to, "CLUSTER", "SETSLOT", s, "IMPORTING", on(t, from, "CLUSTER", "MYID").Str)
	on(t, from, "CLUSTER", "SETSLOT", s, "MIGRATING", id)
	u, err := url.Parse(dep.URL())
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	host, port, err := net.SplitHostPort(to.Addr())
	if err != nil {
		t.Fatal(err)
	}
	migrate := []string{"MIGRATE", host, port, "", "0", "10000", "AUTH2", u.User.Username(), password, "KEYS"}
	for _, key := range on(t, from, "CLUSTER", "GETKEYSINSLOT", s, "100").Elems {
		migrate = append(migrate, key.Str)
	}
	on(t, from, migrate...)
	// The new owner learns of it first, so that no two redirect to each other.
	on(t, to, "CLUSTER", "SETSLOT", s, "NODE", id)
	onEvery(t, dep, "CLUSTER", "SETSLOT", s, "NODE", id)
}

// TestSemanticCacheMovedSlot checks a resharding on both engines: a primary
// joins the cluster and takes over the slot of a principal, with its entries.
// The first lookup goes to the primary they left, which redirects a VSIM, a
// failure of that one call, and answers an FT.SEARCH, which names no key, with
// a miss. The Node then finds the entries on the new primary, where it creates
// the index of valkey-search, and stores there. Its Rate Limits go on.
func TestSemanticCacheMovedSlot(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyCluster) {
		t.Run(string(k), func(t *testing.T) {
			dep := redisserver.Start(t, k, redisserver.Options{})
			members, joining := dep.Nodes()[:2], dep.Nodes()[2]
			leave(t, joining, members...)
			seeds, err := url.Parse(dep.URL())
			if err != nil {
				t.Fatal(err)
			}
			seeds.RawQuery = url.Values{"addr": {members[1].ClientAddr()}}.Encode()
			n, v := startSemantic(t, dep, seeds.String()), statestoretest.Embedding("v", semanticDims)
			n.eventually("an answer", v, answers)
			n.keep(v, "kept")
			if k == redisserver.Valkey9SearchCluster {
				n.until("the registry", func() bool { return onOwner(t, dep, "ZCARD", keys.SemanticIndexes).Int == 1 })
			}

			host, port, err := net.SplitHostPort(joining.Addr())
			if err != nil {
				t.Fatal(err)
			}
			on(t, members[0], "CLUSTER", "MEET", host, port)
			whole(t, dep.Nodes()...)
			ledger, from := string(keys.AppendSemanticLedger(nil, n.key.Principal)), members[0]
			if _, err := from.Do(t.Context(), "EXISTS", ledger); err != nil {
				from = members[1]
			}
			moveSlot(t, dep, keys.DigestSlot(n.key.Principal), from, joining)

			var want *statestore.Error
			if searchCommand(k) == "VSIM" {
				want = statestore.ErrFailed
			}
			c := n.lookup(v)
			// A slot map read in between already leads to the new primary.
			if n.read(c, requestTimeout); !hits("kept")(c) && (c.Err != want || c.Semantic.Found) {
				t.Errorf("the first lookup after the move: Err %v, %+v, want %v and no entry", c.Err, c.Semantic, want)
			}
			if err := n.limit(); err != nil {
				t.Errorf("a Rate Limit of the slot: %v", err)
			}
			n.eventually("the entry on the primary that joined", v, hits("kept"))
			w := statestoretest.Embedding("w", semanticDims)
			n.keep(w, "stored")
			if l := n.look(w); !holds(l, "stored") {
				t.Errorf("a store after the move: %+v", l)
			}
			if on(t, joining, "HGET", ledger, keys.LedgerEntries).Str != "2" {
				t.Error("the primary that joined does not hold both entries")
			}
		})
	}
}

// TestSemanticCacheStuckSearch checks that searches that do not end hold up
// nothing else. While the proxy holds the reply of a search on each of the
// connections of the lookups, Rate Limits, a Response Cache lookup and a store
// of the Semantic Cache are answered, and one lookup more bypasses the cache
// at once. The held ones are hits when their replies pass. The Node has 10
// connections to the shard, 8 of them for the vector commands.
func TestSemanticCacheStuckSearch(t *testing.T) {
	for _, k := range vectorKinds(statestore.TopologyStandalone) {
		t.Run(string(k), func(t *testing.T) {
			dep := redisserver.Start(t, k, redisserver.Options{})
			p, storeURL := proxied(t, dep)
			n, v := startSemantic(t, dep, storeURL), statestoretest.Embedding("v", semanticDims)
			n.eventually("an answer", v, answers)
			n.keep(v, "answer")
			lim := statestore.DefaultLimits()
			n.until("every connection", func() bool {
				if err := n.limit(); err != nil {
					t.Fatalf("a Rate Limit: %v", err)
				}
				return p.Stats().Active == int64(lim.PipelinedPerShard+lim.DedicatedPerShard)
			})
			n.look(v)

			search := searchCommand(k)
			before := p.Snapshot().Count(search)
			if err := p.SetReplyDelays(respproxy.ReplyDelay{Command: search, Delay: slowReply}); err != nil {
				t.Fatal(err)
			}
			held := make([]*statestore.Call, lim.DedicatedPerShard-1)
			var ended sync.WaitGroup
			done := make(chan struct{})
			for i := range held {
				held[i] = n.lookup(v)
				ended.Go(func() { n.read(held[i], requestTimeout) })
			}
			go func() { ended.Wait(); close(done) }()
			waitFor(t, "every search to be sent", func() bool { return p.Snapshot().Count(search)-before == int64(len(held)) })

			over := n.lookup(v)
			if n.read(over, requestTimeout); over.Err != statestore.ErrNotAttempted || !over.Semantic.Capped {
				t.Errorf("a lookup beyond the connections: Err %v, Capped %v, want RZ-STS-004 at once", over.Err, over.Semantic.Capped)
			}
			for range 100 {
				if err := n.limit(); err != nil {
					t.Fatalf("a Rate Limit beside the stuck searches: %v", err)
				}
			}
			d := statestore.DigestOf("uri")
			cached := &statestore.Call{Kind: statestore.OpCacheGet, Timeout: callTimeout, Lookup: statestore.CacheLookup{
				Key: statestore.CacheKey{URI: d, Partition: d}, Variant: d,
			}}
			if n.read(cached, requestTimeout); cached.Err != nil {
				t.Errorf("a Response Cache lookup beside the stuck searches: %v", cached.Err)
			}
			n.keep(statestoretest.Embedding("w", semanticDims), "stored")
			select {
			case <-done:
				t.Fatal("the held searches ended before everything else")
			default:
			}
			if got := p.Snapshot().Count(search) - before; got != int64(len(held)) {
				t.Errorf("%d searches sent, want the %d held ones", got, len(held))
			}

			if err := p.SetReplyDelays(); err != nil {
				t.Fatal(err)
			}
			<-done
			for i, c := range held {
				if !hits("answer")(c) {
					t.Errorf("held lookup %d: Err %v, %+v", i, c.Err, c.Semantic)
				}
			}
		})
	}
}
