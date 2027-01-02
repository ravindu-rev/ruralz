// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// limits are the bounds of a Webhook, which its tests make small.
type limits struct {
	body, objects, text, conversions, connections int
	wait                                          time.Duration
}

// budget bounds the bytes of text that all requests hold at a time.
type budget struct {
	mu   sync.Mutex
	left int
}

// take takes n bytes, or none when fewer are left.
func (b *budget) take(n int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.left {
		return false
	}
	b.left -= n
	return true
}

func (b *budget) give(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.left += n
}

// hold is what one request holds of a budget.
type hold struct {
	b *budget
	n int
}

// grow returns text with room for n bytes more, or false when the budget has
// not as many left. It makes room for more than that, up to limit bytes in
// all, so that a text that grows is copied a few times only. The first
// FirstText bytes of a text take nothing of the budget: a request for single
// objects is served while others with long lists hold all of it.
func (h *hold) grow(text []byte, n, limit int) ([]byte, bool) {
	need := len(text) + n
	if need <= cap(text) {
		return text, true
	}
	size := max(need, min(max(2*cap(text), FirstText), limit))
	take := size - max(cap(text), FirstText)
	if take > 0 {
		if !h.b.take(take) {
			return text, false
		}
		h.n += take
	}
	out := make([]byte, len(text), size)
	copy(out, text)
	return out, true
}

// release gives back what the request holds.
func (h *hold) release() {
	h.b.give(h.n)
	h.n = 0
}

// limited bounds the connections of a listener: Accept waits for one to
// close, and the kernel queues those who connect meanwhile.
type limited struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
}

func limit(ln net.Listener, n int) net.Listener {
	return &limited{Listener: ln, slots: make(chan struct{}, n), done: make(chan struct{})}
}

// Accept implements net.Listener.
func (l *limited) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	conn, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitedConn{Conn: conn, free: func() { <-l.slots }}, nil
}

// Close implements net.Listener; it ends an Accept that waits.
func (l *limited) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

// limitedConn gives its place back once, on the first Close.
type limitedConn struct {
	net.Conn
	once sync.Once
	free func()
}

// Close implements net.Conn.
func (c *limitedConn) Close() error {
	defer c.once.Do(c.free)
	return c.Conn.Close()
}

// failures tells the log of requests that failed: the first one at once, and
// then one record in LogInterval at most, with how many there were since the
// last one.
type failures struct {
	clk clock.Clock
	log *slog.Logger

	mu    sync.Mutex
	next  time.Time
	count int
}

// add counts a failure for a reason, of an object or of none.
func (f *failures) add(ctx context.Context, reason, object string) {
	count := f.due()
	if count == 0 {
		return
	}
	attrs := []slog.Attr{slog.Int(catalog.KeyCount, count), slog.String(catalog.KeyReason, reason)}
	if object != "" {
		attrs = append(attrs, slog.String(catalog.KeyReference, object))
	}
	f.log.LogAttrs(ctx, slog.LevelWarn, "requests of the Kubernetes API server were not converted", attrs...)
}

// due counts a failure and returns how many the log is to tell of, 0 while it is
// too early for another record.
func (f *failures) due() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.clk.Now()
	f.count++
	if now.Before(f.next) {
		return 0
	}
	count := f.count
	f.count, f.next = 0, now.Add(LogInterval)
	return count
}
