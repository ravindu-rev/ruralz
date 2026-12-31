// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package security

import (
	"encoding/binary"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockup"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// The State Store entry MAC (docs/architecture/08-security-and-identity.md
// "Secrets" rule 9, docs/architecture/11-scalability-and-distributed-state.md
// "Response Cache layout"): with RURALZ_STATE_STORE_MAC_KEY_FILE set,
// every Response Cache entry a Node stores carries an HMAC-SHA-256 tag,
// and every stored entry records whether it carries one, so a Cell's
// keyed and key-less Nodes on one State Store never serve each other's
// entries, in either direction. The tag also covers when the response
// arrived.

// refStateStoreURL is the secret holding the State Store URL.
const refStateStoreURL = "file:/etc/ruralz/state-store-url"

// cacheBody is what the mock Upstream answers on the cached Route.
const cacheBody = "cacheable answer"

// failedMAC is what a keyed Node logs, rate-limited, of an entry it refuses.
const failedMAC = "state store cache entry failed its MAC check; served as a miss"

// macRig is a State Store that holds the Response Cache entries of one Route,
// /mac, whose Upstream has its answers live for 10 minutes.
type macRig struct {
	t      *testing.T
	top    *topology.Topology
	store  *topology.StateStore
	mock   *mockup.Server
	client *http.Client
	bundle []byte
}

func newMACRig(t *testing.T) *macRig {
	t.Helper()
	top := newTopology(t, topology.Config{})
	// A shard admits no Response Cache store while it reports maxmemory
	// 0; limit keys need noeviction.
	store := top.StartStateStore("main", topology.StateStoreOptions{Config: []string{"maxmemory 64mb", "maxmemory-policy noeviction"}})
	mock := startMock(t, top, mockup.Config{LogSize: 1 << 14, Behavior: mockup.Behavior{
		Body: []byte(cacheBody), ContentType: "text/plain", Header: http.Header{"Cache-Control": {"max-age=600"}},
	}})
	return &macRig{t: t, top: top, store: store, mock: mock, client: top.HTTPClient(), bundle: bundle(
		gatewayDoc(webListener+"  stateStore:\n    driver: redis\n    url: "+fileRef("/etc/ruralz/state-store-url")+"\n"),
		upstreamDoc("backend", mock.Addr(), ""),
		policyDoc("cache", "cache", ""),
		routeDoc("cached", "/mac", "backend", "cache"),
	)}
}

// node starts a Node with the MAC key, nil for none.
func (r *macRig) node(key []byte) *topology.Node {
	r.t.Helper()
	nodes, err := r.top.AddNodes(r.t.Context(), 1, topology.NodeOptions{
		Bundle: r.bundle, StateStoreURLs: map[string]string{refStateStoreURL: "main"}, MACKey: key,
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return nodes[0]
}

// fetch sends GET path to n and reports whether the cache served it, and
// with what age in seconds. Every request names one authority, as clients
// reaching the Nodes through one load balancer do: the URI an entry is stored
// under carries the authority's port, and each Node listens on its own.
func (r *macRig) fetch(n *topology.Node, path string) (hit bool, age int) {
	r.t.Helper()
	catchUp(r.t, r.top)
	before := r.mock.Stats().Requests
	req, err := http.NewRequestWithContext(r.t.Context(), http.MethodGet, n.URL("web")+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Host = "cache.example"
	res := send(r.t, r.client, req)
	if res.status != http.StatusOK || string(res.body) != cacheBody {
		r.t.Fatalf("%s %s = %v, want 200 %q", n.Name(), path, res, cacheBody)
	}
	field := res.header.Get("Age")
	hit = field != ""
	if forwarded := r.mock.Stats().Requests > before; forwarded == hit {
		r.t.Fatalf("%s %s: Age %q but the Upstream was reached %v", n.Name(), path, field, forwarded)
	}
	if hit {
		if age, err = strconv.Atoi(field); err != nil {
			r.t.Fatalf("%s %s: Age %q", n.Name(), path, field)
		}
	}
	return hit, age
}

// cached waits until n serves path from the cache.
func (r *macRig) cached(n *topology.Node, path string) {
	r.t.Helper()
	waitFor(r.t, n.Name()+" serving "+path+" from the cache", func() (bool, string) {
		hit, _ := r.fetch(n, path)
		return hit, "a miss"
	})
}

// entry returns the partition's key, the field and the stored form of the one
// entry whose saved request target ends in path.
func (r *macRig) entry(path string) (key, field string, stored []byte) {
	r.t.Helper()
	srv := r.store.Deployment().Primary()
	ks, err := srv.Do(r.t.Context(), "KEYS", keys.PrefixCache+"*")
	if err != nil {
		r.t.Fatal(err)
	}
	found := 0
	for _, k := range ks.Elems {
		if strings.HasSuffix(k.Str, keys.SuffixGeneration) || strings.HasSuffix(k.Str, keys.SuffixLease) {
			continue
		}
		h, err := srv.Do(r.t.Context(), "HGETALL", k.Str)
		if err != nil {
			r.t.Fatal(err)
		}
		for i := 0; i+1 < len(h.Elems); i += 2 {
			if strings.HasPrefix(h.Elems[i].Str, keys.FieldEntry) && strings.Contains(h.Elems[i+1].Str, path) {
				key, field, stored = k.Str, h.Elems[i].Str, []byte(h.Elems[i+1].Str)
				found++
			}
		}
	}
	if found != 1 {
		r.t.Fatalf("%d stored entries for %s, want 1", found, path)
	}
	return key, field, stored
}

func TestStateStoreEntryMAC(t *testing.T) {
	r := newMACRig(t)
	keyedNode, keylessNode := r.node([]byte(r.top.Canary())), r.node(nil)
	r.cached(keyedNode, "/mac/keyed")
	if _, _, e := r.entry("/mac/keyed"); e[0] != keys.MarkTagged || len(e) <= 1+keys.TagSize {
		t.Fatalf("keyed Node's entry: mark %d, %d bytes; want mark %d and a tag", e[0], len(e), keys.MarkTagged)
	}
	r.cached(keylessNode, "/mac/keyless")
	if _, _, e := r.entry("/mac/keyless"); e[0] != keys.MarkUntagged {
		t.Fatalf("key-less Node's entry: mark %d, want %d", e[0], keys.MarkUntagged)
	}
	// Each Node reads the other's entry as a miss and serves the
	// Upstream's answer, byte for byte.
	if hit, _ := r.fetch(keylessNode, "/mac/keyed"); hit {
		t.Fatal("the key-less Node served the keyed Node's entry")
	}
	if hit, _ := r.fetch(keyedNode, "/mac/keyless"); hit {
		t.Fatal("the keyed Node served the key-less Node's entry")
	}
	for _, n := range []*topology.Node{keyedNode, keylessNode} {
		if got := freshCounter(t, r.top, n, "ruralz_cache_requests_total", "result", "hit"); got < 1 {
			t.Errorf("%s counted %v hits, want its own entry's", n.Name(), got)
		}
	}
	// Each refusal is a rate-limited warning, written off the request
	// path.
	waitFor(t, "the key-less Node's warning for the tagged entry", func() (bool, string) {
		return len(logRecords(keylessNode, "state store cache entry carries a MAC tag but this Node has no MAC key; served as a miss")) > 0, "none logged"
	})
	waitFor(t, "the keyed Node's warning for the untagged entry", func() (bool, string) {
		return len(logRecords(keyedNode, failedMAC)) > 0, "none logged"
	})
}

// TestStateStoreEntryTime: whoever can write to the State Store but has no key
// cannot make an old answer look fresh. The test has the key, so it can also
// store what a Node seals: an answer of 5 minutes ago is served with that age,
// and is a miss beside a later time. An entry whose tag covers no time, as a
// Node stores it that seals none, is a miss too, until the Node's own takes its
// place.
func TestStateStoreEntryTime(t *testing.T) {
	r := newMACRig(t)
	secret := []byte(r.top.Canary())
	mac, err := keys.NewMAC(secret)
	if err != nil {
		t.Fatal(err)
	}
	n := r.node(secret)
	const path, old = "/mac/time", 5 * time.Minute
	const head = 1 + 8 // the byte 2 and the time that the tag covers
	r.cached(n, path)
	key, field, stored := r.entry(path)
	payload := stored[1 : len(stored)-keys.TagSize]
	if payload[0] != 2 {
		t.Fatalf("the entry opens with %d behind its mark, want 2", payload[0])
	}
	entry := payload[head:]
	sealed := func(ago time.Duration) []byte {
		at := time.Now().Add(-ago).UnixMilli()
		return append(binary.BigEndian.AppendUint64([]byte{2}, uint64(at)), entry...)
	}
	// put stores payload with its tag beside the time ago, and lets go by the
	// second for which the Node holds what it read.
	put := func(payload []byte, ago time.Duration) {
		t.Helper()
		b := mac.AppendTag(append([]byte{keys.MarkTagged}, payload...), []byte(key), []byte(field), payload)
		beside := strconv.FormatInt(time.Now().Add(-ago).UnixMilli(), 10)
		_, err := r.store.Deployment().Primary().Do(t.Context(), "HSET", key, field, string(b), keys.FieldTime+strings.TrimPrefix(field, keys.FieldEntry), beside)
		if err != nil {
			t.Fatal(err)
		}
		advance(t, r.top, 2*time.Second)
	}

	put(sealed(old), old)
	if hit, age := r.fetch(n, path); !hit || age < int(old.Seconds()) || age >= 600 {
		t.Fatalf("an answer of 5 minutes ago: hit %v, Age %d; want it served with its age", hit, age)
	}
	put(sealed(old), 0)
	if hit, age := r.fetch(n, path); hit {
		t.Fatalf("an answer of 5 minutes ago was served with Age %d beside a new time", age)
	}
	waitFor(t, "the warning for the changed time", func() (bool, string) {
		return len(logRecords(n, failedMAC)) > 0, "none logged"
	})

	r.cached(n, path)
	put(entry, 0)
	if hit, _ := r.fetch(n, path); hit {
		t.Fatal("an entry whose tag covers no time was served")
	}
	r.cached(n, path)
	if _, _, stored = r.entry(path); stored[1] != 2 {
		t.Fatalf("the entry opens with %d behind its mark after the Node's own store, want 2", stored[1])
	}
}
