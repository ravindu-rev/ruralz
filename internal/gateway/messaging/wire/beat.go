// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Silence is how often a broker is pinged, and how long it may say nothing at
// all after that before its connection is lost (target).
const Silence = 15 * time.Second

var (
	errSilent = errors.New("the broker says nothing any more")
	errDeaf   = errors.New("the broker reads nothing any more")
)

// Beat finds out that a broker is gone that closed no connection. Its owner
// calls Next each time that C fires.
type Beat struct {
	conn  *Conn
	clk   clock.Clock
	every time.Duration
	ping  []byte
	timer clock.Timer

	// pinged says that a ping was sent, and out is when the last one went out;
	// nil while it waits behind messages.
	pinged bool
	out    atomic.Pointer[time.Time]
	// heard and moved are what the connection had counted at the last Next.
	heard, moved uint64
}

// NewBeat returns a Beat that sends ping over c every so often.
func NewBeat(c *Conn, clk clock.Clock, every time.Duration, ping []byte) *Beat {
	return &Beat{conn: c, clk: clk, every: every, ping: ping, timer: clk.NewTimer(every)}
}

// C fires when it is time for Next.
func (b *Beat) C() <-chan time.Time { return b.timer.C() }

// Stop ends the Beat.
func (b *Beat) Stop() { b.timer.Stop() }

// Next sends the next ping, or ends the connection when nothing has come since
// the last one went out. A ping may wait behind large messages for as long as
// they get on.
func (b *Beat) Next() {
	heard, moved := b.conn.heard.Load(), b.conn.moved.Load()
	out, pause := b.out.Load(), b.every
	switch {
	case b.pinged && out == nil:
		if moved == b.moved {
			b.conn.Fail(errDeaf)
			return
		}
	case !b.pinged || heard != b.heard:
		b.pinged = true
		b.out.Store(nil)
		b.conn.Send(func() {
			now := b.clk.Now()
			b.out.Store(&now)
		}, b.ping)
	default:
		if pause = b.every - b.clk.Since(*out); pause <= 0 {
			b.conn.Fail(errSilent)
			return
		}
	}
	b.heard, b.moved = heard, moved
	b.timer.Reset(pause)
}

// Within returns a context that ends with cause once d has passed on clk, and
// the function that frees it.
func Within(ctx context.Context, clk clock.Clock, d time.Duration, cause error) (context.Context, func()) {
	bounded, cancel := context.WithCancelCause(ctx)
	t := clk.AfterFunc(d, func() { cancel(cause) })
	return bounded, func() {
		t.Stop()
		cancel(nil)
	}
}
