// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"testing"
)

// counted is a waker that counts its wake-ups.
type counted struct{ n int }

func (c *counted) wake() { c.n++ }

// TestGate: transfers are admitted in the order they asked while their
// number and size fit, and the ones that wait are woken as others leave.
func TestGate(t *testing.T) {
	g := newGate(2, 100)
	var w [5]counted
	a, b, c := g.enter(40, &w[0]), g.enter(40, &w[1]), g.enter(10, &w[2])
	if !a.admitted() || !b.admitted() || c.admitted() {
		t.Fatalf("two of two slots = %v %v %v", a.admitted(), b.admitted(), c.admitted())
	}
	if w[0].n+w[1].n != 0 {
		t.Error("a transfer admitted at once was woken")
	}
	a.leave()
	a.leave()
	if !c.admitted() || w[2].n != 1 {
		t.Errorf("after one left the next is admitted %v, woken %d times", c.admitted(), w[2].n)
	}
	b.leave()
	// The first in the queue goes first, though a later one would fit.
	d, e := g.enter(95, &w[3]), g.enter(1, &w[4])
	if d.admitted() || e.admitted() {
		t.Errorf("a transfer over the bytes = %v, the one behind it %v", d.admitted(), e.admitted())
	}
	d.leave()
	if !e.admitted() || w[4].n != 1 || w[3].n != 0 {
		t.Errorf("after the first gave up the next is admitted %v", e.admitted())
	}
	c.leave()
	e.leave()
	if g.n != 0 || g.used != 0 || len(g.queue) != 0 {
		t.Errorf("an empty gate holds %d, %d bytes, %d waiting", g.n, g.used, len(g.queue))
	}
}

// TestGateAdmitsALargeTransferAlone: a transfer larger than the gate's bytes
// is never refused: it waits until it is alone, and nothing joins it.
func TestGateAdmitsALargeTransferAlone(t *testing.T) {
	g := newGate(0, 100)
	small := g.enter(1, &counted{})
	large := g.enter(500, &counted{})
	next := g.enter(1, &counted{})
	if !small.admitted() || large.admitted() || next.admitted() {
		t.Fatal("a large transfer joined another")
	}
	small.leave()
	if !large.admitted() || next.admitted() {
		t.Fatalf("alone, a large transfer = %v, with company %v", large.admitted(), next.admitted())
	}
	large.leave()
	if !next.admitted() {
		t.Error("the large transfer keeps its place")
	}
}
