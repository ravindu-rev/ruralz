// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Tests of panics on the goroutines of an Engine (docs/architecture/03-data-plane.md
// "Goroutines").

// wantFault waits until Run has ended, with the panic of the test.
func (h *harness) wantFault() {
	h.t.Helper()
	select {
	case <-h.ran:
	case <-time.After(10 * time.Second):
		h.t.Fatal("Run did not end")
	}
	goroutinetest.Check(h.t, h.fault)
	h.fault = nil
}

// brokenStatus panics when the health of the pools is told while breaks is set.
type brokenStatus struct {
	emit.NodeStatus
	breaks atomic.Bool
}

func (s *brokenStatus) SetDegraded(reason catalog.Reason, source string, on bool) {
	if reason == catalog.ReasonPluginPoolDegraded && s.breaks.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	s.NodeStatus.SetDegraded(reason, source, on)
}

// timeoutClock panics at the next limit of a call or of a start while breaks is set.
type timeoutClock struct {
	clock.Clock
	breaks atomic.Bool
}

func (c *timeoutClock) AfterFunc(d time.Duration, f func()) clock.Timer {
	if c.breaks.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return c.Clock.AfterFunc(d, f)
}

// TestRunFault checks a panic of each goroutine that Run answers for: Run ends with it,
// and the pools go on for the requests that a Drain waits for, and then close.
func TestRunFault(t *testing.T) {
	t.Run("a worker of the pool manager", func(t *testing.T) {
		status := &brokenStatus{}
		h := newHarnessWith(t, func(o *Options) { status.NodeStatus, o.Status = o.Status, status })
		f := h.one(headersPlugin(continueGuest()), buildOpts{})
		waitIdle(t, f.pool)
		f.pool.mu.Lock()
		f.pool.configFailed = true
		f.pool.mu.Unlock()
		status.breaks.Store(true)
		drainIdle(f.pool)
		h.wantFault()
		goroutinetest.Within(t, "the Close of the Filter", func() { _ = f.Close() })
	})
	t.Run("the health after a change of a fault breaker", func(t *testing.T) {
		status := &brokenStatus{}
		h := newHarnessWith(t, func(o *Options) { status.NodeStatus, o.Status = o.Status, status })
		f := h.one(headersPlugin(continueGuest()), buildOpts{})
		waitIdle(t, f.pool)
		status.breaks.Store(true)
		for range breakerMinCalls {
			f.pool.breaker.record(true, false)
		}
		h.wantFault()
		for _, d := range []time.Duration{breakerOpen, breakerWindow} {
			h.clk.Advance(d)
			f.pool.breaker.open()
		}
		goroutinetest.Within(t, "a request in flight", func() {
			if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
				t.Errorf("Handle = %+v, want Continue", r)
			}
			_ = f.Close()
		})
		h.waitNothingLeft()
	})
	t.Run("the timer of a filter", func(t *testing.T) {
		var clk *goroutinetest.Clock
		h := newHarnessWith(t, func(o *Options) {
			clk = goroutinetest.NewClock(o.Clock)
			o.Clock = clk
		})
		f := h.filter(filterPlugin(ticking(ht.NewFilter(newest, fnTick), 250)).instancesOf(1), buildOpts{})
		h.armed(250*time.Millisecond, 1)
		clk.BreakWait()
		h.clk.Advance(250 * time.Millisecond) // The timer of the tick after this one breaks.
		h.wantFault()
		goroutinetest.Within(t, "a request in flight", func() {
			pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
			_ = f.Close()
		})
		h.waitNothingLeft()
	})
	t.Run("the start of an instance of a filter", func(t *testing.T) {
		h := newHarnessWith(t, func(o *Options) {
			o.Logger = goroutinetest.Logger(o.Logger.Handler(), "plugin instantiation failed")
		})
		f := h.filter(routePlugin(steered(), 4), buildOpts{})
		steer(t, f, refuses)
		h.compute(f, 1)
		h.wantFault()
		goroutinetest.Within(t, "a request in flight", func() {
			pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
			_ = f.Close()
		})
	})
	t.Run("the function of a timer", func(t *testing.T) {
		const message = "activation waits for the instances of a plugin to start"
		h := newHarnessWith(t, func(o *Options) { o.Logger = goroutinetest.Logger(o.Logger.Handler(), message) })
		p := routePlugin(steered(), 4)
		f := h.filter(p, buildOpts{})
		steer(t, f, hangs)
		h.compute(f, 3)
		h.begin(f, 3, 2)
		p.config = map[string]any{"another": true}
		built := make(chan struct{})
		go func() {
			defer close(built)
			// It ends with the filter or without it, as the clock may pass the time to start.
			_, _ = h.buildFilter(p, buildOpts{previous: f})
		}()
		h.armed(waitLogged, 1)
		h.clk.Advance(waitLogged)
		h.wantFault()
		steer(t, f, works)
		h.clk.Advance(startTimeout)
		goroutinetest.Within(t, "the activation", func() { <-built })
	})
}

// TestStartFault checks a panic while an instance starts for the pool manager: that
// instance has not started, which is RZ-PLG-008, and the next one is another try.
func TestStartFault(t *testing.T) {
	failed := func(t *testing.T, h *harness, log *goroutinetest.Log) {
		t.Helper()
		eventually(t, "the pool counts as degraded", func() bool { return h.status.raised(catalog.ReasonPluginPoolDegraded) })
		h.wantFailures(map[string]int{CodeBackground: 1})
		log.Fault(t, "plugin instantiation failed", "policy=pol", "code="+CodeBackground)
	}
	healthy := func(t *testing.T, h *harness) {
		t.Helper()
		eventually(t, "the pool counts as healthy", func() bool { return !h.status.raised(catalog.ReasonPluginPoolDegraded) })
	}
	build := func(t *testing.T) (*harness, *timeoutClock, *goroutinetest.Log) {
		t.Helper()
		clk := &timeoutClock{}
		logger, log := goroutinetest.NewLog()
		return newHarnessWith(t, func(o *Options) { clk.Clock, o.Clock, o.Logger = o.Clock, clk, logger }), clk, log
	}
	t.Run("Plugin ABI v1", func(t *testing.T) {
		h, clk, log := build(t)
		f := h.one(headersPlugin(continueGuest()), buildOpts{})
		waitIdle(t, f.pool)
		clk.breaks.Store(true)
		drainIdle(f.pool)
		failed(t, h, log)
		if n := h.e.Reserved(); n != 0 {
			t.Errorf("%d bytes are reserved without an instance", n)
		}
		f.pool.wake()
		waitIdle(t, f.pool)
		healthy(t, h)
		if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
			t.Errorf("Handle = %+v, want Continue", r)
		}
		_ = f.Close()
		h.waitNothingLeft()
	})
	t.Run("the proxy-wasm ABI", func(t *testing.T) {
		h, clk, log := build(t)
		f := h.filter(routePlugin(steered(), 4), buildOpts{})
		clk.breaks.Store(true)
		h.compute(f, 1)
		failed(t, h, log)
		eventually(t, "the start is over", func() bool { return starting(f) == 0 })
		h.clk.Advance(startPause)
		h.compute(f, 1)
		eventually(t, "the pool has its instances", func() bool { return len(inService(f)) == 2 })
		healthy(t, h)
		_ = f.Close()
		h.waitNothingLeft()
	})
}

// TestCompileFault checks an artifact on which the compiler panics: it does not compile,
// the log has the panic, and the next Build compiles it.
func TestCompileFault(t *testing.T) {
	const message = "plugin compile panic recovered"
	p := headersPlugin(continueGuest())
	p.name, p.policy = "p", "pol"
	compile := func(ctx context.Context, rt wazero.Runtime, bin []byte) (wazero.CompiledModule, error) {
		return rt.CompileModule(ctx, bin)
	}
	t.Run("while the activation waits", func(t *testing.T) {
		var breaks atomic.Bool
		breaks.Store(true)
		logger, log := goroutinetest.NewLog()
		h := newHarnessWith(t, func(o *Options) {
			o.Logger, o.compileIn = logger, func(ctx context.Context, rt wazero.Runtime, bin []byte) (wazero.CompiledModule, error) {
				if breaks.CompareAndSwap(true, false) {
					goroutinetest.Panic()
				}
				return compile(ctx, rt, bin)
			}
		})
		b := h.bundleOf(p)
		_, err := h.build(b, p.policy, buildOpts{})
		wantCode(t, err, CodeCompile)
		if IsTransient(err) || !strings.Contains(err.Error(), "does not compile: panicked with a value of type string") || strings.Contains(err.Error(), goroutinetest.Place) {
			t.Errorf("Build = %v, want a failure of this artifact without the stack", err)
		}
		goroutinetest.NoValue(t, "the error of the Build", err.Error())
		log.Fault(t, message, "digest=sha256:")
		h.waitNothingLeft()
		f := h.mustBuild(b, p.policy, buildOpts{})
		if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
			t.Errorf("Handle after the next Build = %+v, want Continue", r)
		}
	})
	t.Run("after the activation has given it up", func(t *testing.T) {
		gate := make(compileGate)
		logger, log := goroutinetest.NewLog()
		var compiles atomic.Int32
		h := newHarnessWith(t, func(o *Options) {
			o.Logger, o.compileIn = logger, func(ctx context.Context, rt wazero.Runtime, bin []byte) (wazero.CompiledModule, error) {
				if compiles.Add(1) > 1 {
					return compile(ctx, rt, bin)
				}
				defer goroutinetest.Panic()
				return gate.compile(ctx, rt, bin)
			}
		})
		built := make(chan *Filter, 1)
		go func() { built <- h.mustBuild(h.bundleOf(p), p.policy, buildOpts{}) }()
		first := gate.giveUp(t, h.clk)
		f := <-built
		close(first.open)
		eventually(t, "the abandoned compile has ended", func() bool {
			h.e.mu.Lock()
			defer h.e.mu.Unlock()
			return h.e.abandoned == 0
		})
		log.Fault(t, message, "digest=sha256:")
		if slots := len(h.e.compile); slots != 0 {
			t.Errorf("%d compiles hold the slot, want none", slots)
		}
		_ = f.Close()
		h.waitNothingLeft()
	})
}

// faultySource panics in its first Fetch, once the test lets it go on.
type faultySource struct {
	Source
	calls       atomic.Int32
	begun, open chan struct{}
}

func (s *faultySource) Fetch(ctx context.Context, image string, digest revision.Digest) ([]byte, error) {
	if s.calls.Add(1) == 1 {
		close(s.begun)
		<-s.open
		goroutinetest.Panic()
	}
	return s.Source.Fetch(ctx, image, digest)
}

// TestLoadFault checks a panic while a Build loads an artifact for which another one
// waits: that one fails, as its Node has no artifact, and the next Build loads it anew.
func TestLoadFault(t *testing.T) {
	src := &faultySource{begun: make(chan struct{}), open: make(chan struct{})}
	h := newHarnessWith(t, func(o *Options) { src.Source, o.Source = o.Source, src })
	p := headersPlugin(continueGuest())
	p.name, p.policy = "p", "pol"
	b := h.bundleOf(p)
	fault, failed := make(chan *goroutine.Fault, 1), make(chan error, 1)
	go func() {
		fault <- goroutinetest.Caught(func() { _, _ = h.build(b, p.policy, buildOpts{}) })
	}()
	<-src.begun
	go func() {
		_, err := h.build(b, p.policy, buildOpts{})
		failed <- err
	}()
	eventually(t, "the second Build waits", func() bool {
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		for _, d := range h.e.digests {
			return d.refs == 2
		}
		return false
	})
	close(src.open)
	goroutinetest.Check(t, <-fault)
	err := <-failed
	wantCode(t, err, CodeArtifact)
	if !IsTransient(err) || !errors.Is(err, errLoadFault) {
		t.Errorf("the Build that waited = %v, want a transient failure for the fault", err)
	}
	h.waitNothingLeft()
	f := h.mustBuild(b, p.policy, buildOpts{})
	_ = f.Close()
	h.waitNothingLeft()
}

// TestCallFault checks a panic of the host in a call of a request, beside the guest: it is
// that of the request, and the pool has its instance and its slot for the next one.
func TestCallFault(t *testing.T) {
	t.Run("Plugin ABI v1", func(t *testing.T) {
		clk := &timeoutClock{}
		h := newHarnessWith(t, func(o *Options) { clk.Clock, o.Clock = o.Clock, clk })
		f := h.one(headersPlugin(continueGuest()), buildOpts{})
		if _, err := f.pool.warm(t.Context(), 2); err != nil { // No worker starts one during the call.
			t.Fatal(err)
		}
		clk.breaks.Store(true)
		goroutinetest.Check(t, goroutinetest.Caught(func() { handle(f, phase.OnRequestHeaders, exchange(nil)) }))
		p := f.pool
		p.mu.Lock()
		if p.busy != 0 || p.computing != 0 || p.total != 1 || len(p.compute) != cap(p.compute) {
			t.Errorf("%d busy and %d computing calls, %d instances and %d of %d slots are left", p.busy, p.computing, p.total, len(p.compute), cap(p.compute))
		}
		p.mu.Unlock()
		if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
			t.Errorf("the next Handle = %+v, want Continue", r)
		}
		_ = f.Close()
		h.waitNothingLeft()
	})
	t.Run("the proxy-wasm ABI", func(t *testing.T) {
		clk := &timeoutClock{}
		h := newHarnessWith(t, func(o *Options) { clk.Clock, o.Clock = o.Clock, clk })
		f := h.fullPool(ht.NewFilter(newest), 1)
		other, x := begun(t, f), posted(http.Header{}, "")
		slots := f.pool.pw.slots
		clk.breaks.Store(true)
		goroutinetest.Check(t, goroutinetest.Caught(func() { run(f, phase.OnRequestHeaders, x) }))
		refusedWith(t, f, phase.OnResponse, other, CodeTrap) // The instance had its context.
		eventually(t, "the pool has another instance", func() bool { return len(inService(f)) == 1 })
		f.pool.mu.Lock()
		if f.pool.busy != 0 || f.pool.computing != 0 || f.pool.pw.slots != slots {
			t.Errorf("%d busy and %d computing calls and %d of %d slots are left", f.pool.busy, f.pool.computing, f.pool.pw.slots, slots)
		}
		f.pool.mu.Unlock()
		pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
		_ = f.Close()
		h.waitNothingLeft()
	})
}
