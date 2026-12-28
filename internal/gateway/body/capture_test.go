// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
)

// The text of a model call is reserved from the budget of the Node.
var _ genai.Budget = (*Budget)(nil)

// captureBudget is a budget of 64 increments, of which captured text may hold
// four.
const (
	captureBudget = 64 * Increment
	captureLimit  = 4 * Increment
)

// TestCaptureSharesIncrements: many short texts take one increment together,
// and the gauge and the budget are at zero once the last of them is gone,
// whatever the order of their ends.
func TestCaptureSharesIncrements(t *testing.T) {
	g := &sumGauge{}
	b := NewBudget(captureBudget, g)
	const n = Increment / 10
	for i := range int64(25) {
		if err := b.ReserveCapture(n, 3); err != nil {
			t.Fatalf("text %d: %v", i, err)
		}
		if want := increments((i+1)*n) * Increment; b.GateUsed() != want || g.v.Load() != want {
			t.Fatalf("%d texts take %d bytes, gauge %d, want %d", i+1, b.GateUsed(), g.v.Load(), want)
		}
	}
	for i := range int64(25) {
		b.ReleaseCapture(n, 5)
		if want := increments((24-i)*n) * Increment; b.GateUsed() != want || g.v.Load() != want {
			t.Fatalf("%d texts take %d bytes, gauge %d, want %d", 24-i, b.GateUsed(), g.v.Load(), want)
		}
	}
	if b.StreamUsed() != 0 {
		t.Errorf("captured text takes %d bytes of the streams", b.StreamUsed())
	}
}

// TestCaptureLimits: captured text stops at a sixteenth of the budget and takes
// nothing that a gate or a stream could not have, and a refusal reserves
// nothing.
func TestCaptureLimits(t *testing.T) {
	for _, c := range []struct {
		name string
		// before prepares the budget.
		before func(t *testing.T, b *Budget)
		n      int64
		want   error
	}{
		{"all of the sixteenth", nil, captureLimit, nil},
		{"a byte more", nil, captureLimit + 1, ErrBudget},
		{"more than any budget", nil, math.MaxInt64, ErrBudget},
		{"what other texts have left", func(t *testing.T, b *Budget) {
			if err := b.ReserveCapture(captureLimit-10, 0); err != nil {
				t.Fatal(err)
			}
		}, 10, nil},
		{"more than other texts have left", func(t *testing.T, b *Budget) {
			if err := b.ReserveCapture(captureLimit-10, 0); err != nil {
				t.Fatal(err)
			}
		}, 11, ErrBudget},
		{"gates have the general budget", func(t *testing.T, b *Budget) {
			if !b.reserve(Gate, 48, 0) {
				t.Fatal("the gates do not fit")
			}
		}, 1, ErrBudget},
		{"streams have it", func(t *testing.T, b *Budget) {
			if err := b.ReserveStream(captureBudget, 0); err != nil {
				t.Fatal(err)
			}
		}, 1, ErrBudget},
		{"another process has half of it", func(_ *testing.T, b *Budget) {
			b.SetExternal(captureBudget / 2)
		}, captureLimit/2 + 1, ErrBudget},
		{"nothing", nil, 0, nil},
		{"less than nothing", nil, -5, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := NewBudget(captureBudget, nil)
			if c.before != nil {
				c.before(t, b)
			}
			used := b.Used()
			err := b.ReserveCapture(c.n, 0)
			if !errors.Is(err, c.want) || (err == nil) != (c.want == nil) {
				t.Fatalf("ReserveCapture(%d) = %v, want %v", c.n, err, c.want)
			}
			checkInvariants(t, b)
			if err != nil && b.Used() != used {
				t.Errorf("a refusal reserved %d bytes", b.Used()-used)
			}
			if err == nil {
				b.ReleaseCapture(c.n, 0)
				if b.Used() != used {
					t.Errorf("%d bytes are left of a text that is gone", b.Used()-used)
				}
			}
		})
	}
}

// TestCaptureAfterReload: a Hot Reload with a smaller budget keeps the texts
// that spans hold, refuses more, and takes their memory back as they end.
func TestCaptureAfterReload(t *testing.T) {
	b := NewBudget(captureBudget, nil)
	if err := b.ReserveCapture(captureLimit, 0); err != nil {
		t.Fatal(err)
	}
	b.SetTotal(captureBudget / 4)
	if err := b.ReserveCapture(1, 0); !errors.Is(err, ErrBudget) {
		t.Fatalf("ReserveCapture over the new limit = %v, want %v", err, ErrBudget)
	}
	b.ReleaseCapture(captureLimit-1, 0)
	if err := b.ReserveCapture(Increment/2, 0); err != nil {
		t.Fatalf("ReserveCapture within the new limit = %v", err)
	}
	b.ReleaseCapture(Increment/2+1, 0)
	if b.Used() != 0 {
		t.Errorf("%d bytes are left", b.Used())
	}
	// More than was reserved is a fault of the caller that takes nothing from
	// anybody else.
	b.ReleaseCapture(Increment, 0)
	if checkInvariants(t, b); b.Used() != 0 {
		t.Errorf("Used = %d after a release of nothing", b.Used())
	}
}

// TestCaptureConcurrent: texts that come and go at once stay within their share
// and leave nothing behind.
func TestCaptureConcurrent(t *testing.T) {
	g := &sumGauge{}
	b := NewBudget(captureBudget, g)
	var wg sync.WaitGroup
	for w := range emit.Stripe(16) {
		wg.Go(func() {
			r := &lcg{s: int64(w)*7919 + 47}
			var held []int64
			for range 2000 {
				if n := r.int64n(Increment/2) + 1; r.intn(2) == 0 && b.ReserveCapture(n, w) == nil {
					held = append(held, n)
				} else if len(held) > 0 {
					b.ReleaseCapture(held[0], w)
					held = held[1:]
				}
				if used := b.GateUsed(); used > captureLimit || used < 0 {
					t.Errorf("captured text holds %d bytes, limit %d", used, captureLimit)
					return
				}
			}
			for _, n := range held {
				b.ReleaseCapture(n, w)
			}
		})
	}
	wg.Wait()
	if checkInvariants(t, b); b.Used() != 0 || g.v.Load() != 0 {
		t.Errorf("Used %d, gauge %d after every release, want 0", b.Used(), g.v.Load())
	}
}
