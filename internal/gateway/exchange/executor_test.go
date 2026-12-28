// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The real executor (internal/gateway/executor) drives the exchange
// through a whole request, so the RequestState contract is checked as the
// data plane uses it.

// step is a scripted Filter answer for one Phase.
type step func(ctx context.Context, x filter.Exchange) filter.Result

// scripted is a Filter that logs its calls and answers from its script.
type scripted struct {
	name   string
	log    *callLog
	script map[phase.Phase]step
}

func (s *scripted) Handle(ctx context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
	s.log.add(s.name + "." + ph.String())
	if fn := s.script[ph]; fn != nil {
		return fn(ctx, x)
	}
	return filter.Next()
}

// finishing is a scripted Filter with Finish.
type finishing struct {
	scripted
	finish func(x filter.Exchange)
}

func (f *finishing) Finish(_ context.Context, x filter.Exchange) { f.finish(x) }

// callLog is a goroutine-safe ordered log.
type callLog struct {
	mu  sync.Mutex
	evs []string
}

func (l *callLog) add(s string) {
	l.mu.Lock()
	l.evs = append(l.evs, s)
	l.mu.Unlock()
}

func (l *callLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.evs)
}

// compiled returns a compiled Policy over f.
func compiled(name string, class phase.Class, scope phase.Scope, f filter.Filter, phases ...phase.Phase) *snapshot.Policy {
	set := phase.Of(phases...)
	first, _ := set.First()
	return &snapshot.Policy{
		Name: name, Type: v1alpha1.PolicyTypeHeaders, Class: class, Scope: scope, FailureMode: v1alpha1.FailureModeClosed,
		FirstPhase: first, Phases: set, Filter: f,
	}
}

// chainOf compiles client Policies in request order and the leg chain of the
// Upstream orders, as internal/gateway/compile does: per-Phase lists, response
// Phases reversed.
func chainOf(client, legPs []*snapshot.Policy) *snapshot.Chain {
	const upstream = "orders"
	lists := func(ps []*snapshot.Policy) [phase.Count][]*snapshot.Policy {
		var out [phase.Count][]*snapshot.Policy
		for ph := range phase.Count {
			for _, p := range ps {
				if p.Phases.Has(ph) {
					out[ph] = append(out[ph], p)
				}
			}
			if ph.IsResponse() {
				slices.Reverse(out[ph])
			}
		}
		return out
	}
	c := &snapshot.Chain{Client: lists(client), Policies: client, Legs: map[string]*snapshot.LegChain{}}
	for i, p := range client {
		p.Index, p.Position = i, i
		if p.Authenticates() {
			c.AuthPolicies++
		}
	}
	for i, p := range legPs {
		p.Index, p.Position = i, i
	}
	c.Legs[upstream] = &snapshot.LegChain{Upstream: upstream, Phases: lists(legPs)}
	return c
}

// requestFixture is a Route chain of cors, auth, quota, a body-reading
// authz with a CEL when on request.body, validation and an upstream-leg
// headers Policy.
type requestFixture struct {
	log        *callLog
	ch         *snapshot.Chain
	rejected   []bool
	validation *scripted
}

func newRequestFixture(t *testing.T) *requestFixture {
	t.Helper()
	rf := &requestFixture{log: &callLog{}}
	when := celtest.Program(t, expr.Site{
		Place: expr.PlacePolicyWhen, Scope: phase.ScopeRoute, PolicyType: v1alpha1.PolicyTypeAuthzCEL,
		FirstPhase: phase.OnRequestBody, GatesBody: true,
	}, `request.body.kind == "order" && consumer.name == "acme"`)
	cors := &scripted{name: "cors", log: rf.log, script: map[phase.Phase]step{
		phase.OnRequestHeaders: func(_ context.Context, x filter.Exchange) filter.Result {
			*x.PolicyState() = "preflight-checked"
			return filter.Next()
		},
		phase.OnResponse: func(_ context.Context, x filter.Exchange) filter.Result {
			if *x.PolicyState() != "preflight-checked" {
				t.Errorf("cors slot in onResponse = %v", *x.PolicyState())
			}
			x.Message().Header().Set("Access-Control-Allow-Origin", "*")
			return filter.Next()
		},
	}}
	auth := &scripted{name: "auth", log: rf.log, script: map[phase.Phase]step{
		phase.OnRequestHeaders: func(_ context.Context, x filter.Exchange) filter.Result {
			if err := x.SetIdentity(&filter.Identity{Method: filter.MethodAPIKey, Consumer: &expr.Consumer{Name: "acme"}}); err != nil {
				return filter.Undecided("RZ-AUTH-002", err)
			}
			return filter.Next()
		},
	}}
	quota := &finishing{
		scripted: scripted{name: "quota", log: rf.log},
		finish:   func(x filter.Exchange) { rf.rejected = append(rf.rejected, x.Final().RejectedAfter) },
	}
	authz := &scripted{name: "authz", log: rf.log}
	rf.validation = &scripted{name: "validation", log: rf.log}
	headers := &scripted{name: "headers-up", log: rf.log, script: map[phase.Phase]step{
		phase.OnUpstreamRequest: func(_ context.Context, x filter.Exchange) filter.Result {
			x.Message().Header().Set("X-Consumer", x.Vars().Consumer.Name)
			return filter.Next()
		},
	}}
	authzP := compiled("authz", phase.ClassAuthz, phase.ScopeRoute, authz, phase.OnRequestBody)
	authzP.When = when
	rf.ch = chainOf([]*snapshot.Policy{
		compiled("cors", phase.ClassCORS, phase.ScopeRoute, cors, phase.OnRequestHeaders, phase.OnResponse),
		compiled("auth", phase.ClassAuth, phase.ScopeRoute, auth, phase.OnRequestHeaders),
		authzP,
		compiled("quota", phase.ClassAdmission, phase.ScopeRoute, quota, phase.OnRequestHeaders, phase.OnLog),
		compiled("validation", phase.ClassValidation, phase.ScopeRoute, rf.validation, phase.OnRequestBody),
	}, []*snapshot.Policy{
		compiled("headers-up", phase.ClassTransform, phase.ScopeUpstream, headers, phase.OnUpstreamRequest),
	})
	return rf
}

// TestExecutorDrivesExchange runs a request through every Phase with the
// real executor: identity reaches later CEL, a when reading request.body
// sees the gated body, PolicyState slots persist across Phases, a leg
// writes its outgoing request, onResponse edits the response, and a
// request no later Policy rejected leaves Final.RejectedAfter false.
func TestExecutorDrivesExchange(t *testing.T) {
	rf := newRequestFixture(t)
	f := newFixture(t)
	rt := testRoute("orders", snapshot.BodyNeeds{RequestGate: true, StrictJSON: true})
	rt.Chain = *rf.ch
	x := f.routed(serverRequest(http.MethodPost, "/v1/orders", `{"kind":"order"}`, jsonHeader()), rt)
	defer f.pool.Put(x)
	ctx := context.Background()
	run := executor.New(executor.Deps{}).Begin(x, &rt.Chain, nil)
	defer run.Release()
	if resp := run.Request(ctx, phase.OnRequestHeaders); resp != nil {
		t.Fatalf("onRequestHeaders responded %+v", resp)
	}
	if err := x.PrepareBody(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ph := range []phase.Phase{phase.OnRequestBody, phase.OnRoute} {
		if resp := run.Request(ctx, ph); resp != nil {
			t.Fatalf("%s responded %+v", ph, resp)
		}
	}
	o := x.Outbound()
	o.Hooks = run
	lr := o.Hooks.BeginLeg(ctx, "orders", "")
	out := outgoing(t, x)
	if resp := lr.OnUpstreamRequest(ctx, &filter.Leg{Upstream: "orders", Attempt: 1, Request: out}); resp != nil {
		t.Fatalf("onUpstreamRequest responded %+v", resp)
	}
	lr.End(ctx)
	x.SetResponse(&snapshot.UpstreamResponse{Status: http.StatusOK, Header: http.Header{}, Upstream: "orders"})
	if repl := run.Response(ctx, executor.ResponseUpstream); repl != nil {
		t.Fatalf("onResponse replaced the response with %+v", repl)
	}
	x.SetFinal(filter.Final{Status: http.StatusOK, Committed: true}, 0)
	run.Log(ctx)

	want := []string{
		"cors.onRequestHeaders", "auth.onRequestHeaders", "quota.onRequestHeaders",
		"authz.onRequestBody", "validation.onRequestBody", "headers-up.onUpstreamRequest",
		"cors.onResponse", "quota.onLog",
	}
	if got := rf.log.list(); !slices.Equal(got, want) {
		t.Errorf("calls\n got %v\nwant %v", got, want)
	}
	if out.Header.Get("X-Consumer") != "acme" {
		t.Errorf("the leg's outgoing request = %v", out.Header)
	}
	if x.Reply().Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Error("onResponse edits did not reach the response")
	}
	if !slices.Equal(rf.rejected, []bool{false}) {
		t.Errorf("quota Finish saw RejectedAfter %v, want [false]", rf.rejected)
	}
	if _, _, _, ok := x.ShortCircuit(); ok || len(x.FailureModes()) != 0 {
		t.Error("a request without a short-circuit or failure recorded one")
	}
}

// TestExecutorShortCircuitFeedsRecords checks that a later Policy's denial
// recorded through the executor is the access record's short_circuit and
// makes Final.RejectedAfter true for the earlier quota (refund), and that
// a closed failure is listed in failure_modes.
func TestExecutorShortCircuitFeedsRecords(t *testing.T) {
	rf := newRequestFixture(t)
	rf.validation.script = map[phase.Phase]step{
		phase.OnRequestBody: func(context.Context, filter.Exchange) filter.Result {
			return filter.Deny(http.StatusBadRequest, "RZ-RT-009", nil)
		},
	}
	f := newFixture(t)
	rt := testRoute("orders", snapshot.BodyNeeds{RequestGate: true, StrictJSON: true})
	rt.Chain = *rf.ch
	x := f.routed(serverRequest(http.MethodPost, "/v1/orders", `{"kind":"other"}`, jsonHeader()), rt)
	defer f.pool.Put(x)
	ctx := context.Background()
	run := executor.New(executor.Deps{}).Begin(x, &rt.Chain, nil)
	defer run.Release()
	run.Request(ctx, phase.OnRequestHeaders)
	if err := x.PrepareBody(ctx); err != nil {
		t.Fatal(err)
	}
	resp := run.Request(ctx, phase.OnRequestBody)
	if resp == nil || resp.Status != http.StatusBadRequest {
		t.Fatalf("onRequestBody = %+v, want the 400", resp)
	}
	x.SetGenerated(resp)
	run.Response(ctx, executor.ResponseGenerated)
	x.SetFinal(filter.Final{Status: resp.Status, Code: resp.Code, Committed: true}, 0)
	run.Log(ctx)
	if name, ph, status, ok := x.ShortCircuit(); !ok || name != "validation" || ph != phase.OnRequestBody || status != http.StatusBadRequest {
		t.Errorf("ShortCircuit() = %q %s %d %v", name, ph, status, ok)
	}
	if !slices.Equal(rf.rejected, []bool{true}) {
		t.Errorf("quota Finish saw RejectedAfter %v, want [true]", rf.rejected)
	}
	if slices.Contains(rf.log.list(), "authz.onRequestBody") {
		t.Error(`authz ran although its when (request.body.kind == "order") is false`)
	}
	x.Enter(rf.ch.Policies[0], phase.OnResponse, nil)
	x.RecordFailure(rf.ch.Policies[0], phase.OnResponse, v1alpha1.FailureModeClosed)
	if fm := x.FailureModes(); len(fm) != 1 || fm[0].Policy != "cors" || fm[0].Mode != "closed" {
		t.Errorf("FailureModes() = %+v", fm)
	}
}

// TestWhenReadsTheResponseBodyOfALeg checks an Upstream-scoped Policy whose
// spec.when reads response.body before any Filter did: the decision is the
// body's, and the client still gets that body from its first byte on.
func TestWhenReadsTheResponseBodyOfALeg(t *testing.T) {
	when := celtest.Program(t, expr.Site{
		Place: expr.PlacePolicyWhen, Scope: phase.ScopeUpstream, PolicyType: v1alpha1.PolicyTypeTransformResponse,
		FirstPhase: phase.OnUpstreamResponseBody, GatesBody: true,
	}, `response.body.n == 2`)
	for body, runs := range map[string]bool{`{"n":1}`: false, `{"n":2}`: true} {
		t.Run(body, func(t *testing.T) {
			f, calls := newFixture(t), &callLog{}
			p := compiled("p", phase.ClassTransform, phase.ScopeUpstream, &scripted{name: "p", log: calls}, phase.OnUpstreamResponseBody)
			p.When = when
			x := f.routed(serverRequest(http.MethodGet, "/", "", nil), testRoute("orders", snapshot.BodyNeeds{ResponseJSON: true}))
			defer f.pool.Put(x)
			run := executor.New(executor.Deps{}).Begin(x, chainOf(nil, []*snapshot.Policy{p}), nil)
			defer run.Release()
			l := run.BeginLeg(t.Context(), "orders", "")
			defer l.End(t.Context())
			resp, _ := upstreamResponse(http.StatusOK, body)
			if got := l.OnUpstreamResponseBody(t.Context(), &filter.Leg{Upstream: "orders", Attempt: 1, Response: resp}); got != nil {
				t.Fatalf("the leg ended with %+v", got)
			}
			if ran := len(calls.list()) > 0; ran != runs {
				t.Errorf("the Policy ran: %t, want %t", ran, runs)
			}
			b, err := io.ReadAll(resp.Body)
			if err != nil || string(b) != body {
				t.Errorf("the client gets %q, %v, want %q", b, err, body)
			}
			if err := resp.Body.Close(); err != nil {
				t.Errorf("closing the body: %v", err)
			}
		})
	}
}

// TestLegBodyThatCannotBeRead checks a leg whose response body cannot be read
// to its end once a Policy of the leg reads it whole, in its Filter or in its
// spec.when. Part of the body is gone then, so nothing is left to pass on: the
// leg ends with the code of the failure, whatever the Policy made of it and
// whatever its failureMode says, and no later Policy of the leg gets the
// response. A Policy that cannot decide for it counts as failed closed, any
// other as nothing.
func TestLegBodyThatCannotBeRead(t *testing.T) {
	timedOut, cancel := context.WithCancelCause(t.Context())
	cancel(context.DeadlineExceeded)
	whole := strings.Repeat("x", int(testLimits().MaxResponseBodyBytes)+1)
	reads := func(give filter.Result) *scripted {
		return &scripted{name: "p", log: &callLog{}, script: map[phase.Phase]step{
			phase.OnUpstreamResponseBody: func(ctx context.Context, x filter.Exchange) filter.Result {
				if _, err := x.Message().Body(ctx); err != nil && give.Outcome == filter.CannotDecide {
					return filter.Undecided(give.Code, fmt.Errorf("p: body: %w", err))
				}
				return filter.Next()
			},
		}}
	}
	idle := &scripted{name: "p", log: &callLog{}}
	when := celtest.Program(t, expr.Site{
		Place: expr.PlacePolicyWhen, Scope: phase.ScopeUpstream, PolicyType: v1alpha1.PolicyTypeTransformResponse,
		FirstPhase: phase.OnUpstreamResponseBody, GatesBody: true,
	}, `response.body.a == 1`)
	readers := map[string]struct {
		f         *scripted
		when      expr.Program
		undecided bool
	}{
		"a Filter that cannot decide":  {f: reads(filter.Undecided("", nil)), undecided: true},
		"one with a code of its own":   {f: reads(filter.Undecided("RZ-PLG-001", nil)), undecided: true},
		"a Filter that goes on anyway": {f: reads(filter.Next())},
		"spec.when":                    {f: idle, when: when},
	}
	for name, tc := range map[string]struct {
		header http.Header
		body   string
		// err ends the body; nil is its end.
		err    error
		ctx    context.Context
		budget int64
		step   string
		status int
		code   string
	}{
		"over the limit":                 {body: whole, status: 502, code: "RZ-UP-010"},
		"over the limit of a step":       {body: whole, step: "s", status: 502, code: "RZ-RT-015"},
		"without buffer budget":          {body: whole[:1<<10], budget: 1, status: 503, code: "RZ-RT-004"},
		"past the deadline":              {body: `{"a":`, err: context.DeadlineExceeded, status: 504, code: "RZ-UP-003"},
		"cut by the deadline":            {body: `{"a":`, err: context.Canceled, ctx: timedOut, status: 504, code: "RZ-UP-003"},
		"a step past the deadline":       {body: `{"a":`, err: context.DeadlineExceeded, step: "s", status: 504, code: "RZ-UP-003"},
		"broken off":                     {body: `{"a":`, err: io.ErrUnexpectedEOF, status: 502, code: "RZ-UP-004"},
		"an event stream past the bound": {header: http.Header{"Content-Type": {sse.MediaType}}, body: "data: 1\n\n", err: context.DeadlineExceeded, status: 504, code: "RZ-RT-034"},
	} {
		for reader, r := range readers {
			for _, mode := range []v1alpha1.FailureMode{v1alpha1.FailureModeOpen, v1alpha1.FailureModeClosed} {
				t.Run(name+"/"+reader+"/"+string(mode), func(t *testing.T) {
					budget := int64(1 << 20)
					if tc.budget != 0 {
						budget = tc.budget
					}
					f, later := newFixtureBudget(t, budget), &callLog{}
					p := compiled("p", phase.ClassTransform, phase.ScopeUpstream, r.f, phase.OnUpstreamResponseBody)
					p.FailureMode, p.When = mode, r.when
					// The chain of a leg runs its response Phases in reverse.
					q := compiled("q", phase.ClassTransform, phase.ScopeUpstream, &scripted{name: "q", log: later}, phase.OnUpstreamResponseBody)
					rt := testRoute("orders", snapshot.BodyNeeds{})
					x := f.routed(serverRequest(http.MethodGet, "/", "", nil), rt)
					defer f.pool.Put(x)
					run := executor.New(executor.Deps{}).Begin(x, chainOf(nil, []*snapshot.Policy{q, p}), nil)
					defer run.Release()
					ctx := tc.ctx
					if ctx == nil {
						ctx = t.Context()
					}
					h, end := tc.header, tc.err
					if h == nil {
						h = jsonHeader()
					}
					if end == nil {
						end = io.EOF
					}
					l := run.BeginLeg(ctx, "orders", tc.step)
					got := l.OnUpstreamResponseBody(ctx, &filter.Leg{Upstream: "orders", Step: tc.step, Attempt: 1, Response: &http.Response{
						StatusCode: http.StatusOK, Header: h, ContentLength: -1, Body: &failingBody{b: strings.NewReader(tc.body), err: end},
					}})
					if got == nil || got.Status != tc.status || got.Code != tc.code {
						t.Errorf("the leg ended with %+v, want %d %s", got, tc.status, tc.code)
					}
					if calls := later.list(); len(calls) != 0 {
						t.Errorf("a later Policy got the response: %v", calls)
					}
					// The request takes over what its leg recorded once that ended.
					l.End(ctx)
					failed := x.FailureModes()
					if r.undecided != (len(failed) == 1) || r.undecided && (failed[0].Policy != "p" || failed[0].Mode != "closed") {
						t.Errorf("FailureModes() = %+v, want one closed failure of p: %t", failed, r.undecided)
					}
				})
			}
		}
	}
}
