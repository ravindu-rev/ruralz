// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"bytes"
	"cmp"
	"container/heap"
	"container/list"
	"context"
	"encoding/binary"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// semanticCache holds the Semantic Cache entries of the Node
// (docs/architecture/06-ai-llm-gateway.md "Semantic Cache", Storage and
// Bounds). A store at the cap of its partition or its principal is refused, as
// on every deployment. All entries together take at most limit bytes: past
// it, the entry that was stored or hit the longest time ago goes, whoever's it
// is.
//
// An entry never changes once it is stored, so a search holds the lock only to
// learn which entries there are, and compares vectors without it.
type semanticCache struct {
	limit int64
	// caps are the three caps of the Semantic Cache, none of them 0.
	caps statestore.Limits

	mu         sync.Mutex
	bytes      int64 // what all entries count for
	partitions map[statestore.SemanticKey]*semanticPartition
	principals map[statestore.Digest]semanticShare
	used       list.List // of *semanticEntry, the least recently used first
	expiring   semanticHeap
}

// semanticEntry is one entry. Its last three fields belong to the cache's
// lock; the others are fixed.
type semanticEntry struct {
	name keys.EntryID
	unit []float32 // the vector, scaled to length 1
	body statestore.SemanticEntry
	// ended is when the completion ended and expires when the entry does, in
	// Unix milliseconds of the server clock.
	ended, expires int64
	size           int64 // statestore.SemanticStore.Size

	partition *semanticPartition
	use       *list.Element
	place     int // in semanticCache.expiring
}

// semanticPartition holds the entries of one partition, by name.
type semanticPartition struct {
	key     statestore.SemanticKey
	entries []*semanticEntry
	// shared says that a search may be reading entries.
	shared bool
}

// semanticShare is what one principal holds.
type semanticShare struct{ entries, bytes int64 }

// newSemanticCache returns an empty cache of at most limit bytes with the caps
// of lim, where a cap of 0 is that of statestore.DefaultLimits.
func newSemanticCache(limit int64, lim statestore.Limits) *semanticCache {
	def := statestore.DefaultLimits()
	return &semanticCache{
		limit: limit,
		caps: statestore.Limits{
			SemanticPartitionEntries: cmp.Or(lim.SemanticPartitionEntries, def.SemanticPartitionEntries),
			SemanticPrincipalEntries: cmp.Or(lim.SemanticPrincipalEntries, def.SemanticPrincipalEntries),
			SemanticPrincipalBytes:   cmp.Or(lim.SemanticPrincipalBytes, def.SemanticPrincipalBytes),
		},
		partitions: map[statestore.SemanticKey]*semanticPartition{},
		principals: map[statestore.Digest]semanticShare{},
	}
}

// find returns the place of the entry name in p, or the one it would take.
func (p *semanticPartition) find(name keys.EntryID) (int, bool) {
	return slices.BinarySearchFunc(p.entries, name, func(e *semanticEntry, name keys.EntryID) int {
		return bytes.Compare(e.name[:], name[:])
	})
}

// own makes p's entries safe to change: a search keeps the slice it reads.
func (p *semanticPartition) own() {
	if p.shared {
		p.entries, p.shared = slices.Clone(p.entries), false
	}
}

// unitOf returns v scaled to length 1.
func unitOf(v []float32) []float32 {
	sum := 0.0
	for _, f := range v {
		sum += float64(f) * float64(f)
	}
	scale := 1 / math.Sqrt(sum)
	unit := make([]float32, len(v))
	for i, f := range v {
		if x := float32(float64(f) * scale); x != 0 {
			unit[i] = x // a negative zero, whose bits differ, stays a zero
		}
	}
	return unit
}

// nameOf returns the name that a vector of length 1 gives its entry.
func nameOf(unit []float32) keys.EntryID {
	b := make([]byte, 0, 4*len(unit))
	for _, f := range unit {
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
	}
	return keys.EntryIDOf(b)
}

// cosine returns the cosine of two vectors of length 1. It keeps four sums,
// since the processor adds to one while it still waits for another.
func cosine(a, b []float32) float64 {
	b = b[:len(a)]
	var s0, s1, s2, s3 float64
	whole := len(a) &^ 3
	for i := 0; i < whole; i += 4 {
		x, y := a[i:i+4:i+4], b[i:i+4:i+4]
		s0 += float64(x[0]) * float64(y[0])
		s1 += float64(x[1]) * float64(y[1])
		s2 += float64(x[2]) * float64(y[2])
		s3 += float64(x[3]) * float64(y[3])
	}
	for i := whole; i < len(a); i++ {
		s0 += float64(a[i]) * float64(b[i])
	}
	return s0 + s1 + s2 + s3
}

// lookup answers l at nowMs with the nearest fresh entry of its partition,
// each of which it compares. Of two that are equally near the one with the
// smaller name answers.
func (c *semanticCache) lookup(l *statestore.SemanticLookup, nowMs int64) {
	entries := c.entriesOf(&l.Key)
	if len(entries) == 0 {
		return
	}
	asked, oldest := unitOf(l.Vector), nowMs-l.MaxAge.Milliseconds()
	var nearest *semanticEntry
	near := 0.0
	for _, e := range entries {
		if expired(e.expires, nowMs) || e.ended < oldest {
			continue
		}
		if cos := cosine(asked, e.unit); nearest == nil || cos > near {
			nearest, near = e, cos
		}
	}
	if nearest == nil {
		return
	}
	age := time.Duration(nowMs-nearest.ended) * time.Millisecond
	if !l.Hit(statestore.SemanticSimilarity(near), age) {
		return
	}
	completion := l.Entry.Completion[:0]
	completion = append(completion, nearest.body.Completion...)
	l.Entry = nearest.body
	l.Entry.Completion = completion
	c.touch(nearest)
}

// entriesOf returns the entries of k's partition for a search.
func (c *semanticCache) entriesOf(k *statestore.SemanticKey) []*semanticEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.partitions[*k]
	if p == nil {
		return nil
	}
	p.shared = true
	return p.entries
}

// touch makes e the last to go. One that has gone meanwhile stays away, since
// the list knows its own elements.
func (c *semanticCache) touch(e *semanticEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.used.MoveToBack(e.use)
}

// store runs st at nowMs, delay milliseconds after its completion ended, and
// sets its outcome; false for an entry larger than the whole bound.
func (c *semanticCache) store(st *statestore.SemanticStore, nowMs, delay int64) bool {
	size, ttl := int64(st.Size()), ceilMs(st.TTL)
	switch {
	case size > c.limit:
		return false
	case delay >= ttl:
		st.Outcome = statestore.SemanticLate
		return true
	}
	e := &semanticEntry{unit: unitOf(st.Vector), body: st.Entry, ended: nowMs - delay, expires: nowMs - delay + ttl, size: size}
	e.name, e.body.Completion = nameOf(e.unit), bytes.Clone(st.Entry.Completion)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire(nowMs)
	st.Outcome = c.put(&st.Key, e)
	return true
}

// put stores e in k's partition, in place of an older entry of its name,
// unless a cap says no; e replaces what it counts for alone.
func (c *semanticCache) put(k *statestore.SemanticKey, e *semanticEntry) statestore.SemanticOutcome {
	p, share := c.partitions[*k], c.principals[k.Principal]
	entries := int64(0)
	var old *semanticEntry
	if p != nil {
		entries = int64(len(p.entries))
		if i, found := p.find(e.name); found {
			old = p.entries[i]
		}
	}
	if old != nil {
		if old.ended > e.ended {
			return statestore.SemanticKept
		}
		entries, share.entries, share.bytes = entries-1, share.entries-1, share.bytes-old.size
	}
	switch {
	case entries+1 > c.caps.SemanticPartitionEntries:
		return statestore.SemanticPartitionFull
	case share.entries+1 > c.caps.SemanticPrincipalEntries:
		return statestore.SemanticPrincipalFull
	case share.bytes+e.size > c.caps.SemanticPrincipalBytes:
		return statestore.SemanticPrincipalBytes
	}
	if old != nil {
		c.remove(old)
	}
	for c.bytes+e.size > c.limit {
		c.remove(c.used.Front().Value.(*semanticEntry))
	}
	c.add(k, e)
	return statestore.SemanticStored
}

// add puts e into k's partition, which has no entry of its name. The caller
// holds c.mu, as for remove and expire.
func (c *semanticCache) add(k *statestore.SemanticKey, e *semanticEntry) {
	p := c.partitions[*k]
	if p == nil {
		p = &semanticPartition{key: *k}
		c.partitions[*k] = p
	}
	p.own()
	i, _ := p.find(e.name)
	p.entries = slices.Insert(p.entries, i, e)
	share := c.principals[k.Principal]
	c.principals[k.Principal] = semanticShare{share.entries + 1, share.bytes + e.size}
	c.bytes += e.size
	e.partition, e.use = p, c.used.PushBack(e)
	heap.Push(&c.expiring, e)
}

// remove takes e out, with its partition and its principal when it was their
// last entry.
func (c *semanticCache) remove(e *semanticEntry) {
	p := e.partition
	p.own()
	i, _ := p.find(e.name)
	p.entries = slices.Delete(p.entries, i, i+1)
	if len(p.entries) == 0 {
		delete(c.partitions, p.key)
	}
	share := c.principals[p.key.Principal]
	if share.entries == 1 {
		delete(c.principals, p.key.Principal)
	} else {
		c.principals[p.key.Principal] = semanticShare{share.entries - 1, share.bytes - e.size}
	}
	c.bytes -= e.size
	c.used.Remove(e.use)
	heap.Remove(&c.expiring, e.place)
}

// expire takes out every entry that has expired by nowMs.
func (c *semanticCache) expire(nowMs int64) {
	for len(c.expiring) > 0 && expired(c.expiring[0].expires, nowMs) {
		c.remove(c.expiring[0])
	}
}

// sweep is expire for the sweeper, which holds no lock.
func (c *semanticCache) sweep(nowMs int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expire(nowMs)
}

// semanticHeap is a heap of entries, the next to expire on top.
type semanticHeap []*semanticEntry

func (h semanticHeap) Len() int           { return len(h) }
func (h semanticHeap) Less(i, j int) bool { return h[i].expires < h[j].expires }
func (h semanticHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].place, h[j].place = i, j
}

// Push implements heap.Interface.
func (h *semanticHeap) Push(x any) {
	e := x.(*semanticEntry)
	e.place = len(*h)
	*h = append(*h, e)
}

// Pop implements heap.Interface.
func (h *semanticHeap) Pop() any {
	last := len(*h) - 1
	e := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	return e
}

// readSemantic answers one Semantic Cache lookup, a call of its own beside the
// batch of the others.
func (d *Driver) readSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) {
	c.Trip = statestore.TripSingle
	if c.Semantic != nil {
		c.Semantic.Reset()
	}
	stripe := stripeOf(rb)
	if c.Err = d.precheck(ctx, rb, c.Timeout); c.Err == nil && !c.Semantic.Valid() {
		c.Err = statestore.ErrFailed
	}
	if c.Err != nil {
		d.count(stripe, emit.StateOpSemanticGet, c.Err.Result())
		return
	}
	d.semantic.lookup(c.Semantic, instantOf(d.server.Now()).ms)
	c.Done = true
	d.count(stripe, emit.StateOpSemanticGet, statestore.ResultOK)
	d.countOps(stripe, emit.StateOpSemanticGet, 1)
}

var _ statestore.SemanticChecker = (*Driver)(nil)

// CheckSemantic returns the failure that Read would give the lookup c, whose
// vector is still to come, and counts it (statestore.SemanticChecker).
func (d *Driver) CheckSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) *statestore.Error {
	err := d.precheck(ctx, rb, c.Timeout)
	if err != nil {
		d.count(stripeOf(rb), emit.StateOpSemanticGet, err.Result())
	}
	return err
}
