// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// limit is the time by which something that a connection waits for has to come. One timer serves
// however many such times follow each other: it stays armed when the next one is later, and looks
// again when it fires. So a connection that is busy arms it once in a while, and not for each
// packet.
type limit struct {
	// c is the connection that waits.
	c *Conn
	// passed is told how the connection ends when a time is over. It runs under mu on the goroutine
	// of the clock, so it neither waits nor uses the limit.
	passed func(End)
	// every is how long after that passed is told again, unless what is waited for came. It is told
	// once where every is 0.
	every time.Duration

	mu sync.Mutex
	// by is the time, zero while nothing is waited for, and end what it means when it is over.
	by  time.Time
	end End
	// timer fires at at, which is zero while it is not armed.
	timer clock.Timer
	at    time.Time
	// over is set once passed is told nothing more.
	over bool
}

// set has the connection end as e when by comes, unless clear or another set is first.
func (l *limit) set(by time.Time, e End) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return
	}
	l.by, l.end = by, e
	if l.at.IsZero() || by.Before(l.at) {
		l.arm(by)
	}
}

// clear says that what was waited for came.
func (l *limit) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.by = time.Time{}
}

// stop ends the limit: once it returned, passed is told nothing more.
func (l *limit) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.over, l.at = true, time.Time{}
	if l.timer != nil {
		l.timer.Stop()
	}
}

// arm has the timer fire at t.
func (l *limit) arm(t time.Time) {
	l.at = t
	if l.timer == nil {
		l.timer = l.c.s.clk.AfterFuncAt(t, l.fire)
		return
	}
	l.timer.ResetAt(t)
}

// fire looks whether the time is over. It waits on for one that is later, and leaves the timer to
// the next set where there is none.
func (l *limit) fire() {
	defer l.c.contain()
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.c.s.clk.Now()
	if l.at.IsZero() || now.Before(l.at) {
		// The limit was stopped, or armed again, as the timer fired.
		return
	}
	l.at = time.Time{}
	switch {
	case l.by.IsZero():
	case now.Before(l.by):
		l.arm(l.by)
	default:
		l.passed(l.end)
		if l.over = l.every == 0; !l.over {
			l.by = now.Add(l.every)
			l.arm(l.by)
		}
	}
}
