// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// holdCompute takes every compute slot of p, so the next call waits, and
// returns the function that gives them back.
func holdCompute(p *pool) func() {
	n := cap(p.compute)
	for range n {
		<-p.compute
	}
	return func() {
		for range n {
			p.compute <- struct{}{}
		}
	}
}

// loopGuest returns a guest whose onRequestHeaders never returns.
func loopGuest() []byte {
	return simple(nil, nil, func(*ht.Guest) [][]byte {
		return [][]byte{ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End(), ht.I32Const(0)}
	})
}

// settled waits until the pool manager, which runs on goroutines of its
// own, has filled p to its target: it polls with a real-time bound.
func settled(t *testing.T, p *pool) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		p.mu.Lock()
		want := min(p.busy+idleTarget(p.busy), p.n)
		ok := p.total >= want && len(p.idle)+p.busy == p.total
		p.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for the pool manager to fill the pool")
		case <-time.After(time.Millisecond):
		}
	}
}

// TestCallMetrics: a call records, once each, its instance wait, its whole
// time, and in its Phase the host time around the guest call, which leaves
// out the guest's own.
func TestCallMetrics(t *testing.T) {
	h := newHarness(t)
	const wait, guest = 400 * time.Microsecond, 3 * time.Millisecond
	store := stateStore(map[string]string{"rzplg:prod:3:polk": "v"}, nil)
	answer := store.ReadFn
	store.ReadFn = func(calls []*statestore.Call) {
		h.clk.Advance(guest)
		answer(calls)
	}
	f := h.one(headersPlugin(stateGuest("k", 1, false), v1alpha1.CapabilityStateRead), buildOpts{store: store, env: "prod"})
	giveBack := holdCompute(f.pool)
	done := make(chan filter.Result, 1)
	go func() { done <- handle(f, phase.OnRequestHeaders, exchange(nil)) }()
	if err := h.clk.BlockUntilDue(t.Context(), h.clk.Now().Add(poolWait)); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(wait)
	giveBack()
	if r := <-done; r.Outcome != filter.Continue {
		t.Fatalf("Handle = %+v, want Continue", r)
	}
	rec := h.rec("pol")
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, tc := range []struct {
		name string
		got  []time.Duration
		want time.Duration
	}{
		{"ruralz_plugin_pool_wait_seconds", rec.waits, wait},
		{"ruralz_plugin_call_duration_seconds", rec.durations[phase.OnRequestHeaders], wait + guest},
		{"ruralz_plugin_call_overhead_seconds", rec.overheads[phase.OnRequestHeaders], wait},
	} {
		if !slices.Equal(tc.got, []time.Duration{tc.want}) {
			t.Errorf("%s records = %v, want one of %v", tc.name, tc.got, tc.want)
		}
	}
	if len(rec.durations) != 1 || len(rec.overheads) != 1 {
		t.Errorf("Phases recorded = %d durations, %d overheads, want onRequestHeaders alone", len(rec.durations), len(rec.overheads))
	}
	if len(rec.failures) != 0 {
		t.Errorf("failures = %v, want none", rec.failures)
	}
}

// TestFailureMetrics: ruralz_plugin_failures_total counts a call that never
// reached the guest by its code, as it does a guest's fault, and no call
// that its request ended.
func TestFailureMetrics(t *testing.T) {
	waiting := func(refused bool) func(*testing.T, *harness, *Filter) filter.Result {
		return func(t *testing.T, h *harness, f *Filter) filter.Result {
			defer holdCompute(f.pool)()
			f.pool.mu.Lock()
			f.pool.capRefused = refused
			f.pool.mu.Unlock()
			done := make(chan filter.Result, 1)
			go func() { done <- handle(f, phase.OnRequestHeaders, exchange(nil)) }()
			if err := h.clk.BlockUntilDue(t.Context(), h.clk.Now().Add(poolWait)); err != nil {
				t.Fatal(err)
			}
			h.clk.Advance(poolWait)
			return <-done
		}
	}
	// ended cancels the request once a timer of d waits in the call.
	ended := func(t *testing.T, h *harness, f *Filter, d time.Duration) filter.Result {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan filter.Result, 1)
		go func() { done <- f.Handle(ctx, phase.OnRequestHeaders, exchange(nil)) }()
		if err := h.clk.BlockUntilDue(t.Context(), h.clk.Now().Add(d)); err != nil {
			t.Fatal(err)
		}
		cancel()
		return <-done
	}
	cases := []struct {
		name  string
		guest []byte
		call  func(*testing.T, *harness, *Filter) filter.Result
		code  string
		// uncounted marks a call its request ended.
		uncounted bool
		// reached is whether the call reached the guest.
		reached bool
	}{
		{name: "an open fault breaker", call: func(_ *testing.T, h *harness, f *Filter) filter.Result {
			f.pool.breaker.mu.Lock()
			f.pool.breaker.trip(h.clk.Now())
			f.pool.breaker.mu.Unlock()
			return handle(f, phase.OnRequestHeaders, exchange(nil))
		}, code: CodeBreakerOpen},
		{name: "no idle instance", call: waiting(false), code: CodeNoInstance},
		{name: "a fill the Node cap refused", call: waiting(true), code: CodeCapRefused},
		{name: "a Phase the guest does not export", call: func(_ *testing.T, _ *harness, f *Filter) filter.Result {
			return handle(f, phase.OnResponse, exchange(nil))
		}, code: CodeInvalidResult},
		{name: "a trap", guest: simple(nil, nil, func(*ht.Guest) [][]byte { return [][]byte{ht.Op(ht.OpUnreachable)} }), call: func(_ *testing.T, _ *harness, f *Filter) filter.Result {
			return handle(f, phase.OnRequestHeaders, exchange(nil))
		}, code: CodeTrap, reached: true},
		{name: "a request over while it waits", call: func(t *testing.T, h *harness, f *Filter) filter.Result {
			defer holdCompute(f.pool)()
			return ended(t, h, f, poolWait)
		}, code: CodeNoInstance, uncounted: true},
		{name: "a request over during the guest call", guest: loopGuest(), call: func(t *testing.T, h *harness, f *Filter) filter.Result {
			return ended(t, h, f, DefaultTimeout)
		}, code: CodeDeadline, uncounted: true, reached: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			guest := tc.guest
			if guest == nil {
				guest = continueGuest()
			}
			f := h.one(headersPlugin(guest), buildOpts{})
			if r := tc.call(t, h, f); r.Outcome != filter.CannotDecide || codeOf(r) != tc.code {
				t.Fatalf("Handle = %+v (%v), want CannotDecide %s", r, r.Err, tc.code)
			}
			want := map[string]int{tc.code: 1}
			if tc.uncounted {
				want = map[string]int{}
			}
			if got := h.rec("pol").allFailures(); !maps.Equal(got, want) {
				t.Errorf("failures = %v, want %v", got, want)
			}
			calls := 0
			if tc.reached {
				calls = 1
			}
			if got := h.rec("pol").callCount(phase.OnRequestHeaders); got != calls {
				t.Errorf("recorded calls = %d, want %d", got, calls)
			}
		})
	}
}

// TestBackgroundFailureMetrics: a failed background instantiation counts
// RZ-PLG-008 once for each Policy of the pool, however many of its Filters
// hold it.
func TestBackgroundFailureMetrics(t *testing.T) {
	h := newHarness(t)
	bin := continueGuest()
	a, b := headersPlugin(bin), headersPlugin(bin)
	a.name, a.policy, b.name, b.policy = "p", "a", "p", "b"
	bundle := h.bundleOf(a, b)
	f := h.mustBuild(bundle, "a", buildOpts{})
	h.mustBuild(bundle, "a", buildOpts{scope: phase.ScopeGateway})
	h.mustBuild(bundle, "b", buildOpts{})
	f.pool.failed(t.Context(), errors.New("no memory"))
	for _, policy := range []string{"a", "b"} {
		if got := h.rec(policy).allFailures(); !maps.Equal(got, map[string]int{CodeBackground: 1}) {
			t.Errorf("failures of Policy %q = %v, want one %s", policy, got, CodeBackground)
		}
	}
}

// TestPublishMetrics: at each collection a Policy shows the idle and busy
// instances of its pools, a shared pool in every Policy and a pool two of
// its Filters hold once; a swap adds the replaced pool to its successor
// until it closes. A pool's memory counts for one Plugin, the first of the
// names that share it, so the Plugins add up to what the Node reserved.
func TestPublishMetrics(t *testing.T) {
	h := newHarness(t)
	opts := func(bin []byte, plugin, policy string) pluginOpts {
		p := headersPlugin(bin)
		p.name, p.policy = plugin, policy
		return p
	}
	version := func(nops int) []byte {
		return simple(nil, nil, func(*ht.Guest) [][]byte {
			body := [][]byte{ht.I32Const(0)}
			for range nops {
				body = append(body, ht.Op(ht.OpNop))
			}
			return body
		})
	}
	shared := continueGuest()
	bundle := h.bundleOf(opts(shared, "zeta", "a"), opts(shared, "alpha", "b"), opts(version(1), "mid", "c"))
	fa := h.mustBuild(bundle, "a", buildOpts{})
	h.mustBuild(bundle, "a", buildOpts{scope: phase.ScopeGateway})
	fb := h.mustBuild(bundle, "b", buildOpts{})
	fc := h.mustBuild(bundle, "c", buildOpts{})
	if fa.pool != fb.pool || fa.pool == fc.pool {
		t.Fatal("the Policies a and b do not share a pool apart from c's")
	}
	type gauges struct{ idle, busy, reserved int64 }
	check := func(step string, want map[string]gauges) {
		t.Helper()
		h.e.PublishMetrics()
		var sum int64
		for _, policy := range []string{"a", "b", "c"} {
			rec := h.rec(policy)
			got := gauges{rec.idle.v.Load(), rec.busy.v.Load(), rec.reserved.v.Load() / DefaultMemoryBytes}
			if got != want[policy] {
				t.Errorf("%s: Policy %q shows %+v, want %+v", step, policy, got, want[policy])
			}
			sum += rec.reserved.v.Load()
		}
		if got := h.e.Reserved(); got != sum {
			t.Errorf("%s: the Plugins reserve %d bytes in all, the Node %d", step, sum, got)
		}
	}
	check("warm", map[string]gauges{"a": {idle: 1}, "b": {idle: 1, reserved: 1}, "c": {idle: 1, reserved: 1}})

	inst, err := fa.pool.acquire(t.Context(), fa.b.use)
	if err != nil {
		t.Fatal(err)
	}
	settled(t, fa.pool)
	check("one call", map[string]gauges{"a": {idle: 1, busy: 1}, "b": {idle: 1, busy: 1, reserved: 2}, "c": {idle: 1, reserved: 1}})
	fa.pool.release(t.Context(), inst)
	check("call done", map[string]gauges{"a": {idle: 2}, "b": {idle: 2, reserved: 2}, "c": {idle: 1, reserved: 1}})

	next := h.one(opts(version(2), "mid", "c"), buildOpts{previous: fc})
	check("swap", map[string]gauges{"a": {idle: 2}, "b": {idle: 2, reserved: 2}, "c": {idle: 2, reserved: 2}})
	_ = fc.Close()
	check("old snapshot freed", map[string]gauges{"a": {idle: 2}, "b": {idle: 2, reserved: 2}, "c": {idle: 1, reserved: 1}})
	_ = next.Close()
	check("Policy gone", map[string]gauges{"a": {idle: 2}, "b": {idle: 2, reserved: 2}})
}

// TestPublishFoldedMetrics: Policies whose label sets folded together share
// one gauge, which adds their pools up.
func TestPublishFoldedMetrics(t *testing.T) {
	h := newHarness(t)
	folded := h.rec("a")
	h.tel["b"] = folded
	a := headersPlugin(continueGuest())
	a.name, a.policy = "p", "a"
	b := headersPlugin(simple(nil, nil, func(*ht.Guest) [][]byte { return [][]byte{ht.I32Const(0), ht.Op(ht.OpNop)} }))
	b.name, b.policy = "q", "b"
	bundle := h.bundleOf(a, b)
	h.mustBuild(bundle, "a", buildOpts{})
	h.mustBuild(bundle, "b", buildOpts{})
	for range 2 {
		h.e.PublishMetrics()
		if got := folded.idle.v.Load(); got != 2 {
			t.Errorf("idle = %d, want both pools' 2", got)
		}
		if got := folded.reserved.v.Load(); got != 2*DefaultMemoryBytes {
			t.Errorf("reserved = %d, want both pools' %d", got, 2*DefaultMemoryBytes)
		}
	}
}

// TestConfigurer: a pool configures its instances for the newest Policy
// that holds it, so its logs name a Policy still there when the one that
// built the pool is gone.
func TestConfigurer(t *testing.T) {
	h := newHarness(t)
	bin := continueGuest()
	a, b := headersPlugin(bin), headersPlugin(bin)
	a.name, a.policy, b.name, b.policy = "p", "a", "p", "b"
	bundle := h.bundleOf(a, b)
	fa := h.mustBuild(bundle, "a", buildOpts{})
	p := fa.pool
	check := func(step, want string) {
		t.Helper()
		got := p.configurer()
		if got.policy != want || got.state != nil {
			t.Errorf("%s: configurer = Policy %q (State Store access %v), want %q without", step, got.policy, got.state != nil, want)
		}
	}
	check("built", "a")
	fb := h.mustBuild(bundle, "b", buildOpts{})
	check("shared", "b")
	_ = fb.Close()
	check("b gone", "a")
	fb = h.mustBuild(bundle, "b", buildOpts{})
	_ = fa.Close()
	check("a gone", "b")
	_ = fb.Close()
	check("closed", "b")
}

// TestMetricAddPolicyLimit: the 16 event names are the Policy's, so a name
// is ERR_LIMIT also when the Policy's other Filters bound them.
func TestMetricAddPolicyLimit(t *testing.T) {
	h := newHarness(t)
	rec := h.rec("pol")
	rec.maxEvents, rec.events["seen"] = 1, 4
	g := ht.NewGuest("metric_add")
	g.Phase("rz_on_request_headers", nil,
		ht.Check(g.Call("metric_add", g.Str("fresh"), ht.I64Const(1)), errLimit),
		ht.Check(g.Call("metric_add", g.Str("seen"), ht.I64Const(3)), 0),
		ht.I32Const(0))
	f := h.one(headersPlugin(g.Encode(), v1alpha1.CapabilityMetricsWrite), buildOpts{})
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
		t.Fatalf("Handle = %+v, want Continue", r)
	}
	if want := map[string]uint64{"seen": 7}; !maps.Equal(rec.events, want) {
		t.Errorf("events = %v, want %v", rec.events, want)
	}
}

// TestNoMetrics: a Filter built without handles serves calls, events and
// logs, and its pool is published.
func TestNoMetrics(t *testing.T) {
	h := newHarness(t)
	g := ht.NewGuest("metric_add", "log")
	g.Phase("rz_on_request_headers", nil,
		ht.Check(g.Call("metric_add", g.Str("ok"), ht.I64Const(1)), 0),
		ht.Check(g.Call("log", ht.I32Const(levelInfo), g.Str("line")), 0),
		ht.Op(ht.OpUnreachable))
	f := h.one(headersPlugin(g.Encode(), v1alpha1.CapabilityMetricsWrite, v1alpha1.CapabilityLogWrite), buildOpts{})
	f.b.tel = metricsOf(nil)
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); codeOf(r) != CodeTrap {
		t.Fatalf("Handle = %+v, want %s", r, CodeTrap)
	}
	h.e.PublishMetrics()
	if got := h.rec("pol").allFailures(); len(got) != 0 {
		t.Errorf("failures = %v, want none without handles", got)
	}
}

// TestNanos: a clock that went back records 0, not a huge value.
func TestNanos(t *testing.T) {
	for _, tc := range []struct {
		d    time.Duration
		want uint64
	}{{-time.Second, 0}, {0, 0}, {time.Microsecond, 1000}} {
		if got := nanos(tc.d); got != tc.want {
			t.Errorf("nanos(%v) = %d, want %d", tc.d, got, tc.want)
		}
	}
}

// TestPluginMetricIndexes: the emit constants index the catalog's label
// values.
func TestPluginMetricIndexes(t *testing.T) {
	if emit.NumPluginStates != 2 || emit.NumGuestLogResults != 3 {
		t.Errorf("states = %d, log results = %d, want 2 and 3", emit.NumPluginStates, emit.NumGuestLogResults)
	}
}
