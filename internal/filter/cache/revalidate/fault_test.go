// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package revalidate

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests of panics on the goroutines of a Revalidator (docs/architecture/03-data-plane.md
// "Goroutines").

// brokenEntry is a stale entry that panics where the worker asks for its saved request.
type brokenEntry struct{ *testEntry }

func (brokenEntry) Request(context.Context) (*http.Request, error) {
	goroutinetest.Panic()
	return nil, nil
}

// brokenSource panics at the draw of a lease token.
type brokenSource struct{}

func (brokenSource) Uint64() uint64 {
	goroutinetest.Panic()
	return 0
}

// TestJobFault checks a job that panics, on each part of its way: the revalidation has
// failed and the stale entry is kept, the log has the stack, the partition stays held as
// after any attempt, and the worker takes the next job.
func TestJobFault(t *testing.T) {
	for _, tc := range []struct {
		name string
		// breaks has the part of h or of the job panic.
		breaks func(h *harness, j *Job)
	}{
		{"as it draws the lease's token", func(h *harness, _ *Job) { h.rv.rnd = brokenSource{} }},
		{"as it takes the lease", func(h *harness, _ *Job) {
			h.store.setIntercept(func(*statestore.Write) bool { goroutinetest.Panic(); return false })
		}},
		{"as it reads the saved request", func(_ *harness, j *Job) { j.Entry = brokenEntry{entry(staleHeader())} }},
		{"in the replay", func(h *harness, _ *Job) {
			h.rp.setReply(func(context.Context, *http.Request) (*http.Response, error) {
				goroutinetest.Panic()
				return nil, nil
			})
		}},
		{"as it writes the refreshed entry", func(h *harness, _ *Job) {
			h.store.setIntercept(func(w *statestore.Write) bool {
				if w.Lease.Mode == refresh {
					goroutinetest.Panic()
				}
				return false
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			log, logged := goroutinetest.NewLog()
			h.rv.log = log
			k, next := testKey(1), testKey(2)
			h.seed(k)
			h.seed(next)
			h.reply304(nil)
			results, counted := routeMetrics()
			j := h.job(k, entry(staleHeader()))
			j.Metrics = results
			working, rnd := h.rp.reply, h.rv.rnd
			tc.breaks(h, &j)
			h.run()
			if !h.rv.Enqueue(j) {
				t.Fatal("the job was refused")
			}
			if o := h.next(); o != OutcomeKept {
				t.Errorf("outcome %v, want kept", o)
			}
			wantEntry(h, k, "stale")
			logged.Fault(t, "cache revalidation panic recovered; entry kept", "upstream="+testUpstream)
			if got := counts(counted); got[emit.RevalidationKept] != 1 {
				t.Errorf("results %v, want one kept", got)
			}
			if !h.rv.Pending(k) {
				t.Error("the partition is free right after the attempt")
			}

			h.shutdown()
			h.rv.rnd = rnd
			h.rp.setReply(working)
			h.store.setIntercept(nil)
			h.run()
			waitRunning(t, h.rv)
			h.enqueue(next, entry(staleHeader()))
			if o := h.next(); o != OutcomeRefreshed {
				t.Errorf("the next job's outcome %v, want refreshed", o)
			}
		})
	}
}

// brokenStatus panics when a degraded state is told.
type brokenStatus struct{ emit.NodeStatus }

func (brokenStatus) SetDegraded(catalog.Reason, string, bool) { goroutinetest.Panic() }

// brokenCounter panics at every Add.
type brokenCounter struct{}

func (brokenCounter) Add(emit.Stripe, uint64) { goroutinetest.Panic() }

// TestRunFault checks a panic in what the jobs share: it goes on in Run once the replay in
// flight has ended, and the Revalidator refuses the jobs of the requests that the Node still
// serves, without a lock held.
func TestRunFault(t *testing.T) {
	for _, tc := range []struct {
		name string
		// fault has the Revalidator panic.
		fault func(h *harness)
	}{
		{
			"where a worker counts the outcome", func(h *harness) {
				j := h.job(testKey(2), entry(staleHeader()))
				j.Metrics = &emit.RouteMetrics{}
				for i := range j.Metrics.Revalidations {
					j.Metrics.Revalidations[i] = brokenCounter{}
				}
				h.takeLease(j.Key)
				h.rv.Enqueue(j)
			},
		},
		{
			"as it tells that the saturation ended", func(h *harness) {
				h.rv.mu.Lock()
				h.rv.status, h.rv.saturated = brokenStatus{}, true
				h.rv.mu.Unlock()
				h.clk.Advance(SaturatedCheck)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			var ended atomic.Bool
			h.rp.setReply(func(ctx context.Context, _ *http.Request) (*http.Response, error) {
				<-ctx.Done()
				ended.Store(true)
				return nil, ctx.Err()
			})
			run := goroutinetest.Run(t, "Run", func() { _ = h.rv.Run(t.Context()) })
			waitRunning(t, h.rv)
			h.enqueue(testKey(1), entry(staleHeader()))
			h.awaitReplay()
			tc.fault(h)
			goroutinetest.Check(t, run())
			if !ended.Load() {
				t.Error("Run ended before the replay in flight")
			}
			goroutinetest.Within(t, "a request", func() {
				if h.rv.Enqueue(h.job(testKey(3), entry(staleHeader()))) {
					t.Error("a job was accepted after Run")
				}
			})
		})
	}
}
