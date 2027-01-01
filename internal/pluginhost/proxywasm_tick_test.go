// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// onTick is the callback of the timer.
const onTick = "proxy_on_tick"

// ticking gives g a timer with a period of ms milliseconds from its start on, whose
// callback has the body act. g imports the function for that.
func ticking(g *ht.Filter, ms int, act ...[]byte) *ht.Filter {
	g.On("proxy_on_configure", nil, g.Drop(fnTick, ms), ht.I32Const(1))
	g.On(onTick, nil, act...)
	return g
}

// ticks returns how many times the host has called proxy_on_tick of pi, which has no
// call in progress.
func ticks(pi *pwInstance) (n int) {
	for _, call := range ht.Trace(newest, pi.mem()) {
		if strings.HasPrefix(call, onTick) {
			n++
		}
	}
	return n
}

// tick lets the time go on to the next ticks, d from now, and returns when those have
// ended, after which n timers have the period.
func (h *harness) tick(d, period time.Duration, n int) {
	h.t.Helper()
	h.armed(d, n)
	h.clk.Advance(d)
	h.armed(period, n)
}

// TestFilterTicks: proxy_on_tick runs for the root context one period after the filter
// has set the timer, and one period after the end of each call again; a period below
// 100 ms is 100 ms. Every instance has a timer of its own.
func TestFilterTicks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ms     int
		period time.Duration
	}{
		{"a period", 250, 250 * time.Millisecond},
		{"the shortest one", 100, tickMinimum},
		{"a shorter one", 1, tickMinimum},
		{"the longest one", -1, (1<<32 - 1) * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.fullPool(ticking(ht.NewFilter(newest, fnTick), tc.ms), 2)
			for n := range 3 {
				h.armed(tc.period, 2)
				h.clk.Advance(tc.period - 1)
				for _, pi := range inService(f) {
					if got := ticks(pi); got != n {
						t.Errorf("instance %d has had %d ticks shortly before the end of period %d, want %d", pi.number, got, n+1, n)
					}
				}
				h.tick(1, tc.period, 2)
				for _, pi := range inService(f) {
					if got := ticks(pi); got != n+1 {
						t.Errorf("instance %d has had %d ticks after %d periods", pi.number, got, n+1)
					}
				}
			}
			h.wantFailures(map[string]int{})
		})
	}
}

// TestFilterTickPeriodChanges: any callback may set the timer: another period begins
// then, the same one leaves the timer as it is, 0 stops it, and it can start again.
func TestFilterTickPeriodChanges(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, fnTick)
	period := g.Cell()
	g.On(onHeaders, nil, g.Drop(fnTick, ht.Code(ht.Addr(uint32(period)), ht.I32Load(0))), ht.I32Const(0))
	f := h.fullPool(g, 1)
	pi := sole(t, f)
	set := func(ms uint32) {
		t.Helper()
		pi.inst.mod.Memory().WriteUint32Le(uint32(period), ms)
		begun(t, f)
	}
	timers := func(n int) {
		t.Helper()
		if err := h.clk.BlockUntil(t.Context(), n); err != nil {
			t.Fatal(err)
		}
	}
	timers(0)
	set(200)
	h.armed(200*time.Millisecond, 1)
	h.clk.Advance(50 * time.Millisecond)
	set(200)
	h.tick(150*time.Millisecond, 200*time.Millisecond, 1)
	h.clk.Advance(50 * time.Millisecond)
	set(500)
	h.tick(500*time.Millisecond, 500*time.Millisecond, 1)
	timers(1)
	if got := ticks(pi); got != 2 {
		t.Errorf("ticks = %d, want 2", got)
	}
	set(0)
	timers(0)
	h.clk.Advance(time.Hour)
	set(100)
	h.tick(tickMinimum, tickMinimum, 1)
	if got := ticks(pi); got != 3 {
		t.Errorf("ticks = %d after the timer stopped and started again, want 3", got)
	}
}

// TestFilterTickTakesItsTurn: a tick never runs beside another call of its instance. It
// waits for that as long as it takes, and the calls that come later wait for it. The
// next period begins when it has ended.
func TestFilterTickTakesItsTurn(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ticking(ht.NewFilter(newest, fnTick), 100), 1)
	pi := sole(t, f)
	x := begun(t, f)
	h.armed(tickMinimum, 1)
	end := occupy(t, f, pi)
	h.clk.Advance(tickMinimum)
	eventually(t, "the tick waits", func() bool {
		f.pool.mu.Lock()
		defer f.pool.mu.Unlock()
		return pi.waits.Len() == 1
	})
	h.clk.Advance(30 * time.Millisecond)
	if n := ticks(pi); n != 0 {
		t.Errorf("%d ticks beside another call, want none", n)
	}
	done := h.waiting(f, phase.OnResponse, x, 1)
	end()
	wantOutcome(t, "the call behind the tick", done, filter.Continue, "")
	h.armed(tickMinimum, 1)
	wantTrace(t, newest, pi, "proxy_on_context_create(2,1)", "proxy_on_request_headers(2,4,1)", "proxy_on_tick(1)", "proxy_on_response_headers(2,1,0)")
}

// TestFilterTickFailures: a tick that fails counts for the Policy by its code, and the
// first one in a row is logged. One that ends its instance fails the requests that had
// a context there, and the instance that takes its place has a timer of its own.
func TestFilterTickFailures(t *testing.T) {
	const period = 250 * time.Millisecond // No other timer of the host runs as long.
	for _, tc := range []struct {
		name string
		act  func(g *ht.Filter) []byte
		late time.Duration
		code string
		// stays is set when the instance survives the tick.
		stays bool
	}{
		{name: "a trap", act: func(*ht.Filter) []byte { return ht.Op(ht.OpUnreachable) }, code: CodeTrap},
		{
			name: "the deadline", act: func(*ht.Filter) []byte { return ht.Code(ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End()) },
			late: DefaultTimeout, code: CodeDeadline,
		},
		{
			name: "a denied Capability", act: func(g *ht.Filter) []byte { return g.Drop(fnLog, proxywasm.LevelInfo, "x") },
			code: CodeMisuse, stays: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, fnTick, fnLog)
			well := g.Cell()
			p := routePlugin(ticking(g, 250, ht.Addr(uint32(well)), ht.I32Load(0), ht.I32Const(1), ht.Op(ht.OpI32Ne), ht.If(ht.BlockEmpty), tc.act(g), ht.End()), 1)
			p.caps = everyCapability(v1alpha1.CapabilityLogWrite)
			f := h.filter(p, buildOpts{})
			x := begun(t, f)
			first := sole(t, f)
			for range 2 {
				h.armed(period, 1)
				h.clk.Advance(period)
				if tc.late > 0 {
					h.armed(tc.late, 1)
					h.clk.Advance(tc.late)
				}
			}
			h.armed(period, 1)
			want := map[string]int{tc.code: 2}
			if tc.stays {
				pass(t, f, phase.OnResponse, x)
			} else {
				refusedWith(t, f, phase.OnResponse, x, tc.code)
				want[tc.code]++
			}
			h.wantFailures(want)
			if now := sole(t, f); (now == first) != tc.stays {
				t.Errorf("the instance is the same: %v, want %v", now == first, tc.stays)
			}
			if n := strings.Count(h.logs.String(), "plugin timer failed"); n != 1 {
				t.Errorf("the failures are logged %d times, want once:\n%s", n, h.logs.String())
			}

			// It works once, and fails again.
			for _, v := range []uint32{1, 0} {
				sole(t, f).inst.mod.Memory().WriteUint32Le(uint32(well), v)
				h.clk.Advance(period)
				if v == 0 && tc.late > 0 {
					h.armed(tc.late, 1)
					h.clk.Advance(tc.late)
				}
				h.armed(period, 1)
			}
			if n := strings.Count(h.logs.String(), "plugin timer failed"); n != 2 {
				t.Errorf("the failures are logged %d times after one that went well, want twice", n)
			}
		})
	}
}

// timerCounter counts the timers that it makes.
type timerCounter struct {
	clock.Clock
	made atomic.Int64
}

// NewTimer implements clock.Clock.
func (c *timerCounter) NewTimer(d time.Duration) clock.Timer {
	c.made.Add(1)
	return c.Clock.NewTimer(d)
}

// TestFilterTicksEndWithTheInstance: an instance that a tick has ended starts its timer
// no more. Only the one that takes its place has one.
func TestFilterTicksEndWithTheInstance(t *testing.T) {
	const period = 250 * time.Millisecond // No other timer of the host runs as long.
	var clk *timerCounter
	h := newHarnessWith(t, func(o *Options) {
		clk = &timerCounter{Clock: o.Clock}
		o.Clock = clk
	})
	f := h.filter(routePlugin(ticking(ht.NewFilter(newest, fnTick), 250, ht.Op(ht.OpUnreachable)), 1), buildOpts{})
	pi := sole(t, f)
	h.armed(period, 1)
	h.clk.Advance(period)
	eventually(t, "another instance has taken its place", func() bool {
		all := inService(f)
		return len(all) == 1 && all[0] != pi
	})
	h.armed(period, 1)
	before := clk.made.Load()
	f.pool.pwTicks(t.Context(), pi)
	if n := clk.made.Load() - before; n != 0 {
		t.Errorf("an instance that has left its pool starts %d timers, want none", n)
	}
}

// TestFilterTickBreaker: while the fault breaker is open, proxy_on_tick does not run
// either, and the timer goes on.
func TestFilterTickBreaker(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ticking(ht.NewFilter(newest, fnTick), 1000), 1)
	for range breakerMinCalls {
		f.pool.breaker.record(true, false)
	}
	// It is open for 5 s, and lets one call in twenty through for 10 s more.
	for range int((breakerOpen+breakerWindow)/time.Second) - 1 {
		h.tick(time.Second, time.Second, 1)
	}
	if n := ticks(sole(t, f)); n != 0 {
		t.Errorf("%d ticks reached the filter of an open breaker, want none", n)
	}
	h.tick(time.Second, time.Second, 1)
	if n := ticks(sole(t, f)); n != 1 {
		t.Errorf("%d ticks reached the filter once the breaker closed, want 1", n)
	}
	h.wantFailures(map[string]int{})
}

// TestFilterTicksEnd: the timer of an instance stops with it: when its pool closes, and
// when the Engine stops with the pool still open.
func TestFilterTicksEnd(t *testing.T) {
	for name, end := range map[string]func(h *harness, f *pwFilter){
		"with the pool":   func(_ *harness, f *pwFilter) { _ = f.Close() },
		"with the Engine": func(h *harness, _ *pwFilter) { h.e.closeAll(h.t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			f := h.fullPool(ticking(ht.NewFilter(newest, fnTick), 100), 3)
			h.armed(tickMinimum, 3)
			end(h, f)
			eventually(t, "no timer is left", func() bool { return h.clk.Pending() == 0 })
			h.waitNothingLeft()
			h.wantFailures(map[string]int{})
		})
	}
}

// TestFilterPoolClosesDuringATick: the tick that runs when the last snapshot with its
// Policy is gone goes on to its end, and then the instance ends in good order: the
// runtime stays until that.
func TestFilterPoolClosesDuringATick(t *testing.T) {
	gate := &gatedRand{reached: make(chan struct{}), open: make(chan struct{})}
	h := newHarnessWith(t, func(o *Options) { o.Rand = gate })
	g := farewell(fnTick, "wasi.random_get")
	f := h.fullPool(ticking(g, 100, g.Drop("wasi.random_get", g.Cell(), 8)), 1)
	d := f.pool.d
	gate.shut.Store(true)
	h.armed(tickMinimum, 1)
	h.clk.Advance(tickMinimum)
	<-gate.reached
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.left(); code != d.accounted+DefaultMemoryBytes {
		t.Errorf("the Engine holds %d bytes during the tick, want the code of the digest and its instance, %d", code, d.accounted+DefaultMemoryBytes)
	}
	gate.shut.Store(false)
	close(gate.open)
	h.waitNothingLeft()
	h.wantFailures(map[string]int{})
	if logs := h.logs.String(); strings.Contains(logs, "plugin timer failed") || strings.Count(logs, "goodbye") != 1 {
		t.Errorf("the instance did not end in good order:\n%s", logs)
	}
}

// TestFilterSharedDataReach: what a filter shares reaches every instance of its
// Plugin's artifact on the Node, in the pools of other Policies and, over a hot-swap,
// in that of another config. Neither another Plugin with the same artifact nor another
// version of the Plugin sees it, and it is gone with the last pool.
func TestFilterSharedDataReach(t *testing.T) {
	h := newHarness(t)
	found := map[bool]ht.Cell{}
	plugin := func(name, policy string, config, version int) pluginOpts {
		g := ht.NewFilter(newest, fnGetShared, fnSetShared)
		cell := g.Cell()
		found[true] = cell
		g.On(onHeaders, nil, g.Do(cell, fnGetShared, "k", g.Out(), g.Cell()), g.Drop(fnSetShared, "k", "v", 0),
			ht.Repeat(version, ht.Op(ht.OpNop)), ht.I32Const(0))
		p := routePlugin(g, 2)
		p.name, p.policy, p.config = name, policy, map[string]any{"v": config}
		return p
	}
	wantSeen := func(what string, f *pwFilter, want bool) {
		t.Helper()
		status := found[true].Int(home(begun(t, f)).mem())
		if got := status == proxywasm.StatusOK; got != want || !got && status != proxywasm.StatusNotFound {
			t.Errorf("%s: the value is there: %v (status %d), want %v", what, got, status, want)
		}
	}
	a := h.filter(plugin("p", "a", 1, 0), buildOpts{})
	hold(t, a.pool, 2)
	wantSeen("the first request", a, false)
	wantSeen("another instance", a, true)
	b := h.filter(plugin("p", "b", 1, 0), buildOpts{})
	wantSeen("another Policy", b, true)
	wantSeen("another Plugin", h.filter(plugin("q", "c", 1, 0), buildOpts{}), false)
	wantSeen("another version", h.filter(plugin("p", "d", 1, 1), buildOpts{}), false)
	next := h.filter(plugin("p", "a", 2, 0), buildOpts{previous: a})
	_ = a.Close()
	_ = b.Close()
	wantSeen("another config after a hot-swap", next, true)
	_ = next.Close()
	wantSeen("after the last pool", h.filter(plugin("p", "a", 1, 0), buildOpts{}), false)
}

// TestFilterMetricsReach: the instances of a pool share the metrics that they define,
// and those of another Policy have their own.
func TestFilterMetricsReach(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, fnDefine, fnIncrement, fnGetMetric)
	id, value := g.Cell(), g.Cell()
	load := ht.Code(ht.Addr(uint32(id)), ht.I32Load(0))
	g.On(onHeaders, nil, g.Drop(fnDefine, 0, "hits", id), g.Drop(fnIncrement, load, int64(1)), g.Drop(fnGetMetric, load, value), ht.I32Const(0))
	p := routePlugin(g, 2)
	f := h.filter(p, buildOpts{})
	hold(t, f.pool, 2)
	p.policy = "other"
	other := h.filter(p, buildOpts{})
	for i, tc := range []struct {
		f    *pwFilter
		want uint64
	}{{f, 1}, {f, 2}, {f, 3}, {other, 1}} {
		if got := value.Long(home(begun(t, tc.f)).mem()); got != tc.want {
			t.Errorf("request %d counts %d, want %d", i+1, got, tc.want)
		}
	}
	for policy, want := range map[string]map[string]uint64{"pol": {"hits": 3}, "other": {"hits": 1}} {
		if got := h.rec(policy).events; !maps.Equal(got, want) {
			t.Errorf("events of the Policy %s = %v, want %v", policy, got, want)
		}
	}
}

// TestFilterConcurrency: requests, ticks, traps, requests that go away, a hot-swap and
// the pool manager at the same time leave the pool as they found it: no request has an
// instance, no call a slot, and the Node counts the memory of what is in service.
func TestFilterConcurrency(t *testing.T) {
	const clients, each = 16, 60
	h := newHarness(t)
	g := ht.NewFilter(newest, fnTick, fnSetShared, fnDefine, fnIncrement)
	id := g.Cell()
	// A response with two fields ends the instance.
	g.On(onAnswer, nil, loses(ht.Op(ht.OpUnreachable)))
	g.On(onHeaders, nil, g.Drop(fnDefine, 0, "hits", id), g.Drop(fnSetShared, "k", "v", 0),
		g.Drop(fnIncrement, ht.Code(ht.Addr(uint32(id)), ht.I32Load(0)), int64(1)), ht.I32Const(0))
	p := routePlugin(ticking(g, 100, g.Drop(fnSetShared, "k", "t", 0)), 4)
	old := h.filter(p, buildOpts{})
	p.config = map[string]any{"v": 2}
	next := h.filter(p, buildOpts{previous: old})

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				h.clk.Advance(poolWait)
			}
		}
	}()
	done := make(chan map[string]int, clients)
	for c := range clients {
		go func() {
			codes := map[string]int{}
			for i := range each {
				f := old
				if i > each/2 {
					f = next
				}
				ctx, cancel := context.WithCancel(context.Background())
				x := posted(nil, "")
				codes[f.Handle(ctx, phase.OnRequestHeaders, x).Code]++
				switch answered(x, 200, nil, ""); (c + i) % 20 {
				case 3:
					fatal(x)
				case 7:
					cancel()
				}
				codes[f.Handle(ctx, phase.OnResponse, x).Code]++
				if i%3 > 0 {
					codes[f.Handle(context.WithoutCancel(ctx), phase.OnLog, x).Code]++
				}
				f.Finish(context.WithoutCancel(ctx), x)
				cancel()
			}
			done <- codes
		}()
	}
	for range clients {
		for code, n := range <-done {
			switch code {
			case "", CodeTrap, CodeDeadline, CodeNoInstance, CodeBreakerOpen:
			default:
				t.Errorf("%d calls ended with %s", n, code)
			}
		}
	}
	close(stop)
	<-stopped
	for name, f := range map[string]*pwFilter{"old": old, "new": next} {
		f.pool.breaker.mu.Lock()
		f.pool.breaker.state = breakerClosed
		f.pool.breaker.mu.Unlock()
		eventually(t, "the "+name+" pool rests", func() bool {
			f.pool.mu.Lock()
			defer f.pool.mu.Unlock()
			pinned := 0
			for pi := range f.pool.pw.all {
				pinned += pi.pinned + len(pi.ended) + pi.waits.Len()
			}
			w := f.pool.pw
			return pinned == 0 && f.pool.busy == 0 && f.pool.computing == 0 && w.slots == 4 && w.fresh.Len() == 0 && w.turn.Len() == 0 &&
				len(w.open) == len(w.all) && w.live == len(w.all) && f.pool.total == w.live
		})
	}
	_ = old.Close()
	_ = next.Close()
	h.waitNothingLeft()
}
