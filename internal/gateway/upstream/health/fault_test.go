// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package health

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests for a panic on a goroutine of health checking: a probe that panics has failed,
// and any other panic goes on in Run, or to Config.Fault from the timer of the ejections
// (docs/architecture/03-data-plane.md "Goroutines").

// TestProbeFault: a probe that panics counts as a failed one of its Endpoint, gives its
// slot back, and has a record in the log. The Prober goes on.
func TestProbeFault(t *testing.T) {
	log, out := goroutinetest.NewLog()
	clk := clocktest.New(epoch())
	h := startProber(t, clk, ProberConfig{Rand: fixedSource(0), Log: log})
	tr := NewTracker(Config{Upstream: "orders", Clock: clk, Active: &ActivePolicy{Interval: 10 * time.Second, Timeout: time.Second, UnhealthyThreshold: 2, HealthyThreshold: 1}})
	if err := tr.SetEndpoints(ids(2)); err != nil {
		t.Fatal(err)
	}
	var broken atomic.Bool
	broken.Store(true)
	h.p.Attach(tr, func(_ context.Context, p Probe) (int, error) {
		if p.Endpoint == "ep-000" && broken.Load() {
			goroutinetest.Panic()
		}
		return 200, nil
	})
	h.settle(t)
	out.Fault(t, "health check panic recovered", "upstream=orders")
	if n, _ := tr.Healthy(clk.Now()); n != 2 {
		t.Errorf("%d Endpoints are healthy after one probe that panicked, want both", n)
	}
	h.advance(t, 11*time.Second, time.Second, true)
	if s := tr.Status(clk.Now()); s[0].Healthy || !s[1].Healthy {
		t.Errorf("after two probes that panicked the Endpoints are %+v, want the first one unhealthy", s)
	}
	broken.Store(false)
	h.advance(t, 11*time.Second, time.Second, true)
	if n, _ := tr.Healthy(clk.Now()); n != 2 || h.p.inUse.Load() != 0 {
		t.Errorf("%d Endpoints are healthy after a good probe, and %d slots are in use", n, h.p.inUse.Load())
	}
}

// TestProberRunFault: a panic beside the probe itself ends Run with it, once the probes in
// flight have ended, and the next Run probes again.
func TestProberRunFault(t *testing.T) {
	clk := clocktest.New(epoch())
	p := NewProber(ProberConfig{Clock: clk, Rand: fixedSource(0), Status: &fakeStatus{}})
	var faulty atomic.Bool
	// Both Endpoints have a probe in flight at one time.
	probes := &ActivePolicy{Interval: time.Second, Timeout: time.Second, UnhealthyThreshold: 1, HealthyThreshold: 1}
	tr := NewTracker(Config{Upstream: "orders", Clock: clk, Active: probes, OnHealthy: func(int, int) {
		if faulty.CompareAndSwap(true, false) {
			goroutinetest.Panic()
		}
	}})
	if err := tr.SetEndpoints(ids(2)); err != nil {
		t.Fatal(err)
	}
	waits, ended := make(chan struct{}), make(chan struct{})
	p.Attach(tr, func(ctx context.Context, pr Probe) (int, error) {
		if pr.Endpoint == "ep-001" {
			close(waits)
			<-ctx.Done()
			close(ended)
			return 0, ctx.Err()
		}
		<-waits
		return 500, nil
	})
	faulty.Store(true)
	goroutinetest.Check(t, goroutinetest.Caught(func() { p.Run(t.Context()) }))
	select {
	case <-ended:
	default:
		t.Error("Run ended before the probe in flight")
	}
	if n := p.inUse.Load(); n != 0 || clk.Pending() != 0 {
		t.Errorf("%d slots are in use and %d timers run", n, clk.Pending())
	}
	tr.RecordProbe("ep-000", true, clk.Now())
	if n, _ := tr.Healthy(clk.Now()); n != 2 {
		t.Errorf("%d Endpoints are healthy, want what was recorded last", n)
	}
	h := &proberHarness{p: p, clk: clk}
	p.Attach(tr, func(context.Context, Probe) (int, error) { return 200, nil })
	h.start(t)
	h.settle(t)
}

// TestExpiryFault: a panic on the goroutine of the timer that ends an ejection goes to
// Config.Fault.
func TestExpiryFault(t *testing.T) {
	var (
		faulty atomic.Bool
		heard  []goroutine.Fault
	)
	tr, clk, _, _ := newTracker(t, 2, func(c *Config) {
		c.Passive.ConsecutiveErrors = 1
		c.OnHealthy = func(int, int) {
			if faulty.CompareAndSwap(true, false) {
				goroutinetest.Panic()
			}
		}
		c.Fault = func(f goroutine.Fault) { heard = append(heard, f) }
	})
	fail(tr, clk, 0, CauseConnect)
	faulty.Store(true)
	clk.Advance(DefaultEjectionTime)
	if len(heard) != 1 {
		t.Fatalf("%d faults were heard, want 1", len(heard))
	}
	goroutinetest.Check(t, &heard[0])
	if n, _ := tr.Healthy(clk.Now()); n != 2 || ejectedCount(tr, clk.Now()) != 0 {
		t.Errorf("%d Endpoints are healthy after the ejection", n)
	}
}

// brokenGauge is a gauge that panics once, when it is set after breaks was.
type brokenGauge struct {
	gauge
	breaks atomic.Bool
}

func (g *brokenGauge) Set(v int64) {
	if g.breaks.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	g.gauge.Set(v)
}

// TestTrackerFreeAfterAFault: whatever changes the health of an Endpoint leaves the
// Tracker free for the others when it panics.
func TestTrackerFreeAfterAFault(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(tr *Tracker, clk *clocktest.Fake)
	}{
		{name: "a policy without probes", do: func(tr *Tracker, _ *clocktest.Fake) { tr.SetPolicy(PassivePolicy{}, nil, 0) }},
		{name: "other metrics", do: func(tr *Tracker, _ *clocktest.Fake) { tr.SetMetrics(tr.metrics.Load()) }},
		{name: "other Endpoints", do: func(tr *Tracker, _ *clocktest.Fake) { _ = tr.SetEndpoints(ids(3)) }},
		{name: "a probe", do: func(tr *Tracker, clk *clocktest.Fake) { tr.RecordProbe("ep-000", false, clk.Now()) }},
		{name: "an ejection", do: func(tr *Tracker, clk *clocktest.Fake) { fail(tr, clk, 1, CauseConnect) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &brokenGauge{}
			tr, clk, _, _ := newTracker(t, 2, func(c *Config) {
				c.Passive.ConsecutiveErrors = 1
				c.Active = &ActivePolicy{UnhealthyThreshold: 1}
				c.Metrics = &emit.UpstreamMetrics{HealthyEndpoints: g}
			})
			g.breaks.Store(true)
			goroutinetest.Check(t, goroutinetest.Caught(func() { tc.do(tr, clk) }))
			if !tr.mu.TryLock() {
				t.Fatal("the Tracker is locked after the panic")
			}
			tr.mu.Unlock()
			tc.do(tr, clk)
		})
	}
}
