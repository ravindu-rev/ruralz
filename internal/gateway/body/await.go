// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"container/list"
	"context"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// waiter is one stream reservation waiting for bytes to free up. Budget's
// waitMu guards granted.
type waiter struct {
	k       int64
	stripe  emit.Stripe
	granted bool
	// ready is closed once the budget reserved k increments for the waiter.
	ready chan struct{}
}

// AwaitStream reserves least to most more bytes for an open stream whose
// next chunk needs them, from the stream share, then from free general
// budget, and returns what it reserved, a whole number of increments
// (docs/architecture/03-data-plane.md "Streaming"). While no stream waits it
// takes as much of most as is free. When that is less than least, it waits
// until least bytes are free or ctx ends, whose cause it then returns,
// reserving nothing; a least of 0 never waits. Waiting streams are served in
// the order they began to wait, so a small chunk never starves a large one.
// The caller returns what it got with ReleaseStream.
func (b *Budget) AwaitStream(ctx context.Context, least, most int64, s emit.Stripe) (int64, error) {
	k := increments(least)
	if b.waiting.Load() == 0 {
		if got := b.reserveUpTo(Stream, k, increments(most), s); got > 0 {
			return got * Increment, nil
		}
	}
	if k == 0 {
		return 0, nil
	}
	w := &waiter{k: k, stripe: s, ready: make(chan struct{})}
	b.waitMu.Lock()
	el := b.waiters.PushBack(w)
	// The count goes up before the first try, so a release that this try
	// missed sees the waiter and grants it.
	b.waiting.Add(1)
	b.grantLocked()
	b.waitMu.Unlock()
	select {
	case <-w.ready:
		return k * Increment, nil
	case <-ctx.Done():
	}
	b.waitMu.Lock()
	defer b.waitMu.Unlock()
	if w.granted {
		// The bytes came as ctx ended: they are reserved, and the caller
		// learns of ctx where it uses it next.
		return k * Increment, nil
	}
	b.drop(el)
	b.grantLocked()
	return 0, context.Cause(ctx)
}

// BesideStream is Beside for a buffer of a subscribed stream: it takes what is free,
// and never waits for bytes.
func (b *Budget) BesideStream(n int64, s emit.Stripe, move func()) { b.Beside(Stream, n, s, move) }

// Waiting returns the number of stream reservations waiting for bytes.
func (b *Budget) Waiting() int { return int(b.waiting.Load()) }

// wake grants waiting streams what a release or a new limit freed. The
// request path pays one atomic load when none waits.
func (b *Budget) wake() {
	if b.waiting.Load() == 0 {
		return
	}
	b.waitMu.Lock()
	defer b.waitMu.Unlock()
	b.grantLocked()
}

// grantLocked reserves for the waiters from the first on, until one does
// not fit.
func (b *Budget) grantLocked() {
	for {
		el := b.waiters.Front()
		if el == nil {
			return
		}
		w, _ := el.Value.(*waiter)
		if !b.reserve(Stream, w.k, w.stripe) {
			return
		}
		w.granted = true
		b.drop(el)
		close(w.ready)
	}
}

// drop takes a waiter off the queue.
func (b *Budget) drop(el *list.Element) {
	b.waiters.Remove(el)
	b.waiting.Add(-1)
}
