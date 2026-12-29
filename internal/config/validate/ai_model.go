// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiModel checks an AIModel (docs/architecture/02-configuration-model.md
// "AIModel"): a cache.semantic.ttl above zero (RZ-CFG-005) and, against the
// AIProviders it calls, one currency for strategy cost (RZ-CFG-056) and a provider
// region in allowedRegions (RZ-CFG-059). Stage K holds the candidates to the
// currency of the Token Budgets that reach the model.
func (u *unit) aiModel() {
	m, ok := hub.Object[v1alpha1.AIModel](u.r)
	if !ok || m == nil {
		return
	}
	if c := m.Spec.Cache; c != nil && c.Semantic != nil && c.Semantic.TTL <= 0 {
		u.report(CodeSchema, specPath(diag.Field("cache"), diag.Field("semantic"), diag.Field("ttl")),
			"cache.semantic.ttl is zero, so no answer would be kept", "write how long an answer may serve, or remove cache.semantic", nil)
	}
	u.oneCurrency(&m.Spec)
	u.residency(&m.Spec)
}

// oneCurrency checks that strategy cost compares prices in one currency,
// since none is converted. It is one finding per model, at the first
// candidate whose currency is not that of the first priced one; an unpriced
// candidate is tried last and compared with none.
func (u *unit) oneCurrency(sp *v1alpha1.AIModelSpec) {
	if sp.Strategy != v1alpha1.AIModelStrategyCost {
		return
	}
	var first *hub.Resource
	name, currency := "", ""
	set := diag.Path{diag.Field("spec"), diag.Field("pricing"), diag.Field("currency")}
	for i := range sp.Candidates {
		c := &sp.Candidates[i]
		r, p := u.provider(c.Provider)
		cur, priced := provider.Priced(p, c.Model)
		switch {
		case !priced || cur == currency:
		case first == nil:
			first, name, currency = r, c.Name, cur
		default:
			u.report(CodeCurrency, specPath(diag.Field("candidates"), diag.Keyed("name", c.Name)),
				"candidate "+quote(c.Name)+" is priced in "+cur+" and candidate "+quote(name)+" in "+currency+
					", and strategy cost compares prices in one currency",
				"no currency is converted: write the prices of these AIProviders in one", []diag.Related{
					{Location: u.in(r, set), Message: cur + " set in"},
					{Location: u.in(first, set), Message: currency + " set in"},
				})
			return
		}
	}
}

// residency checks that every AIProvider that may process the data of a
// model with allowedRegions does so in one of them
// (docs/architecture/06-ai-llm-gateway.md "Data residency routing"): those
// of its candidates, and those that a Policy on a Route that reaches the
// model asks for embeddings or a moderation. Names compare byte for byte,
// and an authored empty set allows no Region.
func (u *unit) residency(sp *v1alpha1.AIModelSpec) {
	if !setsAllowedRegions(u.r, sp) {
		return
	}
	allowed := make(map[string]bool, len(sp.AllowedRegions))
	names := make([]string, len(sp.AllowedRegions))
	for i, r := range sp.AllowedRegions {
		u.w.charge(1)
		allowed[string(r)], names[i] = true, string(r)
	}
	const hint = "set region on the AIProvider to where it processes data, or use one that does so in an allowed Region"
	// finding reports the provider name at p when its region is not in the
	// set; one that does not resolve is the finding of its reference.
	finding := func(p diag.Path, name, tail string, related ...diag.Related) {
		r, spec := u.provider(name)
		if spec == nil || allowed[spec.Region] {
			return
		}
		why := " names no region"
		if spec.Region != "" {
			why = " processes data in region " + quote(spec.Region)
		}
		u.report(CodeRegion, p, "AIProvider "+quote(name)+why+", and allowedRegions lists "+regionList(names)+tail, hint,
			append([]diag.Related{{Location: u.in(r, specPath(diag.Field("region"))), Message: "declared in"}}, related...))
	}
	for _, c := range sp.Candidates {
		finding(specPath(diag.Field("candidates"), diag.Keyed("name", c.Name), diag.Field("provider")), c.Provider, "")
	}
	reported := map[aiCallKey]bool{}
	for _, up := range u.ix.ai.upstreams[u.r.Name] {
		for _, call := range u.ix.ai.calls[up] {
			u.w.charge(1)
			if reported[call.key()] {
				continue
			}
			reported[call.key()] = true
			finding(specPath(diag.Field("allowedRegions")), call.provider,
				": Policy "+quote(call.policy.Name)+" sends it the model's data on Route "+quote(call.route),
				diag.Related{Location: u.in(call.policy, call.at), Message: "called from"})
		}
	}
}

// setsAllowedRegions reports whether the AIModel r, whose spec is sp, sets
// allowedRegions, an empty set included.
func setsAllowedRegions(r *hub.Resource, sp *v1alpha1.AIModelSpec) bool {
	if len(sp.AllowedRegions) > 0 {
		return true
	}
	n, ok := r.Tree.At(specPath(diag.Field("allowedRegions")))
	return ok && n != nil
}

// maxListed is how many Regions a message lists.
const maxListed = 8

// regionList lists Regions for a message: the first of them, or "none".
func regionList(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	more := ""
	if len(names) > maxListed {
		names, more = names[:maxListed], " and others"
	}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = clip(n)
	}
	return strings.Join(out, ", ") + more
}

// aiCall is a call to an AIProvider that an ai.semantic-cache or
// ai.guardrail Policy makes with the text of a request.
type aiCall struct {
	policy *hub.Resource
	// at is the path of the field that names the provider.
	at       diag.Path
	provider string
	// route is the first Route, in canonical order, whose chain makes the
	// call for the Upstream it is listed under.
	route string
}

// aiCallKey is what one finding is about: a Policy and a provider.
type aiCallKey struct{ policy, provider string }

// key returns the call's key.
func (c aiCall) key() aiCallKey { return aiCallKey{c.policy.Name, c.provider} }

// aiIndex is what the residency check of an AIModel reads about the Routes
// that reach it.
type aiIndex struct {
	// upstreams maps an AIModel to the ai Upstreams that serve it.
	upstreams map[string][]string
	// calls maps an ai Upstream to the calls that the Policies of the Routes
	// that reach it make, each Policy once.
	calls map[string][]aiCall
}

// indexAI builds the index of the calls that Policies make for ai
// Upstreams, an empty one when no AIModel sets allowedRegions. A Route
// makes the calls of its own Policies and of the Gateway's that it neither
// excludes nor replaces in their slot
// (docs/architecture/02-configuration-model.md "Attachment and precedence").
func (v *Validator) indexAI(ix *bundleIndex, w *work) aiIndex {
	out := aiIndex{upstreams: map[string][]string{}, calls: map[string][]aiCall{}}
	limited := false
	for _, r := range ix.byKind[v1alpha1.KindAIModel] {
		w.charge(1)
		if m, ok := hub.Object[v1alpha1.AIModel](r); ok && m != nil && setsAllowedRegions(r, &m.Spec) {
			limited = true
			break
		}
	}
	if !limited {
		return out
	}
	// slot returns the slot of the Policy named, "" when none resolves.
	slot := func(name string) string {
		p, ok := hub.Object[v1alpha1.Policy](ix.byKind[v1alpha1.KindPolicy][name])
		if !ok || p == nil {
			return ""
		}
		e, ok := v.reg.Lookup(p.Spec.Type)
		if !ok {
			return ""
		}
		return e.EffectiveSlot(p)
	}
	type attached struct {
		name, slot string
		calls      []aiCall
	}
	var gateway []attached
	if ix.gw != nil {
		for _, ref := range ix.gw.Spec.Policies {
			w.charge(1)
			if calls := policyCalls(ix.byKind[v1alpha1.KindPolicy][ref.Name]); len(calls) > 0 {
				gateway = append(gateway, attached{ref.Name, slot(ref.Name), calls})
			}
		}
	}
	type use struct{ upstream, policy string }
	seen := map[use]bool{}
	for _, r := range ix.resources {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil {
			continue
		}
		reached := ix.aiUpstreams(&rt.Spec, w)
		if len(reached) == 0 {
			continue
		}
		var effective []attached
		slots := map[string]bool{}
		for _, ref := range rt.Spec.Policies {
			w.charge(1)
			calls := policyCalls(ix.byKind[v1alpha1.KindPolicy][ref.Name])
			if len(calls) > 0 {
				effective = append(effective, attached{name: ref.Name, calls: calls})
			}
			if len(gateway) > 0 {
				slots[slot(ref.Name)] = true
			}
		}
		excluded := map[string]bool{}
		if len(gateway) > 0 {
			for _, ref := range rt.Spec.ExcludePolicies {
				w.charge(1)
				excluded[ref.Name] = true
			}
		}
		for _, g := range gateway {
			w.charge(1)
			if !excluded[g.name] && !slots[g.slot] {
				effective = append(effective, g)
			}
		}
		for _, up := range reached {
			for _, a := range effective {
				w.charge(1)
				if seen[use{up, a.name}] {
					continue
				}
				seen[use{up, a.name}] = true
				for _, c := range a.calls {
					c.route = r.Name
					out.calls[up] = append(out.calls[up], c)
				}
			}
		}
	}
	for _, r := range ix.resources {
		up, ok := hub.Object[v1alpha1.Upstream](r)
		if !ok || up == nil || len(out.calls[r.Name]) == 0 || up.Spec.AI == nil {
			continue
		}
		for _, m := range up.Spec.AI.Models {
			w.charge(1)
			out.upstreams[m.Name] = append(out.upstreams[m.Name], r.Name)
		}
	}
	return out
}

// aiUpstreams returns the ai Upstreams that a Route reaches through its
// upstreams or the steps of its composition, each once.
func (ix *bundleIndex) aiUpstreams(sp *v1alpha1.RouteSpec, w *work) []string {
	var out []string
	add := func(name string) {
		w.charge(1)
		up, ok := hub.Object[v1alpha1.Upstream](ix.byKind[v1alpha1.KindUpstream][name])
		if ok && up != nil && up.Spec.Protocol == v1alpha1.UpstreamProtocolAI && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, e := range sp.Upstreams {
		add(e.Name)
	}
	if c := sp.Composition; c != nil {
		for _, s := range c.Steps {
			add(s.Upstream)
		}
	}
	return out
}

// policyCalls returns the calls to AIProviders that the Policy r declares:
// the embedding call of an ai.semantic-cache Policy, and one for each
// moderation detector of an ai.guardrail one.
func policyCalls(r *hub.Resource) []aiCall {
	if r == nil {
		return nil
	}
	base := specPath(diag.Field("config"))
	switch cfg := r.Config.(type) {
	case *v1alpha1.AISemanticCacheConfig:
		if cfg == nil {
			return nil
		}
		return []aiCall{{policy: r, provider: cfg.Embedding.Provider, at: base.Append(diag.Field("embedding"), diag.Field("provider"))}}
	case *v1alpha1.AIGuardrailConfig:
		if cfg == nil {
			return nil
		}
		var out []aiCall
		for _, d := range cfg.Detectors {
			if d.Moderation != nil {
				out = append(out, aiCall{policy: r, provider: d.Moderation.Provider, at: base.Append(
					diag.Field("detectors"), diag.Keyed("name", d.Name), diag.Field("moderation"), diag.Field("provider"))})
			}
		}
		return out
	default:
		return nil
	}
}
