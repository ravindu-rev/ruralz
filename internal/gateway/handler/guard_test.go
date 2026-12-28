// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// guarded is a writeGuard with a window of 30 s and the times it cut a write,
// in seconds from the start.
type guarded struct {
	writeGuard
	clk  *clocktest.Fake
	cuts []int
}

func newGuarded() *guarded {
	g := &guarded{clk: clocktest.New(epoch())}
	g.writeGuard.clk = g.clk
	g.cut = func() { g.cuts = append(g.cuts, int(g.clk.Since(epoch())/time.Second)) }
	g.start(30 * time.Second)
	return g
}

// after moves the time by s seconds.
func (g *guarded) after(s int) { g.clk.Advance(time.Duration(s) * time.Second) }

// TestWriteGuard checks when a guard cuts writes off: once one of them took the
// whole window, counted from its own beginning, and never for the time between
// writes or for many short ones.
func TestWriteGuard(t *testing.T) {
	tests := []struct {
		name string
		run  func(g *guarded)
		cuts []int
	}{
		{"a write in time", func(g *guarded) { g.begin(); g.after(29); g.end(); g.after(60) }, nil},
		{"a write that is too long", func(g *guarded) { g.begin(); g.after(60) }, []int{30}},
		{"many writes within one window each", func(g *guarded) {
			for range 10 {
				g.begin()
				g.after(20)
				g.end()
			}
		}, nil},
		{"the last of many", func(g *guarded) {
			g.begin()
			g.after(20)
			g.end()
			g.after(5)
			g.begin() // at 25
			g.after(60)
		}, []int{55}},
		{"nothing to write for long", func(g *guarded) {
			g.begin()
			g.end()
			g.after(3600)
			g.begin()
			g.after(29)
			g.end()
		}, nil},
		// Another write waits behind the one in progress on a connection a
		// Server took over: its time begins when it is its turn.
		{"two at once", func(g *guarded) {
			g.begin()
			g.after(20)
			g.begin()
			g.after(5)
			g.end() // at 25
			g.after(29)
			g.end()
			g.after(60)
		}, nil},
		{"the second of two at once", func(g *guarded) {
			g.begin()
			g.begin()
			g.after(20)
			g.end()
			g.after(60)
		}, []int{50}},
		{"a write when the guard stops", func(g *guarded) { g.begin(); g.stop(); g.after(60); g.end() }, nil},
		{"a write behind its stop", func(g *guarded) { g.stop(); g.begin(); g.after(60); g.end() }, nil},
		{"a stop alone", func(g *guarded) { g.stop(); g.stop(); g.after(60) }, nil},
		{"after another start", func(g *guarded) {
			g.begin()
			g.after(10)
			g.stop()
			g.start(5 * time.Second)
			g.begin() // at 10
			g.after(60)
		}, []int{15}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGuarded()
			tt.run(g)
			g.after(3600)
			if len(g.cuts) != len(tt.cuts) || (len(tt.cuts) == 1 && g.cuts[0] != tt.cuts[0]) {
				t.Errorf("cut at %v, want %v", g.cuts, tt.cuts)
			}
			if n := g.clk.Pending(); n != 0 {
				t.Errorf("%d timers armed for a guard that has nothing to watch", n)
			}
		})
	}
}

// TestWriteGuardTimer checks what guarding a stream costs: one timer, made once
// for the pooled guard and armed once per window however many writes there are,
// and no allocation per write.
func TestWriteGuardTimer(t *testing.T) {
	g := newGuarded()
	for range 100 {
		g.begin()
		g.end()
	}
	if n := g.clk.Pending(); n != 1 {
		t.Errorf("%d timers armed after 100 writes in one window, want 1", n)
	}
	first := g.timer
	g.stop()
	g.start(time.Minute)
	g.begin()
	if g.timer != first || g.clk.Pending() != 1 {
		t.Errorf("the guard of the next stream made a timer of its own, or left one armed: %d", g.clk.Pending())
	}
	g.end()
	if n := testing.AllocsPerRun(100, func() { g.begin(); g.end() }); n != 0 {
		t.Errorf("a guarded write allocates %.0f times, want 0", n)
	}
}

// TestWriteGuardStaleTimer checks a timer that fired as its guard stopped, or as
// it was armed again: it cuts nothing off.
func TestWriteGuardStaleTimer(t *testing.T) {
	g := newGuarded()
	g.begin()
	g.stop()
	g.fire()
	g.start(30 * time.Second)
	g.begin()
	g.after(10)
	g.fire()
	if len(g.cuts) != 0 {
		t.Errorf("a stale timer cut at %v", g.cuts)
	}
	g.after(60)
	if len(g.cuts) != 1 || g.cuts[0] != 30 {
		t.Errorf("cut at %v, want at the end of the window", g.cuts)
	}
}
