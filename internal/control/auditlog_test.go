// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
)

// TestPeriodicKeepsUpWithTheClock: the interval of the leader's periodic
// audit work counts from the start of a run, so what passes while one works
// brings the next that much sooner.
func TestPeriodicKeepsUpWithTheClock(t *testing.T) {
	clk := clocktest.New(testStart)
	r := &replica{clk: clk}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() {
		cancel()
		<-done
	}()
	runs := make(chan time.Duration, 8)
	go func() {
		defer close(done)
		r.periodic(ctx, time.Minute, func(context.Context) {
			runs <- clk.Since(testStart)
			if len(runs) == 1 {
				clk.Advance(time.Minute)
			}
		})
	}()
	bounded, stop := context.WithTimeout(t.Context(), waitBound)
	defer stop()
	for _, due := range []time.Duration{time.Minute, 3 * time.Minute} {
		if err := clk.BlockUntilDue(bounded, testStart.Add(due)); err != nil {
			t.Fatalf("no run is due at %v: %v", due, err)
		}
		if due == time.Minute {
			clk.Advance(due)
		}
	}
	var got []time.Duration
	for len(runs) > 0 {
		got = append(got, <-runs)
	}
	if want := []time.Duration{time.Minute, 2 * time.Minute}; !slices.Equal(got, want) {
		t.Errorf("ran at %v, want %v", got, want)
	}
}
