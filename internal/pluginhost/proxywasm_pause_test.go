// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// pause is what a callback returns to stop its message.
const pause = 1

// pausing runs Phase ph of f for x in ctx beside the test, and returns when the call of
// the filter is over, which has paused the request.
func (h *harness) pausing(ctx context.Context, f *pwFilter, ph phase.Phase, x filter.Exchange) <-chan filter.Result {
	h.t.Helper()
	calls := func() (n int) {
		f.pool.mu.Lock()
		defer f.pool.mu.Unlock()
		for pi := range f.pool.pw.all {
			n += pi.inst.calls
		}
		return n
	}
	before := calls()
	done := make(chan filter.Result, 1)
	go func() { done <- f.Handle(ctx, ph, x) }()
	eventually(h.t, "the call is over", func() bool { return calls() > before })
	return done
}

// wantOutcome fails unless the Phase that done tells of ends with the outcome and the
// code.
func wantOutcome(t *testing.T, what string, done <-chan filter.Result, outcome filter.Outcome, code string) filter.Result {
	t.Helper()
	r := <-done
	if r.Outcome != outcome || r.Code != code {
		t.Errorf("%s = %+v (%v), want %v %q", what, r, r.Err, outcome, code)
	}
	return r
}

// TestFilterPauseWithoutEnd: a filter without a timer has nothing by which it could go
// on with a request that it stops, so it could not decide (RZ-PLG-011), in every Phase
// that it can stop. Its context stays for the Phases that follow.
func TestFilterPauseWithoutEnd(t *testing.T) {
	for _, tc := range []struct {
		name     string
		callback string
		phase    v1alpha1.Phase
		scope    phase.Scope
		x        *filtertest.Exchange
	}{
		{name: "a request without a body", callback: onHeaders, phase: v1alpha1.PhaseOnRequestHeaders, x: posted(nil, "")},
		{name: "a request whose body the Plugin does not see", callback: onHeaders, phase: v1alpha1.PhaseOnRequestHeaders, x: posted(nil, "body")},
		{name: "the body of a request", callback: onBody, phase: v1alpha1.PhaseOnRequestBody, x: posted(nil, "body")},
		{name: "a response", callback: onAnswer, phase: v1alpha1.PhaseOnResponse, x: answered(posted(nil, ""), 200, nil, "")},
		{
			name: "an attempt", callback: onHeaders, phase: v1alpha1.PhaseOnUpstreamRequest, scope: phase.ScopeUpstream,
			x: attempt(posted(nil, "body"), 1, http.Header{}, 4),
		},
		{
			name: "the response to an attempt", callback: onAnswer, phase: v1alpha1.PhaseOnUpstreamResponseHeaders, scope: phase.ScopeUpstream,
			x: arrived(attempt(posted(nil, ""), 1, http.Header{}, 0), 200, nil, "hello"),
		},
		{
			name: "the body of the response to an attempt", callback: onAnswerBody, phase: v1alpha1.PhaseOnUpstreamResponseBody, scope: phase.ScopeUpstream,
			x: arrived(attempt(posted(nil, ""), 1, http.Header{}, 0), 200, nil, "hello"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest)
			g.On(tc.callback, nil, ht.I32Const(pause))
			g.All()
			f := h.filter(filterPlugin(g, tc.phase), buildOpts{scope: tc.scope})
			ph, _ := phase.Parse(tc.phase)
			if r := refusedWith(t, f, ph, tc.x, CodeUndecided); !errors.Is(r.Err, errPauseEndless) {
				t.Errorf("the failure is %q, want %q", r.Err, errPauseEndless)
			}
			h.wantFailures(map[string]int{CodeUndecided: 1})
			if home(tc.x) != sole(t, f) {
				t.Error("the request lost its context")
			}
		})
	}
}

// TestFilterPauseForTheBody: a filter stops the headers to look at the body first. That
// does not stop the message, and what it does in the callback for the body, also to the
// headers, comes before the message goes on.
func TestFilterPauseForTheBody(t *testing.T) {
	for _, tc := range []struct {
		name          string
		headers, body string
		phases        [2]v1alpha1.Phase
		scope         phase.Scope
		x             *filtertest.Exchange
		fields        uint32
	}{
		{
			name: "of a request", headers: onHeaders, body: onBody, fields: mapRequest,
			phases: [2]v1alpha1.Phase{v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody}, x: posted(nil, "body"),
		},
		{
			name: "of a response", headers: onAnswer, body: onAnswerBody, fields: mapResponse, scope: phase.ScopeUpstream,
			phases: [2]v1alpha1.Phase{v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody},
			x:      arrived(attempt(posted(nil, ""), 1, http.Header{}, 0), 200, http.Header{}, "hello"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(newest, fnAddValue)
			added := g.Cell()
			g.On(tc.headers, nil, ht.I32Const(pause))
			g.On(tc.body, nil, g.Do(added, fnAddValue, tc.fields, "x-seen", "1"), ht.I32Const(0))
			g.All()
			f := h.filter(filterPlugin(g, tc.phases[:]...), buildOpts{scope: tc.scope})
			for _, p := range tc.phases {
				ph, _ := phase.Parse(p)
				pass(t, f, ph, tc.x)
			}
			if got := tc.x.Msg.(*filtertest.Message).Hdr.Get("X-Seen"); got != "1" || added.Int(sole(t, f).mem()) != 0 {
				t.Errorf("x-seen = %q after the body, want 1", got)
			}
			h.wantFailures(map[string]int{})
		})
	}
}

// TestFilterPauseEndsInTheCallback: a filter that goes on with the stream of its
// message and returns Pause all the same does not stop it, in every version; to go on
// with the other stream changes nothing.
func TestFilterPauseEndsInTheCallback(t *testing.T) {
	type step struct {
		fn   string
		args []any
	}
	stream := func(id uint32) step { return step{fn: fnContinue, args: []any{id}} }
	for _, tc := range []struct {
		name, version string
		phase         phase.Phase
		step          step
		ends          bool
	}{
		{name: "the request", version: newest, phase: phase.OnRequestHeaders, step: stream(proxywasm.StreamRequest), ends: true},
		{name: "the response", version: newest, phase: phase.OnResponse, step: stream(proxywasm.StreamResponse), ends: true},
		{name: "the response instead of the request", version: newest, phase: phase.OnRequestHeaders, step: stream(proxywasm.StreamResponse)},
		{name: "the request instead of the response", version: newest, phase: phase.OnResponse, step: stream(proxywasm.StreamRequest)},
		{name: "the request of 0.1.0", version: "0.1.0", phase: phase.OnRequestHeaders, step: step{fn: "proxy_continue_request"}, ends: true},
		{name: "the response of 0.1.0", version: "0.1.0", phase: phase.OnResponse, step: step{fn: "proxy_continue_response"}, ends: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewFilter(tc.version, tc.step.fn)
			callback := map[phase.Phase]string{phase.OnRequestHeaders: onHeaders, phase.OnResponse: onAnswer}[tc.phase]
			g.On(callback, nil, g.Drop(tc.step.fn, tc.step.args...), ht.I32Const(pause))
			f := h.fullPool(g, 1)
			x := posted(nil, "")
			if tc.phase == phase.OnResponse {
				x = begun(t, f)
			}
			if tc.ends {
				pass(t, f, tc.phase, x)
			} else {
				refusedWith(t, f, tc.phase, x, CodeUndecided)
			}
		})
	}
}

// timed is a filter that stops every request and has a timer of 100 ms, whose callback
// does act for the context 2, the first one.
func timed(act func(g *ht.Filter) []byte, imports ...string) *ht.Filter {
	g := ht.NewFilter(newest, append([]string{fnTick, fnEffective}, imports...)...)
	g.On("proxy_on_configure", nil, g.Drop(fnTick, 100), ht.I32Const(1))
	g.On(onHeaders, nil, ht.LocalGet(0), ht.I32Const(2), ht.Op(ht.OpI32Eq)) // pause for the first one
	g.On("proxy_on_tick", nil, g.Drop(fnEffective, 2), act(g))
	return g
}

// TestFilterPauseUntilTheTimer: a filter that has a timer may stop a request and go on
// with it from there: it acts for the context of the request then, on its headers, its
// answer and its properties. The request waits without an instance, which serves others
// meanwhile, and the wait is none of the metrics of the call.
func TestFilterPauseUntilTheTimer(t *testing.T) {
	h := newHarness(t)
	g := timed(func(g *ht.Filter) []byte {
		return ht.Code(g.Drop(fnAddValue, mapRequest, "x-late", "1"), g.Drop(fnContinue, proxywasm.StreamRequest))
	}, fnAddValue, fnContinue)
	f := h.fullPool(g, 1)
	x := posted(nil, "")
	done := h.pausing(t.Context(), f, phase.OnRequestHeaders, x)
	other := begun(t, f)
	pass(t, f, phase.OnResponse, other)
	pass(t, f, phase.OnLog, other)

	h.armed(tickMinimum, 1)
	h.clk.Advance(tickMinimum)
	wantOutcome(t, "the request", done, filter.Continue, "")
	if got := x.Hdr.Get("X-Late"); got != "1" {
		t.Errorf("x-late = %q, want what the filter did from its timer", got)
	}
	h.armed(tickMinimum, 1) // the tick is over
	answered(x, 200, nil, "")
	pass(t, f, phase.OnResponse, x)
	pass(t, f, phase.OnLog, x)
	h.wantFailures(map[string]int{})
	for _, d := range append(h.rec("pol").durations[phase.OnRequestHeaders], h.rec("pol").waits...) {
		if d != 0 {
			t.Errorf("a call took %v or waited so long, want the pause left out", d)
		}
	}
	if _, err := x.Message().Body(t.Context()); err != nil {
		t.Errorf("the request does not go on with its own message: %v", err)
	}
}

// TestFilterPauseInLaterPhases: the filter goes on with a response from its timer as it
// does with a request, and the request after one wait may wait again.
func TestFilterPauseInLaterPhases(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, fnTick, fnEffective, fnContinue)
	g.On("proxy_on_configure", nil, g.Drop(fnTick, 100), ht.I32Const(1))
	g.On(onHeaders, nil, ht.I32Const(pause))
	g.On(onAnswer, nil, ht.I32Const(pause))
	g.On("proxy_on_tick", nil, g.Drop(fnEffective, 2), g.Drop(fnContinue, proxywasm.StreamRequest), g.Drop(fnContinue, proxywasm.StreamResponse))
	f := h.fullPool(g, 1)
	x := posted(nil, "")
	for _, ph := range []phase.Phase{phase.OnRequestHeaders, phase.OnResponse} {
		if ph == phase.OnResponse {
			answered(x, 200, nil, "")
		}
		done := h.pausing(t.Context(), f, ph, x)
		h.armed(tickMinimum, 1)
		h.clk.Advance(tickMinimum)
		wantOutcome(t, ph.String(), done, filter.Continue, "")
		h.armed(tickMinimum, 1)
	}
	h.wantFailures(map[string]int{})
}

// TestFilterPauseEndedByAnotherRequest: any callback may go on with a request that
// waits, as long as a timer could do it as well.
func TestFilterPauseEndedByAnotherRequest(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, fnTick, fnEffective, fnContinue)
	g.On("proxy_on_configure", nil, g.Drop(fnTick, 100), ht.I32Const(1))
	g.On(onHeaders, nil, ht.LocalGet(0), ht.I32Const(2), ht.Op(ht.OpI32Eq), ht.If(ht.BlockEmpty), ht.I32Const(pause), ht.Op(ht.OpReturn), ht.End(),
		g.Drop(fnEffective, 2), g.Drop(fnContinue, proxywasm.StreamRequest), ht.I32Const(0))
	f := h.fullPool(g, 1)
	done := h.pausing(t.Context(), f, phase.OnRequestHeaders, posted(nil, ""))
	begun(t, f)
	wantOutcome(t, "the first request", done, filter.Continue, "")
}

// TestFilterPauseEndsWithAnAnswer: a filter may answer a request that waits for it, and
// its answer is that of the Phase.
func TestFilterPauseEndsWithAnAnswer(t *testing.T) {
	h := newHarness(t)
	g := timed(func(g *ht.Filter) []byte { return g.Drop(fnRespond, 403, "", "no", ht.Pairs("x-why", "late"), -1) }, fnRespond)
	f := h.fullPool(g, 1)
	x := posted(nil, "")
	done := h.pausing(t.Context(), f, phase.OnRequestHeaders, x)
	h.armed(tickMinimum, 1)
	h.clk.Advance(tickMinimum)
	r := wantOutcome(t, "the request", done, filter.Respond, "")
	if r.Response == nil || r.Response.Status != 403 || string(r.Response.Body) != "no" || r.Response.Header.Get("X-Why") != "late" {
		t.Errorf("the answer = %+v, want that of the filter", r.Response)
	}
}

// TestFilterPauseAbandoned: a filter that stops its timer leaves the requests that wait
// for it without anything that could go on with them: RZ-PLG-011 for each at once.
func TestFilterPauseAbandoned(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, fnTick)
	g.On("proxy_on_configure", nil, g.Drop(fnTick, 100), ht.I32Const(1))
	g.On(onHeaders, nil, ht.I32Const(pause))
	g.On("proxy_on_tick", nil, g.Drop(fnTick, 0))
	f := h.fullPool(g, 1)
	waits := []<-chan filter.Result{
		h.pausing(t.Context(), f, phase.OnRequestHeaders, posted(nil, "")),
		h.pausing(t.Context(), f, phase.OnRequestHeaders, posted(nil, "")),
	}
	h.armed(tickMinimum, 1)
	h.clk.Advance(tickMinimum)
	for _, done := range waits {
		if r := wantOutcome(t, "a request that waits", done, filter.CannotDecide, CodeUndecided); !errors.Is(r.Err, errPauseAbandoned) {
			t.Errorf("the failure is %q, want %q", r.Err, errPauseAbandoned)
		}
	}
	h.wantFailures(map[string]int{CodeUndecided: 2})
}

// TestFilterPauseOutlastsTheRequest: a request waits for the filter for as long as it
// lasts itself. Its own timeout is a failure of the filter (RZ-PLG-011), and a client
// that has gone is none. The filter still forgets the request after that.
func TestFilterPauseOutlastsTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  map[string]int
	}{
		{"the Route timeout", context.DeadlineExceeded, map[string]int{CodeUndecided: 1}},
		{"the client has gone", nil, map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.fullPool(timed(func(*ht.Filter) []byte { return nil }), 1)
			ctx, cancel := context.WithCancelCause(t.Context())
			x := posted(nil, "")
			done := h.pausing(ctx, f, phase.OnRequestHeaders, x)
			cancel(tc.cause)
			if r := wantOutcome(t, "the request", done, filter.CannotDecide, CodeUndecided); !errors.Is(r.Err, errPauseOver) {
				t.Errorf("the failure is %q, want %q", r.Err, errPauseOver)
			}
			h.wantFailures(tc.want)
			f.Finish(context.WithoutCancel(ctx), x)
			if pi := sole(t, f); len(pi.contexts) != 0 || pi.pinned != 0 {
				t.Errorf("the filter still has %d contexts, want none", len(pi.contexts))
			}
		})
	}
}

// TestFilterPauseOfALostInstance: a request that waits for a filter whose instance
// another call ends gets the code of that at once.
func TestFilterPauseOfALostInstance(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(timed(func(*ht.Filter) []byte { return ht.Op(ht.OpUnreachable) }), 1)
	x := posted(nil, "")
	done := h.pausing(t.Context(), f, phase.OnRequestHeaders, x)
	h.armed(tickMinimum, 1)
	h.clk.Advance(tickMinimum)
	wantOutcome(t, "the request", done, filter.CannotDecide, CodeTrap)
	pass(t, f, phase.OnResponse, answered(x, 200, nil, ""))
	pass(t, f, phase.OnLog, x)
	h.wantFailures(map[string]int{CodeTrap: 2}) // the tick, and the request
}

// TestFilterPauseOfAClosedPool: a request that still waits when the last snapshot with
// its Policy is gone does not wait any longer (RZ-PLG-005).
func TestFilterPauseOfAClosedPool(t *testing.T) {
	h := newHarness(t)
	f := h.fullPool(timed(func(*ht.Filter) []byte { return nil }), 1)
	done := h.pausing(t.Context(), f, phase.OnRequestHeaders, posted(nil, ""))
	_ = f.Close()
	if r := wantOutcome(t, "the request", done, filter.CannotDecide, CodeNoInstance); !errors.Is(r.Err, errPoolClosed) {
		t.Errorf("the failure is %q, want %q", r.Err, errPoolClosed)
	}
}

// TestFilterAnswersAfterTheWait: a filter that answers a request, or goes on with it,
// when that no longer waits for it does nothing to its later Phases.
func TestFilterAnswersAfterTheWait(t *testing.T) {
	h := newHarness(t)
	var answer, goOn ht.Cell
	g := timed(func(g *ht.Filter) []byte {
		answer, goOn = g.Cell(), g.Cell()
		return ht.Code(g.Do(answer, fnRespond, 403, "", "", "", -1), g.Do(goOn, fnContinue, proxywasm.StreamRequest))
	}, fnRespond, fnContinue)
	g.On(onAnswer, nil, ht.I32Const(pause))
	f := h.fullPool(g, 1)
	ctx, cancel := context.WithCancel(t.Context())
	x := posted(nil, "")
	done := h.pausing(ctx, f, phase.OnRequestHeaders, x)
	cancel()
	wantOutcome(t, "the request", done, filter.CannotDecide, CodeUndecided)
	h.armed(tickMinimum, 1)
	h.clk.Advance(tickMinimum)
	h.armed(tickMinimum, 1)
	if m := sole(t, f).mem(); answer.Int(m) != proxywasm.StatusBadArgument || goOn.Int(m) != proxywasm.StatusOK {
		t.Errorf("the late answer got the status %d and the end of the pause %d, want %d and %d",
			answer.Int(m), goOn.Int(m), proxywasm.StatusBadArgument, proxywasm.StatusOK)
	}
	done = h.pausing(t.Context(), f, phase.OnResponse, answered(x, 200, nil, ""))
	_ = f.Close()
	wantOutcome(t, "the response, which waits on its own", done, filter.CannotDecide, CodeNoInstance)
}
