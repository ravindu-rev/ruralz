// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiModel reports an AIModel that records prompts and completions, and each
// candidate of it with a residency term that reads what may only narrow it.
func (c *checker) aiModel(r *hub.Resource) {
	m, ok := hub.Object[v1alpha1.AIModel](r)
	if !ok {
		return
	}
	if m.Spec.CaptureContent != nil && *m.Spec.CaptureContent {
		c.contentCapture(r)
	}
	res := c.residency(r)
	for _, t := range res.terms {
		if len(t.others) == 0 {
			continue
		}
		f := c.finding(RuleAIResidencyMixedTerm, r, whenOf(t.candidate), "a residency term of candidate "+strconv.Quote(t.candidate)+
			" also reads "+strings.Join(t.others, ", ")+", which may only narrow it with &&")
		f.Hint = res.oneRegionHint()
		c.out = append(c.out, f)
	}
}

// contentCapture reports the AIModel r, whose captureContent is true, with
// where its spans go: to no collector, or to one over TLS or in cleartext.
func (c *checker) contentCapture(r *hub.Resource) {
	f := c.finding(RuleAIContentCapture, r, spec(diag.Field("captureContent")),
		"AIModel "+strconv.Quote(r.Name)+" records prompts and completions on spans")
	gw := c.gatewayResource()
	g, ok := hub.Object[v1alpha1.Gateway](gw)
	if !ok || g.Spec.Telemetry == nil || g.Spec.Telemetry.OTLP == nil || g.Spec.Telemetry.OTLP.Endpoint == "" {
		f.Message += "; telemetry.otlp.endpoint is not set, so no Node exports them"
		c.out = append(c.out, f)
		return
	}
	if cleartextURL(g.Spec.Telemetry.OTLP.Endpoint) {
		f.Message += ", which reach the telemetry backend in cleartext http"
	} else {
		f.Message += ", which reach the telemetry backend over TLS"
	}
	at := spec(diag.Field("telemetry"), diag.Field("otlp"), diag.Field("endpoint"))
	f.Related = []diag.Related{{Location: c.locate(gw, at), Message: "telemetry.otlp.endpoint in"}}
	c.out = append(c.out, f)
}

// semanticCache reports each ai.semantic-cache Policy that the Route r runs
// while the candidates of an AIModel it serves split on residency, unless
// every AIModel it serves sets allowedRegions: validation then holds the
// embedding provider to those Regions, and each Node itself, whose State
// Store has the entries (docs/architecture/06-ai-llm-gateway.md "Data
// residency routing"). The message names the AIModel that splits when it has
// no allowedRegions itself, and else the first other one without them.
func (c *checker) semanticCache(r *hub.Resource) {
	caches := c.semanticCaches(r.Name)
	if len(caches) == 0 {
		return
	}
	var split, open *modelResidency
	for _, mr := range c.servedModels(r) {
		m := c.residency(mr)
		if split == nil && len(m.terms) > 0 {
			split = m
		}
		if open == nil && !m.limited {
			open = m
		}
	}
	if split == nil || open == nil {
		return
	}
	if !split.limited {
		open = split
	}
	for _, name := range caches {
		f := c.finding(RuleAIResidencySemanticCache, r, spec(diag.Field("policies"), diag.Keyed("name", name)),
			"Route "+strconv.Quote(r.Name)+" runs ai.semantic-cache Policy "+strconv.Quote(name)+" and serves AIModel "+
				strconv.Quote(split.model.Name)+", whose candidates split on residency")
		f.Hint = "with allowedRegions on every AIModel of the Route, embedding, lookup and store stay in listed Regions"
		if h := split.oneRegionHint(); h != "" {
			f.Hint += "; " + h
		}
		first := split.terms[0].candidate
		f.Related = []diag.Related{{Location: c.locate(split.model, whenOf(first)), Message: "split by candidate " + strconv.Quote(first) + " in"}}
		if open == split {
			f.Message += ", without allowedRegions"
		} else {
			f.Message += ", while AIModel " + strconv.Quote(open.model.Name) + " sets no allowedRegions"
			f.Related = append(f.Related, diag.Related{Location: open.model.Source.Start, Message: "AIModel " + strconv.Quote(open.model.Name) + " in"})
		}
		c.out = append(c.out, f)
	}
}

// semanticCaches returns the ai.semantic-cache Policies in the client leg of
// the Route named route, which is their only scope, each once.
func (c *checker) semanticCaches(route string) []string {
	chain := c.v.Chains[route]
	if chain == nil {
		return nil
	}
	var out []string
	for _, entries := range chain.Client {
		for _, e := range entries {
			if e.Type == v1alpha1.PolicyTypeAISemanticCache {
				out = appendNew(out, e.Policy)
			}
		}
	}
	return out
}

// servedModels returns the AIModels that the Route r serves through its
// upstreams, each once. A Route that runs an ai.semantic-cache Policy has no
// composition.
func (c *checker) servedModels(r *hub.Resource) []*hub.Resource {
	rt, ok := hub.Object[v1alpha1.Route](r)
	if !ok {
		return nil
	}
	var out []*hub.Resource
	for _, ref := range rt.Spec.Upstreams {
		u, ok := c.v.Bundle.Upstream(ref.Name)
		if !ok || u.Spec.AI == nil {
			continue
		}
		for _, m := range u.Spec.AI.Models {
			if mr, ok := c.v.Bundle.Get(hub.ID{Kind: v1alpha1.KindAIModel, Name: m.Name}); ok && !slices.Contains(out, mr) {
				out = append(out, mr)
			}
		}
	}
	return out
}

// modelResidency is what an AIModel has to do with data residency.
type modelResidency struct {
	model *hub.Resource
	// limited reports allowedRegions.
	limited bool
	// terms are the candidates whose when holds a residency term, in list
	// order: none where every candidate is in one Region, since no term
	// chooses a Region there.
	terms []residencyTerm
	// unnamed are the AIProviders of the candidates that name no region, in
	// list order, each once: with the region of the others they would put
	// every candidate in one Region. It is empty where the others already
	// name several.
	unnamed []string
}

// oneRegionHint says how to tell the audit that every candidate of m is in
// one Region, "" where they are in several.
func (m *modelResidency) oneRegionHint() string {
	if len(m.unnamed) == 0 {
		return ""
	}
	kind := "AIProvider"
	if len(m.unnamed) > 1 {
		kind += "s"
	}
	names := make([]string, len(m.unnamed))
	for i, n := range m.unnamed {
		names[i] = strconv.Quote(n)
	}
	return "if every candidate is in one Region, set region on " + kind + " " + strings.Join(names, ", ") + " to say so"
}

// residencyTerm is a candidate with a residency term, and what its residency
// terms read besides (expr.Residency.Others).
type residencyTerm struct {
	candidate string
	others    []string
}

// residency returns what the AIModel r has to do with data residency, read
// once for each model.
func (c *checker) residency(r *hub.Resource) *modelResidency {
	if m, ok := c.models[r.Name]; ok {
		return m
	}
	out := &modelResidency{model: r}
	c.models[r.Name] = out
	m, ok := hub.Object[v1alpha1.AIModel](r)
	if !ok {
		return out
	}
	out.limited = len(m.Spec.AllowedRegions) > 0
	var regions, unnamed []string
	for i := range m.Spec.Candidates {
		p := m.Spec.Candidates[i].Provider
		if region := c.regionOf(p); region == "" {
			unnamed = appendNew(unnamed, p)
		} else {
			regions = appendNew(regions, region)
		}
	}
	// An AIProvider without a region may process data anywhere, so it is in
	// one Region with itself alone.
	if len(regions)+len(unnamed) < 2 {
		return out
	}
	if len(regions) < 2 {
		out.unnamed = unnamed
	}
	for i := range m.Spec.Candidates {
		cand := &m.Spec.Candidates[i]
		if cand.When == "" {
			continue
		}
		// The run compiled every when, so none is refused here.
		if res, err := c.cel.Residency(cand.When); err == nil && res.Term {
			out.terms = append(out.terms, residencyTerm{cand.Name, res.Others})
		}
	}
	return out
}

// appendNew returns list with s added unless it has it.
func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// regionOf returns the region of the AIProvider named name, "" when it names
// none.
func (c *checker) regionOf(name string) string {
	r, _ := c.v.Bundle.Get(hub.ID{Kind: v1alpha1.KindAIProvider, Name: name})
	if p, ok := hub.Object[v1alpha1.AIProvider](r); ok {
		return p.Spec.Region
	}
	return ""
}

// whenOf returns the path of the when of the candidate named name.
func whenOf(name string) diag.Path {
	return spec(diag.Field("candidates"), diag.Keyed("name", name), diag.Field("when"))
}
