// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"maps"
	"math"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// want fails the test unless the Tracker reports exactly counts.
func want(t *testing.T, tr *Tracker, counts map[string]Counts) {
	t.Helper()
	if got := tr.Counts(); !maps.Equal(got, counts) {
		t.Errorf("Counts() = %+v, want %+v", got, counts)
	}
}

// TestObserve counts what each finished request adds.
func TestObserve(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		rejected bool
		want     Counts
	}{
		{name: "an answer", status: 200, want: Counts{Requests: 1}},
		{name: "an Upstream's 5xx", status: 503, want: Counts{Requests: 1, ServerErrors: 1}},
		{name: "a rejection", status: 429, rejected: true, want: Counts{Requests: 1, Rejections: 1}},
		{name: "a rejection with a 5xx", status: 500, rejected: true, want: Counts{Requests: 1, ServerErrors: 1, Rejections: 1}},
		{name: "a client that left before any answer", rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := New(1)
			h := tr.Handle("r1")
			tr.Activate(h)
			h.Observe(0, tc.status, tc.rejected)
			want(t, tr, map[string]Counts{"r1": tc.want})
		})
	}
}

// TestFileModeCountsNothing: a snapshot without a Handle, or one whose
// assignment names no Rollout, counts nothing and reports nothing.
func TestFileModeCountsNothing(t *testing.T) {
	var none *Handle
	none.Observe(0, 200, false)
	tr := New(0)
	h := tr.Handle("")
	tr.Activate(h)
	h.Observe(3, 200, false)
	want(t, tr, map[string]Counts{})
}

// TestTwoRollouts: a Tracker reports the Rollout it serves and the one
// before, and a request pinned to an older snapshot counts for its own
// Rollout.
func TestTwoRollouts(t *testing.T) {
	tr := New(2)
	one := tr.Handle("r1")
	want(t, tr, map[string]Counts{})
	tr.Activate(one)
	one.Observe(0, 200, false)
	one.Observe(1, 200, false)
	two := tr.Handle("r2")
	want(t, tr, map[string]Counts{"r1": {Requests: 2}})
	tr.Activate(two)
	one.Observe(0, 200, false)
	two.Observe(1, 502, false)
	want(t, tr, map[string]Counts{"r1": {Requests: 3}, "r2": {Requests: 1, ServerErrors: 1}})
	three := tr.Handle("r3")
	tr.Activate(three)
	want(t, tr, map[string]Counts{"r2": {Requests: 1, ServerErrors: 1}, "r3": {}})
	// A revert to the Rollout before goes on from its counts: they never
	// fall for one rolloutId.
	again := tr.Handle("r2")
	tr.Activate(again)
	again.Observe(0, 200, false)
	want(t, tr, map[string]Counts{"r2": {Requests: 2, ServerErrors: 1}, "r3": {}})
}

// TestAssign: another Rollout of the Revision the Node serves already
// starts its counts at zero on the same snapshot, and the same Rollout
// goes on.
func TestAssign(t *testing.T) {
	tr := New(1)
	h := tr.Handle("r1")
	tr.Activate(h)
	h.Observe(0, 200, false)
	tr.Assign(h, "r1")
	want(t, tr, map[string]Counts{"r1": {Requests: 1}})
	tr.Assign(h, "r2")
	h.Observe(0, 500, false)
	want(t, tr, map[string]Counts{"r1": {Requests: 1}, "r2": {Requests: 1, ServerErrors: 1}})
	tr.Assign(h, "")
	h.Observe(0, 200, false)
	want(t, tr, map[string]Counts{"r2": {Requests: 1, ServerErrors: 1}})
	tr.Assign(h, "")
	tr.Assign(h, "r3")
	h.Observe(0, 200, false)
	want(t, tr, map[string]Counts{"r2": {Requests: 1, ServerErrors: 1}, "r3": {Requests: 1}})
}

// TestObserveIsConcurrentAndAllocatesNothing: requests on every stripe
// lose no count, and counting allocates nothing.
func TestObserveIsConcurrentAndAllocatesNothing(t *testing.T) {
	const workers, each = 8, 1000
	tr := New(4)
	h := tr.Handle("r1")
	tr.Activate(h)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			for range each {
				h.Observe(emit.Stripe(i), 200, true) //nolint:gosec // G115: one of a few workers.
			}
		})
	}
	for range 100 {
		tr.Counts()
	}
	wg.Wait()
	want(t, tr, map[string]Counts{"r1": {Requests: workers * each, Rejections: workers * each}})
	if n := testing.AllocsPerRun(100, func() { h.Observe(math.MaxUint8, 503, true) }); n != 0 {
		t.Errorf("Observe allocates %v times", n)
	}
}
