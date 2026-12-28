// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// WriteWindow is how long one write of a stream or a session to its client
// may take (target; docs/architecture/03-data-plane.md "Bounded resources"):
// the Route deadline of a stream may be hours away, so a client that takes
// nothing for that long loses its stream instead.
const WriteWindow = 30 * time.Second

// writeGuard cuts off a write to the client that takes longer than its
// window. The connection's own write deadline cannot bound one write at a
// time: left armed between two writes it resets an HTTP/2 stream that has
// nothing to say, and arming and clearing it around each costs the
// connection's loop two messages for every event. So one timer watches the
// writes, armed once per window however many there are, and only a write that
// is too long moves the deadline, into the past. The zero value, like a guard
// that stopped, watches nothing. begin and end are safe for concurrent use.
type writeGuard struct {
	clk clock.Clock
	// cut fails the write in progress and every one after it. It runs under
	// mu.
	cut func()

	mu sync.Mutex
	// window is how long one write may take, 0 while the guard is off.
	window time.Duration
	// writes counts the writes in progress and since is when the one whose
	// turn it is began: on a connection a Server took over, another may wait
	// behind it.
	writes int
	since  time.Time
	// timer is made once and fires at at, which is zero while it is not
	// armed.
	timer clock.Timer
	at    time.Time
}

// start has the guard watch every write from now on.
func (g *writeGuard) start(window time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.window = window
}

// stop ends the guard: once it returned, cut runs no more.
func (g *writeGuard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.window == 0 {
		return
	}
	g.window, g.writes, g.since, g.at = 0, 0, time.Time{}, time.Time{}
	if g.timer != nil {
		g.timer.Stop()
	}
}

// begin marks the start of a write.
func (g *writeGuard) begin() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.window == 0 {
		return
	}
	if g.writes++; g.writes > 1 {
		return
	}
	g.since = g.clk.Now()
	if g.at.IsZero() {
		g.arm(g.since.Add(g.window))
	}
}

// end marks the end of a write begin marked.
func (g *writeGuard) end() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.writes == 0 {
		return
	}
	if g.writes--; g.writes > 0 {
		g.since = g.clk.Now()
	}
}

// arm has the timer fire at t.
func (g *writeGuard) arm(t time.Time) {
	g.at = t
	if g.timer == nil {
		g.timer = g.clk.AfterFuncAt(t, g.fire)
		return
	}
	g.timer.ResetAt(t)
}

// fire cuts off a write that began a window ago, and waits for the end of the
// window of one that began later. Without one it leaves the timer to the next
// begin.
func (g *writeGuard) fire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clk.Now()
	if g.at.IsZero() || now.Before(g.at) {
		// The guard stopped, or was armed again, as the timer fired.
		return
	}
	g.at = time.Time{}
	if g.writes == 0 {
		return
	}
	if due := g.since.Add(g.window); now.Before(due) {
		g.arm(due)
		return
	}
	g.cut()
}

// cutWrites fails the write to the client in progress and every later one: a
// writeGuard's cut. A connection the ending protocol already ended is left as
// it is.
func (st *state) cutWrites() {
	past := time.Unix(1, 0)
	st.rec.Mu.Lock()
	defer st.rec.Mu.Unlock()
	switch {
	case st.hijacked != nil:
		_ = st.hijacked.SetWriteDeadline(past)
	case st.rec.RC != nil && st.rec.Ended == snapshot.EndNone:
		_ = st.rec.RC.SetWriteDeadline(past)
	}
}

// guardedConn is a connection a Server took over, whose writes its request's
// guard watches.
type guardedConn struct {
	net.Conn
	guard *writeGuard
}

// NetConn returns the connection as net/http had it, for a Server that ends
// it below its TLS session.
func (c *guardedConn) NetConn() net.Conn { return c.Conn }

// Write implements net.Conn.
func (c *guardedConn) Write(p []byte) (int, error) {
	c.guard.begin()
	defer c.guard.end()
	return c.Conn.Write(p)
}
