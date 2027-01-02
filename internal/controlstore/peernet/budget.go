// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package peernet

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// PeerRate is the most bytes per second this process sends one peer over
// 8092, all classes together: 64 MiB/s (target)
// (docs/architecture/04-control-plane-and-gitops.md "Replica roles").
const PeerRate = 64 << 20

// budget is what may be sent to one peer: a token bucket holding up to one
// second of PeerRate. Every other class yields to Raft within it (ADR-0006
// "Content store"): a Raft write takes tokens whenever they are there, and
// any other write waits while a Raft write waits.
type budget struct {
	clk  clock.Clock
	rate float64

	mu          sync.Mutex
	tokens      float64
	last        time.Time
	raftWaiting int
	// wake is closed and replaced whenever a Raft writer stops waiting.
	wake chan struct{}
}

// newBudget returns a full bucket refilling at rate bytes per second.
func newBudget(clk clock.Clock, rate float64) *budget {
	return &budget{clk: clk, rate: rate, tokens: rate, last: clk.Now(), wake: make(chan struct{})}
}

// refill adds the tokens earned since the last call; b.mu is held.
func (b *budget) refill(now time.Time) {
	if d := now.Sub(b.last); d > 0 {
		b.tokens = min(b.rate, b.tokens+d.Seconds()*b.rate)
		b.last = now
	}
}

// wait blocks until n bytes may be sent, Raft writes first, or ctx ends.
// A write larger than the bucket waits for a full bucket and takes it
// all, going into debt, so it never waits forever.
func (b *budget) wait(ctx context.Context, n int, raftClass bool) error {
	if n <= 0 {
		return nil
	}
	// registered is set while this Raft write waits, and every other class
	// behind it.
	registered := false
	defer func() {
		if registered {
			b.mu.Lock()
			b.raftWaiting--
			close(b.wake)
			b.wake = make(chan struct{})
			b.mu.Unlock()
		}
	}()
	for {
		wait, wake, sent := b.take(float64(n), raftClass, registered)
		if sent {
			return nil
		}
		registered = raftClass
		if wake != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-wake:
			}
			continue
		}
		if err := b.clk.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// take takes the tokens of n bytes and returns true, or what the write waits for:
// the next wake-up, or a time. It counts a Raft write that waits unless it is
// registered already.
func (b *budget) take(n float64, raftClass, registered bool) (wait time.Duration, wake <-chan struct{}, sent bool) {
	need := min(n, b.rate)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(b.clk.Now())
	if (raftClass || b.raftWaiting == 0) && b.tokens >= need {
		b.tokens -= n
		return 0, nil, true
	}
	if raftClass && !registered {
		b.raftWaiting++
	}
	if !raftClass && b.raftWaiting > 0 {
		return 0, b.wake, false
	}
	wait = time.Duration((need - b.tokens) / b.rate * float64(time.Second))
	if wait <= 0 {
		wait = time.Millisecond
	}
	return wait, nil, false
}

// budgets holds one budget per peer server ID.
type budgets struct {
	clk  clock.Clock
	rate float64

	mu  sync.Mutex
	all map[controlstore.ServerID]*budget
}

// newBudgets returns the per-peer budgets.
func newBudgets(clk clock.Clock, rate float64) *budgets {
	return &budgets{clk: clk, rate: rate, all: map[controlstore.ServerID]*budget{}}
}

// of returns the budget of one peer.
func (bs *budgets) of(id controlstore.ServerID) *budget {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b := bs.all[id]
	if b == nil {
		b = newBudget(bs.clk, bs.rate)
		bs.all[id] = b
	}
	return b
}

// chunk is the size of one write that waits for the budget.
const chunk = 64 << 10

// budgetWriter sends through a peer's budget at the priority of content, so
// it yields to Raft.
type budgetWriter struct {
	ctx    context.Context
	w      io.Writer
	budget *budget
}

// Write sends p in chunks.
func (b *budgetWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), chunk)
		if err := b.budget.wait(b.ctx, n, false); err != nil {
			return written, err
		}
		m, err := b.w.Write(p[:n])
		written += m
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}
