// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"net/http"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ResponseKind says what produced the client response onResponse runs
// on.
type ResponseKind uint8

// Response kinds.
const (
	// ResponseUpstream is an Upstream response: plain upstreams (a 5xx
	// included) or a merged composition. Every onResponse Policy runs.
	ResponseUpstream ResponseKind = iota
	// ResponseGenerated is a Filter short-circuit (including an
	// onUpstreamRequest one that became the response) or a Node-generated
	// response that is not an Upstream failure, such as 413 RZ-RT-003 or
	// 504 RZ-RT-007. transform.response, auth.jwt-sign, cache and
	// ai.semantic-cache do not run on it, unless a request Phase's
	// short-circuit is a response the Response Cache or the Semantic Cache
	// serves (filter.Response.Cached), on which every onResponse Policy runs.
	ResponseGenerated
	// ResponseUpstreamError is Node-generated after the Upstream leg failed
	// (an RZ-UP code, the breaker included), or where no provider of a model
	// answers (RZ-AI-004, 005 and 013). transform.response, auth.jwt-sign and
	// ai.semantic-cache do not run on it; cache does, so stale-if-error can
	// replace it.
	ResponseUpstreamError
	// ResponseLive is the header section before the events of a GraphQL
	// subscription, or that opens a session of operations
	// (snapshot.UpstreamResponse.Live). cache and the Policies that read a
	// response body whole do not run on it.
	ResponseLive
	// ResponseResult is the one result of a query or a mutation that a session
	// carries. The Policies that read a response body whole run on it, as on that of
	// an Upstream, and no others: these ran on the ResponseLive of the session.
	ResponseResult
)

// Run is one request's Filter Chain execution over its client
// RequestState. It is used by the request goroutine only, except BeginLeg,
// which concurrent legs may call, and the Chains Chunks returns, which the
// goroutines of a stream call. Run implements snapshot.LegHooks, so the
// handler passes it as snapshot.Outbound.Hooks.
//
// The handler calls Request for onRequestHeaders, onRequestBody and
// onRoute, BeginLeg through the Forwarder, Response for onResponse, Chunks
// for the onChunk Policies of a stream, Log for onLog and Finish once every
// stream is closed, or Withdraw for a request that leaves no trace, and Release
// after every leg has ended.
type Run struct {
	cursor

	chain *snapshot.Chain
	legs  map[string]*snapshot.LegChain
	store statestore.Store
	// generated is set once a request Phase produced the response; served
	// instead when that response is one the Response Cache or the Semantic
	// Cache serves (filter.Response.Cached), which is no generated response.
	generated, served bool
	logged            bool

	// legMu serializes RequestState.Leg for concurrent legs.
	legMu sync.Mutex
	// chunkMu serializes the onChunk calls of the request's streams, and
	// with them the end of a leg whose Policies they call. early is the Chain of
	// a stream that was open before the leg.
	chunkMu sync.Mutex
	early   *chunks

	// Consumptive batching scratch (reused through the pool).
	members []member
	calls   []statestore.Call
	ptrs    []*statestore.Call
	pend    []int
	// noBudget stands in when the RequestState has no budget.
	noBudget statestore.RequestBudget
}

var _ snapshot.LegHooks = (*Run)(nil)

// Begin starts the execution of route chain ch over rs, the request's
// client state. store is the main State Store (snapshot.Snapshot.StateStore)
// the consumptive batch calls; nil when the snapshot has none, which makes
// every prepared call RZ-STS-004. ch may be nil (no Policy).
func (e *Executor) Begin(rs snapshot.RequestState, ch *snapshot.Chain, store statestore.Store) *Run {
	r, _ := e.runs.Get().(*Run)
	if r == nil {
		r = new(Run)
	}
	r.bind(e, rs)
	r.chain, r.store = ch, store
	if ch != nil {
		r.legs = ch.Legs
	}
	return r
}

// BeginLegs starts an execution that only runs upstream legs, over legs
// (snapshot.Snapshot.LegChains): the replay path, whose synthetic
// exchange has no client Phases.
func (e *Executor) BeginLegs(rs snapshot.RequestState, legs map[string]*snapshot.LegChain) *Run {
	r := e.Begin(rs, nil, nil)
	r.legs = legs
	return r
}

// Release returns r to its pool. Every LegRun must have ended; the handler
// releases the client RequestState itself.
func (r *Run) Release() {
	e := r.e
	r.reset()
	r.chain, r.legs, r.store, r.early = nil, nil, nil, nil
	r.generated, r.served, r.logged = false, false, false
	r.noBudget = statestore.RequestBudget{}
	if e != nil {
		e.runs.Put(r)
	}
}

// Request runs one client request Phase: onRequestHeaders, onRequestBody
// or onRoute (other Phases do nothing). It returns the response that
// short-circuits the request (a Filter's Respond, a closed failure, an SPI
// sentinel, or Security rule 1), after which the handler goes to
// onResponse; nil lets the request continue.
//
// A run of consecutive Consumptive Policies whose first Phase this is, is
// batched into shared State Store round trips (pack 8.7 rule 3). In
// onRequestHeaders, once the auth-class Policies are past, a chain whose
// every auth-class Policy was skipped by spec.when fails with 401
// RZ-AUTH-001 carrying each auth Policy's challenge (Security rule 1).
func (r *Run) Request(ctx context.Context, ph phase.Phase) *filter.Response {
	if r.chain == nil || !ph.CanShortCircuit() || !ph.ClientLeg() {
		return nil
	}
	list := r.chain.Client[ph]
	if len(list) == 0 {
		return nil
	}
	authPending := ph == phase.OnRequestHeaders && r.chain.AuthPolicies > 0
	for i := 0; i < len(list); {
		p := list[i]
		if authPending && p.Class > phase.ClassAuth {
			authPending = false
			if resp := r.authRule(); resp != nil {
				return r.shortCircuit(resp)
			}
		}
		if batched(p, ph) {
			j := i + 1
			for j < len(list) && batched(list[j], ph) {
				j++
			}
			if resp := r.batch(ctx, ph, list[i:j]); resp != nil {
				return r.shortCircuit(resp)
			}
			i = j
			continue
		}
		i++
		run, whenErr := r.admit(ctx, p, ph)
		if !run {
			continue
		}
		if v, resp := r.invoke(ctx, p, ph, false, whenErr); v == respond {
			return r.shortCircuit(resp)
		}
	}
	if authPending {
		if resp := r.authRule(); resp != nil {
			return r.shortCircuit(resp)
		}
	}
	return nil
}

// shortCircuit marks the response generated, or served when the Response
// Cache or the Semantic Cache serves it (Cached), and returns it.
func (r *Run) shortCircuit(resp *filter.Response) *filter.Response {
	if resp != nil && resp.Cached {
		r.served = true
	} else {
		r.generated = true
	}
	return resp
}

// authRule applies Security rule 1: when the chain holds client
// authentication Policies (snapshot.Policy.Authenticates) and spec.when
// skipped every one, the request fails with 401 RZ-AUTH-001 and every
// such Policy's challenge. An auth-class Policy of response Phases only,
// auth.jwt-sign, authenticates nobody, so it neither prevents nor joins
// the 401.
func (r *Run) authRule() *filter.Response {
	n := 0
	for _, p := range r.chain.Policies {
		if !p.Authenticates() {
			continue
		}
		if decided, skip := r.rs.When(p); !decided || !skip {
			return nil
		}
		n++
	}
	if n == 0 {
		return nil
	}
	var h http.Header
	for _, p := range r.chain.Policies {
		if !p.Authenticates() {
			continue
		}
		if ch, ok := p.Filter.(Challenger); ok {
			if v := ch.Challenge(); v != "" {
				if h == nil {
					h = make(http.Header, 1)
				}
				h.Add("WWW-Authenticate", v)
			}
		}
	}
	return &filter.Response{Status: r.e.authSkippedStatus, Code: CodeAuthSkipped, Header: h}
}

// Response runs onResponse, in the compiled (reverse) order, on the client
// response kind describes. First, for an Upstream response or failure, a
// Policy implementing filter.Substituter (the Response Cache) may serve a
// stored response in its place, passed to Exchange.ReplaceResponse. A
// response a cache serves, a request Phase's Cached short-circuit or such a
// substitute, runs every Policy, as an Upstream response does. A closed
// failure replaces an Upstream or served response
// with 502 (RZ-RT-012 or the Filter's code), passed to
// Exchange.ReplaceResponse, and the remaining Policies run on that
// generated response, as they do on one that a Policy has decided to put in
// the place of the response, by its answer or by itself; a failure on a
// response that is already generated is counted and never replaces it again.
// It returns what a failure, an answer or a substitute put in the place of the
// response, the last one, or nil.
func (r *Run) Response(ctx context.Context, kind ResponseKind) *filter.Response {
	if r.chain == nil {
		return nil
	}
	list := r.chain.Client[phase.OnResponse]
	if len(list) == 0 {
		return nil
	}
	var out *filter.Response
	if !r.generated && !r.served && (kind == ResponseUpstream || kind == ResponseUpstreamError) {
		if resp := r.substitute(ctx, list); resp != nil {
			r.x.ReplaceResponse(resp)
			out, r.served = resp, true
		}
	}
	made := kind == ResponseGenerated || kind == ResponseUpstreamError
	gen := made && !r.served || r.generated
	upstreamErr := kind == ResponseUpstreamError && !r.generated && !r.served
	for _, p := range list {
		if gen && excluded(p.Type, upstreamErr) || !hasPart(p, kind) {
			continue
		}
		run, whenErr := r.admit(ctx, p, phase.OnResponse)
		if !run {
			continue
		}
		v, resp := r.invoke(ctx, p, phase.OnResponse, gen, whenErr)
		if v == replace {
			r.x.ReplaceResponse(resp)
			out = resp
		}
		if v == replace || !gen && replaced(r.x) {
			gen, upstreamErr = true, false
		}
	}
	return out
}

// replaced reports whether the response of x is generated by now, as one is
// that a Policy has put there (Exchange.ReplaceResponse).
func replaced(x filter.Exchange) bool {
	m := x.Message()
	return m != nil && m.Generated()
}

// substitute offers the response to every onResponse Policy of list that
// implements filter.Substituter and runs (spec.when), in onResponse
// order, and returns the first Cached response one serves in its place;
// nil when none does. A recovered panic, or a substitute that is not
// Cached or has no final status, serves nothing.
func (r *Run) substitute(ctx context.Context, list []*snapshot.Policy) *filter.Response {
	for _, p := range list {
		s, ok := p.Filter.(filter.Substituter)
		if !ok {
			continue
		}
		run, _ := r.admit(ctx, p, phase.OnResponse)
		if !run {
			continue
		}
		r.rs.Enter(p, phase.OnResponse, nil)
		if resp := r.e.substitute(ctx, p, s, r.x); resp != nil && resp.Cached && validStatus(resp.Status) {
			return resp
		}
	}
	return nil
}

// excluded reports whether a Policy type never runs onResponse on a
// generated response: transform.response, ai.semantic-cache, auth.jwt-sign,
// which signs only into the buffered Upstream response, and cache unless
// the response is an Upstream failure (stale-if-error).
func excluded(t v1alpha1.PolicyType, upstreamErr bool) bool {
	switch t {
	case v1alpha1.PolicyTypeTransformResponse, v1alpha1.PolicyTypeAISemanticCache, v1alpha1.PolicyTypeAuthJWTSign:
		return true
	case v1alpha1.PolicyTypeCache:
		return !upstreamErr
	default:
		return false
	}
}

// hasPart reports whether p has a part in a response of kind: with a session, the
// Policies that read a response body whole run on the results of its operations and the
// others on its own response. The Response Cache keeps none of either.
func hasPart(p *snapshot.Policy, kind ResponseKind) bool {
	switch kind {
	case ResponseLive:
		return !p.ReadsResponse && p.Type != v1alpha1.PolicyTypeCache
	case ResponseResult:
		return p.ReadsResponse
	case ResponseUpstream, ResponseGenerated, ResponseUpstreamError:
	}
	return true
}

// Log runs onLog in request order, read-only (failures reach telemetry
// only, no span), then calls Finish on every client Policy that ran and
// implements filter.Finisher, in request order, whether or not it
// subscribes to onLog. The handler calls it once, after the response
// finished or the client went away; later calls do nothing.
func (r *Run) Log(ctx context.Context) {
	r.end(ctx, func(*snapshot.Policy) bool { return true })
}

// Withdraw is Log for an attempt of a message that is to leave no trace
// (docs/architecture/07-multi-protocol.md "How a message ends"): what the Policies took
// for it goes back (filter.Withdrawer), then they get their Finish. No Policy runs in
// onLog, and nothing is invalidated.
func (r *Run) Withdraw(ctx context.Context) {
	if r.logged || r.chain == nil {
		return
	}
	r.logged = true
	for _, p := range r.chain.Policies {
		w, ok := p.Filter.(filter.Withdrawer)
		if !ok || p.Scope == phase.ScopeUpstream {
			continue
		}
		if decided, skip := r.rs.When(p); !decided || skip {
			continue
		}
		r.rs.Enter(p, phase.OnLog, nil)
		r.e.withdraw(ctx, p, w, r.x)
	}
	r.finishRan(ctx, r.chain.Policies, true)
}

// end is Log for the onLog Policies that logs picks.
func (r *Run) end(ctx context.Context, logs func(p *snapshot.Policy) bool) {
	if r.logged || r.chain == nil {
		return
	}
	r.logged = true
	for _, p := range r.chain.Client[phase.OnLog] {
		if !logs(p) {
			continue
		}
		run, whenErr := r.admit(ctx, p, phase.OnLog)
		if !run {
			continue
		}
		r.invoke(ctx, p, phase.OnLog, true, whenErr)
	}
	r.invalidate(ctx, r.chain.Policies)
	r.finishRan(ctx, r.chain.Policies, true)
}

// invalidate calls Invalidate on every client-scope Policy of ps that
// implements filter.Invalidator, in request order, whatever spec.when
// decided and whether or not the request reached it: the Response Cache's
// invalidation applies after every unsafe request's leg response
// (docs/architecture/09-traffic-management-and-resilience.md "Response
// caching").
func (r *Run) invalidate(ctx context.Context, ps []*snapshot.Policy) {
	for _, p := range ps {
		if p.Scope == phase.ScopeUpstream {
			continue
		}
		inv, ok := p.Filter.(filter.Invalidator)
		if !ok {
			continue
		}
		r.rs.Enter(p, phase.OnLog, nil)
		r.e.invalidate(ctx, p, inv, r.x)
	}
}
