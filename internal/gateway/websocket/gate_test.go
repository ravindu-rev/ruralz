// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import "testing"

// TestGate checks when nothing is in hand any more: once every message taken
// before the gate shut is let go of, and nothing is taken after.
func TestGate(t *testing.T) {
	isEmpty := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	g := newGate()
	for range 2 {
		if !g.enter() {
			t.Fatal("an open gate takes no message")
		}
	}
	g.leave()
	g.leave()
	if !g.enter() {
		t.Fatal("a gate that was empty takes no message")
	}
	empty := g.close()
	if isEmpty(empty) {
		t.Error("the gate is empty with a message in hand")
	}
	if g.enter() {
		t.Error("a shut gate took a message")
	}
	g.leave()
	if !isEmpty(empty) || !isEmpty(g.close()) {
		t.Error("the gate is not empty with nothing in hand")
	}
	idle := newGate()
	for range 2 {
		if !isEmpty(idle.close()) {
			t.Error("a gate shut with nothing in hand is not empty")
		}
	}
}
