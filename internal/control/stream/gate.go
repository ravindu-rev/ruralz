// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import "sync"

// Bounds of the configuration a replica has in flight (targets)
// (docs/architecture/04-control-plane-and-gitops.md "Heartbeat and
// backpressure").
const (
	// maxSnapshots and maxSnapshotBytes bound the Snapshots sent at once.
	maxSnapshots     = 32
	maxSnapshotBytes = 256 << 20
	// maxDeltaBytes bounds the Deltas sent at once, whatever their number.
	maxDeltaBytes = 256 << 20
)

// gate admits transfers in the order they asked, while their number and
// the sum of their sizes stay within its bounds. One larger than the sum is
// admitted alone, never refused.
type gate struct {
	slots int
	bytes int

	mu    sync.Mutex
	n     int
	used  int
	queue []*ticket
}

// newGate returns a gate of slots transfers, zero for any number, and
// bytes.
func newGate(slots, bytes int) *gate { return &gate{slots: slots, bytes: bytes} }

// ticket is one transfer's place in a gate.
type ticket struct {
	g    *gate
	size int
	w    waker
	// in and out are guarded by g.mu.
	in, out bool
}

// waker is a stream that waits for something: wake makes it look again,
// from any goroutine and without blocking.
type waker interface{ wake() }

// enter queues a transfer of size bytes; w wakes once it is admitted.
func (g *gate) enter(size int, w waker) *ticket {
	t := &ticket{g: g, size: size, w: w}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.queue = append(g.queue, t)
	g.admit(t)
	return t
}

// admit admits the transfers at the head of the queue that fit, waking
// each but self; g.mu is held.
func (g *gate) admit(self *ticket) {
	for len(g.queue) > 0 {
		t := g.queue[0]
		if !t.out {
			if g.slots > 0 && g.n >= g.slots || g.n > 0 && g.used+t.size > g.bytes {
				return
			}
			t.in = true
			g.n++
			g.used += t.size
			if t != self {
				t.w.wake()
			}
		}
		g.queue[0] = nil
		g.queue = g.queue[1:]
	}
}

// admitted reports whether the transfer may start.
func (t *ticket) admitted() bool {
	t.g.mu.Lock()
	defer t.g.mu.Unlock()
	return t.in
}

// leave gives the transfer's place up, admitted or not; a second call does
// nothing.
func (t *ticket) leave() {
	g := t.g
	g.mu.Lock()
	defer g.mu.Unlock()
	if t.out {
		return
	}
	t.out = true
	if t.in {
		g.n--
		g.used -= t.size
	}
	g.admit(nil)
}
