// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// GoodbyeTimeout is how long a server has for the last message of a call that its
// owner ends behind it (docs/architecture/07-multi-protocol.md "The leg to a grpc
// Upstream").
const GoodbyeTimeout = 5 * time.Second

// Goodbye is the time that a server has to read the last message of a call and to end
// the call by itself ([Sender.Last]). grpc-go resets a call as soon as its owner lets go
// of it, and a server may drop what it has not read by then. So the connection holds that
// reset back until the goodbye is over: when the server has ended the call, when the
// connection is lost, or when the time is up or cut short, and then the reset goes out.
//
// The server counts the call among its streams until then, so the call keeps its place on
// the connection. grpc-go has forgotten it by then, and drops what still comes of it.
type Goodbye struct {
	c      *conn
	stream uint32
	timer  clock.Timer
	done   chan struct{}
	// wide is by how much the server's window is opened once grpc-go reads nothing of
	// the stream any more, so a server that is sending gets to the message as well.
	wide uint32

	// The mutex of the connection guards the rest. late is what the end of the time calls
	// as long as the message is not out.
	late func()
	// holds is set once the reset is held back, passed when it went out before that, and
	// reset when it came since.
	holds, passed, reset bool
	// ended is set once the end of the client's messages went out.
	ended bool
	// over is set at the end, and after is what waits for it.
	over  bool
	after []func()
}

// Done returns a channel that is closed once the goodbye is over.
func (g *Goodbye) Done() <-chan struct{} { return g.done }

// Cut ends the goodbye now: the server gets the reset. It waits for nothing.
func (g *Goodbye) Cut() { g.end(true) }

// expire ends the goodbye as its time is up.
func (g *Goodbye) expire() {
	defer goroutine.Catch(g.c.broke)
	g.c.mu.Lock()
	late := g.late
	g.c.mu.Unlock()
	g.Cut()
	if late != nil {
		late()
	}
}

// After has f run once the goodbye is over, which is at once when it is. f must not wait
// for anything: the goroutine that reads the connection may run it.
func (g *Goodbye) After(f func()) {
	g.c.mu.Lock()
	over := g.over
	if !over {
		g.after = append(g.after, f)
	}
	g.c.mu.Unlock()
	if over {
		f()
	}
}

// hold holds the reset back from here on, now that the message and the end of the
// client's messages are out. It reports whether there is anything to hold back: false
// when the reset went out already.
func (g *Goodbye) hold() bool {
	g.c.mu.Lock()
	defer g.c.mu.Unlock()
	g.holds, g.late = !g.passed, nil
	return g.holds
}

// end ends the goodbye, once. cut says that the server did not end the call itself.
func (g *Goodbye) end(cut bool) {
	c := g.c
	c.mu.Lock()
	if g.over {
		c.mu.Unlock()
		return
	}
	g.over = true
	delete(c.goodbyes, g.stream)
	c.parting.Add(-1)
	after := g.after
	g.after, g.late = nil, nil
	if cut && g.reset {
		c.queue(newReset(g.stream))
		// A server that takes nothing in keeps nobody waiting. A connection on which this was
		// the last call may close before the reset is out, and that tells the server as much.
		c.waits.Go(func() {
			defer goroutine.Catch(c.broke)
			c.flush()
		})
	}
	c.mu.Unlock()
	g.timer.Stop()
	for _, f := range after {
		f()
	}
	close(g.done)
}

// part begins the goodbye of the server of the call with a stream, before the last message
// goes out: the server may be quicker than whoever sends it. late and wide are as in
// Goodbye. It returns nil for a connection that is over.
func (c *conn) part(stream, wide uint32, clk clock.Clock, late func()) *Goodbye {
	g := &Goodbye{c: c, stream: stream, wide: wide, late: late, done: make(chan struct{})}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.shut {
		return nil
	}
	c.goodbyes[stream] = g
	c.parting.Add(1)
	g.timer = clk.AfterFunc(GoodbyeTimeout, g.expire)
	return g
}

// ended notes that the server is done with a stream: it reset the stream or sent the end
// of it.
func (c *conn) ended(stream uint32) {
	if c.parting.Load() == 0 {
		return
	}
	c.mu.Lock()
	g := c.goodbyes[stream]
	c.mu.Unlock()
	if g != nil {
		g.end(false)
	}
}

// lose ends every goodbye, since nothing comes from the server any more, and has none
// begin.
func (c *conn) lose() {
	c.mu.Lock()
	c.shut = true
	left := make([]*Goodbye, 0, len(c.goodbyes))
	for _, g := range c.goodbyes {
		left = append(left, g)
	}
	c.mu.Unlock()
	for _, g := range left {
		g.Cut()
	}
}

// holds reports whether the current frame of grpc-go is the reset of a call whose server
// has its goodbye. In its place go the end of the client's messages, unless that is out,
// which grpc-go drops with what else it has of a stream, and the room for whatever the
// server sends.
func (c *conn) holds() bool {
	kind, stream := c.out.head[3], c.out.stream()
	if !ends(kind, c.out.head[4]) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.goodbyes[stream]
	switch {
	case g == nil:
		return false
	case kind != typeReset:
		g.ended = true
		return false
	case !g.holds:
		g.passed = true
		return false
	}
	g.reset = true
	if !g.ended {
		g.ended = true
		c.queue(newEnd(stream))
	}
	if g.wide > 0 {
		c.queue(newWindowUpdate(stream, g.wide))
	}
	return true
}
