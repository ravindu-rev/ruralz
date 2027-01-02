// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package peernet

import (
	"context"
	"crypto/tls"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// ioTimeout is how long this process waits on 8092 for another one that is
// silent, on which TCP alone gives up after minutes. A connection has this
// long to open, on both sides, and each of raft's calls and a status request
// to be over. What may take a living process longer ends once nothing was
// heard from it for as long.
const ioTimeout = controlstore.SilenceLimit

// Patient returns ctx with an end SilenceLimit from now, for what has to be
// over by then. The cause of that end is controlstore.ErrSilent.
func (n *Net) Patient(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := n.clk.AfterFunc(ioTimeout, func() { cancel(controlstore.ErrSilent) })
	return ctx, func() {
		timer.Stop()
		cancel(nil)
	}
}

// reason returns why something under ctx failed with err: the cause of the
// end of ctx, else err itself.
func reason(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// hangUp closes tc once ctx ends, unless the function it returns is called
// before. The peer hears no close_notify: writing one could wait for a peer
// that is silent.
func hangUp(ctx context.Context, tc *tls.Conn) (stop func() bool) {
	return context.AfterFunc(ctx, func() { _ = tc.NetConn().Close() })
}

// patientConn is a connection to another process that ends, with
// controlstore.ErrSilent, once a read or a write has waited for that process
// for ioTimeout, in which nothing else went through either. A deadline of the
// socket would run on real time whatever the clock of the Net says, so a
// timer closes the connection instead.
type patientConn struct {
	*tls.Conn
	n   *Net
	clk clock.Clock
	// beside, when set, returns when the peer was last heard from elsewhere,
	// which counts too.
	beside func() (time.Time, bool)
	// told, when set, is called for every read that returned something, and
	// a write that went through then tells nothing of the peer: what it sent
	// may have gone no further than this host.
	told func()

	mu sync.Mutex
	// moved is when something last went through, and silent is true once the
	// peer was given up on.
	moved  time.Time
	silent bool
}

// awaited returns tc as a connection that ends once the peer is silent on
// it.
func (n *Net) awaited(tc *tls.Conn) *patientConn { return &patientConn{Conn: tc, n: n, clk: n.clk} }

// awaitedBeside returns tc as a connection that ends once peer id is silent
// on it, on Raft and on the relay feed: a process may take longer than
// ioTimeout over a forwarded request or an object, and meanwhile what goes to
// and fro there tells the two that the other one lives.
func (n *Net) awaitedBeside(tc *tls.Conn, id controlstore.ServerID) *patientConn {
	c := n.awaited(tc)
	c.beside = func() (time.Time, bool) { return n.LastHeard(id) }
	return c
}

// feeding returns tc as the relay feed of peer id, on which each side says at
// least four times within ioTimeout that it lives. It ends once the peer said
// nothing for that long, however much was sent to it.
func (n *Net) feeding(tc *tls.Conn, id controlstore.ServerID) *patientConn {
	c := n.awaited(tc)
	c.told = func() { n.HeardFrom(id) }
	return c
}

// Read reads what arrives.
func (c *patientConn) Read(p []byte) (int, error) {
	n, err := c.await(c.Conn.Read, p, true)
	if n > 0 && c.told != nil {
		c.told()
	}
	return n, err
}

// Write sends p.
func (c *patientConn) Write(p []byte) (int, error) { return c.await(c.Conn.Write, p, c.told == nil) }

// await runs op, a read or a write of p, for as long as the peer is not
// silent. counts tells whether the bytes that go through show that it lives.
func (c *patientConn) await(op func([]byte) (int, error), p []byte, counts bool) (int, error) {
	stop := c.watch()
	n, err := op(p)
	if silent := stop(counts && n > 0); silent && err != nil {
		return n, controlstore.ErrSilent
	}
	return n, err
}

// watch closes the connection once the peer has been silent for ioTimeout
// from now on. The function it returns ends the watch: it is told whether the
// peer showed that it lives meanwhile, and tells whether the peer was given
// up on.
func (c *patientConn) watch() (stop func(moved bool) (silent bool)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var timer clock.Timer
	over := false
	timer = c.clk.AfterFunc(ioTimeout, func() {
		defer goroutine.Catch(func(f goroutine.Fault) {
			// Nothing times the wait any more.
			_ = c.NetConn().Close()
			c.n.faulted(c, f)
		})
		c.mu.Lock()
		defer c.mu.Unlock()
		if over {
			return
		}
		last := c.moved
		if c.beside != nil {
			if at, ok := c.beside(); ok && at.After(last) {
				last = at
			}
		}
		if left := ioTimeout - c.clk.Since(last); left > 0 {
			timer.Reset(left)
			return
		}
		c.silent = true
		_ = c.NetConn().Close()
	})
	return func(moved bool) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		over = true
		timer.Stop()
		if moved {
			c.moved = c.clk.Now()
		}
		return c.silent
	}
}
