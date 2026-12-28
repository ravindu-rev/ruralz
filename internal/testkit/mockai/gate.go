// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockai

import (
	"context"
	"fmt"
	"sync"
)

// Gate holds answers at a Position until the test opens it. No clock opens
// one: an answer waits at its gate until Open, or until its client leaves or
// the Server closes. NewGate makes one; several answers may wait at the same
// Gate.
type Gate struct {
	opened chan struct{}
	once   sync.Once

	mu     sync.Mutex
	held   int
	notify chan struct{} // nil until a waiter asks; closed on the next arrival
}

// NewGate returns a closed Gate.
func NewGate() *Gate { return &Gate{opened: make(chan struct{})} }

// Open lets every answer pass, those that wait and those that arrive later.
// A second Open does nothing.
func (g *Gate) Open() { g.once.Do(func() { close(g.opened) }) }

// arrive counts an answer that reached the gate.
func (g *Gate) arrive() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held++
	if g.notify != nil {
		close(g.notify)
		g.notify = nil
	}
}

// arrivals returns how many answers reached the gate and a channel closed at
// the next one.
func (g *Gate) arrivals() (int, <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.notify == nil {
		g.notify = make(chan struct{})
	}
	return g.held, g.notify
}

// Wait waits until n answers in total have reached the gate: everything
// those answers hold before their Position has then been written and
// flushed. It returns an error that wraps ctx's error when ctx ends first.
func (g *Gate) Wait(ctx context.Context, n int) error {
	for {
		held, more := g.arrivals()
		if held >= n {
			return nil
		}
		select {
		case <-more:
		case <-ctx.Done():
			return fmt.Errorf("mockai: waiting for %d answers at a gate (have %d): %w", n, held, ctx.Err())
		}
	}
}
