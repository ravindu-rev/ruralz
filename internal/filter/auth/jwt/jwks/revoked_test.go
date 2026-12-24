// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jwks

import (
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
)

// keyRevoker is an identity.KeyRevoker whose keys a test changes while a
// Manager follows it.
type keyRevoker struct {
	revoked // for the methods the Manager does not ask

	mu      sync.Mutex
	keys    revoked
	changed chan struct{}
	served  map[Source][]string
	// looks counts the Manager's looks at the revoked keys of a Source.
	looks int
	// held keeps KeysChanged waiting until it closes, and holdNext becomes
	// held with the next change (hold).
	held, holdNext chan struct{}
	// asked, when set, runs after each answer of RevokedKey.
	asked func(kid string)
}

var _ identity.KeyRevoker = (*keyRevoker)(nil)

func newKeyRevoker() *keyRevoker {
	return &keyRevoker{keys: revoked{}, changed: make(chan struct{}), served: map[Source][]string{}}
}

// set lists the key kid of iss, or takes it off the list.
func (r *keyRevoker) set(iss, kid string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys = maps.Clone(r.keys)
	r.keys[[2]string{iss, kid}] = on
	close(r.changed)
	r.changed = make(chan struct{})
	r.held, r.holdNext = r.holdNext, nil
}

// hold keeps the Manager from applying the next change until apply is
// called: the Manager asks KeysChanged first, which waits.
func (r *keyRevoker) hold(t *testing.T) (apply func()) {
	t.Helper()
	held := make(chan struct{})
	apply = sync.OnceFunc(func() { close(held) })
	t.Cleanup(apply)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.holdNext = held
	return apply
}

// looked returns how often the Manager looked at the revoked keys of a
// Source.
func (r *keyRevoker) looked() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.looks
}

func (r *keyRevoker) RevokedKey(iss, kid string) bool {
	r.mu.Lock()
	on, asked := r.keys.RevokedKey(iss, kid), r.asked
	r.mu.Unlock()
	if asked != nil {
		asked(kid)
	}
	return on
}

func (r *keyRevoker) KeysChanged() <-chan struct{} {
	r.mu.Lock()
	held := r.held
	r.mu.Unlock()
	if held != nil {
		<-held
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

func (r *keyRevoker) ObserveKeys(issuer, url string, kids []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.looks++
	src := Source{Issuer: issuer, URL: url}
	if len(kids) == 0 {
		delete(r.served, src)
		return
	}
	r.served[src] = slices.Clone(kids)
}

// serves reports whether src was last seen serving exactly kids of the
// revoked keys.
func (r *keyRevoker) serves(src Source, kids ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	got, want := slices.Sorted(slices.Values(r.served[src])), slices.Sorted(slices.Values(kids))
	return slices.Equal(got, want)
}

// follow makes the harness's Manager follow a keyRevoker and runs it.
func (h *harness) follow() *keyRevoker {
	r := newKeyRevoker()
	h.m.revoker, h.m.follow = r, r
	h.run(h.m)
	return r
}

// holds reports whether hd's set holds the key k.
func holds(hd *Handle, k *mockidp.Key, f Family) bool {
	ks := hd.Keys()
	if ks == nil {
		return false
	}
	_, ok := ks.Lookup(k.ID, f)
	return ok
}

// TestRevokedKeyIsEvicted checks that a kid entry takes a key in use out
// of the set and forces a fetch, that the key stays out while the issuer
// serves it and is reported as served until a document without it, and
// that the issuer's other keys go on serving.
func TestRevokedKeyIsEvicted(t *testing.T) {
	h := newHarness(t, mockidp.Config{})
	var logs lockedBuffer
	h.m.log = slog.New(slog.NewTextHandler(&logs, nil))
	r := h.follow()
	hd := h.acquire(h.src)
	rs, _ := h.idp.Key(mockidp.RS256)
	es, _ := h.idp.Key(mockidp.ES256)
	if !holds(hd, rs, FamilyRSA) || !holds(hd, es, FamilyP256) || !r.serves(h.src) {
		t.Fatalf("before any entry: %v and %v; want both keys, none reported", hd.Keys(), r.served)
	}
	h.waitTimer()
	r.set("https://other.example", rs.ID, true)
	h.waitTimer()
	if !holds(hd, rs, FamilyRSA) {
		t.Fatal("an entry of another issuer evicted the key")
	}
	r.set(h.src.Issuer, rs.ID, true)
	waitFor(t, "the forced fetch", func() bool { return h.fetches() == 2 })
	waitFor(t, "the eviction", func() bool { return !holds(hd, rs, FamilyRSA) })
	if !holds(hd, es, FamilyP256) {
		t.Fatal("the issuer's other key was evicted")
	}
	waitFor(t, "the report", func() bool { return r.serves(h.src, rs.ID) })

	// The issuer rotates the leaked key away.
	if _, err := h.idp.Rotate(mockidp.RS256, false); err != nil {
		t.Fatal(err)
	}
	h.waitTimer()
	h.clk.Advance(30 * time.Minute)
	waitFor(t, "the refresh", func() bool { return h.fetches() == 3 })
	waitFor(t, "the end of the report", func() bool { return r.serves(h.src) })
	fresh, _ := h.idp.Key(mockidp.RS256)
	waitFor(t, "the new key", func() bool { return holds(hd, fresh, FamilyRSA) })
	out := logs.String()
	if strings.Count(out, "an issuer serves revoked keys") != 1 || strings.Count(out, "an issuer serves no revoked key any more") != 1 ||
		!strings.Contains(out, h.src.Issuer) || !strings.Contains(out, "count=1") {
		t.Errorf("log:\n%s\nwant one record when the issuer serves a revoked key and one when it stops", out)
	}
}

// TestRevokedKeyIsRestored checks that removing a kid entry makes the
// Node fetch the issuer's keys at once and load the key again.
func TestRevokedKeyIsRestored(t *testing.T) {
	h := newHarness(t, mockidp.Config{})
	r := h.follow()
	rs, _ := h.idp.Key(mockidp.RS256)
	r.set(h.src.Issuer, rs.ID, true)
	hd := h.acquire(h.src)
	if holds(hd, rs, FamilyRSA) || !r.serves(h.src, rs.ID) {
		t.Fatalf("a revoked key was loaded, or not reported: %v", r.served)
	}
	h.waitTimer()
	r.set(h.src.Issuer, rs.ID, false)
	waitFor(t, "the key", func() bool { return holds(hd, rs, FamilyRSA) })
	if h.fetches() != 2 || !r.serves(h.src) {
		t.Fatalf("fetches = %d and %v reported; want 2 and none", h.fetches(), r.served)
	}
}

// TestRevokedKeysLeaveNone checks an issuer all of whose keys are revoked:
// the Node has no usable key for it, the fetch counts as failed, and what
// its document still holds is reported; the set is gone at once, not when
// the next fetch fails.
func TestRevokedKeysLeaveNone(t *testing.T) {
	h := newHarness(t, mockidp.Config{})
	r := h.follow()
	hd := h.acquire(h.src)
	rs, _ := h.idp.Key(mockidp.RS256)
	es, _ := h.idp.Key(mockidp.ES256)
	h.waitTimer()
	h.idp.SetJWKSOverride(mockidp.Override{Status: http.StatusBadGateway, Header: http.Header{"Retry-After": {"120"}}})
	r.set(h.src.Issuer, rs.ID, true)
	waitFor(t, "the failed fetch", func() bool { return h.status.stale(holder(h.src)) })
	r.set(h.src.Issuer, es.ID, true)
	waitFor(t, "the empty set", func() bool { return hd.Keys() == nil })
	waitFor(t, "the report of the last document", func() bool { return r.serves(h.src, rs.ID, es.ID) })
	h.waitTimer()
	if h.fetches() != 2 {
		t.Fatalf("fetches = %d; want 2: the second entry waits for Retry-After", h.fetches())
	}
	h.idp.SetJWKSOverride(mockidp.Override{})
	h.clk.Advance(120 * time.Second)
	waitFor(t, "the fetch after Retry-After", func() bool { return h.fetches() == 3 })
	h.waitTimer()
	if hd.Keys() != nil || !h.status.stale(holder(h.src)) || !r.serves(h.src, rs.ID, es.ID) {
		t.Fatalf("keys %v, stale %v, reported %v; want no key, a stale issuer and both keys",
			hd.Keys(), h.status.stale(holder(h.src)), r.served)
	}
	hd.Release()
	if !r.serves(h.src) {
		t.Fatalf("a Source no Policy names is still reported: %v", r.served)
	}
}

// TestRevokedKeyInFlight checks a key revoked while its document is on
// its way: the set that arrives does not hold it, and the issuer is asked
// once more, since the document may be older than the entry, whichever of
// the two the Manager takes first.
func TestRevokedKeyInFlight(t *testing.T) {
	for _, tt := range []struct {
		name          string
		documentFirst bool
	}{
		{"the entry first", false},
		{"the document first", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, mockidp.Config{})
			jwksDoc := h.idp.JWKS()
			arrived, release := make(chan struct{}, 1), make(chan struct{})
			var fetches atomic.Int64
			srv := h.tlsServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(jwksDoc)
				if fetches.Add(1) == 1 {
					w.(http.Flusher).Flush()
					arrived <- struct{}{}
					<-release
				}
			}))
			deliver := sync.OnceFunc(func() { close(release) })
			t.Cleanup(deliver)
			r := h.follow()
			src := Source{Issuer: "https://slow.example", URL: srv.URL}
			hs := h.m.Acquire([]Source{src})
			<-arrived
			rs, _ := h.idp.Key(mockidp.RS256)
			apply, looks := r.hold(t), r.looked()
			r.set(src.Issuer, rs.ID, true)
			if tt.documentFirst {
				deliver()
				waitFor(t, "the first set", func() bool { return hs[0].Keys() != nil })
				apply()
			} else {
				apply()
				waitFor(t, "the entry to be applied", func() bool { return r.looked() > looks })
				deliver()
			}
			waitFor(t, "the second fetch", func() bool { return fetches.Load() == 2 })
			h.waitTimer()
			if fetches.Load() != 2 || !r.serves(src, rs.ID) {
				t.Errorf("fetches = %d and %v reported; want 2 and the revoked key", fetches.Load(), r.served)
			}
			if holds(hs[0], rs, FamilyRSA) {
				t.Error("a key revoked while it was fetched is in use")
			}
		})
	}
}

// TestRestoredKeyInFlight checks a key whose entry is removed while its
// document is read: the set that arrives lacks the key, and the issuer is
// asked once more, which brings it back.
func TestRestoredKeyInFlight(t *testing.T) {
	h := newHarness(t, mockidp.Config{})
	rs, _ := h.idp.Key(mockidp.RS256)
	r := newKeyRevoker()
	r.set(h.src.Issuer, rs.ID, true)
	apply := r.hold(t)
	restore := sync.OnceFunc(func() { r.set(h.src.Issuer, rs.ID, false) })
	r.asked = func(kid string) {
		if kid == rs.ID {
			restore()
		}
	}
	h.m.revoker, h.m.follow = r, r
	h.run(h.m)
	hs := h.m.Acquire([]Source{h.src})
	waitFor(t, "the first set", func() bool { return hs[0].Keys() != nil })
	if holds(hs[0], rs, FamilyRSA) {
		t.Fatal("the first set holds a key that was revoked when it was read")
	}
	apply()
	waitFor(t, "the restored key", func() bool { return holds(hs[0], rs, FamilyRSA) })
	h.waitTimer()
	if h.fetches() != 2 || !r.serves(h.src) {
		t.Errorf("fetches = %d and %v reported; want 2 and none", h.fetches(), r.served)
	}
}

// TestRevokedKeyThatIsUnusable checks that an issuer serving a revoked key
// auth.jwt could not verify with counts as serving it: the entry stands
// for the kid, whatever the document says of its use.
func TestRevokedKeyThatIsUnusable(t *testing.T) {
	good, bad := genKey(t, mockidp.EdDSA), jwkMap(t, genKey(t, mockidp.EdDSA))
	bad["use"] = "enc"
	kid := bad["kid"].(string)
	ks, err := NewKeys(doc(t, good.JWK(), bad), testIssuer, revoked{{testIssuer, kid}: true}, t0, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if ks.Len() != 1 || ks.Unusable() != 1 || !slices.Equal(ks.kids, []string{good.ID, kid}) {
		t.Errorf("Len, Unusable, kids = %d, %d, %q; want 1, 1 and both kids", ks.Len(), ks.Unusable(), ks.kids)
	}
}
