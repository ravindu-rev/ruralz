// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package admission

import (
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// PreRouting bounds the pre-routing responses written at once: RZ-RT-001,
// RZ-RT-002, RZ-RT-005, RZ-RT-006 and RZ-RT-017 run no Filter Chain, get a
// 5 s write deadline, and at most DefaultPreRouting of them are written
// concurrently; beyond it the handler aborts with http.ErrAbortHandler
// without writing, so a flood of rejections costs no more than its
// connections. PreRouting is safe for concurrent use.
type PreRouting struct {
	n     atomic.Int64
	limit int64
	clk   clock.Clock
}

// NewPreRouting returns a limiter admitting limit concurrent writes
// (DefaultPreRouting in ruralzd) that sets deadlines from clk.
func NewPreRouting(limit int64, clk clock.Clock) *PreRouting {
	return &PreRouting{limit: max(0, limit), clk: clk}
}

// TryAcquire takes one write slot with one atomic add, or returns false at
// the limit.
func (p *PreRouting) TryAcquire() bool {
	if p.n.Add(1) <= p.limit {
		return true
	}
	p.n.Add(-1)
	return false
}

// Release returns a slot taken by a successful TryAcquire.
func (p *PreRouting) Release() { p.n.Add(-1) }

// InUse returns the pre-routing writes in progress.
func (p *PreRouting) InUse() int64 { return max(0, p.n.Load()) }

// Conn is the client connection of a pre-routing response, as an
// http.ResponseController gives it.
type Conn interface {
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
	Flush() error
}

// Do writes one pre-routing response: it takes a slot, sets the write
// deadline to now plus PreRoutingWriteTimeout and the read deadline to now
// plus PreRoutingReadTimeout through c (a writer that does not support
// deadlines is written without them), calls write, flushes the response
// through c and releases the slot, even when write panics. The flush holds
// the slot until the client took the response or the deadline ended it:
// net/http buffers a small response and would otherwise send it only after
// the handler returns, so a client that never reads, such as an HTTP/2
// client with a zero stream window, blocked the handler outside the bound.
// On HTTP/1.1 the flush first reads the rest of a short request body, which
// a client may never send. At the limit Do calls
// panic(http.ErrAbortHandler) without calling write: net/http then aborts
// the response silently (the HTTP/1.1 connection closes, the HTTP/2 stream
// resets) and logs nothing.
func (p *PreRouting) Do(c Conn, write func()) {
	if !p.TryAcquire() {
		panic(http.ErrAbortHandler)
	}
	defer p.Release()
	if c != nil {
		// ErrNotSupported only: the response is still written.
		now := p.clk.Now()
		_ = c.SetWriteDeadline(now.Add(PreRoutingWriteTimeout))
		_ = c.SetReadDeadline(now.Add(PreRoutingReadTimeout))
	}
	write()
	if c != nil {
		// A failed flush, the deadline's or a closed connection's, leaves
		// nothing more to write; ErrNotSupported leaves the response to
		// net/http's own flush.
		_ = c.Flush()
	}
}
