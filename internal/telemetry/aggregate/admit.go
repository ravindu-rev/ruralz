// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// ErrShape is returned by Admit for a Shape no valid Revision produces.
var ErrShape = errors.New("aggregate: invalid shape")

// unit is one admission decision: the label sets of one family for one
// listener or resource, admitted or folded together.
type unit struct {
	fam  *family
	kind role
	// res names what the label sets belong to, as in groupKey; without the
	// Tier and the currency of a cost.
	res string
	// keys are the groups that hold the label sets: one for each Phase of a
	// per-Phase family, for each tool of an MCP Server, for each Tier of a cost
	// and for each pair of AIProviders of the Provider Fallbacks of an AIModel,
	// and one of any other family. A unit without keys counts label sets that
	// folded.
	keys []groupKey
	// call is the provider call that the label sets of a family perCall
	// belong to.
	call     aiCallRef
	codes    []string
	fan      int
	series   int
	admitted bool
	striped  bool
}

// oneKey is the key of a unit of one group.
func oneKey(res string) []groupKey { return []groupKey{{res: res, phase: -1}} }

// normShape is a Shape with sorted, validated names.
type normShape struct {
	listeners []string
	routes    []string
	upstreams []string
	policies  []emit.PolicyShape
	// kinds holds the listeners of devices (Shape.DeviceListeners) and the event
	// sources (Shape.EventSources); every other listener is a requestListener.
	kinds map[string]listenerKind
	// plugins are the Plugins the plugin Policies name, sorted, each once.
	plugins []string
	// cached holds the Routes with a cache Policy (Shape.CachedRoutes), gated
	// those with a response body gate (Shape.GatedRoutes) and sessions those with
	// GraphQL sessions (Shape.SessionRoutes).
	cached, gated, sessions map[string]bool
	// brokers are the Upstreams of message brokers (Shape.Brokers) by name.
	brokers map[string]emit.BrokerShape
	// mirrors are the Route mirrors (Shape.Mirrors), sorted by Route, then
	// Upstream.
	mirrors []emit.MirrorShape
	ai      aiShape
}

// normalize sorts every list by name bytes, sorts and deduplicates each
// Policy's codes, and rejects empty, reserved and duplicate names, a
// plugin Policy without a Plugin and another one with it, a tool of a Policy
// that is no MCP Server, a marked Route (cached, gated or with sessions) that is
// not a Route, a listener of devices or an event source that is not a listener, an
// event source that stands there twice, is one of devices too or has a protocol that
// no broker speaks, a broker that is not an Upstream or stands there twice and a
// mirror of a Route that is not a Route, so any permutation of a Shape admits
// identically. A marked Route may repeat (a Route with cache Policies at two
// scopes): it is marked once, as Policy codes are deduplicated. The tools of a
// Policy keep their order, which their handles have.
func normalize(s emit.Shape) (normShape, error) {
	var n normShape
	var err error
	if n.listeners, err = sortedNames("listener", s.Listeners); err != nil {
		return n, err
	}
	if n.kinds, err = listenerKinds(s, n.listeners); err != nil {
		return n, err
	}
	if n.routes, err = sortedNames("Route", s.Routes); err != nil {
		return n, err
	}
	if n.cached, err = markedNames("cached", "Route", s.CachedRoutes, n.routes); err != nil {
		return n, err
	}
	if n.gated, err = markedNames("gated", "Route", s.GatedRoutes, n.routes); err != nil {
		return n, err
	}
	if n.sessions, err = markedNames("session", "Route", s.SessionRoutes, n.routes); err != nil {
		return n, err
	}
	if n.upstreams, err = sortedNames("Upstream", s.Upstreams); err != nil {
		return n, err
	}
	if n.brokers, err = brokersByName(s.Brokers, n.upstreams); err != nil {
		return n, err
	}
	if n.mirrors, err = sortedMirrors(s.Mirrors, n.routes); err != nil {
		return n, err
	}
	n.policies = make([]emit.PolicyShape, len(s.Policies))
	names := make([]string, len(s.Policies))
	for i, p := range s.Policies {
		p.Codes = slices.Compact(slices.Sorted(slices.Values(p.Codes)))
		if p.Tools, err = toolLabels(p); err != nil {
			return n, err
		}
		n.policies[i] = p
		names[i] = p.Name
		if (p.Type == typePlugin) != (p.Plugin != "") {
			return n, fmt.Errorf("%w: Policy %q of type %q names the Plugin %q", ErrShape, p.Name, p.Type, p.Plugin)
		}
		if p.Plugin != "" {
			n.plugins = append(n.plugins, p.Plugin)
		}
	}
	if _, err := sortedNames("Policy", names); err != nil {
		return n, err
	}
	// Several Policies may run one Plugin.
	slices.Sort(n.plugins)
	if n.plugins, err = sortedNames("Plugin", slices.Compact(n.plugins)); err != nil {
		return n, err
	}
	slices.SortFunc(n.policies, func(a, b emit.PolicyShape) int { return cmp.Compare(a.Name, b.Name) })
	n.ai, err = normalizeAI(s.AI, n.routes, n.policies)
	return n, err
}

// toolLabels returns the label values of the tools of Policy p, in their order.
// It rejects a tool of a Policy that is no MCP Server, and an empty or duplicate
// name. A tool may be named like a reserved value: the Policy beside it is not.
func toolLabels(p emit.PolicyShape) ([]string, error) {
	if len(p.Tools) > 0 && p.Type != typeMCP {
		return nil, fmt.Errorf("%w: Policy %q of type %q has tools", ErrShape, p.Name, p.Type)
	}
	out := make([]string, len(p.Tools))
	seen := make(map[string]struct{}, len(p.Tools))
	for i, name := range p.Tools {
		out[i] = labelValue(name)
		if name == "" {
			return nil, fmt.Errorf("%w: empty tool name of Policy %q", ErrShape, p.Name)
		}
		if _, ok := seen[out[i]]; ok {
			return nil, fmt.Errorf("%w: duplicate tool %q of Policy %q", ErrShape, name, p.Name)
		}
		seen[out[i]] = struct{}{}
	}
	return out, nil
}

// listenerKinds returns the kind of each listener of devices and of each event source
// of s by its name, each one of listeners (sorted).
func listenerKinds(s emit.Shape, listeners []string) (map[string]listenerKind, error) {
	devices, err := markedNames("device", "listener", s.DeviceListeners, listeners)
	if err != nil {
		return nil, err
	}
	out := make(map[string]listenerKind, len(devices)+len(s.EventSources))
	for name := range devices {
		out[name] = deviceListener
	}
	for _, e := range s.EventSources {
		if _, ok := slices.BinarySearch(listeners, e.Name); !ok {
			return nil, fmt.Errorf("%w: event source %q is not a listener", ErrShape, e.Name)
		}
		if _, ok := out[e.Name]; ok {
			return nil, fmt.Errorf("%w: event source %q twice, or a listener of devices too", ErrShape, e.Name)
		}
		kind, ok := sourceKind(e.Protocol)
		if !ok {
			return nil, fmt.Errorf("%w: event source %q with the protocol %d", ErrShape, e.Name, e.Protocol)
		}
		out[e.Name] = kind
	}
	return out, nil
}

// markedNames returns the set of names, each one of all (sorted), which are the
// names of every what; kind is what those of names have in common.
func markedNames(kind, what string, names, all []string) (map[string]bool, error) {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		if _, ok := slices.BinarySearch(all, name); !ok {
			return nil, fmt.Errorf("%w: %s %s %q is not a %s", ErrShape, kind, what, name, what)
		}
		set[name] = true
	}
	return set, nil
}

// records reports whether the Route named name records family f: the
// Response Cache families only with a cache Policy, those of the Semantic
// Cache only with an ai.semantic-cache one, the count of buffered event
// streams only with a response body gate, those of the operations of GraphQL
// sessions only with such sessions, and every other one always.
func (n *normShape) records(f *family, name string) bool {
	switch f.cat.Name {
	case catalog.AISemanticCacheRequestsTotal, catalog.AISemanticCacheStoreSkippedTotal:
		return n.ai.cached[name]
	case catalog.CacheRequestsTotal, catalog.CacheRevalidationsTotal:
		return n.cached[name]
	case catalog.SSEBufferedTotal:
		return n.gated[name]
	case catalog.GraphQLSessionOperationsTotal, catalog.GraphQLSessionOperationSeconds:
		return n.sessions[name]
	default:
		return true
	}
}

// upstreamRecords reports whether the Upstream named name records family f: what comes
// of a balancer, a health check or a hedge only one that is not of a message broker, the messages
// without confirmation only one that is, those of its credentials only one whose
// credentials the Node fetches, and every other one always.
func (n *normShape) upstreamRecords(f *family, name string) bool {
	b, broker := n.brokers[name]
	switch f.cat.Name {
	case catalog.UpstreamEjectionsTotal, catalog.UpstreamHealthyEndpoints, catalog.UpstreamProbesSkippedTotal, catalog.UpstreamHedgesTotal:
		return !broker
	case catalog.UpstreamUnconfirmedMessages:
		return broker
	case catalog.UpstreamSignInAgeSeconds, catalog.UpstreamRefreshFailuresTotal:
		return b.Fetches
	default:
		return true
	}
}

// brokersByName returns the Upstreams of message brokers by name, each one of upstreams
// (sorted).
func brokersByName(in []emit.BrokerShape, upstreams []string) (map[string]emit.BrokerShape, error) {
	out := make(map[string]emit.BrokerShape, len(in))
	for _, b := range in {
		if _, ok := slices.BinarySearch(upstreams, b.Upstream); !ok {
			return nil, fmt.Errorf("%w: broker Upstream %q is not an Upstream", ErrShape, b.Upstream)
		}
		if _, ok := out[b.Upstream]; ok {
			return nil, fmt.Errorf("%w: duplicate broker Upstream %q", ErrShape, b.Upstream)
		}
		out[b.Upstream] = b
	}
	return out, nil
}

func sortedNames(kind string, in []string) ([]string, error) {
	out := slices.Sorted(slices.Values(in))
	for i, name := range out {
		switch {
		case name == "":
			return nil, fmt.Errorf("%w: empty %s name", ErrShape, kind)
		case strings.HasPrefix(name, "_"):
			return nil, fmt.Errorf("%w: %s name %q is reserved", ErrShape, kind, name)
		case i > 0 && out[i-1] == name:
			return nil, fmt.Errorf("%w: duplicate %s %q", ErrShape, kind, name)
		}
	}
	return out, nil
}

// sortedMirrors returns the mirrors sorted by Route, then Upstream,
// rejecting a mirror of a Route that routes (sorted) does not hold, an
// empty or reserved Upstream name and a mirror named twice.
func sortedMirrors(in []emit.MirrorShape, routes []string) ([]emit.MirrorShape, error) {
	out := slices.SortedFunc(slices.Values(in), compareMirrors)
	for i, m := range out {
		if _, ok := slices.BinarySearch(routes, m.Route); !ok {
			return nil, fmt.Errorf("%w: mirror Route %q is not a Route", ErrShape, m.Route)
		}
		switch {
		case m.Upstream == "":
			return nil, fmt.Errorf("%w: empty mirror Upstream name of Route %q", ErrShape, m.Route)
		case strings.HasPrefix(m.Upstream, "_"):
			return nil, fmt.Errorf("%w: mirror Upstream name %q is reserved", ErrShape, m.Upstream)
		case i > 0 && out[i-1] == m:
			return nil, fmt.Errorf("%w: duplicate mirror of Route %q to %q", ErrShape, m.Route, m.Upstream)
		}
	}
	return out, nil
}

// compareMirrors orders mirrors by Route, then Upstream.
func compareMirrors(a, b emit.MirrorShape) int {
	return cmp.Or(cmp.Compare(a.Route, b.Route), cmp.Compare(a.Upstream, b.Upstream))
}

// budget tracks admission and striping counts while deciding one Plan.
type budget struct {
	lim            Limits
	famSets        []int
	famResources   []int
	revision       int
	listenerSeries int
	listenerHists  int
	policySeries   int
	policyHists    int
}

// decide computes the admission of a normalized shape: listener families
// first (never folded), then AIModels, AIProviders, Plugins, Policies,
// Routes and Upstreams in (kind bytes, name bytes) order, each resource's
// families in catalog order; what a Route shares with a mirror or a provider
// call comes after what every Route has of its own.
// It depends only on the shape and the limits.
func (r *Registry) decide(n normShape) []unit {
	b := &budget{
		lim:            r.limits,
		famSets:        make([]int, len(r.fams)),
		famResources:   make([]int, len(r.fams)),
		listenerSeries: r.nodeStripedSeries,
		listenerHists:  r.nodeStripedHists,
	}
	var units []unit
	for _, l := range n.listeners {
		for _, f := range r.fams {
			if f.role != roleListener {
				continue
			}
			kind := n.kinds[l]
			u := unit{fam: f, kind: roleListener, res: l, keys: oneKey(l), fan: f.kinds[kind].n, admitted: true}
			if u.fan == 0 {
				continue
			}
			if f.byKind {
				u.keys[0].kind = kind
			}
			u.series = u.fan * f.seriesPerSet()
			b.revision += u.series
			b.famSets[f.idx] += u.fan
			u.striped = b.stripeListener(f, u.fan)
			units = append(units, u)
		}
	}
	units = r.decideAI(b, units, &n.ai)
	units = r.decideResources(b, units, rolePlugin, n.plugins, nil, 0)
	for _, p := range n.policies {
		for _, f := range r.fams {
			if f.role != rolePolicy || !policyApplies(f, p) {
				continue
			}
			u := unit{fam: f, kind: rolePolicy, res: p.Name, keys: policyKeys(f, p)}
			if len(u.keys) == 0 {
				continue
			}
			switch f.layout {
			case layoutResultCode:
				u.codes = p.Codes
				u.fan = 1 + len(p.Codes)
			case layoutCode:
				u.fan = r.pluginCodeCapacity()
			case layoutEvents:
				u.fan = guestEventNames
			case layoutValues, layoutStatus, layoutListenerRequests, layoutAttempts, layoutRevisionInfo, layoutInfo, layoutComputed, layoutNamed, layoutMoney:
				u.fan = f.n * len(u.keys)
			}
			b.admit(&u)
			if u.admitted && p.Gateway {
				u.striped = b.stripePolicy(f, u.fan)
			}
			units = append(units, u)
		}
	}
	units = r.decideResources(b, units, roleRoute, n.routes, n.records, b.lim.StripedRoutes)
	units = r.decideMirrors(b, units, n.mirrors)
	units = r.decideCalls(b, units, &n.ai)
	return r.decideResources(b, units, roleUpstream, n.upstreams, n.upstreamRecords, b.lim.StripedUpstreams)
}

// decideMirrors appends the units of the Route mirror families, one per
// mirror in (Route, Upstream) order, after the Routes' own: a mirror's
// label sets belong to its Route, so they take the Route's place in the
// admission order. They are never striped.
func (r *Registry) decideMirrors(b *budget, units []unit, mirrors []emit.MirrorShape) []unit {
	for _, m := range mirrors {
		for _, f := range r.fams {
			if !f.perMirror() {
				continue
			}
			res := joinLabels(m.Route, m.Upstream)
			u := unit{fam: f, kind: roleRoute, res: res, keys: oneKey(res), fan: f.n}
			b.admit(&u)
			units = append(units, u)
		}
	}
	return units
}

// decideResources appends the units of the Plugins, Routes or Upstreams in
// names. A resource gets no label set of a family it does not record, with
// a records not nil: its handles of that family stay no-ops and spend none
// of the family's budget.
func (r *Registry) decideResources(b *budget, units []unit, kind role, names []string, records func(*family, string) bool, stripedCap int) []unit {
	for _, name := range names {
		for _, f := range r.fams {
			if f.role != kind || len(f.labels) > 1 || (records != nil && !records(f, name)) {
				continue
			}
			u := unit{fam: f, kind: kind, res: name, keys: oneKey(name), fan: f.n}
			if f.layout == layoutAttempts {
				u.fan = numClasses + len(f.enums[1].Values) - 1
			}
			b.admit(&u)
			if u.admitted {
				u.striped = f.cat.Striped && b.famResources[f.idx] < stripedCap
				b.famResources[f.idx]++
			}
			units = append(units, u)
		}
	}
	return units
}

// admit decides one resource unit against the family and Revision limits.
func (b *budget) admit(u *unit) {
	f := u.fam
	u.series = u.fan * f.seriesPerSet()
	limit := b.lim.CounterFamily
	if f.hist {
		limit = b.lim.HistogramFamily
	}
	if b.famSets[f.idx]+u.fan <= limit && b.revision+u.series <= b.lim.Revision {
		u.admitted = true
		b.famSets[f.idx] += u.fan
		b.revision += u.series
	}
}

// stripeListener reports whether a listener unit fits the listener and
// enumeration-only striping caps, and counts it.
func (b *budget) stripeListener(f *family, fan int) bool {
	if !f.cat.Striped {
		return false
	}
	if f.hist {
		if b.listenerHists+fan > b.lim.ListenerStripedHistograms {
			return false
		}
		b.listenerHists += fan
		return true
	}
	if b.listenerSeries+fan > b.lim.ListenerStripedSeries {
		return false
	}
	b.listenerSeries += fan
	return true
}

// stripePolicy reports whether a Gateway-scoped Policy unit fits the
// Policy striping caps, and counts it.
func (b *budget) stripePolicy(f *family, fan int) bool {
	if !f.cat.Striped {
		return false
	}
	if f.hist {
		if b.policyHists+fan > b.lim.PolicyStripedHistograms {
			return false
		}
		b.policyHists += fan
		return true
	}
	if b.policySeries+fan > b.lim.PolicyStripedSeries {
		return false
	}
	b.policySeries += fan
	return true
}

// policyKeys returns the keys of the groups that family f has for Policy p:
// one for each of its Phases that the family has label sets for, one for each of
// its tools, or one of a family with neither label.
func policyKeys(f *family, p emit.PolicyShape) []groupKey {
	var out []groupKey
	switch {
	case f.perTool():
		for _, tool := range p.Tools {
			out = append(out, groupKey{res: joinLabels(p.Name, tool), phase: -1})
		}
		return out
	case f.phase == nil:
		return oneKey(p.Name)
	}
	for i := range f.phase {
		if p.Phases&(1<<uint(i)) != 0 && phaseApplies(f, i) {
			out = append(out, groupKey{res: p.Name, phase: int8(i)})
		}
	}
	return out
}

// Plan is the admission result of one Revision (emit.Plan): handles for
// every listener, Route, Upstream and Policy of its Shape, folded label
// sets pointing at _overflow. It is immutable once Admit returns.
type Plan struct {
	r         *Registry
	listeners map[string]*emit.ListenerMetrics
	routes    map[string]*emit.RouteMetrics
	upstreams map[string]*emit.UpstreamMetrics
	policies  map[string]*emit.PolicyMetrics
	// plugins are the metrics of the Policies that run each Plugin.
	plugins map[string][]*emit.PolicyMetrics
	// mirrors are the metrics of the Route mirrors, by the names of the
	// Route and the Upstream, joined.
	mirrors map[string]*emit.MirrorMetrics
	ai      *aiPlan
	entries []*planEntry
	folded  []int
	binding *Binding
}

// planEntry is one plan's reference to one group.
type planEntry struct {
	g   *group
	hs  handleSet
	pos int
}

// Admit implements emit.Meter: it plans handles for Shape s off the
// request path. Admission depends only on s: existing label sets of the
// same names are reused so values survive Hot Reloads, new ones stay
// pending until Bind.
func (r *Registry) Admit(s emit.Shape) (emit.Plan, error) {
	n, err := normalize(s)
	if err != nil {
		return nil, err
	}
	units := r.decide(n)
	now := r.clk.Now()
	p := &Plan{
		r:         r,
		listeners: make(map[string]*emit.ListenerMetrics, len(n.listeners)),
		routes:    make(map[string]*emit.RouteMetrics, len(n.routes)+1),
		upstreams: make(map[string]*emit.UpstreamMetrics, len(n.upstreams)),
		policies:  make(map[string]*emit.PolicyMetrics, len(n.policies)),
		plugins:   make(map[string][]*emit.PolicyMetrics, len(n.plugins)),
		mirrors:   make(map[string]*emit.MirrorMetrics, len(n.mirrors)),
		ai:        newAIPlan(&n.ai),
		folded:    make([]int, len(r.fams)),
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range n.listeners {
		p.listeners[l] = noopListenerMetrics()
	}
	for _, name := range n.routes {
		p.routes[name] = noopRouteMetrics()
	}
	for _, name := range n.upstreams {
		p.upstreams[name] = noopUpstreamMetrics()
	}
	for _, pol := range n.policies {
		m := noopPolicyMetrics()
		m.AI.MCP.Tools = emit.NoopAIMCPTools(len(pol.Tools))
		p.policies[pol.Name] = m
		if pol.Plugin != "" {
			p.plugins[pol.Plugin] = append(p.plugins[pol.Plugin], m)
		}
	}
	for _, m := range n.mirrors {
		p.mirrors[joinLabels(m.Route, m.Upstream)] = noopMirrorMetrics()
	}
	p.routes[Unmatched] = r.unmatchedRoute(now)
	admitted := make([]bool, len(r.fams))
	for i := range units {
		if f := units[i].fam; f.foldable() && !admitted[f.idx] {
			admitted[f.idx] = true
			r.overflowGroups(f, n.ai.currencies, now)
		}
	}
	p.ai.fold(r, now)
	for i := range units {
		u := &units[i]
		for k, key := range u.keys {
			var hs handleSet
			if u.admitted {
				hs = r.planGroup(p, u, key, now)
			} else {
				hs = r.overflowGroup(u.fam, u.fam.overflowKey(key), now).shared
			}
			p.wire(u, k, hs)
		}
		if !u.admitted {
			p.folded[u.fam.idx] += u.fan
		}
	}
	p.ai.finish(p)
	return p, nil
}

// planGroup returns handles for an admitted unit's group, reusing a live
// or retiring group of the same key (kept by name) or creating a pending
// one.
func (r *Registry) planGroup(p *Plan, u *unit, key groupKey, now time.Time) handleSet {
	g := u.fam.groups[key]
	if g == nil {
		g = r.newGroup(u.fam, groupSpec{key: key, striped: u.striped, codes: u.codes, start: now})
	}
	hs := newHandleSet(g)
	p.entries = append(p.entries, &planEntry{g: g, hs: hs})
	return hs
}

// overflowGroup returns the _overflow group key of family f, one that
// overflowKey returns, exported at 0 from the family's first admission. It
// is never folded or released.
func (r *Registry) overflowGroup(f *family, key groupKey, now time.Time) *group {
	if g := f.overflow[key]; g != nil {
		return g
	}
	g := r.fixedGroup(f, key, f.overflowStriped, now)
	f.overflow[key] = g
	return g
}

// overflowGroups creates the _overflow label sets of family f at its first
// admission: every non-code enumeration, for each Phase a Policy of a
// per-Phase family can record (the label sets a folded Policy can reach),
// and for each of currencies those of an amount of money.
func (r *Registry) overflowGroups(f *family, currencies []string, now time.Time) {
	for _, key := range f.overflowKeys(currencies) {
		r.overflowGroup(f, key, now)
	}
}

// unmatchedRoute returns the Route handles of requests no Route matched
// (route="_unmatched"); the families only some Routes record never do.
func (r *Registry) unmatchedRoute(now time.Time) *emit.RouteMetrics {
	m := noopRouteMetrics()
	for _, f := range r.fams {
		if !f.hasUnmatched() {
			continue
		}
		if f.unmatched == nil {
			f.unmatched = r.fixedGroup(f, groupKey{res: Unmatched, phase: -1}, f.unmatchedStriped, now)
		}
		if hs := f.unmatched.shared; f.hist {
			m.Duration = hs.hist(0)
		} else {
			m.Requests = hs.status()
		}
	}
	return m
}

// wire stores the handles of the group u.keys[k] into the plan's metric
// structs.
func (p *Plan) wire(u *unit, k int, hs handleSet) {
	f := u.fam
	switch u.kind {
	case roleListener:
		wireListener(p.listeners[u.res], f.cat.Name, u.keys[k].kind, hs)
	case roleRoute:
		switch {
		case f.perMirror():
			wireMirror(p.mirrors[u.res], f.cat.Name, hs)
		case f.perCall():
			p.ai.wireCall(u, k, hs)
		default:
			wireRoute(p.routes[u.res], f.cat.Name, hs)
		}
	case roleAIModel, roleAIProvider:
		p.ai.wire(u, k, hs)
	case roleUpstream:
		wireUpstream(p.upstreams[u.res], f.cat.Name, hs)
	case rolePolicy:
		if f.perTool() {
			wireTool(&p.policies[u.res].AI.MCP.Tools[k], f.cat.Name, hs)
			return
		}
		wirePolicy(p.policies[u.res], f.cat.Name, u.keys[k].phase, hs)
	case rolePlugin:
		for _, m := range p.plugins[u.res] {
			wirePlugin(m, f.cat.Name, hs)
		}
	case roleNode:
	}
}

// Listener implements emit.Plan; an unknown name records nothing.
func (p *Plan) Listener(name string) *emit.ListenerMetrics {
	if m := p.listeners[name]; m != nil {
		return m
	}
	return noopListenerMetrics()
}

// Route implements emit.Plan; Route(Unmatched) records route="_unmatched",
// an unknown name records nothing.
func (p *Plan) Route(name string) *emit.RouteMetrics {
	if m := p.routes[name]; m != nil {
		return m
	}
	return noopRouteMetrics()
}

// Upstream implements emit.Plan; an unknown name records nothing.
func (p *Plan) Upstream(name string) *emit.UpstreamMetrics {
	if m := p.upstreams[name]; m != nil {
		return m
	}
	return noopUpstreamMetrics()
}

// Mirror implements emit.Plan: the handles of the mirror of route to
// upstream; a mirror the Shape did not name records nothing.
func (p *Plan) Mirror(route, upstream string) *emit.MirrorMetrics {
	if m := p.mirrors[joinLabels(route, upstream)]; m != nil {
		return m
	}
	return noopMirrorMetrics()
}

// AIModel implements emit.Plan: the handles of the AIModel aimodel as route
// serves it. An AIModel the Shape does not name for the Route has no
// candidates.
func (p *Plan) AIModel(route, aimodel string) *emit.AIModelMetrics { return p.ai.model(route, aimodel) }

// AICredential implements emit.Plan: the handles of the credentials that the
// Node fetches for the AIProvider provider. One the Shape does not name in
// emit.AIShape.Credentials records nothing.
func (p *Plan) AICredential(provider string) *emit.CredentialMetrics {
	return p.ai.credential(provider)
}

// Policy implements emit.Plan; an unknown name records nothing.
func (p *Plan) Policy(name string) *emit.PolicyMetrics {
	if m := p.policies[name]; m != nil {
		return m
	}
	return noopPolicyMetrics()
}

// Folded returns the number of label sets of family name this Plan folded
// into _overflow at admission.
func (p *Plan) Folded(name string) int {
	if f := p.r.byName[name]; f != nil {
		return p.folded[f.idx]
	}
	return 0
}
