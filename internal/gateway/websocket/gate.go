// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import "sync"

// gate counts the messages in hand of a session, those of both hops: a
// message is in hand from its first byte until its reader asks for the next, and
// one of the Node's own from Session.Enter until Leave.
// A session that has to go away shuts it, so what is in hand still gets where
// it goes and nothing follows
// (docs/architecture/03-data-plane.md "Why no in-flight request is dropped").
type gate struct {
	mu     sync.Mutex
	inHand int
	shut   bool
	// empty is closed once the gate is shut and nothing is in hand.
	empty chan struct{}
}

// newGate returns an open gate.
func newGate() *gate { return &gate{empty: make(chan struct{})} }

// enter takes a message in hand, and reports false once the gate is shut.
func (g *gate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.shut {
		return false
	}
	g.inHand++
	return true
}

// leave lets go of a message enter took.
func (g *gate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inHand--; g.shut && g.inHand == 0 {
		close(g.empty)
	}
}

// close shuts the gate, once, and returns the channel that is closed once
// nothing is in hand.
func (g *gate) close() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.shut {
		g.shut = true
		if g.inHand == 0 {
			close(g.empty)
		}
	}
	return g.empty
}
