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
	// heard, moved and reads are what the connection had counted at the last
	// Next.
	heard, moved, reads uint64
}

// NewBeat returns a Beat that sends ping over c every so often.
func NewBeat(c *Conn, clk clock.Clock, every time.Duration, ping []byte) *Beat {
	return &Beat{conn: c, clk: clk, every: every, ping: ping, timer: clk.NewTimer(every)}
}

// C fires when it is time for Next.
func (b *Beat) C() <-chan time.Time { return b.timer.C() }

// Stop ends the Beat.
func (b *Beat) Stop() { b.timer.Stop() }

// Pinged says that the client has just pinged the broker in another way, which
// serves as well: the next ping of the Beat is not due before its time.
func (b *Beat) Pinged() {
	now := b.clk.Now()
	b.pinged = true
	b.out.Store(&now)
	b.heard, b.moved, b.reads = b.conn.heard.Load(), b.conn.moved.Load(), b.conn.reads.Load()
	b.timer.Reset(b.every)
}

// Next sends the next ping, and reports whether it did, or ends the connection
// when nothing has come since the last one went out. A ping may wait behind large
// messages for as long as they get on. While the library itself does not read,
// since the client has as many messages as it may have, nobody can say that the
// broker is silent: the pings go on, which keep the connection at the broker.
func (b *Beat) Next() (pinged bool) {
	heard, moved, reads := b.conn.heard.Load(), b.conn.moved.Load(), b.conn.reads.Load()
	held := reads > 0 && (reads != b.reads || reads%2 == 0)
	out, pause := b.out.Load(), b.every
	switch {
	case b.pinged && out == nil:
		if moved == b.moved {
			b.conn.Fail(errDeaf)
			return false
		}
	case !b.pinged || heard != b.heard || held:
		pinged, b.pinged = true, true
		b.out.Store(nil)
		b.conn.Send(func() {
			now := b.clk.Now()
			b.out.Store(&now)
		}, b.ping)
	default:
		if pause = b.every - b.clk.Since(*out); pause <= 0 {
			b.conn.Fail(errSilent)
			return false
		}
	}
	b.heard, b.moved, b.reads = heard, moved, reads
	b.timer.Reset(pause)
	return pinged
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
