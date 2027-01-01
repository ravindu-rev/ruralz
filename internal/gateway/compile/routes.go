// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/router"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ctxEvery is how many Routes the compile handles between checks of its
// context, so an expired compile deadline stops a large Revision soon.
const ctxEvery = 256

// entryKey identifies a Policy within one chain: a Policy runs at most
// once per scope of a Route.
type entryKey struct {
	policy string
	scope  phase.Scope
}

// requestOrder orders entries as a request Phase runs them: Filter class,
// then scope, then position in its scope's spec.policies (foundation pack
// 8.12).
func requestOrder(a, b hub.Entry) int {
	return cmp.Or(cmp.Compare(a.Class, b.Class), cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.Position, b.Position))
}

// distinct returns the entries of phases, each Policy and scope once, in
// request order.
func distinct(phases *[phase.Count][]hub.Entry) []hub.Entry {
	var out []hub.Entry
	seen := map[entryKey]bool{}
	for ph := range phase.Count {
		for _, e := range phases[ph] {
			k := entryKey{policy: e.Policy, scope: e.Scope}
			if !seen[k] {
				seen[k] = true
				out = append(out, e)
			}
		}
	}
	slices.SortStableFunc(out, requestOrder)
	return out
}

// policyOf returns the compiled Policy of entry e at position index of
// its chain, sharing its attachment's Filter, when and handles.
func (b *build) policyOf(e hub.Entry, index int) *snapshot.Policy {
	p := &snapshot.Policy{
		Index: index, Name: e.Policy, Type: e.Type, Class: e.Class, Scope: e.Scope, Position: e.Position,
		FailureMode: e.FailureMode, FirstPhase: e.FirstPhase(), Phases: e.Phases,
		SpanName: catalog.FilterSpanName(e.Policy),
	}
	if a := b.byKey[attachKey{policy: e.Policy, scope: e.Scope, phases: e.Phases}]; a != nil {
		p.When, p.StateStoreTimeout, p.Filter, p.Consumptive, p.Metrics = a.when, a.timeout, a.filter, a.consumptive, a.metrics
		p.ReadsResponse = a.readsResponse || a.readsDocuments
	}
	return p
}

// lists returns the per-Phase arrays of phases over the compiled Policies
// by entry; a Phase without a subscriber stays nil.
func lists(phases *[phase.Count][]hub.Entry, by map[entryKey]*snapshot.Policy) [phase.Count][]*snapshot.Policy {
	var out [phase.Count][]*snapshot.Policy
	for ph := range phase.Count {
		if len(phases[ph]) == 0 {
			continue
		}
		l := make([]*snapshot.Policy, len(phases[ph]))
		for i, e := range phases[ph] {
			l[i] = by[entryKey{policy: e.Policy, scope: e.Scope}]
		}
		out[ph] = l
	}
	return out
}

// chainOf compiles a Route's effective chain: its client Policies once
// each in request order, which Index points into, its per-Phase arrays in
// the chain's execution order, and the shared leg chain of each Upstream
// it reaches.
func (b *build) chainOf(ch *hub.Chain) snapshot.Chain {
	var c snapshot.Chain
	if ch == nil {
		return c
	}
	by := map[entryKey]*snapshot.Policy{}
	for i, e := range distinct(&ch.Client) {
		p := b.policyOf(e, i)
		by[entryKey{policy: e.Policy, scope: e.Scope}] = p
		c.Policies = append(c.Policies, p)
		if p.Authenticates() {
			c.AuthPolicies++
		}
	}
	c.Client = lists(&ch.Client, by)
	if len(ch.Legs) > 0 {
		c.Legs = make(map[string]*snapshot.LegChain, len(ch.Legs))
		for i := range ch.Legs {
			c.Legs[ch.Legs[i].Upstream] = b.legChain(&ch.Legs[i])
		}
	}
	return c
}

// legChain returns the leg chain of leg's Upstream, compiled once per
// snapshot: an Upstream's leg Policies are its own spec.policies whatever
// the Route, so every Route shares it. Its Policies are indexed within the
// leg, whose state holds their slots.
func (b *build) legChain(leg *hub.Leg) *snapshot.LegChain {
	if lc := b.legChains[leg.Upstream]; lc != nil {
		return lc
	}
	by := map[entryKey]*snapshot.Policy{}
	for i, e := range distinct(&leg.Phases) {
		by[entryKey{policy: e.Policy, scope: e.Scope}] = b.policyOf(e, i)
	}
	lc := &snapshot.LegChain{Upstream: leg.Upstream, Phases: lists(&leg.Phases, by)}
	b.legChains[leg.Upstream] = lc
	return lc
}

// compileRoutes compiles every Route, in name order, which Index follows:
// its match.when, chain, what its protocol serves it with and its mirrors,
// or its redirect, body needs, timeouts and State Store bound, recording
// each refusal. Without an Upstream set (an Upstream was refused)
// forwarders and mirrors are left out. It returns the compiled match.when of
// each Route by name, for the Routers, or ctx's error.
func (b *build) compileRoutes(ctx context.Context) (map[string]expr.Program, error) {
	routes := b.b.Routes()
	whens := make(map[string]expr.Program, len(routes))
	b.routes = make([]*snapshot.Route, len(routes))
	inFlight := inFlightOf(b.in.Previous)
	// index counts Routes as Route.Index, an int32 a Revision's resource
	// limit keeps far from overflowing.
	var index int32
	for i, rt := range routes {
		if i%ctxEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		name := rt.Metadata.Name
		res, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindRoute, Name: name})
		if src := rt.Spec.Match.When; src != "" {
			prg, iss := b.builder.Compile(pipeline.RouteSite(rt, expr.PlaceRouteMatchWhen, ""), src)
			if prg == nil {
				if err := b.refuse(refusal{res: res, path: specPath("match", "when"), err: celError(iss)}); err != nil {
					return nil, err
				}
			}
			whens[name] = prg
		}
		captures, err := router.Captures(&rt.Spec.Match)
		if err != nil {
			if err := b.refuse(refusal{res: res, path: specPath("match", "path", "template"), err: err}); err != nil {
				return nil, err
			}
		}
		ch := b.v.Chains[name]
		protocol := b.protocolOf(rt)
		timeout, streamTimeout := timeoutsOf(rt, protocol, len(aiUpstreams(b.b, rt)) > 0)
		out := &snapshot.Route{
			Index: index, Name: name, View: b.views[name], Listeners: b.origins(rt),
			Protocol: protocol, Timeout: timeout, StreamTimeout: streamTimeout, Captures: captures, Chain: b.chainOf(ch), Metrics: b.plan.Route(name),
		}
		gate := false
		switch {
		case rt.Spec.Redirect != nil:
			// A redirect Route answers after onRequestHeaders: no forwarder,
			// and no body to gate or tee.
			rd, err := b.redirectOf(rt)
			if err != nil {
				if err := b.refuse(refusal{res: res, path: specPath("redirect"), err: err}); err != nil {
					return nil, err
				}
			}
			out.Redirect = rd
		case b.set != nil:
			sv, r := b.servingOf(ctx, rt, res, protocol)
			if r != nil {
				if err := b.refuse(*r); err != nil {
					return nil, err
				}
			}
			out.Forward, out.Decoder, out.Transcoder, out.Upgrade, out.Calls = sv.forward, sv.decoder, sv.transcoder, sv.upgrade, sv.calls
			out.Mutates = sv.mutates
			gate = sv.gatesRequest()
			if len(rt.Spec.Upstreams) > 0 {
				out.Mirrors = b.mirrorsOf(rt, inFlight)
			}
		}
		if rt.Spec.Redirect == nil {
			out.Body = b.bodyNeeds(ch, gate)
			if b.readsRequest(res, ch) {
				// The Decoder of a protocol refuses a body that is no strict JSON itself,
				// in the words of that (docs/architecture/06-ai-llm-gateway.md "Surface
				// decoder"). The one of a composition reads no request of the client: its
				// steps do.
				decoded := rt.Spec.Composition == nil && (out.Decoder != nil || protocol == v1alpha1.UpstreamProtocolAI)
				out.Body.StrictJSON, out.Body.DecodedJSON = !decoded, decoded
			}
		}
		out.StateStoreMax = b.stateStoreMax(&out.Chain)
		b.routes[i] = out
		index++
	}
	return whens, nil
}

// origins returns, in order, the names of what a Route takes its requests from: the
// event sources of spec.eventSources, or the listeners of spec.listeners, else every
// listener of the Gateway that is of its kind. A Route with match.topic takes the
// messages of mqtt and mqtts listeners, and every other one the requests of the rest
// (docs/architecture/07-multi-protocol.md "Routes of an event source").
func (b *build) origins(rt *v1alpha1.Route) []string {
	switch {
	case len(rt.Spec.EventSources) > 0:
		return slices.Sorted(slices.Values(rt.Spec.EventSources))
	case len(rt.Spec.Listeners) > 0:
		return slices.Sorted(slices.Values(rt.Spec.Listeners))
	}
	out := make([]string, 0, len(b.gw.Spec.Listeners))
	for _, l := range b.gw.Spec.Listeners {
		if hub.TakesDevices(l.Protocol) == (rt.Spec.Match.Topic != "") {
			out = append(out, l.Name)
		}
	}
	slices.Sort(out)
	return out
}

// bodyNeeds returns a Route's body decisions
// (docs/architecture/02-configuration-model.md "Body buffering and
// limits"). The request body is gated when a client Policy gates it (one
// that runs in onRequestBody, a transform.request whose config needs the
// body), when an Upstream-scope transform.request needs it, as each of its
// attempts reads the same buffered input, when an auth.upstream-sigv4 of
// an Upstream signs its payload, as each attempt signs the SHA-256 of the
// body it sends, or when what the Route serves with does (gate): a
// composition, a Decoder or a Transcoder. The client response is gated for a client
// transform.response whose config or when reads the body, for an
// auth.jwt-sign Policy, which signs into it, and for an ai.guardrail that
// checks a stream whole; one that checks it event by event gates only a
// response that is none. It is teed for a cache Policy's store, and for that
// of an ai.semantic-cache which keeps what the provider has sent
// (cachesLeg). An event stream is read event by event when a Policy of the
// client leg or of an Upstream leg subscribes to onChunk. The Upstreams are
// asked for a response the Node can read when a Policy on either leg reads its
// events or its body, and one becomes a value for CEL when a field of such a Policy
// reads response.body.
func (b *build) bodyNeeds(ch *hub.Chain, gate bool) snapshot.BodyNeeds {
	n := snapshot.BodyNeeds{RequestGate: gate}
	if ch == nil {
		return n
	}
	for _, e := range distinct(&ch.Client) {
		a := b.attachmentOf(e)
		if a == nil {
			continue
		}
		n.RequestGate = n.RequestGate || a.gatesBody
		n.ResponseGate = n.ResponseGate || a.readsResponse
		n.DocumentGate = n.DocumentGate || a.readsDocuments
		n.ResponseJSON = n.ResponseJSON || a.valuesResponse
		n.ResponseTee = n.ResponseTee || e.Type == v1alpha1.PolicyTypeCache
	}
	n.ResponseTee = n.ResponseTee || b.cachesLeg(ch)
	n.Chunks = len(ch.Client[phase.OnChunk]) > 0
	for i := range ch.Legs {
		for _, e := range distinct(&ch.Legs[i].Phases) {
			if a := b.attachmentOf(e); a != nil {
				n.RequestGate = n.RequestGate || a.gatesBody
				n.ResponseJSON = n.ResponseJSON || a.valuesResponse
			}
		}
		n.Chunks = n.Chunks || len(ch.Legs[i].Phases[phase.OnChunk]) > 0
	}
	n.Readable = n.Chunks || b.gatesResponse(ch)
	return n
}

// readsRequest reports whether anything on a Route, resource res with chain ch,
// reads the JSON of the request body: a CEL field of the Route, or one of messaging of
// a broker Upstream in its upstreams, reads request.body, or a Policy on its client leg
// or on an Upstream leg reads the body (attachment.readsRequest). What they read and
// what the Upstream reads must be one value under each name, so the body has to be
// strict JSON then (docs/architecture/03-data-plane.md "Transform Policies").
func (b *build) readsRequest(res *hub.Resource, ch *hub.Chain) bool {
	if b.reads(*res.ResourceID(), func(u *hub.CELUse) (expr.Site, bool) { return u.Site, true }, readsRequestBody) {
		return true
	}
	if rt, ok := hub.Object[v1alpha1.Route](res); ok && slices.ContainsFunc(rt.Spec.Upstreams, func(to v1alpha1.RouteUpstream) bool { return b.bodyReaders[to.Name] }) {
		return true
	}
	if ch == nil {
		return false
	}
	reads := func(e hub.Entry) bool {
		a := b.attachmentOf(e)
		return a != nil && a.readsRequest
	}
	return slices.ContainsFunc(distinct(&ch.Client), reads) || slices.ContainsFunc(ch.Legs, func(l hub.Leg) bool {
		return slices.ContainsFunc(distinct(&l.Phases), reads)
	})
}

// stateStoreMax returns the largest effective stateStoreTimeout of the
// State Store Policies of a Route's chain, the per-request deadline of
// pack 8.7 rule 2 (statestore.RouteMax): ratelimit, quota, cache,
// ai.token-budget and ai.semantic-cache, and the plugin Policies whose
// Plugin calls the State Store, on the client leg and on every
// Upstream leg, whose State Store calls take the request's budget too.
func (b *build) stateStoreMax(c *snapshot.Chain) time.Duration {
	var ts []time.Duration
	add := func(p *snapshot.Policy) {
		if p != nil && b.usesStateStore(p) {
			ts = append(ts, p.StateStoreTimeout)
		}
	}
	for _, p := range c.Policies {
		add(p)
	}
	for _, lc := range c.Legs {
		if lc == nil {
			continue
		}
		for ph := range phase.Count {
			for _, p := range lc.Phases[ph] {
				add(p)
			}
		}
	}
	return statestore.RouteMax(ts)
}

// usesStateStore reports a State Store Policy: ratelimit, quota, cache,
// ai.token-budget, ai.semantic-cache, or a plugin Policy whose Plugin
// holds state.read or state.write, unless it is a filter of the proxy-wasm ABI,
// whose state stays on the Node.
func (b *build) usesStateStore(p *snapshot.Policy) bool {
	switch p.Type {
	case v1alpha1.PolicyTypeRateLimit, v1alpha1.PolicyTypeQuota, v1alpha1.PolicyTypeCache,
		v1alpha1.PolicyTypeAITokenBudget, v1alpha1.PolicyTypeAISemanticCache:
		return true
	case v1alpha1.PolicyTypePlugin:
		pol, ok := b.b.Policy(p.Name)
		if !ok {
			return false
		}
		pl, ok := b.b.Plugin(pol.Spec.Plugin)
		if !ok {
			return false
		}
		return pl.Spec.ABI != v1alpha1.PluginABIProxyWasm &&
			(slices.Contains(pl.Spec.Capabilities, v1alpha1.CapabilityStateRead) ||
				slices.Contains(pl.Spec.Capabilities, v1alpha1.CapabilityStateWrite))
	default:
		return false
	}
}

// compileRouters compiles one Router per listener and per event source from the
// Routes that take its requests, with their compiled match.when, recording each
// Router the Router package refuses at its listener or source. Where messages come
// from, the Router compares topics, by the levels of their protocol. A Route whose
// match.when was refused, a finding already, is left out, as the Revision is
// rejected anyway.
func (b *build) compileRouters(whens map[string]expr.Program) error {
	b.routers = make(map[string]snapshot.Router, len(b.gw.Spec.Listeners)+len(b.gw.Spec.EventSources))
	add := func(list, name string, compile func([]router.Route) (snapshot.Router, error)) error {
		var rs []router.Route
		for i, rt := range b.b.Routes() {
			if !slices.Contains(b.routes[i].Listeners, name) {
				continue
			}
			when := whens[rt.Metadata.Name]
			if rt.Spec.Match.When != "" && when == nil {
				continue
			}
			rs = append(rs, router.Route{Index: b.routes[i].Index, Name: rt.Metadata.Name, Match: &rt.Spec.Match, When: when})
		}
		r, err := compile(rs)
		if err != nil {
			return b.refuse(refusal{res: b.gwRes, path: specPath(list).Append(diag.Keyed("name", name)), err: err})
		}
		b.routers[name] = r
		return nil
	}
	topics := func(sep byte) func([]router.Route) (snapshot.Router, error) {
		return func(rs []router.Route) (snapshot.Router, error) { return router.CompileTopics(sep, rs) }
	}
	for _, l := range b.gw.Spec.Listeners {
		compile := func(rs []router.Route) (snapshot.Router, error) { return router.Compile(l.Hostnames, rs) }
		if hub.TakesDevices(l.Protocol) {
			compile = topics(routematch.SlashLevels)
		}
		if err := add("listeners", l.Name, compile); err != nil {
			return err
		}
	}
	for _, e := range b.gw.Spec.EventSources {
		if err := add("eventSources", e.Name, topics(routematch.LevelSeparator(b.brokersOf(&e)))); err != nil {
			return err
		}
	}
	return nil
}
