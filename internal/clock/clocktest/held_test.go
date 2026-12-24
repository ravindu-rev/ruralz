// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package clocktest

import (
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

var _ clock.Clock = (*Held)(nil)

// TestHeldPassesAfterAReading: time passes once, right after the n-th
// reading by Now or Since, which still shows the time before it; what is due
// meanwhile fires, and moving the clock is no reading.
func TestHeldPassesAfterAReading(t *testing.T) {
	for name, read := range map[string]func(*Held) time.Duration{
		"Now":   func(h *Held) time.Duration { return h.Now().Sub(epoch()) },
		"Since": func(h *Held) time.Duration { return h.Since(epoch()) },
	} {
		t.Run(name, func(t *testing.T) {
			h := &Held{Fake: New(epoch())}
			h.Hold(1, time.Hour)
			h.Hold(2, 10*time.Second)
			var fired []time.Duration
			h.AfterFunc(5*time.Second, func() { fired = append(fired, h.Fake.Since(epoch())) })
			h.Advance(time.Second)
			var got []time.Duration
			for range 4 {
				got = append(got, read(h))
			}
			if want := []time.Duration{time.Second, time.Second, 11 * time.Second, 11 * time.Second}; !slices.Equal(got, want) {
				t.Errorf("read %v, want %v", got, want)
			}
			if want := []time.Duration{5 * time.Second}; !slices.Equal(fired, want) {
				t.Errorf("the timer due meanwhile fired at %v, want %v", fired, want)
			}
		})
	}
}

// TestHeldTellsLateTimers: a timer armed with a duration from the reading is
// late by what passed, and one armed for the deadline is not.
func TestHeldTellsLateTimers(t *testing.T) {
	h := &Held{Fake: New(epoch())}
	deadline := epoch().Add(time.Second)
	h.Hold(1, time.Second)
	late := h.NewTimer(deadline.Sub(h.Now()))
	select {
	case <-h.NewTimerAt(deadline).C():
	default:
		t.Error("the timer due at the deadline did not fire once it passed")
	}
	select {
	case <-late.C():
		t.Error("the timer armed with a duration fired at the deadline")
	default:
	}
}
