// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// mcpTools checks each tool of an ai.mcp Policy against the Route it calls
// (docs/architecture/06-ai-llm-gateway.md "MCP Server"): one that a request
// matches on its headers alone and that can serve a tool (RZ-CFG-060), a
// method the Route allows, and a body schema that inputSchemaFrom can merge
// with the captures of its path (both RZ-CFG-005). The tool schemas the
// Policy writes itself are the injected check's.
func (u *unit) mcpTools(cfg *v1alpha1.AIMCPConfig) {
	c := toolCheck{u: u, bodies: map[string]*bodySchema{}}
	c.listeners = u.servedOn(u.ix.mcpRoutes[u.r.Name])
	for i := range cfg.Tools {
		u.w.charge(1)
		t := &cfg.Tools[i]
		r, ok := u.ix.lookup(v1alpha1.KindRoute, t.Route)
		if !ok {
			continue
		}
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil {
			continue
		}
		at := specPath(diag.Field("config"), diag.Field("tools"), diag.Keyed("name", t.Name))
		c.route(at.Append(diag.Field("route")), r, &rt.Spec)
		c.method(at.Append(diag.Field("method")), t, r, &rt.Spec)
		if t.InputSchemaFrom == v1alpha1.MCPSchemaSourceOpenAPI {
			c.body(at.Append(diag.Field("inputSchemaFrom")), r, &rt.Spec)
		}
	}
}

// toolCheck checks the tools of one ai.mcp Policy.
type toolCheck struct {
	u *unit
	// listeners are the Gateway's listeners that serve the tools, each with
	// the first MCP Route on it.
	listeners []servedListener
	// bodies holds the body schemas read so far by their Policy.
	bodies map[string]*bodySchema
}

// servedListener is a listener on which an MCP Route serves its tools.
type servedListener struct{ listener, route string }

// servedOn returns the listeners the Routes routes are on, in the order of
// the Gateway: a Route without listeners is on every one.
func (u *unit) servedOn(routes []*hub.Resource) []servedListener {
	first := map[string]string{}
	for _, r := range routes {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil {
			continue
		}
		on := rt.Spec.Listeners
		if len(on) == 0 {
			on = u.ix.listeners
		}
		for _, l := range on {
			u.w.charge(1)
			if _, seen := first[l]; !seen {
				first[l] = r.Name
			}
		}
	}
	var out []servedListener
	for _, l := range u.ix.listeners {
		if r, ok := first[l]; ok {
			out = append(out, servedListener{listener: l, route: r})
		}
	}
	return out
}

// route reports, at the path at of a tool's route, each reason why the
// Route r cannot be the target of a tool: the Node builds the call of a
// tool from the Route's own host and path and matches it like any request,
// before anything reads its body.
func (c *toolCheck) route(at diag.Path, r *hub.Resource, sp *v1alpha1.RouteSpec) {
	u := c.u
	refuse := func(why, hint string, field ...diag.PathElem) {
		u.report(CodeToolRoute, at, "Route "+quote(r.Name)+" cannot serve a tool: "+why, hint,
			[]diag.Related{{Location: u.in(r, specPath(field...)), Message: "declared in"}})
	}
	if len(sp.Listeners) > 0 {
		for _, l := range c.listeners {
			u.w.charge(1)
			if !slices.Contains(sp.Listeners, l.listener) {
				refuse("it is not on listener "+quote(l.listener)+", where Route "+quote(l.route)+" serves the tool",
					"list every listener of the MCP Route, or none", diag.Field("listeners"))
				break
			}
		}
	}
	m := &sp.Match
	match := diag.Field("match")
	if !slices.ContainsFunc(m.Hosts, func(h string) bool { return !strings.HasPrefix(h, "*.") }) {
		refuse(`match.hosts has no entry without "*.", and a call names one host`, "add a host name to match.hosts", match, diag.Field("hosts"))
	}
	if m.Path == nil || (m.Path.Exact == "" && m.Path.Template == "") {
		refuse("match.path is neither exact nor a template, and a call has one path", "match the Route with path.exact or path.template", match, diag.Field("path"))
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"headers", len(m.Headers) > 0}, {"when", m.When != ""}, {"grpc", m.GRPC != nil}, {"graphql", m.GraphQL != nil}, {"topic", m.Topic != ""},
	} {
		if f.set {
			refuse("match."+f.name+" asks for more than a host, a path and a method, all that a call is matched on", "", match, diag.Field(f.name))
		}
	}
	c.answer(refuse, sp)
}

// answer refuses a target Route whose requests neither http Upstreams nor a
// composition answer. A Route that nothing answers has a finding of its own.
func (c *toolCheck) answer(refuse func(why, hint string, field ...diag.PathElem), sp *v1alpha1.RouteSpec) {
	const goes = "a tool runs http Upstreams or a composition"
	if mcp, _ := c.u.mcpPolicy(sp.Policies); mcp != "" {
		refuse("its ai.mcp Policy "+quote(mcp)+" makes it an MCP Server, whose tools call none", "", diag.Field("policies"), diag.Keyed("name", mcp))
		return
	}
	switch {
	case sp.Redirect != nil:
		refuse("it answers with a redirect, and "+goes, "", diag.Field("redirect"))
	case sp.GraphQL != nil && sp.GraphQL.Supergraph != nil:
		refuse("graphql.supergraph answers its requests, and "+goes, "", diag.Field("graphql"), diag.Field("supergraph"))
	default:
		for _, e := range sp.Upstreams {
			if p, _, ok := c.u.protocolOf(e.Name); ok && p != v1alpha1.UpstreamProtocolHTTP {
				refuse("its Upstream "+quote(e.Name)+" has protocol "+string(p)+", and "+goes, "", diag.Field("upstreams"), diag.Keyed("name", e.Name))
				return
			}
		}
	}
}

// method checks the HTTP method of a tool: one that the Route allows, its
// only one when the tool names none.
func (c *toolCheck) method(at diag.Path, t *v1alpha1.MCPTool, r *hub.Resource, sp *v1alpha1.RouteSpec) {
	methods := sp.Match.Methods
	related := []diag.Related{{Location: c.u.in(r, specPath(diag.Field("match"), diag.Field("methods"))), Message: "declared in"}}
	switch {
	case t.Method == "" && c.u.f.node(at) == nil:
		if len(methods) == 1 {
			return
		}
		lists := "no method"
		if len(methods) > 1 {
			lists = strconv.Itoa(len(methods)) + " methods"
		}
		c.u.report(CodeSchema, at, "tool "+quote(t.Name)+" needs a method, since Route "+quote(r.Name)+" lists "+lists+" in match.methods",
			"the default is the only method of the Route", related)
	case !httpfield.IsToken(t.Method):
		c.u.report(CodeSchema, at, "method "+quote(t.Method)+" is no HTTP method", "", nil)
	case !routematch.MethodMatch(methods, t.Method):
		c.u.report(CodeSchema, at, "Route "+quote(r.Name)+" does not list method "+quote(t.Method)+" in match.methods", "", related)
	default:
	}
}

// bodySchema is the schema of a Route's request body, from its
// validation.json-schema Policy.
type bodySchema struct {
	policy *hub.Resource
	// doc is the decoded schema.
	doc any
	// faults are the x-mcp-header annotations in it that MCP forbids.
	faults []mcpschema.Fault
}

// bodyOf returns the body schema of the Route whose policies are refs, that
// of the one validation.json-schema Policy it attaches; nil without one or
// for one that does not decode, the finding of an earlier stage.
func (c *toolCheck) bodyOf(refs []v1alpha1.PolicyRef) *bodySchema {
	for _, ref := range refs {
		c.u.w.charge(1)
		if b, read := c.bodies[ref.Name]; read {
			if b == nil {
				continue
			}
			return b
		}
		r, _ := c.u.ix.lookup(v1alpha1.KindPolicy, ref.Name)
		var b *bodySchema
		if r != nil {
			if cfg, ok := r.Config.(*v1alpha1.ValidationJSONSchemaConfig); ok && cfg != nil {
				var doc any
				c.u.w.charge(len(cfg.Schema) / 64)
				if json.Unmarshal(cfg.Schema, &doc) == nil {
					_, faults := mcpschema.Params(doc)
					b = &bodySchema{policy: r, doc: doc, faults: faults}
				}
			}
		}
		c.bodies[ref.Name] = b
		if b != nil {
			return b
		}
	}
	return nil
}

// body checks that inputSchemaFrom can build the schema of a tool from its
// Route: one required property per template capture beside the properties
// of the body schema, whose root is of type object and has no property
// named like a capture, and whose x-mcp-header annotations a client takes.
func (c *toolCheck) body(at diag.Path, r *hub.Resource, sp *v1alpha1.RouteSpec) {
	b := c.bodyOf(sp.Policies)
	if b == nil {
		return
	}
	u := c.u
	schema := specPath(diag.Field("config"), diag.Field("schema"))
	what := "the body schema of Route " + quote(r.Name) + " (Policy " + quote(b.policy.Name) + ") "
	const hint = "write the tool's inputSchema, or change the body schema"
	refuse := func(why string, in diag.Path) {
		u.report(CodeSchema, at, what+why, hint, []diag.Related{{Location: u.in(b.policy, schema.Append(in...)), Message: "declared in"}})
	}
	if !mcpschema.IsObject(b.doc) {
		refuse("has a root that is not type: object, which the input schema of a tool needs", nil)
		return
	}
	if p := sp.Match.Path; p != nil && p.Template != "" {
		if t, err := routematch.ParseTemplate(p.Template); err == nil {
			doc, _ := b.doc.(map[string]any)
			properties, _ := doc["properties"].(map[string]any)
			for _, s := range t.Segments {
				u.w.charge(1)
				if _, clash := properties[s.Param]; clash && s.Param != "" {
					refuse("has a property "+quote(s.Param)+" named like a capture of match.path", diag.Path{diag.Field("properties"), diag.Field(s.Param)})
				}
			}
		}
	}
	for _, f := range b.faults {
		refuse("has an "+mcpschema.Annotation+" annotation MCP forbids at "+clip(f.Pointer)+": "+f.Reason, diag.PointerPath(b.doc, f.Pointer))
	}
}
