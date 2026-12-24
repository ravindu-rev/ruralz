// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package clocktest

import (
	"sync"
	"time"
)

// Held is a Fake on a machine that holds a goroutine up right after it read
// the clock: Hold makes time pass between a reading and what the goroutine
// does with it. Work due at a deadline still comes on time when its timer is
// armed with NewTimerAt, AfterFuncAt or ResetAt, and is late by what passed
// when the timer is armed with a duration computed from that reading
// (docs/engineering/02-repository-layout-and-conventions.md "Code
// conventions").
type Held struct {
	*Fake

	mu   sync.Mutex
	left int // the readings until pass passes; 0 for never
	pass time.Duration
}

// Hold makes d pass right after the n-th reading by Now or Since from here
// on, on the goroutine that reads the clock, in place of what an earlier
// Hold still had to let pass. Advance, Set and Jump read nothing. Timers due
// meanwhile fire as in Advance, so an AfterFunc callback must not wait for
// the goroutine that reads.
func (h *Held) Hold(n int, d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.left, h.pass = n, d
}

// Now returns the fake time, then lets pass what Hold asked for.
func (h *Held) Now() time.Time {
	now := h.Fake.Now()
	if d := h.read(); d > 0 {
		h.Advance(d)
	}
	return now
}

// Since returns the fake time elapsed since t, a reading as Now is.
func (h *Held) Since(t time.Time) time.Duration { return h.Now().Sub(t) }

// read counts a reading and returns what passes after it.
func (h *Held) read() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.left == 0 {
		return 0
	}
	if h.left--; h.left > 0 {
		return 0
	}
	return h.pass
}
