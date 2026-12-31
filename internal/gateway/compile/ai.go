// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiShape returns what metric admission needs from the AI Routes: the
// AIModels that some Route serves, with what each candidate calls and in
// which currency its AIProvider prices that, and for each Route its AIModels,
// its Policies that call a provider themselves and whether it has a Semantic
// Cache. The Tiers are those that the TierIndex of a Consumer indexes.
func (b *build) aiShape() emit.AIShape {
	var s emit.AIShape
	models := map[string]bool{}
	// Routes of the same Upstreams share the list of their AIModels.
	lists := map[string][]string{}
	for _, rt := range b.b.Routes() {
		ups := aiUpstreams(b.b, rt)
		key := strings.Join(ups, "/")
		served, ok := lists[key]
		if !ok {
			served = b.servedModels(ups)
			lists[key] = served
		}
		r := emit.AIRouteShape{Route: rt.Metadata.Name, Models: served}
		if ch := b.v.Chains[rt.Metadata.Name]; ch != nil {
			r.Policies = b.callingPolicies(ch)
			r.SemanticCache = holds(ch, v1alpha1.PolicyTypeAISemanticCache)
		}
		if len(r.Models) == 0 && len(r.Policies) == 0 && !r.SemanticCache {
			continue
		}
		s.Routes = append(s.Routes, r)
		for _, name := range served {
			if models[name] {
				continue
			}
			models[name] = true
			m, _ := b.aiModel(name)
			shape := emit.AIModelShape{Name: name, Candidates: make([]emit.AICallShape, len(m.Spec.Candidates))}
			for i, c := range m.Spec.Candidates {
				shape.Candidates[i] = b.callShape(c.Provider, c.Model)
			}
			s.Models = append(s.Models, shape)
		}
	}
	if len(s.Routes) > 0 {
		s.Tiers = b.tiers
	}
	return s
}

// aiUpstreams returns the Upstreams of protocol ai that rt names in
// spec.upstreams or in a composition step, each once, in that order. A mirror
// is no way to an AIModel.
func aiUpstreams(b *hub.Bundle, rt *v1alpha1.Route) []string {
	var out []string
	add := func(name string) {
		if u, ok := b.Upstream(name); ok && u.Spec.Protocol == v1alpha1.UpstreamProtocolAI && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, u := range rt.Spec.Upstreams {
		add(u.Name)
	}
	if c := rt.Spec.Composition; c != nil {
		for _, s := range c.Steps {
			add(s.Upstream)
		}
	}
	return out
}

// servedModels returns the AIModels that the Upstreams ups serve, each once.
func (b *build) servedModels(ups []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range ups {
		u, ok := b.b.Upstream(name)
		if !ok || u.Spec.AI == nil {
			continue
		}
		for _, ref := range u.Spec.AI.Models {
			if _, ok := b.aiModel(ref.Name); ok && !seen[ref.Name] {
				seen[ref.Name] = true
				out = append(out, ref.Name)
			}
		}
	}
	return out
}

// aiModel returns the AIModel name of the Revision.
func (b *build) aiModel(name string) (*v1alpha1.AIModel, bool) {
	r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindAIModel, Name: name})
	m, ok := hub.Object[v1alpha1.AIModel](r)
	return m, ok && m != nil
}

// aiProvider returns the AIProvider name of the Revision.
func (b *build) aiProvider(name string) (*v1alpha1.AIProvider, bool) {
	r, _ := b.b.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: name})
	p, ok := hub.Object[v1alpha1.AIProvider](r)
	return p, ok && p != nil
}

// callShape returns the labels of a call to a model of the AIProvider name.
func (b *build) callShape(name, model string) emit.AICallShape {
	c := emit.AICallShape{Provider: name, Model: model}
	if p, ok := b.aiProvider(name); ok && provider.Price(&p.Spec, model) != nil {
		c.Currency = p.Spec.Pricing.Currency
	}
	return c
}

// fetchedCredentials returns the AIProviders that something in s calls and that the
// Node fetches a token or credentials for, sorted.
func (b *build) fetchedCredentials(s *emit.Shape) []string {
	fetched := map[string]bool{}
	add := func(calls []emit.AICallShape) {
		for _, c := range calls {
			if p, ok := b.aiProvider(c.Provider); ok && credential.Fetched(&p.Spec) {
				fetched[c.Provider] = true
			}
		}
	}
	for i := range s.AI.Models {
		add(s.AI.Models[i].Candidates)
	}
	for i := range s.Policies {
		add(s.Policies[i].Calls)
	}
	return slices.Sorted(maps.Keys(fetched))
}

// callingPolicies returns the Policies on the client leg of ch that call a
// provider themselves, each once.
func (b *build) callingPolicies(ch *hub.Chain) []string {
	var out []string
	for ph := range phase.Count {
		for _, e := range ch.Client[ph] {
			if a := b.attachmentOf(e); a != nil && !slices.Contains(out, e.Policy) && len(b.providerCalls(a.res)) > 0 {
				out = append(out, e.Policy)
			}
		}
	}
	return out
}

// toolNames returns the names of the tools of the Policy res, an MCP Server, as
// emit.PolicyShape.Tools: in the order of its config.
func toolNames(res *hub.Resource) []string {
	c, ok := res.Config.(*v1alpha1.AIMCPConfig)
	if !ok {
		return nil
	}
	out := make([]string, len(c.Tools))
	for i := range c.Tools {
		out[i] = c.Tools[i].Name
	}
	return out
}

// providerCalls returns the calls that the Policy res makes to an AIProvider
// itself, as emit.PolicyShape.Calls: the embedding of an ai.semantic-cache,
// or the moderations of an ai.guardrail in the order of its detectors.
func (b *build) providerCalls(res *hub.Resource) []emit.AICallShape {
	switch c := res.Config.(type) {
	case *v1alpha1.AISemanticCacheConfig:
		return []emit.AICallShape{b.callShape(c.Embedding.Provider, c.Embedding.Model)}
	case *v1alpha1.AIGuardrailConfig:
		var out []emit.AICallShape
		for i := range c.Detectors {
			if m := c.Detectors[i].Moderation; m != nil {
				out = append(out, b.callShape(m.Provider, m.Model))
			}
		}
		return out
	default:
		return nil
	}
}
