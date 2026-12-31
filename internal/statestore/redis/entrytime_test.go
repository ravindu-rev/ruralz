// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"strconv"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// The time that the tag of a Response Cache entry covers, and the server's
// clock that a Node with a MAC key holds against its own
// (docs/architecture/08-security-and-identity.md "Secrets" rule 9).

// cacheEntry is one Response Cache entry of a fixture's server.
type cacheEntry struct {
	*fixture
	k statestore.CacheKey
	v statestore.Digest
}

func newCacheEntry(t *testing.T, o fixtureOptions) *cacheEntry {
	t.Helper()
	f := newFixture(t, o)
	f.ready()
	return &cacheEntry{fixture: f, k: statestore.CacheKey{URI: statestore.DigestOf("u"), Partition: statestore.DigestOf("p")}, v: statestore.DigestOf("v")}
}

func (e *cacheEntry) look() *statestore.CacheLookup {
	e.t.Helper()
	c := lookupCall(e.k, e.v)
	e.read(c)
	if c.Err != nil || !c.Done {
		e.t.Fatalf("lookup: Done %v Err %v", c.Done, c.Err)
	}
	return &c.Lookup
}

// store is the store of "body" after a lookup that found no generation key.
func (e *cacheEntry) store() *statestore.Write {
	return &statestore.Write{Kind: statestore.OpCacheSet, Timeout: callTO, Cache: &statestore.CacheStore{
		Key: e.k, Names: "n", Variant: e.v, TTL: time.Hour, Entry: []byte("body"), Token: 1, Generation: statestore.Token{1}, Create: true,
	}}
}

// stored edits the field prefix of the entry on the server.
func (e *cacheEntry) stored(prefix string, edit func([]byte) []byte) {
	e.t.Helper()
	if !e.srv.tamper(string(keys.AppendCachePartition(nil, e.k)), string(keys.AppendField(nil, prefix, e.v)), edit) {
		e.t.Fatal("no entry to change")
	}
}

// TestRefusedCacheEntryWarns: a Response Cache entry that no Node sealed as it
// stands, or a server whose clock disagrees, is a miss that shows nothing and
// that the log tells, at most once in 10 s. The entry of a Node that seals no
// time is a miss that the log does not tell.
func TestRefusedCacheEntryWarns(t *testing.T) {
	failed := (*keys.MAC)(nil).Refusal(nil)
	// forge makes the server tell a time by later than its own.
	forge := func(e *cacheEntry, by time.Duration) {
		e.srv.clearFaults()
		at := e.clk.Now().Add(by)
		e.srv.inject(&fault{cmd: "TIME", raw: array(bulk(strconv.FormatInt(at.Unix(), 10)), bulk(strconv.Itoa(at.Nanosecond()/1000)))})
	}
	for _, tc := range []struct {
		name, warning string
		change        func(e *cacheEntry)
	}{
		{"another tag", failed, func(e *cacheEntry) {
			e.stored(keys.FieldEntry, func(b []byte) []byte { b[len(b)-1] ^= 1; return b })
		}},
		{"no tag", failed, func(e *cacheEntry) {
			e.stored(keys.FieldEntry, func([]byte) []byte { return []byte("\x00body") })
		}},
		{"another time", failed, func(e *cacheEntry) {
			e.stored(keys.FieldTime, func([]byte) []byte {
				return strconv.AppendInt(nil, e.clk.Now().Add(statestore.ClockSkew+time.Millisecond).UnixMilli(), 10)
			})
		}},
		{"a server whose clock was set back", keys.ClockWarning, func(e *cacheEntry) { forge(e, -statestore.ClockSkew-time.Millisecond) }},
		{"a server whose clock is ahead", keys.ClockWarning, func(e *cacheEntry) { forge(e, statestore.ClockSkew+time.Millisecond) }},
		{"no sealed time", "", func(e *cacheEntry) {
			e.stored(keys.FieldEntry, func([]byte) []byte {
				return e.d.mac.Seal(nil, keys.AppendCachePartition(nil, e.k), keys.AppendField(nil, keys.FieldEntry, e.v), []byte("\x01body"))
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCacheEntry(t, fixtureOptions{mac: macKey()})
			w := e.store()
			e.write(w)
			if l := e.look(); !w.Applied || !l.Found || string(l.Entry) != "body" {
				t.Fatalf("store Applied %v Err %v, lookup %+v", w.Applied, w.Err, *l)
			}
			tc.change(e)
			warned := func() int { return e.logs.count(failed) + e.logs.count(keys.ClockWarning) }
			for range 3 {
				if l := e.look(); l.Found || len(l.Entry) != 0 || l.Resident != 0 || l.Names != "n" {
					t.Fatalf("%+v; want a miss that shows nothing but the names", *l)
				}
			}
			want := 1
			if tc.warning == "" {
				want = 0
			}
			if n := warned(); n != want || n != e.logs.count(tc.warning) {
				t.Fatalf("%d warnings for three lookups, want %d of %q:\n%s", n, want, tc.warning, e.logs.text())
			}
			e.clk.Advance(10 * time.Second)
			if tc.warning == keys.ClockWarning {
				tc.change(e) // the forged clock runs on with the Node's
			}
			e.look()
			if n := warned(); n != 2*want {
				t.Fatalf("%d warnings after 10 s, want %d", n, 2*want)
			}
		})
	}
	t.Run("tagged, on a Node without a key", func(t *testing.T) {
		e := newCacheEntry(t, fixtureOptions{})
		e.write(e.store())
		e.stored(keys.FieldEntry, func(b []byte) []byte { b[0] = keys.MarkTagged; return b })
		if l := e.look(); l.Found || len(l.Entry) != 0 {
			t.Fatalf("%+v; want a miss that shows nothing", *l)
		}
		if warning := (*keys.MAC)(nil).Refusal([]byte{keys.MarkTagged}); e.logs.count(warning) != 1 {
			t.Fatalf("%q not logged:\n%s", warning, e.logs.text())
		}
	})
}

// TestCacheStoreOnSkewedClock: a Node with a MAC key whose clock is more than
// 60 s off the server's, on either side, stores and refreshes no Response Cache
// entry, as every Node would refuse it. One that is 60 s off does and hits, and
// so does a Node without a key, however far off it is.
func TestCacheStoreOnSkewedClock(t *testing.T) {
	const skew = statestore.ClockSkew
	for _, tc := range []struct {
		name   string
		ahead  time.Duration
		mac    []byte
		stores bool
	}{
		{"a server 60 s behind", -skew, macKey(), true},
		{"a server 60 s ahead", skew, macKey(), true},
		{"a server further behind", -skew - time.Millisecond, macKey(), false},
		{"a server further ahead", skew + time.Millisecond, macKey(), false},
		{"a server a day behind, without a key", -24 * time.Hour, nil, true},
		{"a server a day ahead, without a key", 24 * time.Hour, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCacheEntry(t, fixtureOptions{fake: fakeOptions{ahead: tc.ahead}, mac: tc.mac})
			if l := e.look(); l.Found || l.HasToken {
				t.Fatalf("a hit in an empty cache: %+v", *l)
			}
			w := e.store()
			e.write(w)
			if tc.stores {
				if w.Err != nil || !w.Applied {
					t.Fatalf("store: Err %v, Applied %v", w.Err, w.Applied)
				}
				if l := e.look(); !l.Found || string(l.Entry) != "body" || l.Resident != 0 {
					t.Fatalf("lookup: %+v, want the entry, just stored", *l)
				}
				return
			}
			refresh := &statestore.Write{Kind: statestore.OpCacheSet, Timeout: callTO, Lease: &statestore.CacheLease{
				Key: e.k, Variant: e.v, Mode: statestore.LeaseRefresh, Token: 1, Generation: statestore.Token{1}, Entry: []byte("fresh"), TTL: time.Hour,
			}}
			e.write(refresh)
			for what, w := range map[string]*statestore.Write{"store": w, "refresh": refresh} {
				if w.Err != statestore.ErrFailed || w.Applied {
					t.Errorf("%s: Err %v, Applied %v; want RZ-STS-002", what, w.Err, w.Applied)
				}
			}
			if n := e.srv.count("EVALSHA"); n != 0 {
				t.Errorf("%d scripts sent, want none", n)
			}
			if n := e.logs.count(keys.ClockWarning); n != 1 {
				t.Errorf("%q logged %d times, want once:\n%s", keys.ClockWarning, n, e.logs.text())
			}
			// What seals no time still goes out: a lease, the end of a stale
			// window and a bump.
			take := &statestore.Write{Kind: statestore.OpCacheSet, Timeout: callTO, Lease: &statestore.CacheLease{Key: e.k, Mode: statestore.LeaseTake, Token: 1}}
			end := &statestore.Write{Kind: statestore.OpCacheSet, Timeout: callTO, Lease: &statestore.CacheLease{
				Key: e.k, Variant: e.v, Mode: statestore.LeaseEndStale, Token: 1, Generation: statestore.Token{1},
			}}
			bump := &statestore.Write{Kind: statestore.OpCacheInvalidate, Timeout: callTO, Invalidate: e.k.URI, Bump: statestore.Token{1}}
			e.write(take)
			e.write(bump)
			e.write(end)
			if !take.Applied || !bump.Applied || !end.Applied {
				t.Errorf("take %+v, bump %+v, end %+v; want all applied", *take, *bump, *end)
			}
		})
	}
}

// TestStoreBeforeAnyLookup: a Node that has not read a server's clock yet
// stores, and seals the time by its own.
func TestStoreBeforeAnyLookup(t *testing.T) {
	e := newCacheEntry(t, fixtureOptions{fake: fakeOptions{ahead: time.Hour}, mac: macKey()})
	w := e.store()
	if e.write(w); w.Err != nil || !w.Applied {
		t.Fatalf("store: Err %v, Applied %v", w.Err, w.Applied)
	}
	if l := e.look(); l.Found {
		t.Fatal("an entry served by a server whose clock is an hour off")
	}
}

// TestStoreAsksThePartitionsClock: the time beside an entry is of the clock of
// the server that holds the partition. In a cluster that one decides whether a
// store goes out, not the one that holds the URI's generation key.
func TestStoreAsksThePartitionsClock(t *testing.T) {
	// place returns a key whose generation key is on the first server and whose
	// partition is on the second.
	place := func() statestore.CacheKey {
		for i := 0; ; i++ {
			k := statestore.CacheKey{URI: statestore.DigestOf("u" + strconv.Itoa(i)), Partition: statestore.DigestOf("p")}
			if keys.DigestSlot(k.URI) < 8192 && keys.PartitionSlot(k) >= 8192 {
				return k
			}
		}
	}
	for off, want := range map[int]bool{0: true, 1: false} {
		t.Run("server "+strconv.Itoa(off), func(t *testing.T) {
			e := newCacheEntry(t, fixtureOptions{cluster: 2, mac: macKey(), setupCluster: func(primaries []*fakeServer) { primaries[off].ahead = time.Hour }})
			e.k = place()
			e.look()
			w := e.store()
			e.write(w)
			if w.Applied != want || (w.Err == nil) != want {
				t.Fatalf("clock of server %d off: Err %v, Applied %v; want a store %v", off, w.Err, w.Applied, want)
			}
			if l := e.look(); l.Found != want || l.HasToken != want {
				t.Fatalf("lookup after it: %+v", *l)
			}
		})
	}
}
