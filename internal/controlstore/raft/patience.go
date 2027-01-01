// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"crypto/tls"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// ioTimeout is how long this replica waits on 8092 for another one that is
// silent, on which TCP alone gives up after minutes. A connection has this
// long to open, on both sides, and each of raft's calls and a status request
// to be over. What may take a living replica longer ends once nothing was
// heard from it for as long.
const ioTimeout = controlstore.SilenceLimit

// patient returns ctx with an end ioTimeout from now, for what has to be
// over by then.
func (t *transport) patient(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := t.rclk.AfterFunc(ioTimeout, func() { cancel(controlstore.ErrSilent) })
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

// patientConn is a connection to another replica that ends, with
// controlstore.ErrSilent,
// once a read or a write has waited for that replica for ioTimeout, in which
// nothing else went through either. A deadline of the socket would run on
// real time whatever the transport's clock says, so a timer closes the
// connection instead.
type patientConn struct {
	*tls.Conn
	t   *transport
	clk clock.Clock
	// heard, when set, returns when the replica was last heard from
	// elsewhere, which counts too.
	heard func() (time.Time, bool)

	mu sync.Mutex
	// moved is when a read or a write last went through, and silent is true
	// once the replica was given up on.
	moved  time.Time
	silent bool
}

// awaited returns tc as a connection that ends once the peer is silent on
// it.
func (t *transport) awaited(tc *tls.Conn) *patientConn {
	return &patientConn{Conn: tc, t: t, clk: t.rclk}
}

// awaitedOnRaft returns tc as a connection that ends once peer id is silent
// both on it and on Raft: a replica may take longer than ioTimeout over a
// forwarded request or an object, and meanwhile the leader's heartbeats and
// their answers tell the two that the other one lives.
func (t *transport) awaitedOnRaft(tc *tls.Conn, id controlstore.ServerID) *patientConn {
	c := t.awaited(tc)
	c.heard = func() (time.Time, bool) { return t.lastHeard(id) }
	return c
}

// Read reads what arrives.
func (c *patientConn) Read(p []byte) (int, error) { return c.await(c.Conn.Read, p) }

// Write sends p.
func (c *patientConn) Write(p []byte) (int, error) { return c.await(c.Conn.Write, p) }

// await runs op, a read or a write of p, for as long as the replica is not
// silent.
func (c *patientConn) await(op func([]byte) (int, error), p []byte) (int, error) {
	stop := c.watch()
	n, err := op(p)
	if silent := stop(n > 0); silent && err != nil {
		return n, controlstore.ErrSilent
	}
	return n, err
}

// watch closes the connection once the replica has been silent for
// ioTimeout from now on. The function it returns ends the watch: it is told
// whether bytes went through meanwhile, and tells whether the replica was
// given up on.
func (c *patientConn) watch() (stop func(moved bool) (silent bool)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var timer clock.Timer
	over := false
	timer = c.clk.AfterFunc(ioTimeout, func() {
		defer goroutine.Catch(func(f goroutine.Fault) {
			// Nothing times the wait any more.
			_ = c.NetConn().Close()
			c.t.faulted(c, f)
		})
		c.mu.Lock()
		defer c.mu.Unlock()
		if over {
			return
		}
		last := c.moved
		if c.heard != nil {
			if at, ok := c.heard(); ok && at.After(last) {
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
