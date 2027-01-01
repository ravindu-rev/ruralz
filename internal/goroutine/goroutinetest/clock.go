// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package goroutinetest

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Clock is a clock that a test breaks, so that the goroutine of a part which
// uses it next panics, once; it then works again for the others.
type Clock struct {
	clock.Clock

	use, wait atomic.Bool
	onUse     func()
}

// NewClock returns a working clock over c.
func NewClock(c clock.Clock) *Clock { return &Clock{Clock: c} }

// OnUse returns a clock over c that calls f at each of its uses, such as what PanicIn
// returns.
func OnUse(c clock.Clock, f func()) *Clock { return &Clock{Clock: c, onUse: f} }

// Break has the next use of the clock panic.
func (c *Clock) Break() { c.use.Store(true) }

// BreakWait has the next goroutine panic that waits for a timer of the clock,
// one made before included.
func (c *Clock) BreakWait() { c.wait.Store(true) }

// Broken reports whether nobody has used the clock since it was broken.
func (c *Clock) Broken() bool { return c.use.Load() || c.wait.Load() }

// used panics when the clock is broken.
func (c *Clock) used() {
	if c.onUse != nil {
		c.onUse()
	}
	if c.use.CompareAndSwap(true, false) {
		Panic()
	}
}

// Now implements clock.Clock.
func (c *Clock) Now() time.Time {
	c.used()
	return c.Clock.Now()
}

// Since implements clock.Clock.
func (c *Clock) Since(t time.Time) time.Duration {
	c.used()
	return c.Clock.Since(t)
}

// NewTimer implements clock.Clock.
func (c *Clock) NewTimer(d time.Duration) clock.Timer {
	c.used()
	return timer{Timer: c.Clock.NewTimer(d), c: c}
}

// NewTimerAt implements clock.Clock.
func (c *Clock) NewTimerAt(t time.Time) clock.Timer {
	c.used()
	return timer{Timer: c.Clock.NewTimerAt(t), c: c}
}

// AfterFunc implements clock.Clock.
func (c *Clock) AfterFunc(d time.Duration, f func()) clock.Timer {
	c.used()
	return timer{Timer: c.Clock.AfterFunc(d, f), c: c}
}

// AfterFuncAt implements clock.Clock.
func (c *Clock) AfterFuncAt(t time.Time, f func()) clock.Timer {
	c.used()
	return timer{Timer: c.Clock.AfterFuncAt(t, f), c: c}
}

// Sleep implements clock.Clock.
func (c *Clock) Sleep(ctx context.Context, d time.Duration) error {
	c.used()
	return c.Clock.Sleep(ctx, d)
}

// timer is a timer of a Clock.
type timer struct {
	clock.Timer
	c *Clock
}

// C implements clock.Timer.
func (t timer) C() <-chan time.Time {
	if t.c.wait.CompareAndSwap(true, false) {
		Panic()
	}
	return t.Timer.C()
}

// Stop implements clock.Timer.
func (t timer) Stop() bool {
	t.c.used()
	return t.Timer.Stop()
}

// Reset implements clock.Timer.
func (t timer) Reset(d time.Duration) bool {
	t.c.used()
	return t.Timer.Reset(d)
}

// ResetAt implements clock.Timer.
func (t timer) ResetAt(at time.Time) bool {
	t.c.used()
	return t.Timer.ResetAt(at)
}
