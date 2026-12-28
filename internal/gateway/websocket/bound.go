// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// bound is the write bound of one hop: it tells, once, that a write to the
// peer stayed blocked for its whole window (Upstream.spec.websocket
// writeTimeout). It cuts nothing off, since the peer may still take the write
// and the close frame behind it before the connection ends. One timer watches
// every write, armed once per window however many there are. One write at a
// time is watched.
type bound struct {
	clk clock.Clock
	// window is how long a write may stay blocked.
	window time.Duration
	// stalled runs under mu on the clock's goroutine, so it neither blocks nor
	// calls the bound.
	stalled func()

	mu sync.Mutex
	// since is when the write in progress began, zero without one.
	since time.Time
	// timer is made once and fires at at, which is zero while it is not
	// armed.
	timer clock.Timer
	at    time.Time
	// over is set once the bound told, or stopped.
	over bool
}

// begin marks the start of a write.
func (b *bound) begin() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.over {
		return
	}
	b.since = b.clk.Now()
	if b.at.IsZero() {
		b.arm(b.since.Add(b.window))
	}
}

// end marks the end of the write begin marked.
func (b *bound) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.since = time.Time{}
}

// stop ends the bound: once it returned, stalled runs no more.
func (b *bound) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.over, b.at = true, time.Time{}
	if b.timer != nil {
		b.timer.Stop()
	}
}

// arm has the timer fire at t.
func (b *bound) arm(t time.Time) {
	b.at = t
	if b.timer == nil {
		b.timer = b.clk.AfterFuncAt(t, b.fire)
		return
	}
	b.timer.ResetAt(t)
}

// fire tells of a write that began a window ago, and waits for the end of the
// window of one that began later. Without one it leaves the timer to the next
// begin.
func (b *bound) fire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clk.Now()
	if b.at.IsZero() || now.Before(b.at) {
		// The bound stopped, or was armed again, as the timer fired.
		return
	}
	b.at = time.Time{}
	if b.since.IsZero() {
		return
	}
	if due := b.since.Add(b.window); now.Before(due) {
		b.arm(due)
		return
	}
	b.over = true
	b.stalled()
}
