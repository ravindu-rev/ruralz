// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// watch limits how long each of several things, one after another, may take.
type watch struct {
	clk   clock.Clock
	limit time.Duration
	// late ends what took too long. It never runs once done has returned for
	// it.
	late func()

	mu    sync.Mutex
	timer clock.Timer
	busy  bool
	since time.Time
	// over is true once late ran for what is under way.
	over bool
}

// begin starts the time of the next thing.
func (w *watch) begin() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.busy, w.over, w.since = true, false, w.clk.Now()
	if w.timer == nil {
		w.timer = w.clk.AfterFunc(w.limit, w.expire)
		return
	}
	w.timer.Reset(w.limit)
}

// done ends the time of what began, and reports whether late ran for it.
func (w *watch) done() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.busy = false
	w.timer.Stop()
	return w.over
}

// expire ends what is under way, unless the timer was meant for what came
// before it.
func (w *watch) expire() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy && w.clk.Since(w.since) >= w.limit {
		w.over = true
		w.late()
	}
}
