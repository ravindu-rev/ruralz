// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package precedence

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The reference model of stage I for FuzzPrecedenceInvariants. It restates
// the resolution rules of foundation pack section 8.12 and the protocol
// rules of docs/architecture/07-multi-protocol.md "Validation rules" in the
// most direct form, with linear searches and no shared state, and takes
// only Phase selection, slots, classes, the one protocol a type reads and
// the body an attachment reads whole from the registry (whose own tests
// cover them). Comparing Resolve with it checks every law for completeness,
// not only soundness: a finding Resolve drops, or a chain entry it loses,
// differs from the model.

// modelItem is one valid attachment of one spec.policies list.
type modelItem struct {
	name, slot string
	typ        v1alpha1.PolicyType
	class      phase.Class
	scope      phase.Scope
	pos        int
	set        phase.Set
	locked     bool
	// replaces is the Gateway Policy a Route item replaces.
	replaces string
	// protocol is the one protocol whose requests the type reads, or "".
	protocol v1alpha1.UpstreamProtocol
	// request and response are whether the item reads whole the body of the
	// request or, below no Upstream, of the client response.
	request, response bool
}

// unfitClient reports whether no stream, neither a session nor a gRPC call,
// can run the client-leg item: it caches responses or reads a body whole.
func (it modelItem) unfitClient() bool {
	return it.typ == v1alpha1.PolicyTypeCache || it.request || it.response
}

// unfitAnswer reports whether the client-leg item needs more of a response
// than the confirmation of a message has: it caches it or reads its body whole.
func (it modelItem) unfitAnswer() bool {
	return it.typ == v1alpha1.PolicyTypeCache || it.response
}

// unfitMessage reports whether no message to a broker can run the item of its
// Upstream: it signs an HTTP request or reads the body of a response.
func (it modelItem) unfitMessage() bool {
	return strings.HasPrefix(string(it.typ), "auth.upstream-") || it.set.Has(phase.OnUpstreamResponseBody)
}

// unfitTopic reports whether no Route with match.topic or, with consumes set,
// none that takes the messages of an event source can run the client-leg item:
// it answers a browser or an MCP client, signs in a client, stores answers or
// runs for nothing but them, or needs the Consumer or the address of a client.
func (it modelItem) unfitTopic(consumes bool) bool {
	answers := phase.Of(phase.OnResponse, phase.OnChunk)
	switch it.typ {
	case v1alpha1.PolicyTypeAIMCP, v1alpha1.PolicyTypeCORS, v1alpha1.PolicyTypeCache:
		return true
	case v1alpha1.PolicyTypeQuota, v1alpha1.PolicyTypeAuthzIP, v1alpha1.PolicyTypeAuthzGeoIP:
		return consumes || it.slot == "auth"
	default:
		return it.slot == "auth" || it.set&answers != 0 && it.set&^answers == 0
	}
}

// unfitLeg reports whether no session or, with grpc set, no gRPC stream can
// run the item of an Upstream: it reads a body whole, which for the
// signature of a payload the empty body of an upgrade is.
func (it modelItem) unfitLeg(grpc bool) bool {
	if it.set.Has(phase.OnUpstreamResponseBody) {
		return true
	}
	return it.request && (grpc || it.typ != v1alpha1.PolicyTypeAuthUpstreamSigV4)
}

// key renders the item the way entryKey renders a hub.Entry.
func (it modelItem) key() string {
	return fmt.Sprintf("%s@%s#%d slot=%s replaces=%s", it.name, it.scope, it.pos, it.slot, it.replaces)
}

// entryKey renders the fields of e the model predicts.
func entryKey(e hub.Entry) string {
	return fmt.Sprintf("%s@%s#%d slot=%s replaces=%s", e.Policy, e.Scope, e.Position, e.Slot, e.Replaces)
}

// modelLeg is one expected upstream leg.
type modelLeg struct {
	upstream string
	phases   [phase.Count][]string
}

// modelChain is the expected chain of one Route.
type modelChain struct {
	client  [phase.Count][]string
	legs    []modelLeg
	removed []hub.Removed
}

// precedenceModel is the expected result of Run for one Bundle.
type precedenceModel struct {
	t      *testing.T
	b      *hub.Bundle
	reg    *registry.Registry
	diags  map[string]int
	chains map[string]modelChain
	// related holds the related locations expected on the findings of one
	// key but those of RZ-CFG-019, in text form ("first entry at
	// file:line:column"); none for a list without positions.
	related map[string][]string
}

// findingKey names one expected finding: code, resource and path.
func findingKey(code, kind, name string, path diag.Path) string {
	return code + " " + kind + "/" + name + " " + path.String()
}

// specPath returns spec.<field>, or spec.<field>[name=<name>] when name is
// set.
func specPath(field, name string) diag.Path {
	p := diag.Path{diag.Field("spec"), diag.Field(field)}
	if name != "" {
		p = append(p, diag.Keyed("name", name))
	}
	return p
}

func (m *precedenceModel) add(code string, kind v1alpha1.Kind, name string, path diag.Path) {
	m.diags[findingKey(code, string(kind), name, path)]++
}

// addAttached adds a finding that relates the PolicyRef of it, an item of
// the spec.policies list of owner.
func (m *precedenceModel) addAttached(code string, kind v1alpha1.Kind, name string, path diag.Path, owner *hub.Resource, it modelItem) {
	m.add(code, kind, name, path)
	if at := modelEntryAt(owner, fieldPolicies, it.pos); at != "" {
		key := findingKey(code, string(kind), name, path)
		m.related[key] = append(m.related[key], "attached at "+at)
	}
}

// closedOnly is foundation pack section 8.10: auth.* (auth.upstream-*
// included), authz.*, and a plugin Policy of Filter class auth or authz.
func closedOnly(p *v1alpha1.Policy) bool {
	t := string(p.Spec.Type)
	if strings.HasPrefix(t, "auth.") || strings.HasPrefix(t, "authz.") {
		return true
	}
	return p.Spec.Type == v1alpha1.PolicyTypePlugin && p.Spec.FilterClass != nil &&
		(*p.Spec.FilterClass == v1alpha1.FilterClassAuth || *p.Spec.FilterClass == v1alpha1.FilterClassAuthz)
}

// modelOf computes the expected chains and findings of b.
func modelOf(t *testing.T, b *hub.Bundle) *precedenceModel {
	t.Helper()
	m := &precedenceModel{t: t, b: b, reg: registry.New(), diags: map[string]int{}, chains: map[string]modelChain{}, related: map[string][]string{}}
	// Rule: once per Policy, attached or not.
	for _, res := range b.Resources() {
		if p, ok := hub.Object[v1alpha1.Policy](res); ok && res.Kind == v1alpha1.KindPolicy &&
			p.Spec.FailureMode != nil && *p.Spec.FailureMode == v1alpha1.FailureModeOpen && closedOnly(p) {
			m.add(CodeFailureMode, v1alpha1.KindPolicy, res.Name, specPath("failureMode", ""))
		}
	}
	// Every list is checked once, whether or not a Route reaches it, that of
	// a websocket Upstream for what no session can run, or none that shares
	// its connection, and that of a broker's for what no message can.
	var gwRes *hub.Resource
	var gw []modelItem
	ups := map[string][]modelItem{}
	for _, res := range b.Resources() {
		switch res.Kind {
		case v1alpha1.KindGateway:
			if g, ok := hub.Object[v1alpha1.Gateway](res); ok && gwRes == nil {
				gwRes, gw = res, m.list(res, phase.ScopeGateway, g.Spec.Policies)
			}
		case v1alpha1.KindUpstream:
			u, ok := hub.Object[v1alpha1.Upstream](res)
			if !ok {
				continue
			}
			ups[res.Name] = m.list(res, phase.ScopeUpstream, u.Spec.Policies)
			for _, it := range ups[res.Name] {
				shared := u.Spec.WebSocket != nil && *u.Spec.WebSocket.Mode == v1alpha1.WebSocketModeMultiplex
				if u.Spec.Protocol == v1alpha1.UpstreamProtocolWebSocket && (it.unfitLeg(false) || shared && it.set.Has(phase.OnChunk)) {
					m.add(CodeProtocol, v1alpha1.KindUpstream, res.Name, specPath(fieldPolicies, it.name))
				}
				if slices.Contains(brokerProtocols(), u.Spec.Protocol) && it.unfitMessage() {
					m.add(CodeProtocol, v1alpha1.KindUpstream, res.Name, specPath(fieldPolicies, it.name))
				}
			}
		default:
		}
	}
	for _, res := range b.Resources() {
		if rt, ok := hub.Object[v1alpha1.Route](res); ok && res.Kind == v1alpha1.KindRoute {
			m.chains[res.Name] = m.route(res, rt, gwRes, gw, ups)
		}
	}
	return m
}

// modelUpstream returns the Upstream name of b, when a reference to it
// resolves.
func modelUpstream(b *hub.Bundle, name string) (*v1alpha1.Upstream, bool) {
	res, ok := b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: name})
	if !ok || len(name) > 63 {
		return nil, false
	}
	return hub.Object[v1alpha1.Upstream](res)
}

// modelServes returns the protocols of the Upstreams of rt, those that its
// composition calls included, and whether every one of them exists: if not,
// the Route may serve more. A supergraph says all on its own.
func modelServes(b *hub.Bundle, rt *v1alpha1.Route) (protocols map[v1alpha1.UpstreamProtocol]bool, all bool) {
	if modelSupergraph(rt) {
		return map[v1alpha1.UpstreamProtocol]bool{v1alpha1.UpstreamProtocolGraphQL: true}, true
	}
	protocols, all = map[v1alpha1.UpstreamProtocol]bool{}, true
	read := func(name string) {
		up, ok := modelUpstream(b, name)
		if !ok {
			all = false
			return
		}
		protocols[up.Spec.Protocol] = true
	}
	for _, u := range rt.Spec.Upstreams {
		read(u.Name)
	}
	if rt.Spec.Composition != nil {
		for _, st := range rt.Spec.Composition.Steps {
			read(st.Upstream)
		}
	}
	return protocols, all
}

// modelSupergraph reports whether rt has a supergraph.
func modelSupergraph(rt *v1alpha1.Route) bool {
	return rt.Spec.GraphQL != nil && rt.Spec.GraphQL.Supergraph != nil
}

// modelStream reports whether the requests of rt are sessions, with an
// Upstream of spec.upstreams that is a websocket one, or else gRPC streams:
// match.grpc and there a grpc Upstream whose descriptors are missing or, as
// far as methodOracle knows them, do not prove every method unary.
func modelStream(b *hub.Bundle, rt *v1alpha1.Route) (session, grpc bool) {
	if modelSupergraph(rt) {
		return false, false
	}
	for _, u := range rt.Spec.Upstreams {
		up, ok := modelUpstream(b, u.Name)
		if !ok {
			continue
		}
		session = session || up.Spec.Protocol == v1alpha1.UpstreamProtocolWebSocket
		if rt.Spec.Match.GRPC != nil && up.Spec.Protocol == v1alpha1.UpstreamProtocolGRPC {
			grpc = grpc || up.Spec.GRPC == nil || up.Spec.GRPC.Descriptors == nil || up.Spec.GRPC.Descriptors.File == streamPin().File
		}
	}
	return session, grpc && !session
}

// modelPublishes reports whether rt publishes its requests: an Upstream of
// spec.upstreams is one of a message broker.
func modelPublishes(b *hub.Bundle, rt *v1alpha1.Route) bool {
	return !modelSupergraph(rt) && slices.ContainsFunc(rt.Spec.Upstreams, func(u v1alpha1.RouteUpstream) bool {
		up, ok := modelUpstream(b, u.Name)
		return ok && slices.Contains(brokerProtocols(), up.Spec.Protocol)
	})
}

// modelMessages reports whether rt takes messages, and whether from event
// sources, and names the one Policy by which the devices of each of its
// listeners sign in when they connect: "" when there is none, or several. Only a
// Policy of the four types that take the credential of a client can.
func modelMessages(b *hub.Bundle, rt *v1alpha1.Route) (messages, consumes bool, signIn string) {
	messages, consumes = rt.Spec.Match.Topic != "", len(rt.Spec.EventSources) > 0
	if !messages || consumes || b.Gateway() == nil {
		return messages, consumes, ""
	}
	named := map[string]bool{}
	for _, l := range b.Gateway().Spec.Listeners {
		if l.Protocol != v1alpha1.ListenerProtocolMQTT && l.Protocol != v1alpha1.ListenerProtocolMQTTS ||
			len(rt.Spec.Listeners) > 0 && !slices.Contains(rt.Spec.Listeners, l.Name) {
			continue
		}
		signIn = ""
		if l.MQTT != nil {
			for _, p := range b.Policies() {
				switch p.Spec.Type {
				case v1alpha1.PolicyTypeAuthJWT, v1alpha1.PolicyTypeAuthAPIKey, v1alpha1.PolicyTypeAuthBasic, v1alpha1.PolicyTypeAuthMTLS:
					if p.Metadata.Name == l.MQTT.Authentication {
						signIn = p.Metadata.Name
					}
				default:
				}
			}
		}
		named[signIn] = true
	}
	if len(named) != 1 {
		return messages, consumes, ""
	}
	return messages, consumes, signIn
}

// modelEntryAt is the location positionAll gives entry i of the list
// spec.<field> of res, or "" when res has no positions: the text form of
// a related location.
func modelEntryAt(res *hub.Resource, field string, i int) string {
	if res.Tree == nil || res.Source.File == "" {
		return ""
	}
	line := 10 + i
	if field == fieldExclude {
		line = 1000 + i
	}
	return fmt.Sprintf("%s:%d:7", res.Source.File, line)
}

// list checks one spec.policies list (rules 3 and 4): unresolved entries,
// a name longer than any resource name included, and an entry naming the
// same Policy as an earlier one (stage G's RZ-CFG-005) are skipped; a
// disallowed scope is RZ-CFG-020, a slot an earlier valid entry of another
// Policy holds is RZ-CFG-018 with that entry's location related; both drop
// the entry.
func (m *precedenceModel) list(owner *hub.Resource, scope phase.Scope, refs []v1alpha1.PolicyRef) []modelItem {
	var out []modelItem
	seen := map[string]bool{}
	for i, ref := range refs {
		if len(ref.Name) > 63 {
			continue
		}
		res, ok := m.b.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: ref.Name})
		if !ok {
			continue
		}
		p, _ := hub.Object[v1alpha1.Policy](res)
		e, ok := m.reg.Lookup(p.Spec.Type)
		if !ok {
			m.t.Fatalf("model: Policy %s of unknown type %s", ref.Name, p.Spec.Type)
		}
		var pluginPhases []v1alpha1.Phase
		if p.Spec.Type == v1alpha1.PolicyTypePlugin {
			pl, ok := m.b.Plugin(p.Spec.Plugin)
			if !ok || len(p.Spec.Plugin) > 63 {
				continue
			}
			pluginPhases = pl.Spec.Phases
		}
		if seen[ref.Name] {
			continue
		}
		seen[ref.Name] = true
		at := registry.Attachment{Policy: p, Config: res.Config, Scope: scope, PluginPhases: pluginPhases}
		set, err := m.reg.Phases(at, bodyOracle{})
		var se *registry.ScopeError
		if errors.As(err, &se) {
			m.add(CodeScope, owner.Kind, owner.Name, specPath(fieldPolicies, ref.Name))
			continue
		}
		if err != nil {
			m.t.Fatalf("model: Phases of %s: %v", ref.Name, err)
		}
		request, err := m.reg.GatesRequest(at, set, bodyOracle{})
		if err != nil {
			m.t.Fatalf("model: request body need of %s: %v", ref.Name, err)
		}
		response := false
		if scope != phase.ScopeUpstream {
			if response, err = m.reg.GatesResponse(at, set, bodyOracle{}); err != nil {
				m.t.Fatalf("model: response body need of %s: %v", ref.Name, err)
			}
		}
		it := modelItem{
			name: p.Metadata.Name, slot: e.EffectiveSlot(p), typ: p.Spec.Type, class: e.EffectiveClass(p), scope: scope, pos: i,
			set: set, locked: p.Spec.Overridable != nil && !*p.Spec.Overridable, protocol: e.Protocol, request: request, response: response,
		}
		if k := slices.IndexFunc(out, func(o modelItem) bool { return o.slot == it.slot }); k >= 0 {
			key := findingKey(CodeSlot, string(owner.Kind), owner.Name, specPath(fieldPolicies, ref.Name))
			m.diags[key]++
			if at := modelEntryAt(owner, fieldPolicies, out[k].pos); at != "" {
				m.related[key] = []string{"first entry at " + at}
			}
			continue
		}
		out = append(out, it)
	}
	return out
}

// route applies rules 1, 2 and 5, the cache guardrail, the leg order and
// the protocol rules to one Route.
func (m *precedenceModel) route(res *hub.Resource, rt *v1alpha1.Route, gwRes *hub.Resource, gw []modelItem, ups map[string][]modelItem) modelChain {
	name := res.Name
	protocols, all := modelServes(m.b, rt)
	removed := make([]*hub.Removed, len(gw))
	// Rule 1: excluding a locked Gateway Policy is RZ-CFG-019 at the first
	// excludePolicies entry naming it; a repeated name is stage G's
	// RZ-CFG-005 and changes nothing.
	exSeen := map[string]bool{}
	for _, ex := range rt.Spec.ExcludePolicies {
		gi := slices.IndexFunc(gw, func(g modelItem) bool { return g.name == ex.Name })
		again := exSeen[ex.Name]
		exSeen[ex.Name] = true
		switch {
		case gi < 0, again:
		case gw[gi].locked:
			m.add(CodeOverridable, v1alpha1.KindRoute, name, specPath(fieldExclude, ex.Name))
		case removed[gi] == nil:
			removed[gi] = &hub.Removed{Policy: gw[gi].name, Slot: gw[gi].slot, Reason: hub.Excluded}
		default:
		}
	}
	// Rule 1 too: a remaining Gateway Policy of a type that reads one
	// protocol, a locked one included, joins only a Route known to serve it.
	for gi, g := range gw {
		if removed[gi] == nil && g.protocol != "" && !protocols[g.protocol] {
			removed[gi] = &hub.Removed{Policy: g.name, Slot: g.slot, Protocol: g.protocol, Reason: hub.NotServed}
		}
	}
	// Nor does the Policy by which the devices of the Route have signed in.
	messages, consumes, signIn := modelMessages(m.b, rt)
	for gi, g := range gw {
		if removed[gi] == nil && signIn != "" && g.name == signIn {
			removed[gi] = &hub.Removed{Policy: g.name, Slot: g.slot, Reason: hub.SignedIn}
		}
	}
	// Rule 2: a valid Route entry in the slot of a remaining Gateway
	// Policy replaces it, or is RZ-CFG-019 when that Policy is locked. The
	// Policy by which the devices have signed in replaces one too, and does not
	// run either.
	var signedIn []hub.Removed
	var chain []modelItem
	var kept []modelItem
	for _, it := range m.list(res, phase.ScopeRoute, rt.Spec.Policies) {
		gi := slices.IndexFunc(gw, func(g modelItem) bool { return g.slot == it.slot })
		if gi >= 0 && removed[gi] == nil {
			if gw[gi].locked {
				m.add(CodeOverridable, v1alpha1.KindRoute, name, specPath(fieldPolicies, it.name))
				continue
			}
			removed[gi] = &hub.Removed{Policy: gw[gi].name, Slot: gw[gi].slot, By: it.name, Reason: hub.Replaced}
			it.replaces = gw[gi].name
		}
		if signIn != "" && it.name == signIn {
			signedIn = append(signedIn, hub.Removed{Policy: it.name, Slot: it.slot, Reason: hub.SignedIn, Own: true})
			continue
		}
		kept = append(kept, it)
	}
	for gi, g := range gw {
		if removed[gi] == nil {
			chain = append(chain, g)
		}
	}
	chain = append(chain, kept...)

	var c modelChain
	c.client = modelPhases(chain)
	// Nobody gets the answer to a message.
	if messages {
		c.client[phase.OnResponse], c.client[phase.OnChunk] = nil, nil
	}
	// Cache guardrail: one RZ-CFG-038 per cache attachment of a chain
	// whose onRequestBody runs authz, validation other than
	// validation.graphql, or plugin auth. No message may have a cache at all.
	if !messages && slices.ContainsFunc(chain, func(it modelItem) bool {
		return it.set.Has(phase.OnRequestBody) && (it.class == phase.ClassAuthz ||
			(it.class == phase.ClassValidation && it.typ != v1alpha1.PolicyTypeValidationGraphQL) ||
			(it.class == phase.ClassAuth && it.typ == v1alpha1.PolicyTypePlugin))
	}) {
		for _, it := range chain {
			if it.typ != v1alpha1.PolicyTypeCache {
				continue
			}
			if it.scope == phase.ScopeGateway {
				m.add(CodeCacheGuardrail, v1alpha1.KindGateway, gwRes.Name, specPath(fieldPolicies, it.name))
			} else {
				m.add(CodeCacheGuardrail, v1alpha1.KindRoute, name, specPath(fieldPolicies, it.name))
			}
		}
	}
	// Protocol rules, one finding per Policy: a Route Policy of a type that
	// reads one protocol, but ai.mcp, where the Route serves another; an
	// ai.* Policy a composition that calls an ai Upstream cannot run; on a
	// stream one that caches or reads a body whole; and where the Route
	// publishes one that caches or reads the response body whole. An
	// inherited one is the Route's to exclude, and one of a grpc Upstream is
	// at the Route's entry for it. A Route that takes messages has rules of its
	// own (unfitTopic) instead of those of a stream, a composition and a
	// response.
	session, grpc := modelStream(m.b, rt)
	grpc = grpc && !messages
	publishes := modelPublishes(m.b, rt)
	composed := func(it modelItem) bool {
		return rt.Spec.Composition != nil && protocols[v1alpha1.UpstreamProtocolAI] && it.protocol == v1alpha1.UpstreamProtocolAI &&
			(it.typ != v1alpha1.PolicyTypeAITokenBudget || rt.Spec.Composition.Mode != v1alpha1.CompositionModeAggregate)
	}
	for _, it := range chain {
		code := ""
		switch {
		case messages:
			if it.unfitTopic(consumes) || it.scope == phase.ScopeRoute && it.protocol != "" && !protocols[it.protocol] && all {
				code = CodeProtocol
			}
		case it.scope == phase.ScopeRoute && it.typ == v1alpha1.PolicyTypeAIMCP:
		case it.scope == phase.ScopeRoute && it.protocol != "" && !protocols[it.protocol] && all:
			code = CodeProtocol
		case composed(it):
			code = CodeComposition
		case (session || grpc) && it.unfitClient():
			code = CodeProtocol
		case publishes && it.unfitAnswer():
			code = CodeProtocol
		default:
		}
		switch {
		case code == "":
		case it.scope == phase.ScopeRoute:
			m.add(code, v1alpha1.KindRoute, name, specPath(fieldPolicies, it.name))
		default:
			m.addAttached(code, v1alpha1.KindRoute, name, specPath(fieldExclude, it.name), gwRes, it)
		}
	}
	// Leg order: spec.upstreams by name, then composition steps in
	// authored order, then the subgraphs of a supergraph, each existing
	// Upstream once.
	var names []string
	for _, u := range rt.Spec.Upstreams {
		if len(u.Name) <= 63 {
			names = append(names, u.Name)
		}
	}
	slices.Sort(names)
	if grpc {
		for _, n := range slices.Compact(slices.Clone(names)) {
			up, ok := modelUpstream(m.b, n)
			if !ok || up.Spec.Protocol != v1alpha1.UpstreamProtocolGRPC {
				continue
			}
			owner, _ := m.b.Get(hub.ID{Kind: v1alpha1.KindUpstream, Name: n})
			for _, it := range ups[n] {
				if it.unfitLeg(true) {
					m.addAttached(CodeProtocol, v1alpha1.KindRoute, name, specPath(fieldUpstreams, n), owner, it)
				}
			}
		}
	}
	if rt.Spec.Composition != nil {
		for _, st := range rt.Spec.Composition.Steps {
			if len(st.Upstream) <= 63 {
				names = append(names, st.Upstream)
			}
		}
	}
	if modelSupergraph(rt) {
		for _, sub := range rt.Spec.GraphQL.Subgraphs {
			if len(sub.Upstream) <= 63 {
				names = append(names, sub.Upstream)
			}
		}
	}
	for i, n := range names {
		items, ok := ups[n]
		if ok && !slices.Contains(names[:i], n) {
			c.legs = append(c.legs, modelLeg{upstream: n, phases: modelPhases(items)})
		}
	}
	for _, reason := range []hub.RemovalReason{hub.Replaced, hub.Excluded, hub.NotServed, hub.SignedIn} {
		for _, r := range removed {
			if r != nil && r.Reason == reason {
				c.removed = append(c.removed, *r)
			}
		}
	}
	c.removed = append(c.removed, signedIn...)
	return c
}

// modelPhases places items in every Phase of their set and orders each
// Phase by class, scope and position, response Phases reversed (rule 5).
func modelPhases(items []modelItem) [phase.Count][]string {
	var out [phase.Count][]string
	for p := range phase.Count {
		var es []modelItem
		for _, it := range items {
			if it.set.Has(p) {
				es = append(es, it)
			}
		}
		slices.SortStableFunc(es, func(a, b modelItem) int {
			if a.class != b.class {
				return cmp.Compare(a.class, b.class)
			}
			if a.scope != b.scope {
				return cmp.Compare(a.scope, b.scope)
			}
			return cmp.Compare(a.pos, b.pos)
		})
		if p.IsResponse() {
			slices.Reverse(es)
		}
		for _, it := range es {
			out[p] = append(out[p], it.key())
		}
	}
	return out
}

// keys renders the entries of one Phase.
func keys(es []hub.Entry) []string {
	var out []string
	for _, e := range es {
		out = append(out, entryKey(e))
	}
	return out
}

// compare reports every difference between the model and a Run result.
func (m *precedenceModel) compare(t *testing.T, chains map[string]*hub.Chain, ds diag.List) {
	t.Helper()
	got, related := map[string]int{}, map[string][]string{}
	for _, d := range ds {
		switch d.Code {
		case CodeSlot, CodeOverridable, CodeScope, CodeFailureMode, CodeCacheGuardrail, CodeProtocol, CodeComposition:
		default:
			t.Errorf("stage I raised %s: %+v", d.Code, d)
			continue
		}
		if d.Resource == nil {
			t.Errorf("finding without a resource: %+v", d)
			continue
		}
		key := findingKey(d.Code, d.Resource.Kind, d.Resource.Name, d.Path)
		got[key]++
		if d.Code == CodeOverridable {
			continue
		}
		for _, r := range d.Related {
			related[key] = append(related[key], fmt.Sprintf("%s %s:%d:%d", r.Message, r.File, r.Line, r.Column))
		}
	}
	for k, n := range got {
		if want := m.diags[k]; n != want {
			t.Errorf("finding %s raised %d times, want %d", k, n, want)
		}
		// Findings of one key differ in the Policy they relate alone, so
		// their related locations compare as one sorted list.
		rel, want := slices.Sorted(slices.Values(related[k])), slices.Sorted(slices.Values(m.related[k]))
		if !slices.Equal(rel, want) {
			t.Errorf("finding %s: related %q, want %q", k, rel, want)
		}
	}
	for k, want := range m.diags {
		if _, ok := got[k]; !ok {
			t.Errorf("finding %s raised 0 times, want %d", k, want)
		}
	}
	if len(chains) != len(m.chains) {
		t.Errorf("%d chains, want %d", len(chains), len(m.chains))
	}
	for name, want := range m.chains {
		c, ok := chains[name]
		if !ok {
			t.Errorf("no chain for Route %s", name)
			continue
		}
		for p := range phase.Count {
			if g := keys(c.Client[p]); !slices.Equal(g, want.client[p]) {
				t.Errorf("%s client %s = %q, want %q", name, p, g, want.client[p])
			}
		}
		var legs []string
		for _, l := range c.Legs {
			legs = append(legs, l.Upstream)
		}
		var wantLegs []string
		for _, l := range want.legs {
			wantLegs = append(wantLegs, l.upstream)
		}
		if !slices.Equal(legs, wantLegs) {
			t.Errorf("%s legs = %q, want %q", name, legs, wantLegs)
			continue
		}
		for i, l := range want.legs {
			for p := range phase.Count {
				if g := keys(c.Legs[i].Phases[p]); !slices.Equal(g, l.phases[p]) {
					t.Errorf("%s leg %s %s = %q, want %q", name, l.upstream, p, g, l.phases[p])
				}
			}
		}
		if !slices.Equal(c.Removed, want.removed) {
			t.Errorf("%s Removed = %+v, want %+v", name, c.Removed, want.removed)
		}
	}
}
