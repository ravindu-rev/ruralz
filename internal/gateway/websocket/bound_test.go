// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// TestBound checks when the write bound tells: a write that stays blocked for
// the whole window, however the ones before it went, and once.
func TestBound(t *testing.T) {
	const window = 30 * time.Second
	type step func(b *bound, clk *clocktest.Fake)
	begin := func(b *bound, _ *clocktest.Fake) { b.begin() }
	end := func(b *bound, _ *clocktest.Fake) { b.end() }
	stop := func(b *bound, _ *clocktest.Fake) { b.stop() }
	wait := func(d time.Duration) step { return func(_ *bound, clk *clocktest.Fake) { clk.Advance(d) } }
	for _, tt := range []struct {
		name  string
		steps []step
		told  int
	}{
		{"a write that ends in time", []step{begin, wait(window - 1), end, wait(time.Hour)}, 0},
		{"a write blocked for the window", []step{begin, wait(window)}, 1},
		{"it tells once", []step{begin, wait(window), end, begin, wait(window), wait(time.Hour)}, 1},
		{"no write", []step{wait(time.Hour)}, 0},
		{"each write has a window of its own", []step{begin, wait(20 * time.Second), end, begin, wait(20 * time.Second), end, begin, wait(20 * time.Second), end}, 0},
		{"the window of a write that began inside one", []step{begin, wait(20 * time.Second), end, begin, wait(window - 1)}, 0},
		{"the end of that window", []step{begin, wait(20 * time.Second), end, begin, wait(window)}, 1},
		{"a write after a pause", []step{begin, end, wait(time.Hour), begin, wait(window - 1), end}, 0},
		{"a write blocked after a pause", []step{begin, end, wait(time.Hour), begin, wait(window)}, 1},
		{"a bound that stopped", []step{begin, stop, wait(time.Hour)}, 0},
		{"a write after the bound stopped", []step{stop, begin, wait(time.Hour)}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk, told := clocktest.New(epoch()), 0
			b := &bound{clk: clk, window: window, stalled: func() { told++ }}
			for _, s := range tt.steps {
				s(b, clk)
			}
			if told != tt.told {
				t.Errorf("told %d times, want %d", told, tt.told)
			}
			b.stop()
			if n := clk.Pending(); n != 0 {
				t.Errorf("%d timers left behind", n)
			}
		})
	}
}

// TestBoundArmsOneTimer checks that the bound costs one timer a window, however
// many writes there are.
func TestBoundArmsOneTimer(t *testing.T) {
	clk := clocktest.New(epoch())
	b := &bound{clk: clk, window: time.Second, stalled: func() {}}
	for range 1000 {
		b.begin()
		b.end()
	}
	if n := clk.Pending(); n != 1 {
		t.Errorf("%d timers armed, want 1", n)
	}
	allocs := testing.AllocsPerRun(1000, func() {
		b.begin()
		b.end()
	})
	if allocs != 0 {
		t.Errorf("a write makes %v allocations for its bound", allocs)
	}
}
