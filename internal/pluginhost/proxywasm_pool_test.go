// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// routePlugin is the Plugin of the filter g for the headers of the request and of the
// response, and the end of both, with n instances at most.
func routePlugin(g *ht.Filter, n int) pluginOpts {
	g.All()
	return filterPlugin(g, v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog).instancesOf(int64(n))
}

// fullPool returns the Filter of routePlugin with all its n instances in service.
func (h *harness) fullPool(g *ht.Filter, n int) *pwFilter {
	h.t.Helper()
	f := h.filter(routePlugin(g, n), buildOpts{})
	hold(h.t, f.pool, n)
	return f
}

// begun returns a request whose first call has gone to an instance of f, with the
// response for its other Phases.
func begun(t *testing.T, f *pwFilter) *filtertest.Exchange {
	t.Helper()
	x := posted(nil, "")
	pass(t, f, phase.OnRequestHeaders, x)
	return answered(x, 200, nil, "")
}

// home returns the instance that has the context of x, nil without one.
func home(x *filtertest.Exchange) *pwInstance {
	req, _ := x.State.(*pwRequest)
	if req == nil || req.pc == nil {
		return nil
	}
	return req.pc.pi
}

// occupy has a call of the filter's own on pi that goes on until the test calls end.
func occupy(t *testing.T, f *pwFilter, pi *pwInstance) (end func()) {
	t.Helper()
	return occupyAs(t, f, pi, pwOwn)
}

// occupyAs is occupy for a call of kind.
func occupyAs(t *testing.T, f *pwFilter, pi *pwInstance, kind pwKind) (end func()) {
	t.Helper()
	if _, _, err := f.pool.pwAcquire(t.Context(), pi, kind); err != nil {
		t.Fatal(err)
	}
	return func() { f.pool.pwRelease(context.Background(), pi, 0) }
}

// waiting runs Phase ph of f for x beside the test, and returns when n calls wait for
// an instance.
func (h *harness) waiting(f *pwFilter, ph phase.Phase, x filter.Exchange, n int) <-chan filter.Result {
	h.t.Helper()
	done := make(chan filter.Result, 1)
	go func() { done <- run(f, ph, x) }()
	h.armed(poolWait, n)
	return done
}

// armed waits until n timers are due after d.
func (h *harness) armed(d time.Duration, n int) {
	h.t.Helper()
	if err := h.clk.BlockUntilAllDue(h.t.Context(), h.clk.Now().Add(d), n); err != nil {
		h.t.Fatal(err)
	}
}

// wantFailures fails unless the failures of the Policy pol, by code, are want.
func (h *harness) wantFailures(want map[string]int) {
	h.t.Helper()
	if got := h.rec("pol").allFailures(); !maps.Equal(got, want) {
		h.t.Errorf("failures = %v, want %v", got, want)
	}
}

// TestFilterAffinity: every call of a request goes to the instance that had its first
// one. A new request goes to the instance with the fewest requests, to the oldest among
// equals, and to none that has a call while another is free.
func TestFilterAffinity(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 3)
	var xs []*filtertest.Exchange
	homes := func(step string, want ...int) {
		t.Helper()
		got := make([]int, len(xs))
		for i, x := range xs {
			if pi := home(x); pi != nil {
				got[i] = pi.number
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: instances of the requests = %v, want %v", step, got, want)
		}
	}
	for range 5 {
		xs = append(xs, begun(t, f))
	}
	homes("five requests", 1, 2, 3, 1, 2)
	f.Finish(t.Context(), xs[1])
	f.Finish(t.Context(), xs[4])
	xs = append(xs, begun(t, f), begun(t, f))
	homes("after the end of two", 1, 0, 3, 1, 0, 2, 2)
	end := occupy(t, f, inService(f)[2])
	xs = append(xs, begun(t, f))
	end()
	homes("while the instance with the fewest has a call", 1, 0, 3, 1, 0, 2, 2, 1)
	for _, ph := range []phase.Phase{phase.OnResponse, phase.OnLog} {
		for _, x := range xs {
			if home(x) != nil {
				pass(t, f, ph, x)
			}
		}
	}
	wantTrace(t, newest, inService(f)[2], "proxy_on_context_create(2,1)", "proxy_on_request_headers(2,4,1)",
		"proxy_on_response_headers(2,1,0)", "proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)")
	for _, pi := range inService(f) {
		if pi.pinned != 0 || len(pi.contexts) != 0 {
			t.Errorf("instance %d has %d requests and %d contexts after the last one, want none", pi.number, pi.pinned, len(pi.contexts))
		}
	}
	if f.pool.busy != 0 || f.pool.computing != 0 {
		t.Errorf("the pool counts %d busy instances and %d calls, want none", f.pool.busy, f.pool.computing)
	}
}

// TestFilterContextLimit: an instance has at most 1,000 requests at a time. One more
// gets no instance while there is no other (RZ-PLG-005), and the filter has no part in
// it from then on; the next one has the place of a request that ended.
func TestFilterContextLimit(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 1)
	xs := make([]*filtertest.Exchange, contextsPerInstance)
	for i := range xs {
		xs[i] = begun(t, f)
	}
	late := posted(nil, "")
	done := h.waiting(f, phase.OnRequestHeaders, late, 1)
	h.clk.Advance(poolWait)
	if r := <-done; r.Code != CodeNoInstance || !errors.Is(r.Err, errNoInstance) {
		t.Errorf("request %d = %+v (%v), want %s", len(xs)+1, r, r.Err, CodeNoInstance)
	}
	pass(t, f, phase.OnResponse, answered(late, 200, nil, ""))
	pass(t, f, phase.OnLog, late)
	h.wantFailures(map[string]int{CodeNoInstance: 1})

	done = h.waiting(f, phase.OnRequestHeaders, posted(nil, ""), 1)
	f.Finish(t.Context(), xs[0])
	if r := <-done; r.Outcome != filter.Continue {
		t.Errorf("a request after the end of another = %+v (%v), want Continue", r, r.Err)
	}
}

// TestFilterWithoutInstance: the first call of a request waits for an instance for 1 ms:
// RZ-PLG-005, or RZ-PLG-004 when the Node cap refused the pool another one. A request
// that ends before that is no failure of the Plugin.
func TestFilterWithoutInstance(t *testing.T) {
	for _, tc := range []struct {
		name           string
		refused, ended bool
		code           string
		want           map[string]int
	}{
		{name: "no instance is free", code: CodeNoInstance, want: map[string]int{CodeNoInstance: 1}},
		{name: "the Node cap is full", refused: true, code: CodeCapRefused, want: map[string]int{CodeCapRefused: 1}},
		{name: "the request ends", ended: true, code: CodeNoInstance, want: map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.fullPool(ht.NewFilter(newest), 1)
			f.pool.mu.Lock()
			f.pool.capRefused = tc.refused
			f.pool.mu.Unlock()
			end := occupy(t, f, sole(t, f))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan filter.Result, 1)
			go func() { done <- f.Handle(ctx, phase.OnRequestHeaders, posted(nil, "")) }()
			h.armed(poolWait, 1)
			if tc.ended {
				cancel()
			} else {
				h.clk.Advance(poolWait)
			}
			if r := <-done; r.Code != tc.code {
				t.Errorf("Handle = %+v (%v), want %s", r, r.Err, tc.code)
			}
			h.wantFailures(tc.want)
			if n := f.pool.pw.fresh.Len(); n != 0 {
				t.Errorf("%d calls still wait, want none", n)
			}
			end()
		})
	}
}

// passes moves the clock on by d, for calls that wait for an instance which have to be n
// in number, and have asked for one more once poolWait has passed.
func (h *harness) passes(d time.Duration, n int) {
	h.t.Helper()
	h.clk.Advance(poolWait)
	h.armed(DefaultTimeout-poolWait, n)
	h.clk.Advance(d - poolWait)
}

// TestFilterBusyInstance: a call waits for the instance that has the context of its
// request, and for no other, as long as a call may take (limits.timeout). Meanwhile it
// has no compute slot. A request whose call did not get its turn (RZ-PLG-005) keeps its
// context for the next one.
func TestFilterBusyInstance(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 2)
	x := begun(t, f)
	pi := home(x)

	end := occupy(t, f, pi)
	done := h.waiting(f, phase.OnResponse, x, 1)
	h.passes(DefaultTimeout-1, 1)
	f.pool.mu.Lock()
	if f.pool.computing != 1 || f.pool.pw.slots != 1 {
		t.Errorf("while one call waits for another: %d calls run, with %d slots left, want 1 and 1", f.pool.computing, f.pool.pw.slots)
	}
	f.pool.mu.Unlock()
	end()
	if r := <-done; r.Outcome != filter.Continue {
		t.Errorf("a call that waited for its instance = %+v (%v), want Continue", r, r.Err)
	}

	end = occupy(t, f, pi)
	done = h.waiting(f, phase.OnResponse, x, 1)
	h.passes(DefaultTimeout, 1)
	if r := <-done; r.Code != CodeNoInstance || !errors.Is(r.Err, errInstanceBusy) {
		t.Errorf("a call that waited for limits.timeout = %+v (%v), want %s for a busy instance", r, r.Err, CodeNoInstance)
	}
	end()
	pass(t, f, phase.OnLog, x)
	wantTrace(t, newest, pi, "proxy_on_context_create(2,1)", "proxy_on_request_headers(2,4,1)", "proxy_on_response_headers(2,1,0)",
		"proxy_on_done(2)", "proxy_on_log(2)", "proxy_on_delete(2)")
	h.wantFailures(map[string]int{CodeNoInstance: 1})
	if got, want := h.rec("pol").waits, []time.Duration{0, DefaultTimeout - 1, DefaultTimeout, 0}; !slices.Equal(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

// TestFilterWaitInAQueue: the calls before one on its instance have limits.timeout
// together for it, however many they are: the last of several gets no turn when they
// take longer.
func TestFilterWaitInAQueue(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 1)
	x, pi := begun(t, f), sole(t, f)
	first := occupy(t, f, pi)
	turn := make(chan error, 1)
	go func() {
		_, _, err := f.pool.pwAcquire(t.Context(), pi, pwLater)
		turn <- err
	}()
	h.armed(poolWait, 1)
	last := h.waiting(f, phase.OnResponse, x, 2)
	h.passes(DefaultTimeout/2, 2)
	first()
	if err := <-turn; err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(DefaultTimeout - DefaultTimeout/2)
	if r := <-last; r.Code != CodeNoInstance || !errors.Is(r.Err, errInstanceBusy) {
		t.Errorf("the last call = %+v (%v), want %s for a busy instance", r, r.Err, CodeNoInstance)
	}
	f.pool.pwRelease(t.Context(), pi, 0)
	h.wantFailures(map[string]int{CodeNoInstance: 1})
}

// TestFilterWaitOfAShortTimeout: a request never waits for its instance for longer than
// limits.timeout, also where that is less than the wait of a new request.
func TestFilterWaitOfAShortTimeout(t *testing.T) {
	const short = poolWait / 4
	h := newHarness(t)
	p := routePlugin(ht.NewFilter(newest), 1)
	p.timeout = short
	f := h.filter(p, buildOpts{})
	x := begun(t, f)
	defer occupy(t, f, home(x))()
	done := make(chan filter.Result, 1)
	go func() { done <- run(f, phase.OnResponse, x) }()
	h.armed(short, 1)
	h.clk.Advance(short)
	if r := <-done; r.Code != CodeNoInstance || !errors.Is(r.Err, errInstanceBusy) {
		t.Errorf("a call that waited for limits.timeout = %+v (%v), want %s for a busy instance", r, r.Err, CodeNoInstance)
	}
}

// TestFilterWaitEndsWithItsRequest: a request that ends no longer waits for its
// instance, which is no failure of the Plugin.
func TestFilterWaitEndsWithItsRequest(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 1)
	x := begun(t, f)
	pi := home(x)
	defer occupy(t, f, pi)()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan filter.Result, 1)
	go func() { done <- f.Handle(ctx, phase.OnResponse, x) }()
	h.armed(poolWait, 1)
	cancel()
	if r := <-done; r.Code != CodeNoInstance || !errors.Is(r.Err, context.Canceled) {
		t.Errorf("the call = %+v (%v), want the end of the request", r, r.Err)
	}
	h.wantFailures(map[string]int{})
	if pi.waits.Len() != 0 || h.clk.Now() != epoch() {
		t.Errorf("%d calls still wait after %v, want none at once", pi.waits.Len(), h.clk.Since(epoch()))
	}
}

// TestFilterCallOrder: the calls for an instance run one after the other in the order in
// which they came, and before the first call of a new request.
func TestFilterCallOrder(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 1)
	a, b := begun(t, f), begun(t, f)
	end := occupy(t, f, sole(t, f))
	results := []<-chan filter.Result{
		h.waiting(f, phase.OnRequestHeaders, posted(nil, ""), 1),
		h.waiting(f, phase.OnResponse, b, 2),
		h.waiting(f, phase.OnResponse, a, 3),
	}
	end()
	for _, done := range results {
		if r := <-done; r.Outcome != filter.Continue {
			t.Errorf("Handle = %+v (%v), want Continue", r, r.Err)
		}
	}
	wantTrace(t, newest, sole(t, f),
		"proxy_on_context_create(2,1)", "proxy_on_request_headers(2,4,1)", "proxy_on_context_create(3,1)", "proxy_on_request_headers(3,4,1)",
		"proxy_on_response_headers(3,1,0)", "proxy_on_response_headers(2,1,0)",
		"proxy_on_context_create(4,1)", "proxy_on_request_headers(4,4,1)")
}

// TestFilterComputeSlots: no more instances have a call at a time than twice the
// processors. The next one is that of a request whose instance is free, and a new
// request comes after it.
func TestFilterComputeSlots(t *testing.T) {
	h := newHarnessWith(t, func(o *Options) { o.Procs = 1 })
	g := ht.NewFilter(newest, fnLog)
	g.On(onHeaders, nil, g.Drop(fnLog, proxywasm.LevelInfo, "sees a request"), ht.I32Const(0))
	g.On(onAnswer, nil, g.Drop(fnLog, proxywasm.LevelInfo, "sees a response"), ht.I32Const(0))
	f := h.fullPool(g, 3)
	all := inService(f)
	begun(t, f)
	begun(t, f)
	x := begun(t, f) // on the third
	first, second := occupy(t, f, all[0]), occupy(t, f, all[1])
	fresh := h.waiting(f, phase.OnRequestHeaders, posted(nil, ""), 1)
	pinned := h.waiting(f, phase.OnResponse, x, 2)
	first()
	for _, done := range []<-chan filter.Result{pinned, fresh} {
		if r := <-done; r.Outcome != filter.Continue {
			t.Errorf("Handle = %+v (%v), want Continue", r, r.Err)
		}
	}
	second()
	if logs := h.logs.String(); strings.LastIndex(logs, "sees a request") < strings.Index(logs, "sees a response") || !strings.Contains(logs, "sees a response") {
		t.Errorf("the new request had its call before the one that has an instance:\n%s", logs)
	}
	if f.pool.pw.slots != 2 {
		t.Errorf("free compute slots = %d, want 2", f.pool.pw.slots)
	}
}

// loses returns the instructions that act in the callback for the headers of a response
// with two fields, and go on with any other.
func loses(act []byte) []byte {
	return ht.Code(ht.LocalGet(1), ht.I32Const(3), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), act, ht.End(), ht.I32Const(0))
}

// fatal is a response for loses.
func fatal(x *filtertest.Exchange) *filtertest.Exchange {
	return answered(x, 200, http.Header{"A": {"1"}, "B": {"2"}}, "")
}

// TestFilterLostInstance: a call that ends its instance fails with the code of what
// happened. The next call of every other request with a context there fails with the
// same code, once, and the filter has no part in the rest of these requests. Requests
// of another instance go on, and a new instance takes the place of the lost one.
func TestFilterLostInstance(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(g *ht.Filter) []byte
		// late is how long the call runs.
		late         time.Duration
		code, others string
	}{
		{name: "a trap", act: func(*ht.Filter) []byte { return ht.Op(ht.OpUnreachable) }, code: CodeTrap, others: CodeTrap},
		{
			name: "the deadline", act: func(*ht.Filter) []byte { return ht.Code(ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End()) },
			late: DefaultTimeout, code: CodeDeadline, others: CodeDeadline,
		},
		{
			name: "the memory limit", act: func(*ht.Filter) []byte {
				return ht.Code(ht.I32Const(1024), ht.MemoryGrow(), ht.Op(ht.OpDrop), ht.Op(ht.OpUnreachable))
			}, code: CodeMemory, others: CodeMemory,
		},
		{
			name: "a trap behind a denied Capability",
			act: func(g *ht.Filter) []byte {
				return ht.Code(g.Drop(fnLog, proxywasm.LevelInfo, "x"), ht.Op(ht.OpUnreachable))
			},
			code: CodeMisuse, others: CodeTrap,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, fnLog)
			g.On(onAnswer, nil, loses(tc.act(g)))
			p := routePlugin(g, 2)
			p.caps = everyCapability(v1alpha1.CapabilityLogWrite)
			f := h.filter(p, buildOpts{})
			hold(t, f.pool, 2)
			a, other, b, c := begun(t, f), begun(t, f), begun(t, f), begun(t, f)
			lost := home(a)
			if home(b) != lost || home(other) == lost || home(c) == lost {
				t.Fatal("the requests are not on the instances that the test needs")
			}

			done := make(chan filter.Result, 1)
			go func() { done <- run(f, phase.OnResponse, fatal(a)) }()
			if tc.late > 0 {
				h.armed(tc.late, 1)
				h.clk.Advance(tc.late)
			}
			if r := <-done; r.Code != tc.code {
				t.Errorf("the call = %+v (%v), want %s", r, r.Err, tc.code)
			}
			eventually(t, "a new instance is in service", func() bool { return len(inService(f)) == 2 })
			if !lost.inst.mod.IsClosed() || slices.Contains(inService(f), lost) {
				t.Error("the lost instance is still there")
			}
			r := refusedWith(t, f, phase.OnResponse, b, tc.others)
			if want := "another call ended the instance that had the request's context"; !strings.Contains(r.Err.Error(), want) {
				t.Errorf("the failure of another request says %q, want %q", r.Err, want)
			}
			for _, x := range []*filtertest.Exchange{a, b} {
				pass(t, f, phase.OnLog, x)
				f.Finish(t.Context(), x)
			}
			for _, x := range []*filtertest.Exchange{other, c} {
				pass(t, f, phase.OnResponse, x)
				pass(t, f, phase.OnLog, x)
			}
			want := map[string]int{tc.code: 1}
			want[tc.others]++
			h.wantFailures(want)
			begun(t, f)
		})
	}
}

// TestFilterLostWhileWaiting: a call that waits for an instance learns at once that
// another call has ended it.
func TestFilterLostWhileWaiting(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest)
	g.On(onAnswer, nil, loses(ht.Code(ht.Loop(ht.BlockEmpty), ht.Br(0), ht.End())))
	f := h.fullPool(g, 1)
	a, b := begun(t, f), begun(t, f)
	first := make(chan filter.Result, 1)
	go func() { first <- run(f, phase.OnResponse, fatal(a)) }()
	h.armed(DefaultTimeout, 1)
	h.clk.Advance(DefaultTimeout - poolWait/2)
	second := h.waiting(f, phase.OnResponse, b, 1)
	h.clk.Advance(poolWait / 2)
	for name, done := range map[string]<-chan filter.Result{"the call": first, "the one that waited": second} {
		if r := <-done; r.Code != CodeDeadline {
			t.Errorf("%s = %+v (%v), want %s", name, r, r.Err, CodeDeadline)
		}
	}
	if h.clk.Now().Sub(epoch()) != DefaultTimeout {
		t.Fatal("the wait ended by its own time")
	}
}

// TestFilterBreaker: while the fault breaker is open, no new request reaches the filter
// (RZ-PLG-009, once per request), and one that has its context goes on. Half-open, one
// request in twenty has the filter, with all its calls.
func TestFilterBreaker(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 1)
	old := begun(t, f)
	for range breakerMinCalls {
		f.pool.breaker.record(true, false)
	}
	late := posted(nil, "")
	refusedWith(t, f, phase.OnRequestHeaders, late, CodeBreakerOpen)
	pass(t, f, phase.OnResponse, answered(late, 200, nil, ""))
	pass(t, f, phase.OnResponse, old)
	pass(t, f, phase.OnLog, old)
	h.wantFailures(map[string]int{CodeBreakerOpen: 1})
	eventually(t, "the pool counts as degraded", func() bool { return h.status.raised(catalog.ReasonPluginPoolDegraded) })

	h.clk.Advance(breakerOpen)
	through := 0
	for range 100 {
		x := posted(nil, "")
		if r := run(f, phase.OnRequestHeaders, x); r.Outcome == filter.Continue {
			through++
			answered(x, 200, nil, "")
			pass(t, f, phase.OnResponse, x)
			pass(t, f, phase.OnLog, x)
		} else if r.Code != CodeBreakerOpen {
			t.Fatalf("Handle = %+v (%v), want %s", r, r.Err, CodeBreakerOpen)
		}
	}
	if through != breakerProbePercent || f.pool.breaker.probes != 3*breakerProbePercent {
		t.Errorf("%d of 100 requests reached the filter with %d calls, want %d with 3 each", through, f.pool.breaker.probes, breakerProbePercent)
	}
	h.clk.Advance(breakerWindow)
	begun(t, f)
	eventually(t, "the pool no longer counts as degraded", func() bool { return !h.status.raised(catalog.ReasonPluginPoolDegraded) })
}

// farewell is a filter that logs when its root context is deleted, and imports the host
// functions named beside that.
func farewell(imports ...string) *ht.Filter {
	g := ht.NewFilter(newest, append([]string{fnLog}, imports...)...)
	g.On("proxy_on_delete", nil,
		ht.LocalGet(0), ht.I32Const(rootContext), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), g.Drop(fnLog, proxywasm.LevelInfo, "goodbye"), ht.End())
	return g
}

// TestFilterRecycling: an instance that has served its calls takes no new request, and
// once none has a context there it gives its place to a new one. The filter gets its last
// callbacks before that.
func TestFilterRecycling(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(farewell(), 2)
	pi := inService(f)[0]
	pi.inst.calls = recycleAfter - 1
	a := begun(t, f)
	if got := home(begun(t, f)); got == pi {
		t.Error("a new request went to an instance that has served its calls")
	}
	if home(a) != pi || pi.isLost() {
		t.Fatal("the instance went before its last request")
	}
	f.Finish(t.Context(), a)
	eventually(t, "a new instance is in service", func() bool { return len(inService(f)) == 2 && pi.isLost() })
	if !pi.inst.mod.IsClosed() || strings.Count(h.logs.String(), "goodbye") != 1 {
		t.Errorf("the instance is closed: %v, and its root context is gone: %q", pi.inst.mod.IsClosed(), h.logs.String())
	}
	if got := home(begun(t, f)).number; got != 3 {
		t.Errorf("a new request went to instance %d, want the new one", got)
	}
	h.wantFailures(map[string]int{})
}

// TestFilterRecyclingOfTheOnlyInstance: an instance that has served its calls goes on
// while it is the only one in service, since the start of another may take long. One that
// makes room already takes new requests again when the others are gone, and makes room
// once more when the next one is there.
func TestFilterRecyclingOfTheOnlyInstance(t *testing.T) {
	h := newHarness(t)
	g := steered()
	g.On(onAnswer, nil, loses(ht.Op(ht.OpUnreachable)))
	f := h.filter(routePlugin(g, 2), buildOpts{})
	pi := sole(t, f)
	pi.inst.calls = recycleAfter
	steer(t, f, hangs)
	a := begun(t, f)
	pass(t, f, phase.OnLog, begun(t, f))
	h.begin(f, 1, 1)
	if home(begun(t, f)) != pi || pi.draining {
		t.Error("the only instance makes room for one that is not there")
	}

	steer(t, f, works)
	eventually(t, "the second instance is in service", func() bool { return len(inService(f)) == 2 })
	pass(t, f, phase.OnResponse, a)
	b := begun(t, f)
	if home(b) == pi || !pi.draining {
		t.Fatal("the instance does not make room beside another one")
	}
	steer(t, f, hangs)
	refusedWith(t, f, phase.OnResponse, fatal(b), CodeTrap)
	h.begin(f, 1, 1)
	if home(begun(t, f)) != pi || pi.draining {
		t.Error("the instance takes no new request although it is the only one")
	}
	h.clk.Advance(startTimeout / 2)

	steer(t, f, works)
	eventually(t, "a new instance is in service", func() bool { return len(inService(f)) == 2 })
	pass(t, f, phase.OnResponse, a)
	if home(begun(t, f)) == pi || !pi.draining {
		t.Error("the instance no longer makes room")
	}
	h.clk.Advance(drainTimeout - 1)
	if pi.isLost() {
		t.Error("the instance went before its time")
	}
	h.clk.Advance(1)
	eventually(t, "the instance is gone", pi.isLost)
}

// TestFilterDraining: an instance that has served its calls takes no new requests while
// another one can, one instance at a time. It is replaced once its last request has
// ended. After ten minutes the requests that are still there lose their context
// (RZ-PLG-005).
func TestFilterDraining(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 3)
	all := inService(f)
	a, b := begun(t, f), begun(t, f)
	begun(t, f)
	all[0].inst.calls, all[1].inst.calls = recycleAfter, recycleAfter
	pass(t, f, phase.OnResponse, a)
	pass(t, f, phase.OnResponse, b)
	c, d, e := begun(t, f), begun(t, f), begun(t, f)
	if got, want := [3]int{home(c).number, home(d).number, home(e).number}, [3]int{2, 3, 2}; got != want {
		t.Errorf("new requests went to the instances %v, want %v", got, want)
	}
	pass(t, f, phase.OnLog, a)
	eventually(t, "a new instance is in service", func() bool { return len(inService(f)) == 3 && all[0].isLost() })

	pass(t, f, phase.OnLog, b)
	if got := home(begun(t, f)).number; got != 4 {
		t.Errorf("a new request went to instance %d, want the new one", got)
	}
	h.clk.Advance(drainTimeout - 1)
	pass(t, f, phase.OnResponse, c)
	h.clk.Advance(1)
	eventually(t, "the instance is replaced", func() bool { return len(inService(f)) == 3 && all[1].isLost() })
	for _, x := range []*filtertest.Exchange{c, e} {
		if r := refusedWith(t, f, phase.OnResponse, x, CodeNoInstance); !errors.Is(r.Err, errInstanceReplaced) {
			t.Errorf("a request of the instance = %v, want that it was replaced", r.Err)
		}
		pass(t, f, phase.OnLog, x)
	}
	pass(t, f, phase.OnResponse, d)
	h.wantFailures(map[string]int{CodeNoInstance: 2})
}

// TestFilterHotSwap: a Policy that stays as it is keeps its pool and every context in
// it. One with another config gets a pool beside the old one, which keeps its instances
// until a request comes to the new snapshot, since the Node may refuse that before. Then
// it gives back those without a request and goes on with the others. They end with the
// last snapshot of the old config, at the end of a call that runs then, and a request
// that is still there loses its context (RZ-PLG-005).
func TestFilterHotSwap(t *testing.T) {
	h := newHarness(t)
	p := routePlugin(farewell(), 3)
	old := h.filter(p, buildOpts{})
	hold(t, old.pool, 3)
	x, y := begun(t, old), begun(t, old)
	same := h.filter(p, buildOpts{previous: old})
	if same.pool != old.pool {
		t.Error("an unchanged Policy got another pool")
	}
	pass(t, same, phase.OnResponse, x)
	_ = same.Close()

	p.config = map[string]any{"v": 2}
	_ = h.filter(p, buildOpts{}).Close() // Its Revision is refused.
	others := strings.Count(h.logs.String(), "goodbye")
	next := h.filter(p, buildOpts{})
	if next.pool == old.pool {
		t.Fatal("another config runs in the old pool")
	}
	if got := len(inService(old)); got != 3 {
		t.Errorf("the old pool has %d instances before its successor serves, want 3", got)
	}
	begun(t, next)
	eventually(t, "the old pool is down to the 2 instances with a request", func() bool { return instances(old.pool) == 2 })
	old.pool.fill(t.Context())
	pass(t, old, phase.OnResponse, x)
	if got := instances(old.pool); got != 2 {
		t.Errorf("the old pool has %d instances, want no new one", got)
	}
	running := home(y)
	end := occupy(t, old, running)
	_ = old.Close()
	if !home(x).isLost() || running.isLost() {
		t.Errorf("after the last snapshot: the free instance is gone %v, the one with a call %v; want only the first", home(x).isLost(), running.isLost())
	}
	if r := refusedWith(t, old, phase.OnLog, x, CodeNoInstance); !errors.Is(r.Err, errPoolClosed) {
		t.Errorf("a request of the old pool = %v, want that it is closed", r.Err)
	}
	end()
	refusedWith(t, old, phase.OnResponse, y, CodeNoInstance)
	if got := strings.Count(h.logs.String(), "goodbye") - others; got != 3 {
		t.Errorf("%d instances of the old pool ended with their last callbacks, want 3", got)
	}
	eventually(t, "the memory is that of the new pool alone", func() bool {
		return h.e.Reserved() == int64(instances(next.pool))*DefaultMemoryBytes
	})
	begun(t, next)
}

// TestFilterLateRequest: a request of an older snapshot that comes to its first Phase of
// the filter after the swap gets an instance of the old pool, which grows with such
// requests again.
func TestFilterLateRequest(t *testing.T) {
	h := newHarness(t)
	p := routePlugin(ht.NewFilter(newest), 3)
	old := h.filter(p, buildOpts{})
	p.config = map[string]any{"v": 2}
	begun(t, h.filter(p, buildOpts{}))
	eventually(t, "the old pool is replaced", func() bool {
		old.pool.mu.Lock()
		defer old.pool.mu.Unlock()
		return old.pool.pw.replaced
	})
	x := begun(t, old)
	eventually(t, "the old pool has an idle instance", func() bool { return len(inService(old)) == 2 })
	pass(t, old, phase.OnResponse, x)
	h.wantFailures(map[string]int{})
}

// TestFilterPools: the filters of two Policies never share an instance, however alike
// they are, since a filter also works between requests.
func TestFilterPools(t *testing.T) {
	h := newHarness(t)
	p := routePlugin(ht.NewFilter(newest), 2)
	q := p
	q.policy = "other"
	b := h.bundleOf(p, q)
	var pools []*pool
	for _, name := range []string{p.policy, q.policy, p.policy} {
		f, err := h.buildAny(t.Context(), b, name, buildOpts{})
		if err != nil {
			t.Fatal(err)
		}
		pf := f.(*pwFilter)
		t.Cleanup(func() { _ = pf.Close() })
		pools = append(pools, pf.pool)
	}
	if pools[0] == pools[1] || pools[0] != pools[2] {
		t.Error("want a pool for each Policy, and one for two Filters of the same Policy")
	}
}

// fills has the pool manager make what the pool of f is to hold, and returns when n
// instances are in service, which are all that the pool holds.
func fills(t *testing.T, step string, f *pwFilter, n int) {
	t.Helper()
	f.pool.fill(t.Context())
	eventually(t, step, func() bool { return len(inService(f)) == n && instances(f.pool) == n })
}

// TestFilterPoolGrowth: a pool gets an instance for each request and some idle ones, so
// that requests seldom wait for each other, but only while that takes no more than half
// of the Node cap. Past that it grows for calls of requests that run at a time, for
// instances that can take no more requests, and for a call that waits for its instance
// for longer than a new request does, and never for the ticks of its instances.
func TestFilterPoolGrowth(t *testing.T) {
	// taken returns the Filter of a pool of up to 8 instances beside others that leave
	// half of the Node cap free but for n.
	taken := func(t *testing.T, n int) (*harness, *pwFilter) {
		h := newHarness(t)
		f := h.filter(routePlugin(ht.NewFilter(newest), 8), buildOpts{})
		if !h.e.reserve(h.e.nodeCap*spreadShare/100-int64(n)*DefaultMemoryBytes, false) {
			t.Fatal("the other instances do not fit")
		}
		return h, f
	}
	t.Run("requests", func(t *testing.T) {
		_, f := taken(t, 3)
		for _, want := range []int{2, 3, 3, 3, 3} {
			begun(t, f)
			fills(t, "the pool holds an instance for each request and an idle one, and 3 at most", f, want)
		}
	})
	// pair returns the Filter of a pool that has the instances of half the cap, two,
	// and a request on one of them.
	pair := func(t *testing.T) (*harness, *pwFilter, *filtertest.Exchange) {
		h, f := taken(t, 2)
		x := begun(t, f)
		fills(t, "the pool holds an idle instance", f, 2)
		return h, f, x
	}
	t.Run("calls at a time", func(t *testing.T) {
		_, f, _ := pair(t)
		for _, pi := range inService(f) {
			defer occupyAs(t, f, pi, pwLater)()
		}
		if r := run(f, phase.OnRequestHeaders, posted(nil, "")); r.Outcome != filter.Continue {
			t.Errorf("a request while each instance has a call = %+v (%v), want a new instance for it", r, r.Err)
		}
	})
	t.Run("ticks", func(t *testing.T) {
		_, f, _ := pair(t)
		for _, pi := range inService(f) {
			defer occupy(t, f, pi)()
		}
		fills(t, "the pool stays as it is", f, 2)
	})
	t.Run("full instances", func(t *testing.T) {
		_, f, _ := pair(t)
		for range 2*contextsPerInstance - 1 {
			begun(t, f)
		}
		if r := run(f, phase.OnRequestHeaders, posted(nil, "")); r.Outcome != filter.Continue {
			t.Errorf("a request while no instance can take one = %+v (%v), want a new instance for it", r, r.Err)
		}
	})
	t.Run("a call that waits for long", func(t *testing.T) {
		h, f, x := pair(t)
		defer occupy(t, f, home(x))()
		done := h.waiting(f, phase.OnResponse, x, 1)
		h.passes(poolWait, 1)
		fills(t, "the pool has one more instance while the call waits", f, 3)
		h.clk.Advance(DefaultTimeout - poolWait)
		if r := <-done; r.Code != CodeNoInstance {
			t.Errorf("a call to an instance with another = %+v (%v), want %s", r, r.Err, CodeNoInstance)
		}
		fills(t, "a wait asks for one instance", f, 3)
	})
	t.Run("hot-swap", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			room int
			want int
		}{
			{"with room", 16, 5},
			{"past half of the cap", 5, 2},
		} {
			h, f := taken(t, tc.room)
			for n := range 4 {
				begun(t, f)
				fills(t, tc.name+": the pool holds an instance for each request and an idle one", f, n+2)
			}
			p := routePlugin(ht.NewFilter(newest), 8)
			p.config = map[string]any{"v": 2}
			if got := instances(h.filter(p, buildOpts{}).pool); got != tc.want {
				t.Errorf("%s: the successor starts with %d instances, want %d", tc.name, got, tc.want)
			}
		}
	})
}

// TestFilterForgetsLater: the end of a request never waits for an instance with a call.
// The pool manager has the filter forget the request once the instance is free, and
// however many they are.
func TestFilterForgetsLater(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 1)
	pi := sole(t, f)
	const n = 3*tendTurns + 1
	var xs []*filtertest.Exchange
	for range n {
		xs = append(xs, begun(t, f))
	}
	end := occupy(t, f, pi)
	for _, x := range xs {
		f.Finish(t.Context(), x)
		if x.State != nil {
			t.Fatal("a request kept its state after its end")
		}
	}
	if got := len(pi.ended); got != n || pi.pinned != n {
		t.Errorf("%d of %d contexts wait for their end, want %d", got, pi.pinned, n)
	}
	end()
	eventually(t, "the filter has forgotten the requests", func() bool {
		f.pool.mu.Lock()
		defer f.pool.mu.Unlock()
		return pi.pinned == 0 && !pi.running
	})
	trace := ht.Trace(newest, pi.mem())
	for _, call := range []string{"proxy_on_done(", "proxy_on_delete("} {
		if got := len(slices.DeleteFunc(slices.Clone(trace), func(s string) bool { return !strings.HasPrefix(s, call) })); got != n {
			t.Errorf("calls of %s) = %d, want %d", call, got, n)
		}
	}
	if f.pool.busy != 0 || len(f.pool.pw.care) != 0 {
		t.Errorf("the pool counts %d busy instances, and cares for %d, want none", f.pool.busy, len(f.pool.pw.care))
	}
}

// TestFilterEndsWithItsRequests: an instance that is retired runs the last callbacks of
// the requests that are over first and those of its root context after them.
func TestFilterEndsWithItsRequests(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, fnLog)
	for _, name := range []string{"proxy_on_done", "proxy_on_delete"} {
		root, request := g.Drop(fnLog, proxywasm.LevelInfo, name+" of the root"), g.Drop(fnLog, proxywasm.LevelInfo, name+" of a request")
		body := [][]byte{ht.LocalGet(0), ht.I32Const(rootContext), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), root, ht.Op(ht.OpElse), request, ht.End()}
		if name == "proxy_on_done" {
			body = append(body, ht.I32Const(1))
		}
		g.On(name, nil, body...)
	}
	f := h.fullPool(g, 1)
	x := begun(t, f)
	end := occupy(t, f, home(x))
	f.Finish(t.Context(), x)
	_ = f.Close()
	end()
	var got []string
	for line := range strings.Lines(h.logs.String()) {
		if _, rest, ok := strings.Cut(line, "proxy_on_"); ok {
			name, _, _ := strings.Cut(rest, `"`)
			got = append(got, name)
		}
	}
	if want := []string{"done of a request", "delete of a request", "done of the root", "delete of the root"}; !slices.Equal(got, want) {
		t.Errorf("last callbacks = %q, want %q", got, want)
	}
}

// TestFilterTrim: what a handover takes from a pool of filters are instances without a
// request, down to its busy ones and those that it keeps idle.
func TestFilterTrim(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 6)
	x, y := begun(t, f), begun(t, f)
	h.clk.Advance(time.Hour)
	h.e.setCap(DefaultMemoryBytes)
	h.e.Trim(t.Context(), true)
	if got, want := len(inService(f)), 2+idleTarget(2); got != want {
		t.Errorf("instances after the trim = %d, want %d", got, want)
	}
	pass(t, f, phase.OnResponse, x)
	pass(t, f, phase.OnResponse, y)
	h.wantFailures(map[string]int{})
}

// TestFilterGauges: an instance is busy as long as a request has a context there, with
// or without a call.
func TestFilterGauges(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(ht.NewFilter(newest), 3)
	rec := h.rec("pol")
	gauges := func(step string, idle, busy int64) {
		t.Helper()
		h.e.PublishMetrics()
		if got := [3]int64{rec.idle.v.Load(), rec.busy.v.Load(), rec.reserved.v.Load() / DefaultMemoryBytes}; got != [3]int64{idle, busy, 3} {
			t.Errorf("%s: idle, busy and reserved instances = %v, want [%d %d 3]", step, got, idle, busy)
		}
	}
	gauges("at the start", 3, 0)
	a, b := begun(t, f), begun(t, f)
	begun(t, f)
	begun(t, f)
	gauges("four requests", 0, 3)
	pass(t, f, phase.OnLog, b)
	gauges("the only one of an instance ended", 1, 2)
	f.Finish(t.Context(), a)
	gauges("one of two ended", 1, 2)
}
