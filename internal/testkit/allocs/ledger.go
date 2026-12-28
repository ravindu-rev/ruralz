// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package allocs

import (
	"math"
	"runtime"
	"sync"
	"time"
)

// Ledger is a budget of memory for a test of code that reserves what it takes,
// with the methods that the Node's buffer budget has for it. It refuses what
// goes past Limit, and records what is taken. One goroutine at a time uses it.
type Ledger struct {
	// Limit is the most that may be reserved at one time; 0 is no limit.
	Limit int64
	// Calls beyond the first After ones are all refused; 0 is no limit. As the code
	// under test may try again with less, one call alone is never refused.
	After int
	// Refusal is what Reserve returns then.
	Refusal error
	// Heap, when set, compares each amount with the heap in use.
	Heap *Heap
	// Reserved is what is reserved now, and Peak the most that was.
	Reserved, Peak int64
	// Calls counts the calls of Reserve.
	Calls int
}

// Reserve takes n bytes, or returns Refusal and takes none.
func (l *Ledger) Reserve(n int64) error {
	l.Calls++
	if l.Heap != nil {
		l.Heap.Compare(l.Reserved)
	}
	if l.Limit > 0 && l.Reserved+n > l.Limit || l.After > 0 && l.Calls > l.After {
		return l.Refusal
	}
	l.Reserved += n
	l.Peak = max(l.Peak, l.Reserved)
	return nil
}

// Release gives n bytes back.
func (l *Ledger) Release(n int64) { l.Reserved -= n }

// Gauge records what a budget gives out that a Ledger cannot take the place of,
// because the code under test needs that one: the buffer budget of a Node reports
// each change to a gauge, and a Gauge[emit.Stripe] is one. Any number of goroutines
// may use the budget at a time.
type Gauge[Stripe any] struct {
	// Heap, when set, compares each amount with the heap in use.
	Heap *Heap
	// Reserved is what is reserved now, and Peak the most that was.
	Reserved, Peak int64

	mu sync.Mutex
	// before is what was reserved before Heap began to count.
	before int64
}

// Watch has the gauge compare what is reserved from now on with the heap that is in
// use from now on, and look for the peak anew.
func (g *Gauge[Stripe]) Watch() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.before, g.Peak = g.Reserved, g.Reserved
	g.Heap = Watch()
}

// Measure compares what is reserved with the heap in use, wherever a test asks for it
// (Heap.Measure).
func (g *Gauge[Stripe]) Measure() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Heap.Measure(g.Reserved - g.before)
}

// Add records that the budget gave out n more bytes, or got so many back when n is
// below 0. Whoever gets them has not taken them yet.
func (g *Gauge[Stripe]) Add(_ Stripe, n int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.Heap != nil && n > 0 {
		g.Heap.Compare(g.Reserved - g.before)
	}
	g.Reserved += n
	g.Peak = max(g.Peak, g.Reserved)
}

// Set records that n bytes are reserved.
func (g *Gauge[Stripe]) Set(n int64) {
	var one Stripe
	g.Add(one, n-g.Reserved)
}

// Heap compares the heap in use with what is reserved for it, for a test of code
// that has to reserve memory before it takes it. A budget calls Compare before it
// gives out more: what it gave out before has been taken by then. Without the
// race detector, which changes what small allocations take, the heap is never
// above that but for what a test names.
type Heap struct {
	base, last int64
	// Over is the most that the heap in use was above what was reserved for it.
	Over int64
}

// Watch returns a Heap that counts what is in use from now on, itself excluded. What
// calls Compare is counted where the test makes it later.
func Watch() *Heap {
	h := &Heap{last: -1, Over: math.MinInt64}
	stock(2 * spare)
	h.base = InUse()
	return h
}

// Compare compares the heap in use with reserved bytes for a budget, which calls it
// each time that it gives out more. It measures the heap only where reserved has changed
// by a sixteenth since the last time, as that takes two collections.
func (h *Heap) Compare(reserved int64) {
	if change := reserved - h.last; max(change, -change) >= h.last/16 {
		h.Measure(reserved)
	}
}

// Measure compares the heap in use with reserved bytes wherever a test asks for it: at
// the end of the work above all, where nothing more is reserved.
func (h *Heap) Measure(reserved int64) {
	h.last = reserved
	h.Over = max(h.Over, h.above(reserved))
}

const (
	// looks is how often a Heap looks at most at what is in use.
	looks = 6
	// few is how many bytes above what is reserved are no reason to look again: those
	// of the small structures that every test allows.
	few = 512
)

// above returns how many bytes in use are above reserved, the fewest of several looks.
// The code under test waits meanwhile, so what it holds is there at each of them. What a
// goroutine of an earlier test holds while it ends, such as the one of a connection, is
// not.
func (h *Heap) above(reserved int64) int64 {
	least := InUse() - h.base - reserved
	for i := 1; i < looks && least > max(h.Over, few); i++ {
		time.Sleep(time.Duration(i) * time.Millisecond)
		least = min(least, InUse()-h.base-reserved)
	}
	return least
}

// InUse returns the bytes of the heap that are in use. What is in a sync.Pool is
// not: the second of two collections frees it.
func InUse() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // G115: no heap has 2^63 bytes.
}
