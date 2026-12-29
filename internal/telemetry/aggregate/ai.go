// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// aiShape is emit.AIShape in the order of admission, its names as the
// values of labels.
type aiShape struct {
	tiers []string
	// currencies are those of the calls that have a price, sorted.
	currencies []string
	// models are the AIModels, sorted by name. The first, without a name, are
	// the calls of the Policies, when there are any.
	models []aiModel
	// providers are the models of AIProviders that anything calls, sorted.
	providers []aiProvider
	// credentials are the AIProviders of these that the Node fetches a token or
	// credentials for, sorted.
	credentials []string
	// policyCalls are the calls of the Policies: those of the first Policy by
	// name in config order, then those of the next. The index of one is its
	// emit.AICallID, and ofPolicy those of a Policy.
	policyCalls []aiCall
	ofPolicy    map[string][]emit.AICallID
	// routes are the AI Routes, sorted by name, and cached holds those with
	// a Semantic Cache.
	routes []aiRoute
	cached map[string]bool
}

// aiCall is a provider call by its labels: emit.AICallShape.
type aiCall struct{ provider, model, currency string }

// aiProvider is a model of an AIProvider.
type aiProvider struct {
	provider, model string
	// estimated says that a candidate of an AIModel calls it, whose input
	// tokens the Node estimates.
	estimated bool
}

// aiModel is an AIModel, or what the Policies call.
type aiModel struct {
	name string
	// calls are the distinct calls of the candidates, sorted, and of holds the
	// index of the call of each candidate.
	calls []aiCall
	of    []int
	// providers are the distinct AIProviders of the candidates, sorted, and
	// provider holds the index of that of each candidate.
	providers []string
	provider  []int
}

// aiRoute is an AI Route.
type aiRoute struct {
	name string
	// models are the names of the AIModels it serves and policies those of
	// its Policies that call a provider, each sorted, without duplicates.
	models, policies []string
}

// aiCallRef names a call of a Route in an aiShape.
type aiCallRef struct {
	route *aiRoute
	model *aiModel
	// call is an index of aiModel.calls.
	call int
}

// labelValue returns v as the value of a label: without labelSep, which a
// model identifier and a Tier may hold.
func labelValue(v string) string { return strings.ReplaceAll(v, labelSep, "\uFFFD") }

// normalizeAI checks an AIShape and sorts it, so that any permutation of it
// is admitted alike. The order of the Tiers has a meaning and stays.
func normalizeAI(s emit.AIShape, routes []string, policies []emit.PolicyShape) (aiShape, error) {
	a := aiShape{ofPolicy: map[string][]emit.AICallID{}, cached: map[string]bool{}}
	if len(s.Tiers) > 0 && s.Tiers[0] != "" {
		return a, fmt.Errorf("%w: the first Tier is %q, not that of a request without one", ErrShape, s.Tiers[0])
	}
	a.tiers = []string{""}
	for i, tier := range s.Tiers[min(1, len(s.Tiers)):] {
		if slices.Contains(s.Tiers[:i+1], tier) {
			return a, fmt.Errorf("%w: duplicate Tier %q", ErrShape, tier)
		}
		a.tiers = append(a.tiers, labelValue(tier))
	}
	priced := map[emit.AICallShape]string{}
	for _, p := range policies {
		for _, c := range p.Calls {
			call, err := callOf(c, priced)
			if err != nil {
				return a, fmt.Errorf("%w, called by Policy %q", err, p.Name)
			}
			a.ofPolicy[p.Name] = append(a.ofPolicy[p.Name], emit.AICallID(len(a.policyCalls)))
			a.policyCalls = append(a.policyCalls, call)
		}
	}
	if len(a.policyCalls) > 0 {
		a.models = append(a.models, newAIModel("", a.policyCalls))
	}
	names := make([]string, len(s.Models))
	for i, m := range s.Models {
		names[i] = m.Name
	}
	if _, err := sortedNames("AIModel", names); err != nil {
		return a, err
	}
	for _, m := range s.Models {
		if len(m.Candidates) == 0 {
			return a, fmt.Errorf("%w: AIModel %q has no candidate", ErrShape, m.Name)
		}
		calls := make([]aiCall, len(m.Candidates))
		for i, c := range m.Candidates {
			var err error
			if calls[i], err = callOf(c, priced); err != nil {
				return a, fmt.Errorf("%w, called by AIModel %q", err, m.Name)
			}
		}
		a.models = append(a.models, newAIModel(m.Name, calls))
	}
	slices.SortFunc(a.models, func(x, y aiModel) int { return cmp.Compare(x.name, y.name) })
	a.collect()
	if err := a.setCredentials(s.Credentials); err != nil {
		return a, err
	}
	return a, a.setRoutes(s.Routes, routes)
}

// callOf returns the labels of a call. priced holds the currency of each call
// before it, by the call without one: a model of an AIProvider has one price,
// whoever calls it.
func callOf(c emit.AICallShape, priced map[emit.AICallShape]string) (aiCall, error) {
	if c.Provider == "" || strings.HasPrefix(c.Provider, "_") || c.Model == "" {
		return aiCall{}, fmt.Errorf("%w: model %q of AIProvider %q", ErrShape, c.Model, c.Provider)
	}
	of := emit.AICallShape{Provider: c.Provider, Model: c.Model}
	if before, ok := priced[of]; ok && before != c.Currency {
		return aiCall{}, fmt.Errorf("%w: model %q of AIProvider %q is priced in %q and in %q", ErrShape, c.Model, c.Provider, before, c.Currency)
	}
	priced[of] = c.Currency
	return aiCall{provider: labelValue(c.Provider), model: labelValue(c.Model), currency: labelValue(c.Currency)}, nil
}

// compareCalls orders calls by AIProvider, then model.
func compareCalls(a, b aiCall) int {
	return cmp.Or(cmp.Compare(a.provider, b.provider), cmp.Compare(a.model, b.model))
}

// newAIModel returns the AIModel name of the given candidates.
func newAIModel(name string, candidates []aiCall) aiModel {
	m := aiModel{name: name}
	// Two models can share a label value and not the currency (labelValue).
	m.calls = slices.SortedFunc(slices.Values(candidates), func(a, b aiCall) int {
		return cmp.Or(compareCalls(a, b), cmp.Compare(a.currency, b.currency))
	})
	m.calls = slices.CompactFunc(m.calls, func(a, b aiCall) bool { return compareCalls(a, b) == 0 })
	for _, c := range m.calls {
		if n := len(m.providers); n == 0 || m.providers[n-1] != c.provider {
			m.providers = append(m.providers, c.provider)
		}
	}
	m.of, m.provider = make([]int, len(candidates)), make([]int, len(candidates))
	for i, c := range candidates {
		m.of[i], _ = slices.BinarySearchFunc(m.calls, c, compareCalls)
		m.provider[i], _ = slices.BinarySearch(m.providers, c.provider)
	}
	return m
}

// pairs returns the pairs of AIProviders that a Provider Fallback of the
// AIModel can go between, each as the index of the one that failed times
// len(m.providers) plus that of the one that follows: any two of them, and
// an AIProvider and itself when two candidates call it.
func (m *aiModel) pairs() []int {
	of := make([]int, len(m.providers))
	for _, p := range m.provider {
		of[p]++
	}
	var out []int
	for from := range of {
		for to := range of {
			if from != to || of[from] > 1 {
				out = append(out, from*len(of)+to)
			}
		}
	}
	return out
}

// numPairs returns len(m.pairs()).
func (m *aiModel) numPairs() int {
	n := len(m.providers) * (len(m.providers) - 1)
	of := make([]int, len(m.providers))
	for _, p := range m.provider {
		of[p]++
		if of[p] == 2 {
			n++
		}
	}
	return n
}

// collect sets the AIProviders and the currencies of all calls.
func (a *aiShape) collect() {
	for i := range a.models {
		m := &a.models[i]
		for _, c := range m.calls {
			a.providers = append(a.providers, aiProvider{provider: c.provider, model: c.model, estimated: m.name != ""})
			if c.currency != "" {
				a.currencies = append(a.currencies, c.currency)
			}
		}
	}
	slices.Sort(a.currencies)
	a.currencies = slices.Compact(a.currencies)
	slices.SortFunc(a.providers, func(x, y aiProvider) int {
		return cmp.Or(cmp.Compare(x.provider, y.provider), cmp.Compare(x.model, y.model), compareBool(y.estimated, x.estimated))
	})
	// Of two alike the first stays, which is one that a candidate calls.
	a.providers = slices.CompactFunc(a.providers, func(x, y aiProvider) bool { return x.provider == y.provider && x.model == y.model })
}

// setCredentials sets the AIProviders that the Node fetches a token or
// credentials for, checking that something calls each.
func (a *aiShape) setCredentials(in []string) error {
	var err error
	if a.credentials, err = sortedNames("AIProvider", in); err != nil {
		return err
	}
	for _, name := range a.credentials {
		if !slices.ContainsFunc(a.providers, func(p aiProvider) bool { return p.provider == name }) {
			return fmt.Errorf("%w: nothing calls AIProvider %q, whose credentials the Node fetches", ErrShape, name)
		}
	}
	return nil
}

// compareBool orders false before true.
func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	default:
		return 1
	}
}

// setRoutes sets the AI Routes, each one of routes (sorted), checking that
// what they name is in the shape.
func (a *aiShape) setRoutes(in []emit.AIRouteShape, routes []string) error {
	// Routes that serve the same AIModels may share the list of them.
	type list struct {
		first *string
		n     int
	}
	sorted := map[list][]string{}
	a.routes = make([]aiRoute, len(in))
	for i, s := range in {
		if _, ok := slices.BinarySearch(routes, s.Route); !ok {
			return fmt.Errorf("%w: AI Route %q is not a Route", ErrShape, s.Route)
		}
		for _, p := range s.Policies {
			if len(a.ofPolicy[p]) == 0 {
				return fmt.Errorf("%w: Policy %q of Route %q calls no AIProvider", ErrShape, p, s.Route)
			}
		}
		r := &a.routes[i]
		r.name = s.Route
		r.policies = slices.Compact(slices.Sorted(slices.Values(s.Policies)))
		if len(s.Models) > 0 {
			key := list{&s.Models[0], len(s.Models)}
			if sorted[key] == nil {
				for _, name := range s.Models {
					if name == "" || a.model(name) == nil {
						return fmt.Errorf("%w: AIModel %q of Route %q is not in the shape", ErrShape, name, s.Route)
					}
				}
				sorted[key] = slices.Compact(slices.Sorted(slices.Values(s.Models)))
			}
			r.models = sorted[key]
		}
		if s.SemanticCache {
			a.cached[s.Route] = true
		}
	}
	slices.SortFunc(a.routes, func(x, y aiRoute) int { return cmp.Compare(x.name, y.name) })
	for i := range a.routes {
		if i > 0 && a.routes[i-1].name == a.routes[i].name {
			return fmt.Errorf("%w: duplicate AI Route %q", ErrShape, a.routes[i].name)
		}
	}
	return nil
}

// model returns the AIModel name, "" for the calls of the Policies, or nil.
func (a *aiShape) model(name string) *aiModel {
	i, ok := slices.BinarySearchFunc(a.models, name, func(m aiModel, name string) int { return cmp.Compare(m.name, name) })
	if !ok {
		return nil
	}
	return &a.models[i]
}

// serves reports whether route serves the AIModel aimodel.
func (a *aiShape) serves(route, aimodel string) bool {
	i, ok := slices.BinarySearchFunc(a.routes, route, func(r aiRoute, name string) int { return cmp.Compare(r.name, name) })
	if !ok {
		return false
	}
	_, ok = slices.BinarySearch(a.routes[i].models, aimodel)
	return ok
}

// policyCallRecords reports whether what a Policy calls a provider for
// records family f of class catalog.ClassAIModel: its price and how long it
// takes. It is never streamed, has no Prompt Cache marker of a client and no
// other candidate.
func policyCallRecords(f *family) bool {
	return f.cat.Name == catalog.AIUnpricedRequestsTotal || f.cat.Name == catalog.AIRequestDurationSeconds
}

// decideAI appends the units of the AIModels, those of the calls of the
// Policies first, then of the models of the AIProviders, and then of the
// credentials that the Node fetches for these.
func (r *Registry) decideAI(b *budget, units []unit, a *aiShape) []unit {
	add := func(u unit) {
		b.admit(&u)
		if u.admitted && u.fam.cat.Name == catalog.AIFallbacksTotal {
			u.keys = fallbackKeys(a.model(u.res))
		}
		units = append(units, u)
	}
	for i := range a.models {
		m := &a.models[i]
		for _, c := range m.calls {
			res := joinLabels(m.name, c.provider, c.model)
			for _, f := range r.fams {
				if f.role == roleAIModel && f.labels[1] == labelProvider && (m.name != "" || policyCallRecords(f)) {
					add(unit{fam: f, kind: roleAIModel, res: res, keys: oneKey(res), fan: f.n})
				}
			}
		}
		// The label sets of the Provider Fallbacks exist at 0 for every pair
		// of AIProviders, so an alert rule sees the first one.
		if f := r.byName[catalog.AIFallbacksTotal]; f != nil && m.name != "" && m.numPairs() > 0 {
			add(unit{fam: f, kind: roleAIModel, res: m.name, keys: oneKey(m.name), fan: f.n * m.numPairs()})
		}
	}
	for _, p := range a.providers {
		res := joinLabels(p.provider, p.model)
		for _, f := range r.fams {
			if f.role == roleAIProvider && !f.perCredential() && (p.estimated || f.cat.Name != catalog.AIEstimateErrorRatio) {
				add(unit{fam: f, kind: roleAIProvider, res: res, keys: oneKey(res), fan: f.n})
			}
		}
	}
	for _, name := range a.credentials {
		for _, f := range r.fams {
			if f.perCredential() {
				add(unit{fam: f, kind: roleAIProvider, res: name, keys: oneKey(name), fan: f.n})
			}
		}
	}
	return units
}

// fallbackKeys returns the keys of the groups of the Provider Fallbacks of
// m, one for each of its pairs.
func fallbackKeys(m *aiModel) []groupKey {
	pairs := m.pairs()
	out := make([]groupKey, len(pairs))
	for i, p := range pairs {
		out[i] = groupKey{res: joinLabels(m.name, m.providers[p/len(m.providers)], m.providers[p%len(m.providers)]), phase: -1}
	}
	return out
}

// decideCalls appends the units of what the Routes call, in the order of
// Route, AIModel, with the calls of the Route's Policies first, AIProvider
// and model. A Revision can have a Route for each of many AIModels, so a
// call whose label sets fold gets no unit of its own: they are counted by
// one unit without keys for each family.
func (r *Registry) decideCalls(b *budget, units []unit, a *aiShape) []unit {
	var fams []*family
	for _, f := range r.fams {
		if f.perCall() {
			fams = append(fams, f)
		}
	}
	folded := make([]int, len(fams))
	decide := func(ref aiCallRef) {
		c := &ref.model.calls[ref.call]
		for i, f := range fams {
			u := unit{fam: f, kind: roleRoute, call: ref, fan: f.n}
			if f.layout == layoutMoney {
				if c.currency == "" {
					continue
				}
				u.fan = len(a.tiers)
			}
			if b.admit(&u); !u.admitted {
				folded[i] += u.fan
				continue
			}
			u.res = joinLabels(ref.route.name, ref.model.name, c.provider, c.model)
			if f.layout == layoutMoney {
				for _, tier := range a.tiers {
					u.keys = append(u.keys, groupKey{res: joinLabels(u.res, tier, c.currency), phase: -1})
				}
			} else {
				u.keys = oneKey(u.res)
			}
			units = append(units, u)
		}
	}
	for i := range a.routes {
		route := &a.routes[i]
		if len(route.policies) > 0 {
			m := a.model("")
			for _, call := range a.callsOf(route) {
				decide(aiCallRef{route: route, model: m, call: call})
			}
		}
		for _, name := range route.models {
			m := a.model(name)
			for call := range m.calls {
				decide(aiCallRef{route: route, model: m, call: call})
			}
		}
	}
	for i, n := range folded {
		if n > 0 {
			units = append(units, unit{fam: fams[i], kind: roleRoute, fan: n})
		}
	}
	return units
}

// callsOf returns the distinct calls of the Policies of route, as indexes of
// the calls of the AIModel without a name, sorted.
func (a *aiShape) callsOf(route *aiRoute) []int {
	var out []int
	for _, p := range route.policies {
		for _, id := range a.ofPolicy[p] {
			out = append(out, a.models[0].of[id])
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// aiPlan holds the AI handles of a Plan. Its keys are the values of labels
// as joinLabels joins them.
type aiPlan struct {
	a *aiShape
	// providers are the handles by AIProvider and model, credentials by
	// AIProvider, models by AIModel, AIProvider and model, and fallbacks by
	// AIModel.
	providers   map[string]*emit.AIProviderMetrics
	credentials map[string]*emit.AICredentialMetrics
	models      map[string]*emit.AIModelCallMetrics
	fallbacks   map[string]*emit.AIFallbackMetrics
	// folded are the handles of a call whose label sets of a Route are
	// folded, by AIModel, AIProvider and model. Every Route shares them, and
	// so do the AIModels in shared, by name.
	folded map[string]*emit.AICallMetrics
	shared map[string]*emit.AIModelMetrics
	// own are the handles of the calls with a label set of their own, by
	// Route, AIModel, AIProvider and model, and served the AIModels with such
	// a call, by Route and AIModel.
	own    map[string]*emit.AICallMetrics
	served map[string]*emit.AIModelMetrics
}

// newAIPlan returns handles of everything in a that record nothing.
func newAIPlan(a *aiShape) *aiPlan {
	p := &aiPlan{
		a:           a,
		providers:   make(map[string]*emit.AIProviderMetrics, len(a.providers)),
		credentials: make(map[string]*emit.AICredentialMetrics, len(a.credentials)),
		models:      make(map[string]*emit.AIModelCallMetrics),
		fallbacks:   make(map[string]*emit.AIFallbackMetrics, len(a.models)),
		folded:      make(map[string]*emit.AICallMetrics),
		shared:      make(map[string]*emit.AIModelMetrics, len(a.models)),
		own:         make(map[string]*emit.AICallMetrics),
		served:      make(map[string]*emit.AIModelMetrics),
	}
	for _, v := range a.providers {
		p.providers[joinLabels(v.provider, v.model)] = emit.NoopAIProvider()
	}
	for _, name := range a.credentials {
		p.credentials[name] = emit.NoopAICredential()
	}
	for i := range a.models {
		m := &a.models[i]
		p.fallbacks[m.name] = emit.NoopAIFallbacks(len(m.of))
		for _, c := range m.calls {
			call := emit.NoopAIModelCall()
			call.AIProviderMetrics = p.providers[joinLabels(c.provider, c.model)]
			p.models[joinLabels(m.name, c.provider, c.model)] = call
		}
	}
	return p
}

// fold sets the handles of the calls whose label sets of a Route are
// folded; r.mu is held.
func (p *aiPlan) fold(r *Registry, now time.Time) {
	shared := func(name, currency string) handleSet {
		f := r.byName[name]
		if f == nil || !f.perCall() {
			return nil
		}
		return r.overflowGroup(f, f.overflowKey(groupKey{res: currency, phase: -1}), now).shared
	}
	if len(p.a.models) == 0 {
		return
	}
	tokens := shared(catalog.AITokensTotal, "")
	costs := map[string][]emit.MoneyCounter{}
	for _, currency := range p.a.currencies {
		if hs := shared(catalog.AICostTotal, currency); hs != nil {
			costs[currency] = slices.Repeat([]emit.MoneyCounter{hs.money()}, len(p.a.tiers))
		}
	}
	for i := range p.a.models {
		m := &p.a.models[i]
		calls := make([]*emit.AICallMetrics, len(m.calls))
		for k, c := range m.calls {
			calls[k] = emit.NoopAICall()
			if tokens != nil {
				for typ := range calls[k].Tokens {
					calls[k].Tokens[typ] = tokens.counter(typ)
				}
			}
			calls[k].Cost = costs[c.currency]
			calls[k].AIModelCallMetrics = p.models[joinLabels(m.name, c.provider, c.model)]
			p.folded[joinLabels(m.name, c.provider, c.model)] = calls[k]
		}
		all := &emit.AIModelMetrics{Candidates: make([]*emit.AICallMetrics, len(m.of)), Fallbacks: p.fallbacks[m.name]}
		for k, call := range m.of {
			all.Candidates[k] = calls[call]
		}
		p.shared[m.name] = all
	}
}

// wire stores the handles of the group u.keys[k] of an AIModel or an
// AIProvider.
func (p *aiPlan) wire(u *unit, k int, hs handleSet) {
	switch name := u.fam.cat.Name; {
	case u.fam.perCredential():
		wireAICredential(p.credentials[u.res], name, hs)
	case u.kind == roleAIProvider:
		wireAIProvider(p.providers[u.res], name, hs)
	case name == catalog.AIFallbacksTotal:
		p.wireFallbacks(u, k, hs)
	default:
		wireAIModelCall(p.models[u.res], name, hs)
	}
}

// wireFallbacks stores the counters of one pair of AIProviders of the
// AIModel u.res, or the one set that all pairs fold into.
func (p *aiPlan) wireFallbacks(u *unit, k int, hs handleSet) {
	f, at := p.fallbacks[u.res], 0
	if m := p.a.model(u.res); u.admitted {
		if k == 0 {
			none := f.Counters[0]
			f.Provider, f.Providers = m.provider, len(m.providers)
			f.Counters = slices.Repeat([][emit.NumAIErrorClasses]emit.Counter{none}, f.Providers*f.Providers)
		}
		at = m.pairs()[k]
	}
	for i := range f.Counters[at] {
		f.Counters[at][i] = hs.counter(i)
	}
}

// wireCall stores the handles of the group u.keys[k] of a provider call of a
// Route.
func (p *aiPlan) wireCall(u *unit, k int, hs handleSet) {
	c := p.own[u.res]
	if c == nil {
		c = p.ownCall(u)
	}
	switch u.fam.cat.Name {
	case catalog.AITokensTotal:
		for i := range c.Tokens {
			c.Tokens[i] = hs.counter(i)
		}
	case catalog.AICostTotal:
		if k == 0 {
			c.Cost = make([]emit.MoneyCounter, len(u.keys))
		}
		c.Cost[k] = hs.money()
	}
}

// ownCall returns the handles of the call of u, which has label sets of its
// own: those of a folded call, for the caller to replace, in the place of
// that one in the AIModel as the Route serves it.
func (p *aiPlan) ownCall(u *unit) *emit.AICallMetrics {
	m := u.call.model
	c := m.calls[u.call.call]
	call := *p.folded[joinLabels(m.name, c.provider, c.model)]
	p.own[u.res] = &call
	if m.name == "" {
		return &call
	}
	key := joinLabels(u.call.route.name, m.name)
	served := p.served[key]
	if served == nil {
		all := p.shared[m.name]
		served = &emit.AIModelMetrics{Candidates: slices.Clone(all.Candidates), Fallbacks: all.Fallbacks}
		p.served[key] = served
	}
	for i, of := range m.of {
		if of == u.call.call {
			served.Candidates[i] = &call
		}
	}
	return &call
}

// finish gives the Policies the IDs of their calls and the Routes the
// handles of those of their Policies.
func (p *aiPlan) finish(plan *Plan) {
	for name, ids := range p.a.ofPolicy {
		plan.policies[name].AI.Calls = ids
	}
	for i := range p.a.routes {
		route := &p.a.routes[i]
		var calls []emit.AIPolicyCall
		for _, name := range route.policies {
			for _, id := range p.a.ofPolicy[name] {
				c := p.a.policyCalls[id]
				of := joinLabels("", c.provider, c.model)
				m := p.own[joinLabels(route.name, of)]
				if m == nil {
					m = p.folded[of]
				}
				calls = append(calls, emit.AIPolicyCall{ID: id, Metrics: m})
			}
		}
		plan.routes[route.name].AI.PolicyCalls = calls
	}
}

// model returns the handles of the AIModel aimodel as route serves it.
func (p *aiPlan) model(route, aimodel string) *emit.AIModelMetrics {
	if m := p.served[joinLabels(route, aimodel)]; m != nil {
		return m
	}
	if p.a.serves(route, aimodel) {
		return p.shared[aimodel]
	}
	return emit.NoopAIModel(0)
}

// credential returns the handles of the credentials that the Node fetches for
// the AIProvider provider.
func (p *aiPlan) credential(provider string) *emit.AICredentialMetrics {
	if m := p.credentials[provider]; m != nil {
		return m
	}
	return emit.NoopAICredential()
}

// wireAICredential stores the handles of a family of the credentials that the
// Node fetches for an AIProvider.
func wireAICredential(m *emit.AICredentialMetrics, name string, hs handleSet) {
	switch name {
	case catalog.AIProviderTokenAgeSeconds:
		m.Age = hs.gauge(0)
	case catalog.AIProviderRefreshFailuresTotal:
		for i := range m.Failures {
			m.Failures[i] = hs.counter(i)
		}
	}
}

// wireAIProvider stores the handles of a family of a model of an AIProvider.
func wireAIProvider(m *emit.AIProviderMetrics, name string, hs handleSet) {
	switch name {
	case catalog.AISettlementsTotal:
		m.Settled = hs.counter(0)
	case catalog.AIFailedAttemptsTotal:
		for i := range m.Failed {
			m.Failed[i] = hs.counter(i)
		}
	case catalog.AIAbandonedAttemptsTotal:
		m.Abandoned = hs.counter(0)
	case catalog.AIUsageMissingTotal:
		for i := range m.UsageMissing {
			m.UsageMissing[i] = hs.counter(i)
		}
	case catalog.AIEstimateErrorRatio:
		m.EstimateError = hs.hist(0)
	}
}

// wireAIModelCall stores the handles of a family of a call of an AIModel.
func wireAIModelCall(m *emit.AIModelCallMetrics, name string, hs handleSet) {
	switch name {
	case catalog.AIUnpricedRequestsTotal:
		m.Unpriced = hs.counter(0)
	case catalog.AIRequestDurationSeconds:
		m.Duration = hs.hist(0)
	case catalog.AITimeToFirstTokenSeconds:
		m.FirstToken = hs.hist(0)
	case catalog.AITimePerOutputChunkSeconds:
		m.PerOutputChunk = hs.hist(0)
	case catalog.AICacheMarkersDroppedTotal:
		m.MarkersDropped = hs.counter(0)
	case catalog.AIUnfitCandidatesTotal:
		m.Unfit = hs.counter(0)
	}
}

// The words of an amount of money: whole millionths of the unit of its
// currency, and a rest in the units of price.RestUnits. carryAt is when a
// record moves whole millionths out of the rest, so that no word overflows
// however long nobody collects.
const (
	moneyMicros = iota
	moneyRest
	moneyWords

	carryAt = 1 << 60
)

// moneyH is an emit.MoneyCounter over two words.
type moneyH struct{ p atomic.Pointer[slot] }

// Add implements emit.MoneyCounter. The words are added to one after the
// other, so a collection between the two sees less than was spent, and never
// more.
func (h *moneyH) Add(s emit.Stripe, c price.Cost) {
	micros, rest := c.Fixed()
	t := h.p.Load()
	if micros > 0 {
		t.wordAt(s, moneyMicros).Add(uint64(micros))
	}
	if rest <= 0 {
		return
	}
	w := t.wordAt(s, moneyRest)
	// Whoever fails here leaves the carry to the record that came between.
	if v := w.Add(uint64(rest)); v >= carryAt && w.CompareAndSwap(v, v%price.RestUnits) {
		t.wordAt(s, moneyMicros).Add(v / price.RestUnits)
	}
}

func (h *moneyH) retarget(g *group) { h.p.Store(&g.slots[0]) }

func (hs handleSet) money() *moneyH { return hs[0].(*moneyH) }

// moneyState is what the last collection exported of an amount of money.
type moneyState struct {
	micros, rest uint64
	value        float64
}

// read returns the amount in s as the float64 nearest to it: the sum itself
// is exact. It never returns less than the last time, as when a record moves
// millionths from one word to the other meanwhile.
func (m *moneyState) read(s *slot) float64 {
	// In this order: what moves from the rest to the millionths between the
	// two is missed once, and never counted twice.
	micros := s.c.sum(s.off + moneyMicros)
	rest := s.c.sum(s.off + moneyRest)
	micros += rest / price.RestUnits
	rest %= price.RestUnits
	if micros > m.micros || micros == m.micros && rest > m.rest {
		m.micros, m.rest, m.value = micros, rest, nearest(micros, rest)
	}
	return m.value
}

// nearest returns the float64 nearest to micros millionths and rest units of
// 10^-18.
func nearest(micros, rest uint64) float64 {
	var buf [40]byte
	text := strconv.AppendUint(buf[:0], micros, 10)
	// The 1 in front of the rest keeps its leading zeros, and goes again.
	n := len(text)
	text = strconv.AppendUint(text, price.RestUnits+rest, 10)
	text = append(append(text[:n], text[n+1:]...), "e-18"...)
	// Digits with an exponent always parse.
	v, _ := strconv.ParseFloat(string(text), 64)
	return v
}
