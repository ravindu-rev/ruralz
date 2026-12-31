// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"context"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
)

// Response Cache targets, in milliseconds.
const (
	fillLeaseMs       = 1000       // store fill lease, 1 s
	revalidateLeaseMs = 5000       // revalidation lease, 5 s
	generationTTLMs   = 93_600_000 // generation keys, 26 h after a creation, bump or store
	maxPartitionTTLMs = 90_000_000 // partitions, at most 25 h
)

// Generation step modes, as the library's n script takes them.
const (
	// genCreate creates the key holding the token (SET NX) and fails when
	// a key exists.
	genCreate uint8 = iota + 1
	// genHold checks that the key holds the token and refreshes its 26 h
	// TTL: a store, refresh or replacement under the token.
	genHold
	// genCheck only checks that the key holds the token: an end-stale.
	genCheck
)

// ceilMs returns d in milliseconds, rounded up.
func ceilMs(d time.Duration) int64 {
	return int64((d + time.Millisecond - 1) / time.Millisecond)
}

// entryTTL is a store's TTL in milliseconds within [1 ms, 25 h]: no key
// is ever written without a TTL.
func entryTTL(d time.Duration) int64 { return min(max(ceilMs(d), 1), maxPartitionTTLMs) }

// receipt returns how long ago a write's response arrived, whose time on
// the Node clock is received, in whole milliseconds, and that same time in
// Unix milliseconds. The store time t:<V> is the server time less delay;
// with a MAC key the entry's tag covers at.
func (d *Driver) receipt(received time.Time) (delay, at int64) {
	now := d.node.Now()
	delay = statestore.ReceiptDelay(received, now).Milliseconds()
	return delay, now.UnixMilli() - delay
}

// inTime reports whether the Node clock agrees with the server's, which with
// a MAC key a store needs: every Node would refuse the entry, which would
// only take the place of a good one.
func (d *Driver) inTime(ctx context.Context, now instant) bool {
	if !d.mac.Enabled() || statestore.ClocksAgree(d.node.Now(), now.ms) {
		return true
	}
	d.refuse(ctx, keys.ClockWarning)
	return false
}

// refuse logs, rate-limited, why an entry was not served or stored.
func (d *Driver) refuse(ctx context.Context, warning string) {
	if d.macLog.allow(d.node.Now()) {
		d.logger.WarnContext(ctx, warning) //nolint:sloglint // one of three constant warnings, which tests match verbatim
	}
}

// reserveBytes takes n cache entry bytes from the 64 MiB bound; false
// means the store is full (a noeviction refusal, RZ-STS-002).
func (d *Driver) reserveBytes(n int64) bool {
	if n <= 0 {
		d.bytes.Add(n)
		return true
	}
	for {
		cur := d.bytes.Load()
		if cur+n > d.maxBytes {
			return false
		}
		if d.bytes.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

// livePartition returns k's partition, reclaiming it when expired. The
// caller holds s.mu.
func (d *Driver) livePartition(s *shard, k statestore.CacheKey, nowMs int64) *partition {
	p := s.part[k]
	if p != nil && expired(p.exp, nowMs) {
		delete(s.part, k)
		d.bytes.Add(-p.bytes)
		return nil
	}
	return p
}

// lookup is the pipelined lookup: GET rz:rc:{U}:gen (unless SkipToken),
// HMGET rz:rc:{U:P} n t:<V> e:<V> and TIME on the partition's shard, the
// injected server clock. The MAC opens the stored entry (keys.MAC.OpenEntry),
// which goes into c.Entry's storage; one it refuses is a miss, never an
// error. A stored entry never changes in place, so the shard's lock is held
// only to find it.
func (d *Driver) lookup(ctx context.Context, c *statestore.CacheLookup, now instant) {
	k := c.Key
	if !c.SkipToken {
		c.Token, c.HasToken = statestore.Token{}, false
		gs := d.shardOf(int(keys.DigestSlot(k.URI)))
		gs.mu.Lock()
		if e, held := gs.gen[k.URI]; held && !expired(e.exp, now.ms) {
			c.Token, c.HasToken = e.token, true
		}
		gs.mu.Unlock()
	}

	ps := d.shardOf(int(keys.PartitionSlot(k)))
	names, part, found := "", false, false
	var stored variant
	ps.mu.Lock()
	if p := d.livePartition(ps, k, now.ms); p != nil {
		names, part = p.names, true
		if i := p.find(c.Variant); i >= 0 {
			stored, found = p.variants[i], true
		}
	}
	ps.mu.Unlock()

	c.Partition, c.Names, c.Found, c.Entry, c.Resident = part, names, false, c.Entry[:0], 0
	if !found {
		return
	}
	entry, warning, ok := d.mac.OpenEntry(k, c.Variant, stored.entry, stored.t, now.ms, d.node.Now())
	if !ok {
		if warning != "" {
			d.refuse(ctx, warning)
		}
		return
	}
	c.Found, c.Entry = true, append(c.Entry, entry...)
	c.Resident = time.Duration(max(now.ms-stored.t, 0)) * time.Millisecond
}

// generation runs the generation step (the library's n script) on uri's
// generation key: genCreate creates it holding token unless a key exists,
// genHold applies while it holds token and refreshes its 26 h TTL, and
// genCheck applies while it holds token. applied is false when the key
// does not qualify; ok is false where the cache's half of the shard is full.
func (d *Driver) generation(uri statestore.Digest, token statestore.Token, mode uint8, now instant) (applied, ok bool) {
	s := d.shardOf(int(keys.DigestSlot(uri)))
	s.mu.Lock()
	defer s.mu.Unlock()
	e, held := s.gen[uri]
	live := held && !expired(e.exp, now.ms)
	switch mode {
	case genCreate:
		if live {
			return false, true
		}
		if !d.cacheRoom(s, 1, now.ms) {
			return false, false
		}
	case genHold, genCheck:
		if !live || e.token != token {
			return false, true
		}
		if mode == genCheck {
			return true, true
		}
	default:
		return false, false
	}
	s.gen[uri] = genEntry{token: token, exp: now.ms + generationTTLMs}
	s.track(now.ms + generationTTLMs)
	return true, true
}

// store runs a store's two steps. The generation step creates the URI's
// generation key holding w.Generation (w.Create) or checks that it still
// holds it, refreshing its 26 h TTL; only then the partition step takes
// the 1 s fill lease or writes nothing, drops the partition when its names
// differ, writes names, the variant's store time (the server time less the
// write's receipt delay) and entry, keeps at most 8 variants in store
// order, dropping the oldest, and extends the partition's TTL to the
// larger of its remaining TTL and the entry TTL, capped at 25 h. applied is
// false when a step did not apply; ok is false for a full store and for a
// Node clock that is off (inTime).
func (d *Driver) store(ctx context.Context, w *statestore.CacheStore, now instant) (applied, ok bool) {
	if !d.inTime(ctx, now) {
		return false, false
	}
	mode := genHold
	if w.Create {
		mode = genCreate
	}
	if applied, ok := d.generation(w.Key.URI, w.Generation, mode, now); !applied || !ok {
		return false, ok
	}
	k := w.Key
	delay, at := d.receipt(w.Received)
	stored := d.mac.SealEntry(k, w.Variant, at, w.Entry)
	s := d.shardOf(int(keys.PartitionSlot(k)))
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, held := s.lease[k]; held && !expired(l.exp, now.ms) {
		return false, true
	}
	p := d.livePartition(s, k, now.ms)
	keep := p != nil && p.names == w.Names
	// Size the write before changing anything, so a refusal writes nothing.
	var freed int64
	switch {
	case p != nil && !keep:
		freed = p.bytes
	case keep:
		if i := p.find(w.Variant); i >= 0 {
			freed = int64(len(p.variants[i].entry))
		} else if len(p.variants) >= maxVariants {
			freed = int64(len(p.variants[0].entry))
		}
	}
	// The lease is new or expired: one key, plus the partition when new.
	fresh := 1
	if p == nil {
		fresh++
	}
	delta := int64(len(stored)) - freed
	if delta > 0 && !d.reserveBytes(delta) {
		return false, false
	}
	if !d.cacheRoom(s, fresh, now.ms) {
		d.bytes.Add(-max(delta, 0))
		return false, false
	}
	if delta <= 0 {
		d.bytes.Add(delta)
	}
	s.lease[k] = leaseEntry{token: w.Token, exp: now.ms + fillLeaseMs}
	s.track(now.ms + fillLeaseMs)
	ttl := entryTTL(w.TTL)
	if !keep {
		// A partition stored under other names is deleted first.
		if p != nil {
			delete(s.part, k)
		}
		p = &partition{names: w.Names}
		s.part[k] = p
	} else {
		ttl = min(max(p.exp-now.ms, ttl), maxPartitionTTLMs)
	}
	if i := p.find(w.Variant); i >= 0 {
		p.remove(i)
	}
	p.variants = append(p.variants, variant{v: w.Variant, t: now.ms - delay, entry: stored})
	p.bytes += int64(len(stored))
	for len(p.variants) > maxVariants {
		p.remove(0)
	}
	p.exp = now.ms + ttl
	s.track(p.exp)
	return true, true
}

// holds reports whether k's lease is live and holds token.
func holds(s *shard, k statestore.CacheKey, token uint64, nowMs int64) bool {
	l, held := s.lease[k]
	return held && !expired(l.exp, nowMs) && l.token == token
}

// lease runs a revalidation lease operation: take the 5 s lease (SET NX
// PX 5000; w.TTL does not change it, as the take sends none), rewrite a
// variant's entry with a freshened or replacing one (script f, which
// extends the partition by w.TTL like a store and records the store time
// less the receipt delay), or end the stale window by deleting the variant
// (script x). Refresh and end-stale first run the generation step, which
// applies only while the URI's generation key holds w.Generation (a
// refresh also renews its 26 h TTL), and then act only while the lease
// holds the caller's token. ok is false for an unknown mode, a full store
// and, on a refresh, a Node clock that is off (inTime).
func (d *Driver) lease(ctx context.Context, w *statestore.CacheLease, now instant) (applied, ok bool) {
	k := w.Key
	s := d.shardOf(int(keys.PartitionSlot(k)))
	switch w.Mode {
	case statestore.LeaseTake:
		s.mu.Lock()
		defer s.mu.Unlock()
		if l, held := s.lease[k]; held && !expired(l.exp, now.ms) {
			return false, true
		}
		if !d.cacheRoom(s, 1, now.ms) {
			return false, false
		}
		s.lease[k] = leaseEntry{token: w.Token, exp: now.ms + revalidateLeaseMs}
		s.track(now.ms + revalidateLeaseMs)
		return true, true
	case statestore.LeaseRefresh:
		if !d.inTime(ctx, now) {
			return false, false
		}
		if applied, ok := d.generation(k.URI, w.Generation, genHold, now); !applied || !ok {
			return false, ok
		}
		delay, at := d.receipt(w.Received)
		stored := d.mac.SealEntry(k, w.Variant, at, w.Entry)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !holds(s, k, w.Token, now.ms) {
			return false, true
		}
		p := d.livePartition(s, k, now.ms)
		if p == nil {
			return false, true
		}
		i := p.find(w.Variant)
		if i < 0 {
			return false, true
		}
		v := &p.variants[i]
		delta := int64(len(stored) - len(v.entry))
		if !d.reserveBytes(delta) {
			return false, false
		}
		v.entry, v.t = stored, now.ms-delay
		p.bytes += delta
		if w.TTL > 0 {
			p.exp = now.ms + min(max(p.exp-now.ms, entryTTL(w.TTL)), maxPartitionTTLMs)
			s.track(p.exp)
		}
		return true, true
	case statestore.LeaseEndStale:
		if applied, ok := d.generation(k.URI, w.Generation, genCheck, now); !applied || !ok {
			return false, ok
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if !holds(s, k, w.Token, now.ms) {
			return false, true
		}
		if p := d.livePartition(s, k, now.ms); p != nil {
			if i := p.find(w.Variant); i >= 0 {
				d.bytes.Add(-p.remove(i))
			}
		}
		return true, true
	default:
		return false, false
	}
}

// invalidate runs sub-operation i: the URI's generation key takes the
// fresh token the Node passes, for 26 h, so no entry written under an
// earlier token hits again. Generation bumps bypass the memory rules of
// AdmitStoreBytes.
func (d *Driver) invalidate(uri statestore.Digest, token statestore.Token, now instant) (applied, ok bool) {
	s := d.shardOf(int(keys.DigestSlot(uri)))
	s.mu.Lock()
	defer s.mu.Unlock()
	e, held := s.gen[uri]
	if live := held && !expired(e.exp, now.ms); !live && !d.cacheRoom(s, 1, now.ms) {
		return false, false
	}
	s.gen[uri] = genEntry{token: token, exp: now.ms + generationTTLMs}
	s.track(now.ms + generationTTLMs)
	return true, true
}
