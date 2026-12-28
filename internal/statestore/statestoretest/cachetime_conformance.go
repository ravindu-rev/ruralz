// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"bytes"
	"encoding/binary"
	"math"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// allowance returns a time within what the entry MAC allows two clocks to be
// apart, and one beyond it: the last and the first of them where the suite
// holds the clock.
func (s *suite) allowance() (within, beyond time.Duration) {
	if s.h.Exact {
		return statestore.ClockSkew, statestore.ClockSkew + time.Millisecond
	}
	return statestore.ClockSkew / 2, 2 * statestore.ClockSkew
}

// headSize is what stands before a Response Cache entry that a MAC key seals:
// the byte 2 and a time in 8 bytes.
const headSize = 9

// cacheTimeCases cover the time beside a Response Cache entry and the time that
// the entry's tag covers (docs/architecture/08-security-and-identity.md
// "Secrets" rule 9): whoever can write to the State Store but has no key cannot
// make an old answer look fresh to a Node with one.
func cacheTimeCases() []conformanceCase {
	// fillLease outlasts the 1 s fill lease of a store.
	const fillLease = time.Second + 10*time.Millisecond
	keyed := OpenOptions{MACKey: macKey()}
	needRetime := func(h Harness) string {
		if h.Tamper == nil || h.Retime == nil {
			return "harness cannot change entries and their times"
		}
		return ""
	}
	needExactRetime := func(h Harness) string {
		if why := needExact(h); why != "" {
			return why
		}
		return needRetime(h)
	}
	// raw returns the stored form of f's entry.
	raw := func(s *suite, f cacheFixture) (stored []byte) {
		s.t.Helper()
		s.h.Tamper(s.t, s.d, f.k, f.v, func(b []byte) []byte {
			stored = bytes.Clone(b)
			return stored
		})
		return stored
	}
	// hit wants f's entry, and miss a miss that shows nothing of it, which
	// still tells the names that the partition was stored under.
	hit := func(s *suite, what string, f cacheFixture) *statestore.CacheLookup {
		s.t.Helper()
		l := s.lookup(what, f.k, f.v)
		if !l.Found || !bytes.Equal(l.Entry, f.body) {
			s.t.Fatalf("%s: found %v, %q; want %q", what, l.Found, l.Entry, f.body)
		}
		return l
	}
	miss := func(s *suite, what string, f cacheFixture) {
		s.t.Helper()
		l := s.lookup(what, f.k, f.v)
		if l.Found || len(l.Entry) != 0 || l.Resident != 0 {
			s.t.Fatalf("%s: found %v, %q after %v; want a miss", what, l.Found, l.Entry, l.Resident)
		}
		if !l.Partition || l.Names != "n" {
			s.t.Fatalf("%s: partition %v, names %q; want those it was stored under", what, l.Partition, l.Names)
		}
	}
	// put stores f's entry and returns the store's time of it, at most a round
	// trip early on real time.
	put := func(s *suite, f cacheFixture) (at int64) {
		s.t.Helper()
		at = s.serverNow().UnixMilli()
		if ok, _ := s.put("store", f, "n", f.v, 1); !ok {
			s.t.Fatal("store not applied")
		}
		return at
	}
	return []conformanceCase{
		{name: "cache/mac-another-time", opts: keyed, skip: needRetime, run: func(s *suite) {
			// The time beside an entry holds only as far as the time that its
			// tag covers bears it out.
			f := s.fix("")
			at := put(s, f)
			within, beyond := s.allowance()
			for _, sign := range []time.Duration{1, -1} {
				s.h.Retime(s.t, s.d, f.k, f.v, at+(sign*within).Milliseconds())
				l := hit(s, "within the allowance", f)
				if want := max(-sign*within, 0); l.Resident < want || s.h.Exact && l.Resident != want {
					s.t.Fatalf("time moved by %v: resident %v, want %v", sign*within, l.Resident, want)
				}
				s.h.Retime(s.t, s.d, f.k, f.v, at+(sign*beyond).Milliseconds())
				miss(s, "beyond the allowance", f)
			}
			for name, other := range map[string]int64{
				"zero": 0, "in the year 5138": 100_000_000_000_000, "the least number": math.MinInt64, "the greatest number": math.MaxInt64,
				"as far off as numbers go": at + math.MinInt64,
			} {
				s.h.Retime(s.t, s.d, f.k, f.v, other)
				miss(s, name, f)
			}
			s.h.Retime(s.t, s.d, f.k, f.v, at)
			hit(s, "restored", f)
		}},
		{name: "cache/mac-kept-fresh", opts: keyed, skip: needExactRetime, run: func(s *suite) {
			// Whatever time stands beside an entry, however often it is written
			// again, the entry never looks younger than its real age less the
			// allowance.
			f := s.fix("")
			at := put(s, f)
			stored := s.now()
			for _, age := range []time.Duration{0, time.Second, time.Minute, time.Minute + time.Millisecond, 5 * time.Minute, 50 * time.Minute} {
				s.advance(stored.Add(age).Sub(s.now()))
				for moved := -2 * time.Minute; moved <= age+2*time.Minute; moved += 10 * time.Second {
					s.h.Retime(s.t, s.d, f.k, f.v, at+moved.Milliseconds())
					l := s.lookup("another time", f.k, f.v)
					if want := moved.Abs() <= statestore.ClockSkew; l.Found != want {
						s.t.Fatalf("%v old, time moved by %v: found %v, want %v", age, moved, l.Found, want)
					}
					if l.Found && l.Resident < age-statestore.ClockSkew {
						s.t.Fatalf("%v old, time moved by %v: resident %v", age, moved, l.Resident)
					}
				}
			}
		}},
		{name: "cache/mac-receipt", opts: keyed, skip: needExactRetime, run: func(s *suite) {
			// The tag covers when the response arrived, which is not when it was
			// stored, and a refresh seals the time of its own response.
			f := s.fix("")
			received := s.now().Add(-90 * time.Second)
			tok := s.token("gen")
			if !s.store("store", statestore.CacheStore{
				Key: f.k, Names: "n", Variant: f.v, TTL: f.ttl, Entry: f.body, Token: 1, Generation: tok, Create: true, Received: received,
			}) {
				s.t.Fatal("store not applied")
			}
			if l := hit(s, "stored", f); l.Resident != 90*time.Second {
				s.t.Fatalf("resident %v, want 90s", l.Resident)
			}
			s.h.Retime(s.t, s.d, f.k, f.v, s.now().UnixMilli())
			miss(s, "beside the time of the store", f)
			s.advance(10 * time.Minute)
			if !s.leaseOp("take", statestore.CacheLease{Key: f.k, Mode: statestore.LeaseTake, Token: 7}) {
				s.t.Fatal("lease not taken")
			}
			refreshed := s.now().Add(-1500 * time.Millisecond)
			f.body = append([]byte("refreshed-"), f.body...)
			if !s.leaseOp("refresh", statestore.CacheLease{
				Key: f.k, Variant: f.v, Mode: statestore.LeaseRefresh, Token: 7, Generation: tok, Entry: f.body, TTL: f.ttl, Received: refreshed,
			}) {
				s.t.Fatal("refresh not applied")
			}
			if l := hit(s, "refreshed", f); l.Resident != 1500*time.Millisecond {
				s.t.Fatalf("resident %v, want 1.5s", l.Resident)
			}
			s.h.Retime(s.t, s.d, f.k, f.v, received.UnixMilli())
			miss(s, "beside the time of the entry it took the place of", f)
			s.h.Retime(s.t, s.d, f.k, f.v, refreshed.UnixMilli())
			hit(s, "beside its own time again", f)
		}},
		{name: "cache/mac-head", opts: keyed, skip: needRetime, run: func(s *suite) {
			// A Node that knows of no head reads one as the start of the entry:
			// the tag is right for it, and the entry has a format that it does
			// not know, a miss. The entry of such a Node has a right tag and no
			// head. It is a miss as well, and never an error, until a store
			// takes its place.
			f := s.fix("")
			f.body = append([]byte{1}, f.body...)
			at := put(s, f)
			mac, err := keys.NewMAC(macKey())
			if err != nil {
				s.t.Fatal(err)
			}
			key, field := keys.AppendCachePartition(nil, f.k), keys.AppendField(nil, keys.FieldEntry, f.v)
			stored := raw(s, f)
			b, ok := mac.Open(key, field, stored)
			if !ok || len(b) != headSize+len(f.body) || b[0] != 2 || !bytes.Equal(b[headSize:], f.body) {
				s.t.Fatalf("stored form %x, right tag %v; want the byte 2, a time and the entry", stored, ok)
			}
			sealed := time.UnixMilli(int64(binary.BigEndian.Uint64(b[1:headSize]))) //nolint:gosec // G115: a time in this century
			if off := sealed.Sub(s.nodeNow()).Abs(); off > time.Minute || s.h.Exact && sealed.UnixMilli() != at {
				s.t.Fatalf("sealed time %v, %v off the Node's", sealed, off)
			}
			for name, entry := range map[string][]byte{
				"without a head": f.body, "shorter than a head": f.body[:headSize-1], "nothing": {}, "a head cut short": b[:headSize-1],
			} {
				s.h.Tamper(s.t, s.d, f.k, f.v, func([]byte) []byte { return mac.Seal(nil, key, field, entry) })
				miss(s, name, f)
			}
			s.advance(fillLease)
			if ok, _ := s.put("store over it", f, "n", f.v, 2); !ok {
				s.t.Fatal("store not applied")
			}
			hit(s, "stored again", f)
		}},
		{name: "cache/mac-node-clock", opts: keyed, skip: needSkew, run: func(s *suite) {
			// A Node whose clock is at most ClockSkew off the store's shares its
			// entries with the others. One whose clock is further off serves
			// none, and stores and refreshes none, so that it never takes a good
			// one away.
			within, beyond := s.allowance()
			for i, sign := range []time.Duration{1, -1} {
				tag := strconv.Itoa(i)
				f, other := s.fix(tag), s.fix("other"+tag)
				s.h.SkewNode(s.t, s.d, sign*within)
				ok, tok := s.put("within the allowance", f, "n", f.v, 1)
				if !ok {
					s.t.Fatal("store within the allowance not applied")
				}
				if l := hit(s, "within the allowance", f); l.Resident > time.Minute {
					s.t.Fatalf("Node clock off by %v: resident %v", sign*within, l.Resident)
				}
				s.advance(fillLease)
				s.h.SkewNode(s.t, s.d, sign*beyond)
				miss(s, "on a Node whose clock is off", f)
				if !s.leaseOp("take", statestore.CacheLease{Key: f.k, Variant: f.v, Mode: statestore.LeaseTake, Token: 7}) {
					s.t.Fatal("lease not taken")
				}
				// Each store of a Node follows a lookup, which tells it the clock of
				// the shard: in a cluster, not that of f's entry.
				if l := s.lookup("before the store", other.k, other.v); l.Found || l.Partition {
					s.t.Fatalf("nothing is stored yet: %+v", *l)
				}
				for what, w := range map[string]*statestore.Write{
					"store": {Kind: statestore.OpCacheSet, Timeout: callTimeout, Cache: &statestore.CacheStore{
						Key: other.k, Names: "n", Variant: other.v, TTL: other.ttl, Entry: other.body, Token: 1, Generation: s.token("gen"), Create: true,
					}},
					"refresh": {Kind: statestore.OpCacheSet, Timeout: callTimeout, Lease: &statestore.CacheLease{
						Key: f.k, Variant: f.v, Mode: statestore.LeaseRefresh, Token: 7, Generation: tok, Entry: other.body, TTL: f.ttl,
					}},
				} {
					s.write(w)
					if w.Err != statestore.ErrFailed || w.Applied {
						s.t.Fatalf("%s of a Node whose clock is off: Err %v, Applied %v; want RZ-STS-002", what, w.Err, w.Applied)
					}
				}
				s.h.SkewNode(s.t, s.d, 0)
				hit(s, "with a clock that is right", f)
				if l := s.lookup("never stored", other.k, other.v); l.HasToken || l.Partition {
					s.t.Fatalf("a Node whose clock is off wrote: %+v", *l)
				}
			}
		}},
		{name: "cache/node-clock", skip: needSkew, run: func(s *suite) {
			// Without a MAC key every age counts on the store's clock alone, and
			// the Node's may be off by any time.
			for i, off := range []time.Duration{36 * time.Hour, -36 * time.Hour} {
				f := s.fix(strconv.Itoa(i))
				at := s.serverNow()
				s.h.SkewNode(s.t, s.d, off)
				if ok, _ := s.put("store", f, "n", f.v, 1); !ok {
					s.t.Fatal("store not applied")
				}
				l := hit(s, "clock off", f)
				s.h.SkewNode(s.t, s.d, 0)
				if slack := s.serverNow().Sub(at) + time.Millisecond; l.Resident > slack {
					s.t.Fatalf("Node clock off by %v: resident %v, want at most %v", off, l.Resident, slack)
				}
			}
		}},
	}
}
