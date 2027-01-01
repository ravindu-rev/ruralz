// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamcred

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests of panics on the goroutines of a Registry (docs/architecture/03-data-plane.md
// "Goroutines").

// usedClock calls use before it tells the time or makes a timer.
type usedClock struct {
	clock.Clock
	use func()
}

func (c usedClock) Now() time.Time {
	c.use()
	return c.Clock.Now()
}

func (c usedClock) NewTimerAt(t time.Time) clock.Timer {
	c.use()
	return c.Clock.NewTimerAt(t)
}

// TestClockFault has the Registry panic wherever it reads the clock, from a request that
// misses to the timer of the refresh. A panic of the request is its own. Any other one ends
// Run, once, after the fetch of another entry that is in flight. Either way the request has
// its answer, and the Filters that close while the Node drains find no lock held.
func TestClockFault(t *testing.T) {
	goroutinetest.EachUse(t, func(use func()) {
		h := newHarness(t)
		var armed, over atomic.Bool
		h.reg.clock = usedClock{h.clk, func() {
			if armed.Load() && !over.Load() {
				use()
			}
		}}
		defer over.Store(true)
		slow := newSource(held(newGate(t), fail()))
		other := h.acquire("other", testParams{}, slow, nil)
		l := h.acquire(testPolicy, testParams{}, newSource(issue(300*time.Second)), nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var ended atomic.Bool
		run := goroutinetest.Run(t, "Run", func() {
			defer ended.Store(true)
			_ = h.reg.Run(ctx)
		})
		blocked := getAsync(t.Context(), other.Lease)
		slow.waitArrival(t, 1)
		waitFor(t, "a wait for the one fetch", func() bool { return len(h.reg.wake) == 0 })
		armed.Store(true)
		request := goroutinetest.Run(t, "the request", func() { _, _, _ = l.Get(t.Context(), emit.NoopExcluder()) })()
		if request == nil {
			waitFor(t, "the timer of the refresh, or the end of Run", func() bool { return h.clk.Pending() > 0 || ended.Load() })
		}
		over.Store(true)
		cancel()
		own := run()
		if res := await(t, blocked, "the request of the other entry"); res.err == nil {
			t.Error("a fetch that the end of Run cut short brought a credential")
		}
		goroutinetest.Within(t, "the Close of the Filters", func() {
			l.Close()
			other.Close()
		})
		if request != nil && own != nil {
			t.Errorf("the panic arrived twice: %v, %v", request, own)
		}
		for _, fault := range []*goroutine.Fault{request, own} {
			if fault != nil {
				fault.Raise()
			}
		}
	})
}

// TestAcquireFault checks a panic where a Source is made, which fails one activation: the
// next one finds the Registry free.
func TestAcquireFault(t *testing.T) {
	h := newHarness(t)
	goroutinetest.Check(t, goroutinetest.Caught(func() {
		h.reg.Acquire(Key{Policy: testPolicy, Timeout: time.Hour}, func() Source {
			goroutinetest.Panic()
			return nil
		}, Holder{})
	}))
	goroutinetest.Within(t, "the next activation", func() {
		h.reg.Acquire(Key{Policy: testPolicy, Timeout: time.Hour}, func() Source { return newSource(fail()) }, Holder{}).Close()
	})
	if n := h.reg.Len(); n != 0 {
		t.Errorf("%d entries, want none", n)
	}
}
