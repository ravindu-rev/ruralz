// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package jwks

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
)

// Tests of panics on the goroutines of a Manager (docs/architecture/03-data-plane.md
// "Goroutines").

// transport answers the fetches of a Manager.
type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestFetchFault checks a panic while a key set is fetched: that fetch has failed, each time
// with the stack in the log, and a later one brings the keys.
func TestFetchFault(t *testing.T) {
	h := newHarness(t, mockidp.Config{})
	log, logged := goroutinetest.NewLog()
	h.m.log = log
	const msg = "jwks fetch panic recovered"
	var fetches atomic.Int64
	next := h.m.client.Transport
	h.m.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if fetches.Add(1) <= 2 {
			goroutinetest.Panic()
		}
		return next.RoundTrip(r)
	})
	h.run(h.m)
	hd := h.acquire(h.src)
	if hd.Keys() != nil || !h.status.stale(holder(h.src)) {
		t.Fatalf("keys %v, jwks_stale %t after a fetch that panicked; want none, and jwks_stale", hd.Keys(), h.status.stale(holder(h.src)))
	}
	logged.Fault(t, msg, "component=jwks", h.src.Issuer)
	h.waitTimer()
	h.clk.Advance(RetryInterval)
	waitFor(t, "the record of the second panic", func() bool { return len(logged.Records(msg)) == 2 })
	h.waitTimer()
	h.clk.Advance(RetryInterval)
	waitFor(t, "the keys of the third fetch", func() bool { return hd.Keys() != nil })
	waitFor(t, "the end of jwks_stale", func() bool { return !h.status.stale(holder(h.src)) })
	if n := len(logged.Records(msg)); n != 2 {
		t.Errorf("%d records of panics, want 2; the log is\n%s", n, logged)
	}
}

// brokenStatus panics when a degraded state is raised.
type brokenStatus struct{ emit.NodeStatus }

func (brokenStatus) SetDegraded(catalog.Reason, string, bool) { goroutinetest.Panic() }

// TestRunFault checks a panic where the Manager works under its lock on what every issuer
// shares: Run ends with it, after the fetches in flight, and the filters that release their
// key sets while the Node drains find the lock free.
func TestRunFault(t *testing.T) {
	slow, fast := Source{Issuer: "slow", URL: "https://slow.example"}, Source{Issuer: "fast", URL: "https://fast.example"}
	for _, tc := range []struct {
		name string
		// fault has the Manager panic, which has a fetch of slow in flight.
		fault func(m *Manager, clk *goroutinetest.Clock)
	}{
		{"as it looks for the fetches that are due", func(m *Manager, clk *goroutinetest.Clock) {
			clk.Break()
			m.signal()
		}},
		{"where it records the outcome of a fetch", func(m *Manager, _ *goroutinetest.Clock) { m.Acquire([]Source{fast}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, mockidp.Config{})
			clk := goroutinetest.NewClock(h.clk)
			h.m.clock, h.m.status = clk, brokenStatus{h.status}
			var begun, ended atomic.Bool
			h.m.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == slow.URL {
					begun.Store(true)
					<-r.Context().Done()
					ended.Store(true)
					return nil, r.Context().Err()
				}
				return nil, context.DeadlineExceeded
			})
			hd := h.m.Acquire([]Source{slow})[0]
			run := goroutinetest.Run(t, "Run", func() { _ = h.m.Run(t.Context()) })
			waitFor(t, "a fetch in flight", begun.Load)
			tc.fault(h.m, clk)
			goroutinetest.Check(t, run())
			if !ended.Load() {
				t.Error("Run ended before the fetch in flight")
			}
			goroutinetest.Within(t, "the Close of a Filter", hd.Release)
			if h.m.running.Load() {
				t.Error("the Manager still counts as running")
			}
		})
	}
}
