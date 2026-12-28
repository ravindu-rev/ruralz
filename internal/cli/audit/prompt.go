// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// promptText reports what the transform.request Policy r writes as text into
// the request of a model, where text of a client can add messages to the
// prompt (docs/architecture/03-data-plane.md "Transform Policies"): a body
// whose result is text of a client, and each replace entry without a path.
func (c *checker) promptText(r *hub.Resource) {
	cfg, ok := r.Config.(*v1alpha1.TransformRequestConfig)
	if !ok || cfg == nil {
		return
	}
	at, ok := c.promptUses()[r.Name]
	if !ok {
		return
	}
	policy, sent := "Policy "+strconv.Quote(r.Name), "Route "+strconv.Quote(at.route)+" sends to ai Upstream "+strconv.Quote(at.upstream)
	report := func(path diag.Path, msg, hint string) {
		f := c.finding(RuleAIPromptRawText, r, path, msg+", so text of a client can add messages to the prompt")
		f.Hint = hint
		f.Related = []diag.Related{{Location: at.ref, Message: "attached to " + at.owner + " in"}}
		c.out = append(c.out, f)
	}
	if cfg.Body != "" {
		// The run compiled the body, so it is not refused here.
		if raw, err := c.cel.ClientText(cfg.Body); err == nil && raw {
			report(spec(diag.Field("config"), diag.Field("body")), policy+" writes as text what "+sent,
				"a body that builds a map writes each value as one JSON value")
		}
	}
	for i := range cfg.Replace {
		if cfg.Replace[i].Path == "" {
			report(spec(diag.Field("config"), diag.Field("replace"), diag.Index(i)), policy+" replaces matches in the raw body that "+sent,
				"with path, only the string at that path changes")
		}
	}
}

// promptUse is where a transform.request Policy changes the request of a
// model: on the way from a Route to an ai Upstream.
type promptUse struct {
	route, upstream string
	// owner names the resource that attaches the Policy, and ref is the
	// place of its entry.
	owner string
	ref   diag.Location
}

// promptUses returns the first such place of each Policy, by its name: the
// Routes in canonical order, and for each its client leg before its upstream
// legs. A Policy of the client leg changes what every ai Upstream of the
// Route gets, and one of an ai Upstream what that Upstream gets.
func (c *checker) promptUses() map[string]promptUse {
	if c.prompts != nil {
		return c.prompts
	}
	c.prompts = map[string]promptUse{}
	for _, r := range c.v.Bundle.Resources() {
		rt, ok := hub.Object[v1alpha1.Route](r)
		chain := c.v.Chains[r.Name]
		if !ok || chain == nil {
			continue
		}
		if u := c.promptTarget(rt); u != "" {
			c.addPromptUses(chain.Client[:], r.Name, u)
		}
		for i := range chain.Legs {
			if leg := &chain.Legs[i]; c.isAI(leg.Upstream) {
				c.addPromptUses(leg.Phases[:], r.Name, leg.Upstream)
			}
		}
	}
	return c.prompts
}

// addPromptUses adds the transform.request Policies in phases, those of a leg
// on which the Route route sends a request to the ai Upstream upstream.
func (c *checker) addPromptUses(phases [][]hub.Entry, route, upstream string) {
	for _, entries := range phases {
		for _, e := range entries {
			if _, known := c.prompts[e.Policy]; known || e.Type != v1alpha1.PolicyTypeTransformRequest {
				continue
			}
			owner := route
			switch e.Scope {
			case phase.ScopeGateway:
				owner = c.gatewayResource().Name
			case phase.ScopeUpstream:
				owner = upstream
			default:
			}
			c.prompts[e.Policy] = promptUse{
				route: route, upstream: upstream, owner: e.Scope.String() + " " + strconv.Quote(owner), ref: e.Ref,
			}
		}
	}
}

// promptTarget returns the first ai Upstream that gets the body of the
// client leg of the Route rt, "" without one: that of its upstreams, or that
// of a step which may have the method of the client, since any other step
// sends no body.
func (c *checker) promptTarget(rt *v1alpha1.Route) string {
	for _, u := range rt.Spec.Upstreams {
		if c.isAI(u.Name) {
			return u.Name
		}
	}
	if rt.Spec.Composition == nil {
		return ""
	}
	methods := rt.Spec.Match.Methods
	for i := range rt.Spec.Composition.Steps {
		s := &rt.Spec.Composition.Steps[i]
		if c.isAI(s.Upstream) && (s.Method == "" || len(methods) == 0 || slices.Contains(methods, s.Method)) {
			return s.Upstream
		}
	}
	return ""
}

// isAI reports whether the Upstream named name calls AIProviders.
func (c *checker) isAI(name string) bool {
	u, ok := c.v.Bundle.Upstream(name)
	return ok && u.Spec.Protocol == v1alpha1.UpstreamProtocolAI
}
