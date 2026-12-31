// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/ai/mcpschema"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// fixedRequest is what the requests of a Route with a fixed GraphQL operation hold for it.
// The tools that call the Route share one.
type fixedRequest struct {
	once sync.Once
	of   *restparam.Request
}

// fixedOperation returns the fixed GraphQL operation of a Route, nil for one without.
func fixedOperation(sp *v1alpha1.RouteSpec) *v1alpha1.GraphQLOperation {
	if sp.GraphQL == nil {
		return nil
	}
	return sp.GraphQL.Operation
}

// Operation returns what the requests of the Route rt, in the Bundle b with the Gateway gw,
// hold for its fixed GraphQL operation, or nil for a Route without one. references returns
// what the expression of a variable reads (expr.Compiler.References). The error is that of
// the document or of an expression, which stages K and J report.
func Operation(b *hub.Bundle, reg *registry.Registry, gw *v1alpha1.Gateway, rt *v1alpha1.Route, references func(source string) (expr.Refs, error)) (*restparam.Request, error) {
	o := fixedOperation(&rt.Spec)
	if o == nil {
		return nil, nil
	}
	return restparam.Of(o, clientPolicies(b, reg, gw, rt, nil), references)
}

// request returns Operation of the Route rt, whose name is name. It is nil without a
// compiler too, and for a document or an expression that does not compile.
func (v *Validator) request(ix *bundleIndex, name string, rt *v1alpha1.Route, w *work) *restparam.Request {
	f, o := ix.fixed[name], fixedOperation(&rt.Spec)
	if v.cel == nil || f == nil || o == nil {
		return nil
	}
	f.once.Do(func() {
		w.charge(1 + len(o.Document)/64)
		f.of, _ = Operation(ix.bundle, v.reg, ix.gw, rt, func(source string) (expr.Refs, error) {
			w.charge(1 + len(source)/64)
			return v.cel.References(expr.Site{Place: expr.PlaceOperationVariables}, source)
		})
	})
	return f.of
}

// carries reports whether the request of a tool with an HTTP method may have a header
// field, whose name is in lower case, before one of policies, those of its Route, writes it
// (docs/architecture/06-ai-llm-gateway.md "MCP Server", Dispatch).
func carries(name, method string, policies []*hub.Resource) bool {
	switch name {
	case "authorization", "traceparent", "tracestate", "x-forwarded-for", "x-forwarded-proto":
		return true
	case "content-type", "content-length":
		return !mcpschema.InQuery(method)
	default:
		return slices.ContainsFunc(policies, func(r *hub.Resource) bool {
			c, ok := r.Config.(*v1alpha1.AuthAPIKeyConfig)
			if !ok || c == nil {
				return false
			}
			// An empty config.header is the default, as an absent one is.
			field := "x-api-key"
			if c.Header != nil && *c.Header != "" {
				field = *c.Header
			}
			return strings.EqualFold(field, name)
		})
	}
}

// operation returns what the requests of the Route r hold for its fixed GraphQL operation,
// as request does. It refuses at the path at, the tool's route, a Route whose operation
// always needs what the call of a tool with an HTTP method cannot have, whatever the
// schema of the tool asks for.
func (c *toolCheck) operation(at diag.Path, r *hub.Resource, rt *v1alpha1.Route, method string) *restparam.Request {
	u := c.u
	q := u.v.request(u.ix, r.Name, rt, u.w)
	if q == nil || q.Plugin != "" || method == "" {
		// A Plugin may write what the call lacks.
		return q
	}
	refuse := func(needs, hint string) {
		u.report(CodeToolRoute, at, "Route "+quote(r.Name)+" cannot serve a tool: the variables of its operation need "+needs, hint,
			[]diag.Related{{Location: u.in(r, variablesPath()), Message: "declared in"}})
	}
	const rename = "one argument fills one place in the request, so give them different names"
	place := map[string]string{}
	for _, name := range captureNames(rt.Spec.Match.Path, u.w) {
		place[name] = "a capture of match.path"
	}
	for _, p := range q.Query {
		if in := place[p.Name]; in != "" && p.Needed {
			refuse("the query parameter "+quote(p.Name)+", which has the name of "+in, rename)
		} else if in == "" {
			place[p.Name] = "a query parameter that they read"
		}
	}
	if b := q.Body; b != nil && b.Needed {
		if mcpschema.InQuery(method) {
			refuse("the body of a request, and that of a tool has none for "+method, "give the tool a method whose requests have a body, such as POST")
		} else if names, ok := b.Schema.Get("required"); ok {
			for _, name := range names.Items {
				if in := place[name.Text]; in != "" {
					refuse("the member "+quote(name.Text)+" of the body, which has the name of "+in, rename)
				}
			}
		}
	}
	if slices.ContainsFunc(q.Header, func(p restparam.Parameter) bool { return p.Needed }) {
		policies := clientPolicies(u.ix.bundle, u.v.reg, u.ix.gw, rt, nil)
		for _, p := range q.Header {
			if p.Needed && !carries(p.Name, method, policies) {
				refuse("the header field "+quote(p.Name)+", which the request of a tool does not have",
					"write it with a headers Policy of the Route, or read the value from an argument or from auth")
			}
		}
	}
	return q
}

// variablesPath is the path of the variables of a fixed operation in its Route.
func variablesPath() diag.Path {
	return specPath(diag.Field("graphql"), diag.Field("operation"), diag.Field("variables"))
}

// argument is a property of an input schema beside those of the body: a capture of the
// path or a parameter of the query.
type argument struct {
	name string
	// schema is that of its value, nil for a text, and needed is set for one that each
	// call has.
	schema *tree.Node
	needed bool
	// query is set for a parameter of the query.
	query bool
}

// captured returns the arguments for the captures of the path that a Route matches, in its
// order, each of which every call needs.
func captured(p *v1alpha1.PathMatch, w *work) []argument {
	var out []argument
	for _, name := range captureNames(p, w) {
		out = append(out, argument{name: name, needed: true})
	}
	return out
}

// requested returns the arguments beside those of the body for a Route whose requests hold
// q for its fixed operation: the captures of its path, each of the type that an expression
// takes it for, and the parameters of the query by name.
func requested(p *v1alpha1.PathMatch, q *restparam.Request, w *work) []argument {
	out := captured(p, w)
	for i := range out {
		if at := slices.IndexFunc(q.Path, func(p restparam.Parameter) bool { return p.Name == out[i].name }); at >= 0 {
			out[i].schema = q.Path[at].Schema
		}
	}
	for _, p := range q.Query {
		w.charge(1)
		out = append(out, argument{name: p.Name, schema: p.Schema, needed: p.Needed, query: true})
	}
	return out
}

// operationSchema returns the schema that inputSchemaFrom, at the path at, builds for a
// tool from its Route r, whose requests hold q for its fixed operation: the captures of
// the path, the parameters of the query and, for an HTTP method with a body, the members
// of the body that the expressions of the variables name. The body schema of the Route
// takes the place of the last. It returns nil where the expressions do not name all that
// they read, and for a name that stands for two values, which it reports.
func (c *toolCheck) operationSchema(at diag.Path, r *hub.Resource, sp *v1alpha1.RouteSpec, method string, q *restparam.Request) *tree.Node {
	const rename = "give one of them another name, or " + writeSchema
	u, refused := c.u, false
	refuse := func(why, hint string) {
		refused = true
		u.report(CodeSchema, at, "the operation of Route "+quote(r.Name)+" gives no input schema: "+why, hint,
			[]diag.Related{{Location: u.in(r, variablesPath()), Message: "declared in"}})
	}
	extra, taken := requested(sp.Match.Path, q, u.w), map[string]bool{}
	for _, a := range extra {
		if a.query && taken[a.name] {
			refuse("its query parameter "+quote(a.name)+" has the name of a capture of match.path", rename)
		}
		taken[a.name] = true
	}
	if q.OpenQuery != "" {
		refuse("the expression of its variable "+quote(q.OpenQuery)+" takes the query as a whole, or computes the name of a parameter", writeSchema)
	}
	var declared *bodySchema
	if !mcpschema.InQuery(method) {
		declared = c.bodyOf(sp.Policies)
	}
	var members *tree.Node
	if b := q.Body; b != nil && declared == nil && !mcpschema.InQuery(method) {
		members = b.Schema
		const declare = writeSchema + ", or attach a validation.json-schema Policy to the Route"
		switch {
		case b.Rewrites != "":
			refuse("Policy "+quote(b.Rewrites)+" writes the body before the expressions read it", declare)
		case b.Open != "":
			refuse("the expression of its variable "+quote(b.Open)+" takes the body as a whole, or computes the name of a member", declare)
		}
		if properties, ok := members.Get("properties"); ok {
			for i := range properties.Members {
				u.w.charge(1)
				if name := properties.Members[i].Key; taken[name] {
					refuse("the member "+quote(name)+" of its body has the name of a capture of match.path or of a query parameter", rename)
				}
			}
		}
	}
	switch {
	case refused:
		return nil
	case declared != nil:
		return c.schema(at, r, declared, extra)
	default:
		return c.closedSchema(at, r, members, extra)
	}
}

// closedSchema returns the schema of the arguments extra and of the members of body, the
// schema that the expressions of a fixed operation give the body of the Route r, or nil. It
// takes no other argument, which nothing would read. A schema that no Node compiles is
// reported at the path at.
func (c *toolCheck) closedSchema(at diag.Path, r *hub.Resource, body *tree.Node, extra []argument) *tree.Node {
	base := &tree.Node{Kind: tree.KindMap}
	base.Set("additionalProperties", tree.Pos{}, &tree.Node{Kind: tree.KindBool})
	for _, name := range [...]string{"properties", "required"} {
		if v, ok := body.Get(name); ok {
			base.Set(name, tree.Pos{}, v.Clone())
		}
	}
	base.Set("type", tree.Pos{}, &tree.Node{Kind: tree.KindString, Text: "object"})
	s, _ := inputSchema(base, extra)
	if doc, ok := s.JSONValue().(map[string]any); ok && c.u.v.schemas != nil {
		if _, issues := c.u.v.schemas.Compile(doc); len(issues) > 0 {
			c.u.report(CodeSchema, at, "the operation of Route "+quote(r.Name)+" gives no input schema: that of what its variables read does not compile: "+issues[0].Message,
				writeSchema, []diag.Related{{Location: c.u.in(r, variablesPath()), Message: "declared in"}})
			return nil
		}
	}
	return s
}

// schemaSize returns how many bytes the JSON text of a schema has.
func schemaSize(n *tree.Node) int {
	if n == nil {
		return 0
	}
	b, _ := json.Marshal(n.JSONValue())
	return len(b)
}
