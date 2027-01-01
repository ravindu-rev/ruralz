// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// mcpTools checks each tool of an ai.mcp Policy against the Route it calls
// (docs/architecture/06-ai-llm-gateway.md "MCP Server"): one that a request
// matches on its headers alone and that can serve a tool (RZ-CFG-060), a
// method the Route allows, and a schema that asks for the captures of its path:
// an inputSchema that names them, or, for inputSchemaFrom, a body schema that merges
// with them, a request message whose fields a schema can describe, or a fixed GraphQL
// operation whose variables say what they read (each RZ-CFG-005). It records the schema
// that inputSchemaFrom stands for (Result.ToolSchemas). Whatever else the tool schemas of
// the Policy break is a finding of the injected check.
func (u *unit) mcpTools(ctx context.Context, cfg *v1alpha1.AIMCPConfig) {
	c := toolCheck{u: u, bodies: map[string]*bodySchema{}}
	c.listeners = u.servedOn(u.ix.mcpRoutes[u.r.Name])
	stop := u.ix.schemaStop
	for i := range cfg.Tools {
		if ctx.Err() != nil {
			return
		}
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
		if !c.route(at.Append(diag.Field("route")), r, &rt.Spec) {
			continue
		}
		method := c.method(at.Append(diag.Field("method")), t, r, &rt.Spec)
		var (
			rule *httprule.Binding
			why  error
		)
		transcodes, fixed := u.ix.transcodes(&rt.Spec, u.w), fixedOperation(&rt.Spec) != nil
		var request *restparam.Request
		switch {
		case transcodes:
			rule, why = c.rule(ctx, at.Append(diag.Field("route")), r, rt, method)
		case fixed:
			request = c.operation(at.Append(diag.Field("route")), r, rt, method)
		}
		if t.InputSchemaFrom != v1alpha1.MCPSchemaSourceOpenAPI {
			c.captures(at.Append(diag.Field("inputSchema")), t, r, &rt.Spec)
			continue
		}
		from := at.Append(diag.Field("inputSchemaFrom"))
		if past, here := stop.reached(u.idx, i); here {
			u.report(CodeLimit, from, "the input schemas that inputSchemaFrom stands for, up to this tool, have "+strconv.FormatInt(stop.bytes, 10)+
				" bytes, which passes the limit of "+strconv.FormatInt(u.v.maxContent, 10)+" bytes of the canonical form", "", nil)
			continue
		} else if past {
			continue
		}
		var s *tree.Node
		switch {
		case transcodes:
			s = c.messageSchema(from, r, rt, method, rule, why)
		case !fixed:
			s = c.routeSchema(from, r, &rt.Spec)
		case request != nil && method != "":
			s = c.operationSchema(from, r, &rt.Spec, method, request)
		}
		if s != nil {
			u.schemas = append(u.schemas, ToolSchema{Policy: u.r.Name, Tool: t.Name, Schema: s})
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

// hostGate holds the hostnames of a listener; nil admits every host.
type hostGate = routematch.HostTable[struct{}]

// hostGates returns the hostnames of each of the listeners that bounds its
// Routes by some. One that is no host pattern has a finding of its own.
func hostGates(listeners []v1alpha1.Listener, w *work) map[string]*hostGate {
	out := map[string]*hostGate{}
	for i := range listeners {
		l := &listeners[i]
		if _, dup := out[l.Name]; dup || len(l.Hostnames) == 0 {
			continue
		}
		g := new(hostGate)
		for _, h := range l.Hostnames {
			w.charge(1)
			if p, err := routematch.ParseHostPattern(h); err == nil {
				g.Entry(p)
			}
		}
		out[l.Name] = g
	}
	return out
}

// admits reports whether the listener takes requests for host.
func (ix *bundleIndex) admits(listener, host string) bool {
	g := ix.hostGates[listener]
	if g == nil {
		return true
	}
	in := false
	g.Lookup(routematch.NormalizeHost(host), func(routematch.HostPattern, *struct{}) bool {
		in = true
		return false
	})
	return in
}

// servedOn returns the listeners the Routes routes are on, in the order of
// the Gateway: a Route without listeners is on every one that takes HTTP
// requests, as the calls of tools are.
func (u *unit) servedOn(routes []*hub.Resource) []servedListener {
	first := map[string]string{}
	for _, r := range routes {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if !ok || rt == nil {
			continue
		}
		on := rt.Spec.Listeners
		if len(on) == 0 {
			on = u.ix.requestListeners
		}
		for _, l := range on {
			u.w.charge(1)
			if _, seen := first[l]; !seen {
				first[l] = r.Name
			}
		}
	}
	var out []servedListener
	for _, l := range u.ix.requestListeners {
		if r, ok := first[l]; ok {
			out = append(out, servedListener{listener: l, route: r})
		}
	}
	return out
}

// route reports, at the path at of a tool's route, each reason why the
// Route r cannot be the target of a tool: the Node builds the call of a
// tool from the Route's own host and path and matches it like any request,
// before anything reads its body. It is false for a Route that
// takes messages, of which nothing else about a call can be said.
func (c *toolCheck) route(at diag.Path, r *hub.Resource, sp *v1alpha1.RouteSpec) bool {
	u := c.u
	refuse := func(why, hint string, field ...diag.PathElem) {
		u.report(CodeToolRoute, at, "Route "+quote(r.Name)+" cannot serve a tool: "+why, hint,
			[]diag.Related{{Location: u.in(r, specPath(field...)), Message: "declared in"}})
	}
	if sp.Match.Topic != "" {
		refuse("match.topic takes messages, and a call is an HTTP request", "", diag.Field("match"), diag.Field("topic"))
		return false
	}
	if len(sp.Listeners) > 0 {
		on := make(map[string]bool, len(sp.Listeners))
		for _, l := range sp.Listeners {
			u.w.charge(1)
			on[l] = true
		}
		for _, l := range c.listeners {
			u.w.charge(1)
			if !on[l.listener] {
				refuse("it is not on listener "+quote(l.listener)+", where Route "+quote(l.route)+" serves the tool",
					"list every listener of the MCP Route, or none", diag.Field("listeners"))
				break
			}
		}
	}
	m := &sp.Match
	match := diag.Field("match")
	if i := slices.IndexFunc(m.Hosts, func(h string) bool { return !strings.HasPrefix(h, "*.") }); i < 0 {
		refuse(`match.hosts has no entry without "*.", and a call names one host`, "add a host name to match.hosts", match, diag.Field("hosts"))
	} else {
		for _, l := range c.listeners {
			u.w.charge(1)
			if !u.ix.admits(l.listener, m.Hosts[i]) {
				refuse("a call names the host "+quote(m.Hosts[i])+", which is not among the hostnames of listener "+quote(l.listener)+", where Route "+quote(l.route)+" serves the tool",
					`the host of a call is the first entry of match.hosts without "*.", in byte order`, match, diag.Field("hosts"))
				break
			}
		}
	}
	if m.Path == nil || (m.Path.Exact == "" && m.Path.Template == "") {
		refuse("match.path is neither exact nor a template, and a call has one path", "match the Route with path.exact or path.template", match, diag.Field("path"))
	}
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"headers", len(m.Headers) > 0}, {"when", m.When != ""}, {"grpc", m.GRPC != nil}, {"graphql", m.GraphQL != nil},
	} {
		if f.set {
			refuse("match."+f.name+" asks for more than a host, a path and a method, all that a call is matched on", "", match, diag.Field(f.name))
		}
	}
	c.answer(refuse, sp)
	return true
}

// answer refuses a target Route whose requests neither http or grpc Upstreams, nor a
// composition, nor a fixed GraphQL operation answer. A Route that nothing answers has a
// finding of its own.
func (c *toolCheck) answer(refuse func(why, hint string, field ...diag.PathElem), sp *v1alpha1.RouteSpec) {
	const goes = "a tool runs http or grpc Upstreams, a composition or a fixed GraphQL operation"
	if mcp, _ := c.u.mcpPolicy(sp.Policies); mcp != "" {
		refuse("its ai.mcp Policy "+quote(mcp)+" makes it an MCP Server, whose tools call none", "", diag.Field("policies"), diag.Keyed("name", mcp))
		return
	}
	switch {
	case sp.Redirect != nil:
		refuse("it answers with a redirect, and "+goes, "", diag.Field("redirect"))
	case fixedOperation(sp) != nil:
	case sp.GraphQL != nil && sp.GraphQL.Supergraph != nil:
		refuse("graphql.supergraph answers its requests, and "+goes, "", diag.Field("graphql"), diag.Field("supergraph"))
	default:
		for _, e := range sp.Upstreams {
			if p, _, ok := c.u.protocolOf(e.Name); ok && p != v1alpha1.UpstreamProtocolHTTP && p != v1alpha1.UpstreamProtocolGRPC {
				refuse("its Upstream "+quote(e.Name)+" has protocol "+string(p)+", and "+goes, "", diag.Field("upstreams"), diag.Keyed("name", e.Name))
				return
			}
		}
	}
}

// method checks the HTTP method of a tool: one that the Route allows, its
// only one when the tool names none. It returns the method, "" for one that it
// refuses.
func (c *toolCheck) method(at diag.Path, t *v1alpha1.MCPTool, r *hub.Resource, sp *v1alpha1.RouteSpec) string {
	methods := sp.Match.Methods
	related := []diag.Related{{Location: c.u.in(r, specPath(diag.Field("match"), diag.Field("methods"))), Message: "declared in"}}
	switch {
	case t.Method == "" && c.u.f.node(at) == nil:
		if len(methods) == 1 {
			return methods[0]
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
		return t.Method
	}
	return ""
}

// bodySchema is the schema of a Route's request body, from its
// validation.json-schema Policy.
type bodySchema struct {
	policy *hub.Resource
	// node is the schema, and doc its decoded value.
	node *tree.Node
	doc  any
	// faults are the x-mcp-header annotations in it that MCP forbids.
	faults []mcpschema.Fault
	// compiled is the schema as a Node compiles it, nil without a compiler;
	// broken is set for one that no Node compiles, a finding of its own Policy.
	compiled hub.ConfigSchema
	broken   bool
}

// bodyPolicy returns the validation.json-schema Policy among refs, the Policies
// of a Route, with its config: at most one, as each takes the slot of its type.
// It returns nil without one, and for one that does not decode, the finding of
// an earlier stage.
func (ix *bundleIndex) bodyPolicy(refs []v1alpha1.PolicyRef, w *work) (*hub.Resource, *v1alpha1.ValidationJSONSchemaConfig) {
	for _, ref := range refs {
		w.charge(1)
		if r, ok := ix.lookup(v1alpha1.KindPolicy, ref.Name); ok {
			if cfg, ok := r.Config.(*v1alpha1.ValidationJSONSchemaConfig); ok && cfg != nil {
				return r, cfg
			}
		}
	}
	return nil, nil
}

// bodyOf returns the body schema of the Route whose policies are refs, nil for
// a Route without one.
func (c *toolCheck) bodyOf(refs []v1alpha1.PolicyRef) *bodySchema {
	r, cfg := c.u.ix.bodyPolicy(refs, c.u.w)
	if r == nil {
		return nil
	}
	b, read := c.bodies[r.Name]
	if !read {
		if n, ok := r.Tree.At(schemaPath()); ok {
			c.u.w.charge(len(cfg.Schema) / 64)
			b = c.read(r, n)
		}
		c.bodies[r.Name] = b
	}
	return b
}

// read returns the body schema n of the Policy r.
func (c *toolCheck) read(r *hub.Resource, n *tree.Node) *bodySchema {
	b := &bodySchema{policy: r, node: n, doc: n.JSONValue()}
	_, b.faults = mcpschema.Params(b.doc)
	doc, ok := b.doc.(map[string]any)
	if !ok || c.u.v.schemas == nil {
		return b
	}
	s, issues := c.u.v.schemas.Compile(doc)
	b.compiled, b.broken = s, len(issues) > 0
	return b
}

// schemaPath is the path of the schema of a validation.json-schema Policy.
func schemaPath() diag.Path { return specPath(diag.Field("config"), diag.Field("schema")) }

// routeSchema returns the schema that inputSchemaFrom, at the path at, builds for a
// tool from its Route r: one required property per capture of the path beside
// the properties of the Route's body schema, as schema does.
func (c *toolCheck) routeSchema(at diag.Path, r *hub.Resource, sp *v1alpha1.RouteSpec) *tree.Node {
	extra := captured(sp.Match.Path, c.u.w)
	if b := c.bodyOf(sp.Policies); b != nil {
		return c.schema(at, r, b, extra)
	}
	s, _ := inputSchema(nil, extra)
	return s
}

// schema returns the schema of the arguments extra beside the properties of b, the body
// schema of the Route r. It returns nil for a body schema that it cannot merge with
// them, which it reports at the path at: one whose root is not of type
// object, that would judge one of extra as a member of the body, that no Node
// compiles with them, or whose x-mcp-header annotations no client takes.
func (c *toolCheck) schema(at diag.Path, r *hub.Resource, b *bodySchema, extra []argument) *tree.Node {
	u, refused := c.u, false
	// These are the captures of a path, unless the variables of a GraphQL operation read
	// the query too.
	names, all := make([]string, len(extra)), "the captures of match.path"
	for i, a := range extra {
		names[i] = a.name
		if a.query {
			all = "the captures of match.path and the query parameters of the operation"
		}
	}
	what := "the body schema of Route " + quote(r.Name) + " (Policy " + quote(b.policy.Name) + ") "
	refuse := func(why, pointer string) {
		refused = true
		u.report(CodeSchema, at, what+why, "write the tool's inputSchema, or change the body schema",
			[]diag.Related{{Location: u.in(b.policy, schemaPath().Append(diag.PointerPath(b.doc, pointer)...)), Message: "declared in"}})
	}
	if !mcpschema.IsObject(b.doc) {
		refuse("has a root that is not type: object, which the input schema of a tool needs", "")
		return nil
	}
	if properties, ok := b.node.Get("properties"); ok {
		like := make(map[string]string, len(extra))
		for _, a := range extra {
			like[a.name] = "a capture of match.path"
			if a.query {
				like[a.name] = "a query parameter of the operation"
			}
		}
		for i := range properties.Members {
			u.w.charge(1)
			if name := properties.Members[i].Key; like[name] != "" {
				refuse("has a property "+quote(name)+" named like "+like[name], "/properties/"+name)
			}
		}
	}
	for _, f := range b.faults {
		refuse("has an "+mcpschema.Annotation+" annotation MCP forbids at "+clip(f.Pointer)+": "+f.Reason, f.Pointer)
	}
	if refused || b.broken {
		return nil
	}
	if b.compiled != nil && len(extra) > 0 {
		if pointer, found := b.compiled.Obstacle(names); found {
			refuse("cannot take "+all+" as further properties, because of its keyword "+clip(pointer), pointer)
			return nil
		}
	}
	s, count := inputSchema(b.node, extra)
	if count != "" {
		refuse("has a "+count+" too large to count "+all, "/"+count)
		return nil
	}
	if doc, ok := s.JSONValue().(map[string]any); ok && u.v.schemas != nil && len(extra) > 0 {
		// They may take a schema past a limit.
		if _, issues := u.v.schemas.Compile(doc); len(issues) > 0 {
			refuse("does not compile with "+all+": "+issues[0].Message, "")
			return nil
		}
	}
	return s
}

// captures checks that the schema a tool writes itself, at the path at, asks for
// what the path of its Route r captures: the Node fills each capture from the
// argument of the same name, so a call without that argument has no path. The root
// of the schema therefore has a property for each capture and requires it, where a
// model reads it. A root that is no object is a finding of the injected check.
func (c *toolCheck) captures(at diag.Path, t *v1alpha1.MCPTool, r *hub.Resource, sp *v1alpha1.RouteSpec) {
	names := captureNames(sp.Match.Path, c.u.w)
	if len(names) == 0 || !mcpschema.IsObject(t.InputSchema) {
		return
	}
	properties, _ := t.InputSchema["properties"].(map[string]any)
	list, _ := t.InputSchema["required"].([]any)
	c.u.w.charge(len(list) / 64)
	required := make(map[string]bool, len(list))
	for _, v := range list {
		if name, ok := v.(string); ok {
			required[name] = true
		}
	}
	for _, name := range names {
		c.u.w.charge(1)
		field, why := "", ""
		switch _, listed := properties[name]; {
		case !listed:
			field, why = "properties", "has no property "+quote(name)
		case !required[name]:
			field, why = "required", "does not require its property "+quote(name)
		default:
			continue
		}
		c.u.report(CodeSchema, at.Append(diag.Field(field)),
			"the input schema of tool "+quote(t.Name)+" "+why+", which fills the capture of that name in the path of Route "+quote(r.Name),
			"list every capture of match.path in properties and in required, at the root of the schema",
			[]diag.Related{{Location: c.u.in(r, specPath(diag.Field("match"), diag.Field("path"), diag.Field("template"))), Message: "captured in"}})
	}
}

// captureNames returns the names of the captures of the path a Route matches, in
// its order.
func captureNames(p *v1alpha1.PathMatch, w *work) []string {
	if p == nil || p.Template == "" {
		return nil
	}
	t, err := routematch.ParseTemplate(p.Template)
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range t.Segments {
		w.charge(1)
		if s.Param != "" {
			out = append(out, s.Param)
		}
	}
	return out
}
