// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the Run of an operation that a session carries
// (docs/architecture/07-multi-protocol.md "Subscriptions"): Admit, Settle, the
// Policies that read a response body, and the stream of a leg alone, Events.

// operation compiles the Policies of a Route whose session carries operations:
// authentication that spec.when skips, two rate limits, a headers Policy, a
// quota, and what logs, stores and finishes.
func operation(h *harness, rl1, rl2, quota *consumer) *snapshot.Chain {
	const admission, transform = phase.ClassAdmission, phase.ClassTransform
	charged := []phase.Phase{phase.OnRequestHeaders, phase.OnLog}
	fin := &finishFilter{fakeFilter: *h.filter("fin", nil)}
	return chain([]*snapshot.Policy{
		policy(spec{name: "auth", class: phase.ClassAuth, phases: charged, f: h.filter("auth", nil), when: &constProgram{ok: false}}),
		policy(spec{name: "rl1", class: admission, typ: v1alpha1.PolicyTypeRateLimit, phases: charged[:1], f: rl1}),
		policy(spec{name: "rl2", class: admission, typ: v1alpha1.PolicyTypeRateLimit, phases: charged[:1], f: rl2}),
		policy(spec{name: "head", class: transform, phases: charged, f: h.filter("head", nil)}),
		policy(spec{name: "quota", class: admission, typ: v1alpha1.PolicyTypeQuota, phases: charged, f: quota}),
		policy(spec{name: "cache", class: phase.ClassCache, typ: v1alpha1.PolicyTypeCache, phases: charged[:1], f: newCacheFilter(h, nil)}),
		policy(spec{name: "fin", class: transform, phases: []phase.Phase{phase.OnRequestBody, phase.OnLog}, f: fin}),
	}, nil)
}

func TestAdmitChargesAndNothingElse(t *testing.T) {
	// An operation passes the rate limits and the quota of the Route, those that
	// follow one another in one round trip. No other Policy of onRequestHeaders
	// runs for it, and that no Policy authenticates it is no 401: its session did.
	h := newHarness(t)
	r := h.e.Begin(h.st, operation(h, h.consumer("rl1"), h.consumer("rl2"), h.consumer("quota")), h.store)
	defer r.Release()
	if resp := r.Admit(t.Context()); resp != nil {
		t.Fatalf("refused with %s", got(resp))
	}
	want := []string{"rl1.prepare", "rl2.prepare", "rl1.complete", "rl2.complete", "quota.prepare", "quota.complete"}
	if evs := h.ev.list(); !slices.Equal(evs, want) || h.store.Trips != 2 {
		t.Errorf("events %v in %d round trips, want %v in 2", evs, h.store.Trips, want)
	}
}

func TestAdmitRefuses(t *testing.T) {
	// The first refusal ends it: what the later ones of its round trip took goes
	// back, the next Policy is not asked, and the record names the one that refused.
	h := newHarness(t)
	h.store.ConsumeFn = func(calls []*statestore.Call) int {
		calls[0].Done, calls[0].GCRA.Allowed = true, false
		return len(calls)
	}
	r := h.e.Begin(h.st, operation(h, h.consumer("rl1"), h.consumer("rl2"), h.consumer("quota")), h.store)
	defer r.Release()
	if resp := r.Admit(t.Context()); got(resp) != "429 RZ-RL-002" {
		t.Errorf("answered %s", got(resp))
	}
	want := []string{"rl1.prepare", "rl2.prepare", "rl1.complete", "rl2.undo"}
	if evs := h.ev.list(); !slices.Equal(evs, want) {
		t.Errorf("events %v, want %v", evs, want)
	}
	if len(h.st.shorts) != 1 || h.st.shorts[0] != (shortRec{"rl1", phase.OnRequestHeaders, 429}) {
		t.Errorf("short-circuits %+v", h.st.shorts)
	}
}

func TestAdmitWithoutAChain(t *testing.T) {
	h := newHarness(t)
	r := h.e.Begin(h.st, nil, nil)
	defer r.Release()
	if resp := r.Admit(t.Context()); resp != nil {
		t.Errorf("answered %s", got(resp))
	}
	r.Settle(t.Context())
	if evs := h.ev.list(); len(evs) != 0 {
		t.Errorf("events %v", evs)
	}
}

func TestSettleIsNoLog(t *testing.T) {
	// The end of an operation has its quota settle what it reserved. onLog runs
	// for the session alone, so nobody else sees it; the Response Cache forgets
	// what the operation made old, and what ran finishes. It happens once.
	h := newHarness(t)
	r := h.e.Begin(h.st, operation(h, h.consumer("rl1"), h.consumer("rl2"), h.consumer("quota")), h.store)
	defer r.Release()
	r.Admit(t.Context())
	r.Request(t.Context(), phase.OnRequestBody)
	seen := len(h.ev.list())
	r.Settle(t.Context())
	r.Settle(t.Context())
	r.Log(t.Context())
	want := []string{"quota.onLog", "cache.invalidate", "fin.finish"}
	if evs := h.ev.list()[seen:]; !slices.Equal(evs, want) {
		t.Errorf("events %v, want %v", evs, want)
	}
}

func TestLiveResponseIsNotTheCaches(t *testing.T) {
	// The Response Cache puts nothing it stored in the place of a subscription's
	// response, and a closed failure replaces that as any other: what runs behind it
	// runs on a generated response.
	h := newHarness(t)
	c := newCacheFilter(h, nil)
	c.sub = cachedResponse()
	ps := append(responseChain(h, c), policy(spec{
		name: "sec", class: phase.ClassCustom, phases: []phase.Phase{phase.OnResponse},
		f: h.filter("sec", map[phase.Phase]result{phase.OnResponse: undecided("")}),
	}))
	r := h.e.Begin(h.st, chain(ps, nil), nil)
	defer r.Release()
	repl := r.Response(t.Context(), ResponseLive)
	if got(repl) != "502 RZ-PLG-001" || h.st.x.Replaced != repl {
		t.Errorf("replacement %s (exchange %v)", got(repl), h.st.x.Replaced)
	}
	if evs, want := h.ev.list(), []string{"sec.onResponse", "cors.onResponse"}; !slices.Equal(evs, want) {
		t.Errorf("events %v, want %v", evs, want)
	}
}

// reading compiles s as a Policy that reads a response body whole.
func reading(s spec) *snapshot.Policy {
	p := policy(s)
	p.ReadsResponse = true
	return p
}

// refsProgram is a constProgram that reads some variables.
type refsProgram struct {
	constProgram
	refs expr.Refs
}

func (p *refsProgram) Refs() expr.Refs { return p.refs }

func TestResultIsForThePoliciesOfABody(t *testing.T) {
	// The response of a session passes the onResponse Policies that read no body,
	// and the result of a query on it those that do, in the order that they have on a
	// request's response. The Response Cache has a part in neither.
	on := []phase.Phase{phase.OnResponse}
	for name, tt := range map[string]struct {
		kind ResponseKind
		// sign is what the first of the Policies that read a body does.
		sign result
		want []string
		repl string
	}{
		"the session":           {ResponseLive, nil, []string{"head.onResponse", "cors.onResponse"}, "no response"},
		"a result":              {ResponseResult, nil, []string{"sign.onResponse", "plug.onResponse", "mask.onResponse"}, "no response"},
		"a result that is lost": {ResponseResult, undecided(""), []string{"sign.onResponse", "plug.onResponse"}, "502 RZ-RT-012"},
		"a Policy's own code":   {ResponseResult, undecided("RZ-PLG-002"), []string{"sign.onResponse", "plug.onResponse"}, "502 RZ-PLG-002"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			c := newCacheFilter(h, nil)
			c.sub = cachedResponse()
			ps := []*snapshot.Policy{
				policy(spec{name: "cors", class: phase.ClassCORS, phases: on, f: h.filter("cors", nil)}),
				policy(spec{name: "cache", class: phase.ClassCache, typ: v1alpha1.PolicyTypeCache, phases: on, f: c}),
				reading(spec{name: "mask", class: phase.ClassTransform, typ: v1alpha1.PolicyTypeTransformResponse, phases: on, f: h.filter("mask", nil)}),
				policy(spec{name: "head", class: phase.ClassTransform, phases: on, f: h.filter("head", nil)}),
				reading(spec{name: "plug", class: phase.ClassCustom, typ: v1alpha1.PolicyTypePlugin, phases: on, f: h.filter("plug", nil)}),
				reading(spec{name: "sign", class: phase.ClassTransform, typ: v1alpha1.PolicyTypeAuthJWTSign, phases: on, f: h.filter("sign", map[phase.Phase]result{phase.OnResponse: tt.sign})}),
			}
			r := h.e.Begin(h.st, chain(ps, nil), nil)
			defer r.Release()
			repl := r.Response(t.Context(), tt.kind)
			if got(repl) != tt.repl || h.st.x.Replaced != repl {
				t.Errorf("replacement %s (exchange %v), want %s", got(repl), h.st.x.Replaced, tt.repl)
			}
			if evs := h.ev.list(); !slices.Equal(evs, tt.want) {
				t.Errorf("events %v, want %v", evs, tt.want)
			}
		})
	}
}

func TestSubscriptionHasNoBody(t *testing.T) {
	// A Policy that reads a response body whole cannot decide on a subscription, in
	// onResponse and in onUpstreamResponseBody of the leg that opens it: a closed one
	// refuses that with the code of a failed response Phase, whatever its class, and an
	// open one misses that Phase and no other. Its Filter is not asked. One whose
	// spec.when leaves the request out has nothing to decide, and a spec.when that reads
	// the response leaves none out, since what it would read is not there.
	const closed, open = v1alpha1.FailureModeClosed, v1alpha1.FailureModeOpen
	failed := func(ph phase.Phase, modes ...v1alpha1.FailureMode) []failRec {
		out := make([]failRec, len(modes))
		for i, m := range modes {
			out[i] = failRec{"p", ph, m}
		}
		return out
	}
	yes := func() expr.Program { return &constProgram{ok: true} }
	for name, tt := range map[string]struct {
		class phase.Class
		mode  v1alpha1.FailureMode
		blind bool
		when  expr.Program
		want  string
		fails []v1alpha1.FailureMode
		// others is set where the other Phases of the Policy run.
		others bool
	}{
		"closed":                       {class: phase.ClassTransform, mode: closed, want: "502 RZ-RT-012", fails: []v1alpha1.FailureMode{closed}, others: true},
		"a closed Plugin":              {class: phase.ClassCustom, mode: closed, want: "502 RZ-RT-012", fails: []v1alpha1.FailureMode{closed}, others: true},
		"open":                         {class: phase.ClassCustom, mode: open, want: "no response", fails: []v1alpha1.FailureMode{open}, others: true},
		"that reads no body":           {class: phase.ClassTransform, mode: closed, blind: true, want: "no response", others: true},
		"with a true spec.when":        {class: phase.ClassTransform, mode: closed, when: yes(), want: "502 RZ-RT-012", fails: []v1alpha1.FailureMode{closed}, others: true},
		"left out by its spec.when":    {class: phase.ClassTransform, mode: closed, when: &constProgram{}, want: "no response"},
		"closed with a failing when":   {class: phase.ClassTransform, mode: closed, when: &constProgram{err: errUndecidedTest}, want: "502 RZ-RT-012", fails: []v1alpha1.FailureMode{closed, closed}, others: true},
		"open with a failing when":     {class: phase.ClassTransform, mode: open, when: &constProgram{err: errUndecidedTest}, want: "no response", fails: []v1alpha1.FailureMode{open}},
		"a spec.when of the response":  {class: phase.ClassTransform, mode: closed, when: &refsProgram{refs: expr.Refs{Vars: expr.VarResponse}}, want: "502 RZ-RT-012", fails: []v1alpha1.FailureMode{closed}},
		"open, a when of the response": {class: phase.ClassTransform, mode: open, when: &refsProgram{refs: expr.Refs{Vars: expr.VarResponse}}, want: "no response", fails: []v1alpha1.FailureMode{open}},
	} {
		of := spec{name: "p", class: tt.class, mode: tt.mode, when: tt.when}
		compiled := func(f filter.Filter, scope phase.Scope, phases ...phase.Phase) (*snapshot.Policy, *probe) {
			of.f, of.scope, of.phases = f, scope, phases
			p := reading(of)
			p.ReadsResponse = !tt.blind
			m, pr := newProbe()
			p.Metrics = m
			return p, pr
		}
		counted := func(mode v1alpha1.FailureMode) (n int64) {
			for _, m := range tt.fails {
				if m == mode {
					n++
				}
			}
			return n
		}
		check := func(t *testing.T, h *harness, st *fakeState, pr *probe, ph phase.Phase, gen *filter.Response) {
			t.Helper()
			if got(gen) != tt.want {
				t.Errorf("answered %s, want %s", got(gen), tt.want)
			}
			if want := failed(ph, tt.fails...); !slices.Equal(st.fails, want) {
				t.Errorf("failures %+v, want %+v", st.fails, want)
			}
			if c, o := pr.failures(ph, emit.ModeClosed), pr.failures(ph, emit.ModeOpen); c != counted(closed) || o != counted(open) {
				t.Errorf("%d closed and %d open failures are counted, want %d and %d", c, o, counted(closed), counted(open))
			}
			if evs := h.ev.list(); len(evs) != 0 {
				t.Errorf("events %v, want no call of the Filter", evs)
			}
			// A closed spec.when that fails has its failure on the span of the call.
			spans := len(tt.fails)
			if spans > 1 {
				spans = 1
			}
			sp := h.tr.named("p")
			if len(sp) != spans || spans == 1 && (sp[0].ended != 1 || sp[0].errType == "" || sp[0].ph != ph) {
				t.Errorf("%d spans %+v, want %d that end with an error", len(sp), sp, spans)
			}
		}
		t.Run(name+" on the Route", func(t *testing.T) {
			h := newHarness(t)
			p, pr := compiled(h.tag("p"), phase.ScopeRoute, phase.OnResponse, phase.OnChunk)
			r := h.e.Begin(h.st, chain([]*snapshot.Policy{p}, nil), nil)
			defer r.Release()
			check(t, h, h.st, pr, phase.OnResponse, r.BeginSubscription(t.Context()))
			if h.st.ph != phase.OnRoute || h.st.cur != nil {
				t.Errorf("the exchange is left in %s, want the request at hand for its legs", h.st.ph)
			}
			s := h.stream(r, nil, nil)
			defer s.Close()
			if out := send(t, s, stream.ToClient, "."); out == ".p" != tt.others {
				t.Errorf("an event leaves as %q, want it changed: %t", out, tt.others)
			}
		})
		t.Run(name+" on the Upstream", func(t *testing.T) {
			h := newHarness(t)
			p, pr := compiled(&fakeFilter{name: "p", ev: h.ev}, phase.ScopeUpstream, phase.OnUpstreamRequest, phase.OnUpstreamResponseBody)
			r := h.e.Begin(h.st, chain(nil, map[string][]*snapshot.Policy{"up": {p}}), nil)
			defer r.Release()
			l := r.BeginLeg(t.Context(), "up", "")
			defer l.End(t.Context())
			leg := &filter.Leg{Upstream: "up", Attempt: 1}
			gen := l.Bodiless(t.Context(), leg)
			st := h.st.legs[0]
			if st.x.LegV != leg {
				t.Error("a spec.when does not see the attempt")
			}
			check(t, h, st, pr, phase.OnUpstreamResponseBody, gen)
			l.OnUpstreamRequest(t.Context(), leg)
			if n := len(h.ev.list()); n == 1 != tt.others {
				t.Errorf("onUpstreamRequest ran %d times, want it to run: %t", n, tt.others)
			}
		})
	}
}

func TestSubscriptionRefusedByTheFirstOfABody(t *testing.T) {
	// The Policies are asked in the order of the Phase, until a closed one refuses.
	h := newHarness(t)
	on := []phase.Phase{phase.OnResponse}
	of := func(name string, mode v1alpha1.FailureMode) *snapshot.Policy {
		return reading(spec{name: name, class: phase.ClassTransform, mode: mode, phases: on, f: h.filter(name, nil)})
	}
	ps := []*snapshot.Policy{of("d", v1alpha1.FailureModeOpen), of("c", v1alpha1.FailureModeClosed), of("b", v1alpha1.FailureModeClosed), of("a", v1alpha1.FailureModeOpen)}
	r := h.e.Begin(h.st, chain(ps, nil), nil)
	defer r.Release()
	if gen := r.BeginSubscription(t.Context()); got(gen) != "502 RZ-RT-012" {
		t.Errorf("answered %s", got(gen))
	}
	want := []failRec{{"a", phase.OnResponse, v1alpha1.FailureModeOpen}, {"b", phase.OnResponse, v1alpha1.FailureModeClosed}}
	if !slices.Equal(h.st.fails, want) {
		t.Errorf("failures %+v, want %+v", h.st.fails, want)
	}
}

func TestSubscriptionWithoutPolicies(t *testing.T) {
	h := newHarness(t)
	r := h.e.Begin(h.st, nil, nil)
	defer r.Release()
	l := r.BeginLeg(t.Context(), "up", "")
	defer l.End(t.Context())
	if gen, leg := r.BeginSubscription(t.Context()), l.Bodiless(t.Context(), &filter.Leg{Upstream: "up", Attempt: 1}); gen != nil || leg != nil {
		t.Errorf("answered %s and %s", got(gen), got(leg))
	}
}

func TestEventsPassTheLegAlone(t *testing.T) {
	// What a leg of a subscription sends passes the onChunk Policies of its
	// Upstream on a stream of its own. Those of the client chain see what the Node
	// makes of it, on the stream of the operation.
	h := newHarness(t)
	client := []*snapshot.Policy{chunkPolicy("c", phase.ScopeRoute, h.tag("c"))}
	legs := map[string][]*snapshot.Policy{"up": {chunkPolicy("u", phase.ScopeUpstream, h.tag("u"))}}
	r := h.e.Begin(h.st, chain(client, legs), nil)
	defer r.Release()
	leg, attempt := h.keep(r)
	s, err := r.Events(leg, nil)
	if err != nil {
		t.Fatal(err)
	}
	whole := h.stream(r, nil, nil)
	if out := send(t, s, stream.ToClient, "."); out != ".u" {
		t.Errorf("an event of the leg leaves as %q", out)
	}
	if out := send(t, whole, stream.ToClient, "."); out != ".c" {
		t.Errorf("a result of the operation leaves as %q", out)
	}
	s.Close()
	leg.End(t.Context())
	if out := send(t, whole, stream.ToClient, "."); out != ".c" {
		t.Errorf("a result behind the end of the leg leaves as %q", out)
	}
	whole.Close()
	if sp := h.tr.named("u"); len(sp) != 1 || sp[0].parent != attempt || sp[0].ended != 1 {
		t.Errorf("spans of the leg's Policy: %+v", sp)
	}
}

func TestEventsWithoutAPolicyOrRoom(t *testing.T) {
	h := newHarness(t)
	client := []*snapshot.Policy{chunkPolicy("c", phase.ScopeRoute, h.tag("c"))}
	legs := map[string][]*snapshot.Policy{"up": {chunkPolicy("u", phase.ScopeUpstream, h.tag("u"))}}
	r := h.e.Begin(h.st, chain(client, legs), nil)
	defer r.Release()
	if s, err := r.Events(nil, nil); s != nil || err != nil {
		t.Errorf("a leg that no Policy waits for has the stream %v, %v", s, err)
	}
	leg, _ := h.keep(r)
	defer leg.End(t.Context())
	h.st.streams.spent.Store(true)
	s, err := r.Events(leg, nil)
	if code, _ := errcode.CodeOf(err); s != nil || code != CodeBudget {
		t.Errorf("without room: %v, %v", s, err)
	}
}
