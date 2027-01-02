// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/brokermsg"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// attachKey identifies one attachment environment of a Policy: a Filter
// is built per Policy, scope and Phase set, never per Route
// (filter.BuildEnv).
type attachKey struct {
	policy string
	scope  phase.Scope
	phases phase.Set
}

// compareKeys orders attachment keys by Policy name, scope and Phase set.
func compareKeys(a, b attachKey) int {
	return cmp.Or(cmp.Compare(a.policy, b.policy), cmp.Compare(a.scope, b.scope), cmp.Compare(a.phases, b.phases))
}

// attachment is one Policy at one attachment environment that some
// Route's effective chain runs, or that signs the devices of a listener in,
// and what the compile built for it.
type attachment struct {
	key attachKey
	res *hub.Resource
	pol *v1alpha1.Policy
	// timeout is the effective stateStoreTimeout.
	timeout time.Duration
	// gatesBody is set when the attachment gates the request body: it
	// runs in onRequestBody, is a transform.request whose config needs
	// the body, or is an auth.upstream-sigv4 that signs its payload
	// (pipeline.Pipeline.PolicySite).
	gatesBody bool
	// readsRequest is set when the attachment reads the JSON of the request
	// body: a CEL field of the Policy reads request.body there, or its Filter
	// says so (filter.JSONReader). A JSON body then has to be strict JSON
	// (docs/architecture/03-data-plane.md "Transform Policies").
	readsRequest bool
	// readsResponse is set when the attachment reads a response body whole,
	// the client response's at Gateway and Route scope and its leg's at
	// Upstream scope: a transform.response whose config needs the body or
	// whose when reads it, every auth.jwt-sign, which signs into the body,
	// and a Plugin in onUpstreamResponseBody
	// (registry.Registry.GatesResponse).
	readsResponse bool
	// valuesResponse is set when a CEL field of the Policy reads response.body
	// there.
	valuesResponse bool
	// readsDocuments is set when the attachment reads a client response whole
	// that is no stream of messages, and those of a stream one by one: an
	// ai.guardrail, whose readsResponse is its streaming: buffer.
	readsDocuments bool
	// readsEstimate is set when a CEL field of the Policy reads
	// ai.estimatedInputTokens there.
	readsEstimate bool
	when          expr.Program
	filter        filter.Filter
	consumptive   filter.Consumptive
	metrics       *emit.PolicyMetrics
	// failed is the field and error of a refused build; nil when built.
	failed *refusal
	// late is set when the build had not ended by the time the context of the
	// compile did.
	late bool
}

// refusal is one compile error at a field of a resource: a finding when
// err carries an RZ code, else a fault of the release.
type refusal struct {
	res  *hub.Resource
	path diag.Path
	err  error
}

// build is the state of one compile.
type build struct {
	c      *Compiler
	in     Input
	v      *hub.Validated
	b      *hub.Bundle
	gw     *v1alpha1.Gateway
	gwRes  *hub.Resource
	loc    locator
	opened resources

	// collect fills these. uses are the Revision's CEL expressions that can
	// run, by the resource that holds them, read the Upstreams that an event
	// source reads, and readOnly those that nothing publishes to.
	atts           []*attachment
	byKey          map[attachKey]*attachment
	upstreams      []string
	read, readOnly map[string]bool
	uses           map[diag.ResourceID][]hub.CELUse
	// transcodings holds an entry for each Route that makes gRPC calls of its HTTP
	// requests, by its name, and operations one for each with a fixed GraphQL operation.
	transcodings map[string]*transcoding
	operations   map[string]*operation
	// limitPolicies reports a reached ratelimit, quota or ai.token-budget
	// Policy, cachePolicies a reached cache Policy and semanticPolicies a
	// reached ai.semantic-cache Policy.
	limitPolicies, cachePolicies, semanticPolicies bool
	// semantic is the indexes the Routes' Semantic Caches use.
	semantic []statestore.SemanticUse

	// sharedStore reports that the caches write to the servers that hold limit
	// keys (stores).
	sharedStore bool

	stateTimeout time.Duration
	limits       snapshot.Limits
	secrets      secret.Store
	consumers    map[string]*expr.Consumer
	tiers        []string
	views        map[string]*expr.Route
	builder      expr.Builder
	plan         emit.Plan
	shared       *shared
	carry        carryOver

	// policyEngines fills these: the compiled engine of each attached
	// authz.opa and authz.cedar Policy by name, the policy artifact
	// references, and the engines' Revision-wide use.
	engines     map[string]*hub.CompiledEngine
	artifacts   []string
	engineUsage hub.UsageTotal

	// ai is what the AI Routes call providers with, nil without one
	// (compileModels).
	ai *modelSet

	// bodyReaders are the broker Upstreams whose messages take a text from the body of
	// the request, by name (upstreamConfigs).
	bodyReaders map[string]bool

	// compile fills these.
	set           *upstream.Set
	sharers       sharers
	routes        []*snapshot.Route
	routers       map[string]snapshot.Router
	legChains     map[string]*snapshot.LegChain
	listeners     []*snapshot.Listener
	eventSources  map[string]*snapshot.EventSource
	digests       map[string]snapshot.Digest
	gateway       snapshot.Gateway
	upstreamConns int
	warnings      []Warning
	findings      diag.List
	reproduces    bool // some finding reproduces from the Revision
}

// newBuild starts the compile of in, whose Revision must hold its
// Gateway. The snapshot gets a view of its own: the pinned images change its
// Bundle, and it drops the bytes of the pinned files (fetch).
func (c *Compiler) newBuild(in Input) (*build, error) {
	var gwRes *hub.Resource
	for _, r := range in.Validated.Bundle.Resources() {
		if r.Kind == v1alpha1.KindGateway {
			gwRes = r
			break
		}
	}
	gw, ok := hub.Object[v1alpha1.Gateway](gwRes)
	if !ok || gw == nil {
		return nil, fmt.Errorf("%w: the Revision holds no Gateway", ErrInput)
	}
	v := *in.Validated
	b := &build{
		c: c, in: in, v: &v, b: v.Bundle, gw: gw, gwRes: gwRes,
		loc: locator{files: in.Files}, opened: resources{log: c.log},
		stateTimeout: statestore.DefaultTimeout,
	}
	if ss := gw.Spec.StateStore; ss != nil && ss.Timeout != nil {
		b.stateTimeout = time.Duration(*ss.Timeout)
	}
	return b, nil
}

// collect finds what some Route reaches: the attachment of each Policy an
// effective chain runs, client and upstream legs alike, the indexes of its
// Semantic Cache, and the Upstreams the Routes name in upstreams, a
// composition step, a subgraph of their supergraph or a mirror, with those of the event
// sources. The Policies that sign the devices of a listener in are reached too. It
// indexes the CEL expressions of the Revision by their resource, the Routes that
// transcode and those with a fixed GraphQL operation.
func (b *build) collect() {
	b.byKey = map[attachKey]*attachment{}
	b.uses = map[diag.ResourceID][]hub.CELUse{}
	b.transcodings, b.operations = map[string]*transcoding{}, map[string]*operation{}
	for _, u := range b.v.CEL {
		b.uses[u.Resource] = append(b.uses[u.Resource], u)
	}
	for i := range b.gw.Spec.Listeners {
		if e, ok := b.signInEntry(&b.gw.Spec.Listeners[i]); ok {
			b.attach(e)
		}
	}
	ups := map[string]bool{}
	for _, rt := range b.b.Routes() {
		if b.transcodes(rt) {
			b.transcodings[rt.Metadata.Name] = new(transcoding)
		}
		if g := rt.Spec.GraphQL; g != nil && g.Operation != nil {
			b.operations[rt.Metadata.Name] = new(operation)
		}
		for _, u := range rt.Spec.Upstreams {
			ups[u.Name] = true
		}
		if comp := rt.Spec.Composition; comp != nil {
			for _, s := range comp.Steps {
				ups[s.Upstream] = true
			}
		}
		if g := rt.Spec.GraphQL; g != nil {
			for _, s := range g.Subgraphs {
				ups[s.Upstream] = true
			}
		}
		if len(rt.Spec.Upstreams) > 0 {
			for _, m := range rt.Spec.Mirrors {
				ups[m.Upstream] = true
			}
		}
		ch := b.v.Chains[rt.Metadata.Name]
		if ch == nil {
			continue
		}
		b.semantic = append(b.semantic, b.semanticUses(rt, ch)...)
		for ph := range phase.Count {
			for _, e := range ch.Client[ph] {
				b.attach(e)
			}
		}
		for _, leg := range ch.Legs {
			for ph := range phase.Count {
				for _, e := range leg.Phases[ph] {
					b.attach(e)
				}
			}
		}
	}
	b.sourceUpstreams(ups)
	for _, name := range slices.Sorted(maps.Keys(ups)) {
		if _, ok := b.b.Upstream(name); ok {
			b.upstreams = append(b.upstreams, name)
		}
	}
	b.atts = slices.SortedFunc(maps.Values(b.byKey), func(x, y *attachment) int { return compareKeys(x.key, y.key) })
}

// attach records the attachment of entry e once.
func (b *build) attach(e hub.Entry) {
	k := attachKey{policy: e.Policy, scope: e.Scope, phases: e.Phases}
	if b.byKey[k] != nil {
		return
	}
	r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: e.Policy})
	pol, ok := hub.Object[v1alpha1.Policy](r)
	if !ok || pol == nil {
		// Stage I builds chains from the Bundle's Policies only.
		return
	}
	a := &attachment{key: k, res: r, pol: pol, timeout: effectiveTimeout(pol, b.stateTimeout)}
	b.byKey[k] = a
	switch pol.Spec.Type {
	case v1alpha1.PolicyTypeRateLimit, v1alpha1.PolicyTypeQuota, v1alpha1.PolicyTypeAITokenBudget:
		b.limitPolicies = true
	case v1alpha1.PolicyTypeCache:
		b.cachePolicies = true
	case v1alpha1.PolicyTypeAISemanticCache:
		b.semanticPolicies = true
	default:
	}
}

// responseGates decides which attachments read a response body whole
// (attachment.readsResponse) on the worker pool, before the metric label sets
// are admitted: those of registry.Registry.GatesResponse, and an ai.guardrail
// that checks a stream whole in onResponse (config.streaming: buffer). One that
// checks a stream event by event still reads any other response whole
// (docs/architecture/06-ai-llm-gateway.md "Guardrails"). An error is ctx's or a
// fault of the release, since validation checked every attachment.
func (b *build) responseGates(ctx context.Context) error {
	errs := make([]error, len(b.atts))
	if err := parallel(ctx, len(b.atts), b.c.workers, b.c.clk.Now, func(i int) {
		a := b.atts[i]
		gates, err := b.c.reg.GatesResponse(registry.Attachment{Policy: a.pol, Config: a.res.Config, Scope: a.key.scope}, a.key.phases, b.c.d.CEL)
		if err != nil {
			errs[i] = fmt.Errorf("compile: body need of Policy %q: %w", a.key.policy, err)
			return
		}
		a.readsResponse = gates
		if c, ok := a.res.Config.(*v1alpha1.AIGuardrailConfig); ok && c != nil && a.key.phases.Has(phase.OnResponse) {
			a.readsDocuments = true
			a.readsResponse = c.Streaming != nil && *c.Streaming == v1alpha1.GuardrailStreamingBuffer
		}
	}); err != nil {
		return err
	}
	return errors.Join(errs...)
}

// reads reports whether one of the CEL expressions of the resource id reads
// what of says at the site siteOf gives its use; siteOf returns false for a use
// that does not count. The snapshot's Builder compiled each expression already,
// for the Filter or the Forwarder that evaluates it there.
func (b *build) reads(id diag.ResourceID, siteOf func(*hub.CELUse) (expr.Site, bool), of func(expr.Refs) bool) bool {
	uses := b.uses[id]
	for i := range uses {
		site, ok := siteOf(&uses[i])
		if !ok {
			continue
		}
		if prg, _ := b.builder.Compile(site, uses[i].Expr); prg != nil && of(prg.Refs()) {
			return true
		}
	}
	return false
}

// readsRequestBody is what reads asks for request.body.
func readsRequestBody(r expr.Refs) bool { return r.RequestBody }

// readsResponseBody is what reads asks for response.body.
func readsResponseBody(r expr.Refs) bool { return r.ResponseBody }

// readsEstimate is what reads asks for ai.estimatedInputTokens.
func readsEstimate(r expr.Refs) bool { return r.InputTokens }

// shape returns what metric admission needs from the Revision: every
// listener, those that take devices once more, every event source with the
// protocol of its messages, and every Route, and only the
// Upstreams that some Route or event source reaches and the Policies that some Route
// runs or some listener signs its devices in with, each Policy with the scopes and
// Phases it runs in; an Upstream of a message broker gets the label sets of one; a Route
// whose chain holds a cache Policy gets the Response Cache label sets, one
// that gates a response body for a Policy the count of buffered event
// streams, one with GraphQL sessions those of their operations, each mirror
// of a Route with upstreams the mirror label sets, each
// AI Route those of what it calls a provider for (aiShape), and an AIProvider
// that something calls those of the credentials that the Node fetches for it.
func (b *build) shape() emit.Shape {
	s := emit.Shape{Upstreams: slices.Clone(b.upstreams), AI: b.aiShape()}
	for _, name := range b.upstreams {
		if u, ok := b.b.Upstream(name); ok && brokermsg.IsBroker(u.Spec.Protocol) {
			s.Brokers = append(s.Brokers, emit.BrokerShape{Upstream: name, Fetches: upstream.Fetched(u.Spec.Messaging)})
		}
	}
	for _, l := range b.gw.Spec.Listeners {
		s.Listeners = append(s.Listeners, l.Name)
		if hub.TakesDevices(l.Protocol) {
			s.DeviceListeners = append(s.DeviceListeners, l.Name)
		}
	}
	for i := range b.gw.Spec.EventSources {
		e := &b.gw.Spec.EventSources[i]
		s.Listeners = append(s.Listeners, e.Name)
		s.EventSources = append(s.EventSources, emit.EventSourceShape{Name: e.Name, Protocol: protocolLabel(b.brokersOf(e))})
	}
	for _, rt := range b.b.Routes() {
		s.Routes = append(s.Routes, rt.Metadata.Name)
		ch := b.v.Chains[rt.Metadata.Name]
		if ch != nil && holds(ch, v1alpha1.PolicyTypeCache) {
			s.CachedRoutes = append(s.CachedRoutes, rt.Metadata.Name)
		}
		// A redirect Route has no response of an Upstream to gate.
		if ch != nil && rt.Spec.Redirect == nil && b.gatesResponse(ch) {
			s.GatedRoutes = append(s.GatedRoutes, rt.Metadata.Name)
		}
		if b.hasSessions(rt) {
			s.SessionRoutes = append(s.SessionRoutes, rt.Metadata.Name)
		}
		if len(rt.Spec.Upstreams) > 0 {
			for _, m := range rt.Spec.Mirrors {
				s.Mirrors = append(s.Mirrors, emit.MirrorShape{Route: rt.Metadata.Name, Upstream: m.Upstream})
			}
		}
	}
	byName := map[string]*emit.PolicyShape{}
	for _, a := range b.atts {
		ps := byName[a.key.policy]
		if ps == nil {
			ps = &emit.PolicyShape{
				Name: a.key.policy, Type: string(a.pol.Spec.Type), Plugin: a.pol.Spec.Plugin, Fetches: fetchesCredentials(a.res),
				Calls: b.providerCalls(a.res), Tools: toolNames(a.res),
			}
			byName[a.key.policy] = ps
		}
		ps.Scopes |= phase.Scopes(a.key.scope)
		ps.Phases |= a.key.phases
		ps.Gateway = ps.Gateway || a.key.scope == phase.ScopeGateway
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		s.Policies = append(s.Policies, *byName[name])
	}
	s.AI.Credentials = b.fetchedCredentials(&s)
	return s
}

// fetchesCredentials reports, as emit.PolicyShape.Fetches, whether the Node
// fetches what the Policy res gives an Upstream: always the token of an
// auth.upstream-oauth2, and the credentials of an auth.upstream-sigv4 unless its
// config holds static keys.
func fetchesCredentials(res *hub.Resource) bool {
	switch c := res.Config.(type) {
	case *v1alpha1.AuthUpstreamOAuth2Config:
		return true
	case *v1alpha1.AuthUpstreamSigV4Config:
		return c.Credentials != v1alpha1.SigV4CredentialsStatic
	default:
		return false
	}
}

// gatesResponse reports whether a Policy of chain ch, on its client leg or
// on one of its Upstream legs, reads a response body whole.
func (b *build) gatesResponse(ch *hub.Chain) bool {
	reads := func(phases *[phase.Count][]hub.Entry) bool {
		for ph := range phase.Count {
			for _, e := range phases[ph] {
				if a := b.attachmentOf(e); a != nil && a.readsResponse {
					return true
				}
			}
		}
		return false
	}
	return reads(&ch.Client) || slices.ContainsFunc(ch.Legs, func(l hub.Leg) bool { return reads(&l.Phases) })
}

// attachmentOf returns the attachment chain entry e runs, nil when collect
// recorded none.
func (b *build) attachmentOf(e hub.Entry) *attachment {
	return b.byKey[attachKey{policy: e.Policy, scope: e.Scope, phases: e.Phases}]
}

// holds reports whether the client leg of chain ch holds a Policy of type
// typ.
func holds(ch *hub.Chain, typ v1alpha1.PolicyType) bool {
	for ph := range phase.Count {
		for _, e := range ch.Client[ph] {
			if e.Type == typ {
				return true
			}
		}
	}
	return false
}
