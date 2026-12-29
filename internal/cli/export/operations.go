// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// methods returns the HTTP methods an OpenAPI path item describes, in the
// order the document lists them.
func methods() []string {
	return []string{"GET", "PUT", "POST", "DELETE", "OPTIONS", "HEAD", "PATCH", "TRACE"}
}

// methodRank is the position of method in methods, or len(methods()) for
// a method OpenAPI does not describe.
func methodRank(method string) int {
	all := methods()
	if i := slices.Index(all, method); i >= 0 {
		return i
	}
	return len(all)
}

// API is what the Routes of a Bundle offer to HTTP clients.
type API struct {
	// Operations are the HTTP operations, the Routes in canonical order by name.
	Operations []Operation
	// Types are the schemas of gRPC message types and enums, under the names by which
	// the schemas of the operations refer to them: "#/components/schemas/<name>".
	Types map[string]*tree.Node
	// Skips are the Routes, or parts of them, that have no operation, in the same order.
	Skips []Skip
}

// Operation is one HTTP operation of a Route: a path and a method.
type Operation struct {
	// Route is the metadata.name of the Route.
	Route string
	// Method is the HTTP method, one of the eight OpenAPI describes.
	Method string
	// Path is the OpenAPI path: the Route's exact path, or its template, or
	// for a gRPC method that of its google.api.http rule as far as the Route
	// goes, or the path an earlier Route of the same hierarchy exported.
	Path string
	// Params are its parameters: Path's captures, in order, then the
	// parameters of the query and the header fields that a gRPC method or
	// the variables of a fixed GraphQL operation read.
	Params []Parameter
	// Body is the config.schema of the first validation.json-schema
	// Policy of the Route's effective client chain, in the validated
	// Bundle's normalized form (numbers exact, members sorted), or else
	// what the variables of a fixed GraphQL operation read of the body, or
	// for a gRPC method the part of its request message that is the body; nil
	// without any. It may be the validated Bundle's own node: read it, never
	// change it.
	Body *tree.Node
	// AnyBody is set for a body of any content, which has no Body.
	AnyBody bool
	// BodyOptional is set when the operation also runs without a body.
	BodyOptional bool
	// Description says what the schemas do not, or is "".
	Description string
	// OperationID is the Route name when the Route exports one operation,
	// else "<route>-<method in lower case>", or for a gRPC method
	// "<route>-<gRPC method>", with the HTTP method behind it when it has
	// several, made unique by "-2", "-3".
	OperationID string
}

// Skip is a Route, or a part of one, that has no operation.
type Skip struct {
	// Route is the metadata.name of the Route.
	Route string
	// Reason says why, such as "a prefix path has no OpenAPI path".
	Reason string
}

// collector gathers what a document holds.
type collector struct {
	v   *hub.Validated
	cel expr.Compiler
	api API
	// taken maps "<METHOD> <shape>" to the Route that exported it, and
	// exported the shape of a path to the path text that holds it.
	taken, exported map[string]string
	// ids are the operationIds, for unique.
	ids map[string]int
	// types has those of each descriptor set, and sets the same in the order
	// in which the Routes name them.
	types map[*transcode.Shared]*typeSet
	sets  []*typeSet
	// left is how many bytes the calls of gRPC methods may still have.
	left int
}

// Operations returns the HTTP operations of v's Routes and the Routes or
// methods that have none, the Routes in canonical order by name and each
// Route's methods in OpenAPI order, for gRPC methods those of one rule after
// another (package documentation, "Operations" and "gRPC methods"). cel tells
// what the expressions of a fixed GraphQL operation read. The error is that of
// ctx.
func Operations(ctx context.Context, v *hub.Validated, cel expr.Compiler) (API, error) {
	return collect(ctx, v, cel, maxCallBytes)
}

// collect is Operations for a document whose calls of gRPC methods have at the
// most limit bytes.
func collect(ctx context.Context, v *hub.Validated, cel expr.Compiler, limit int) (API, error) {
	c := &collector{
		v: v, cel: cel, api: API{Types: map[string]*tree.Node{}}, left: limit,
		taken: map[string]string{}, exported: map[string]string{}, ids: map[string]int{},
		types: map[*transcode.Shared]*typeSet{},
	}
	if v == nil || v.Bundle == nil {
		return c.api, nil
	}
	for _, r := range v.Bundle.Resources() {
		rt, ok := hub.Object[v1alpha1.Route](r)
		if r.Kind != v1alpha1.KindRoute || !ok {
			continue
		}
		if transcodes(v, rt) {
			c.transcoded(ctx, r.Name, rt)
		} else {
			c.served(r.Name, rt)
		}
		if err := ctx.Err(); err != nil {
			return API{}, err
		}
	}
	c.nameTypes()
	return c.api, nil
}

// served adds the operations of the Route rt, whose name is name: one for each of its
// methods on its own path.
func (c *collector) served(name string, rt *v1alpha1.Route) {
	own, reason := qualify(c.v, name, rt)
	if reason != "" {
		c.skip(name, reason)
		return
	}
	holds, err := requestOf(c.v, name, own, rt, c.cel)
	if err != nil {
		c.skip(name, err.Error())
		return
	}
	known, unknown := routeMethods(rt.Spec.Match.Methods)
	for _, m := range unknown {
		c.skipMethod(name, m)
	}
	first := len(c.api.Operations)
	for _, m := range known {
		if other, ok := c.taken[m+" "+shapeOf(own)]; ok {
			c.skip(name, fmt.Sprintf("%s %s is already exported by Route %s", m, own, strconv.Quote(other)))
			continue
		}
		c.api.Operations = append(c.api.Operations, holds.operation(name, m, c.claim(name, m, own)))
	}
	ops := c.api.Operations[first:]
	for i := range ops {
		id := name
		if len(ops) > 1 {
			id += "-" + strings.ToLower(ops[i].Method)
		}
		ops[i].OperationID = unique(c.ids, id)
	}
}

// claim gives a method on the path own to a Route, and returns the path of the document
// for it: OpenAPI holds one path per hierarchy, so it is the first one of its shape.
func (c *collector) claim(route, method, own string) string {
	shape := shapeOf(own)
	c.taken[method+" "+shape] = route
	if _, ok := c.exported[shape]; !ok {
		c.exported[shape] = own
	}
	return c.exported[shape]
}

// skip notes why a Route, or a part of it, has no operation.
func (c *collector) skip(route, reason string) {
	c.api.Skips = append(c.api.Skips, Skip{Route: route, Reason: reason})
}

// skipMethod notes that a Route takes a method that OpenAPI does not describe.
func (c *collector) skipMethod(route, method string) {
	c.skip(route, "method "+quoteMethod(method)+" has no OpenAPI operation")
}

// qualify returns the OpenAPI path of the Route rt named name, the exact path
// or the template as written, or the reason it has no operation. That its clients do
// not speak HTTP comes first, since no other path would change it.
func qualify(v *hub.Validated, name string, rt *v1alpha1.Route) (path, reason string) {
	if reason = notHTTP(v, name, rt); reason != "" {
		return "", reason
	}
	switch p := rt.Spec.Match.Path; {
	case p == nil:
	case p.Prefix != "":
		return "", "a prefix path has no OpenAPI path"
	case p.Regex != "":
		return "", "a regex path has no OpenAPI path"
	case strings.ContainsAny(p.Exact, "{}"):
		return "", "an exact path holding { or } has no OpenAPI path"
	case p.Exact != "":
		return p.Exact, ""
	case p.Template != "":
		return p.Template, ""
	default:
	}
	return "", "a Route without a path has no OpenAPI path"
}

// notHTTP returns what says that the clients of the Route rt do not speak HTTP, or "": a
// grpc, graphql or topic match, an ai.mcp Policy, which answers JSON-RPC, or an Upstream
// that answers their requests and does not speak http. The Upstreams of a composition
// and of a fixed GraphQL operation get requests of their own, so what these speak does
// not count.
func notHTTP(v *hub.Validated, name string, rt *v1alpha1.Route) string {
	switch m := &rt.Spec.Match; {
	case m.GRPC != nil:
		return "match.grpc has no OpenAPI operation"
	case m.GraphQL != nil:
		return "match.graphql has no OpenAPI operation"
	case m.Topic != "":
		return "match.topic has no OpenAPI operation"
	}
	if policy, ok := firstPolicy(v, name, v1alpha1.PolicyTypeAIMCP); ok {
		return fmt.Sprintf("ai.mcp Policy %s answers MCP messages, which have no OpenAPI operation", strconv.Quote(policy))
	}
	if rt.Spec.Composition != nil || fixedOperation(rt) != nil {
		return ""
	}
	for _, upstream := range reached(rt) {
		up, ok := v.Bundle.Upstream(upstream)
		if ok && up.Spec.Protocol != v1alpha1.UpstreamProtocolHTTP {
			return fmt.Sprintf("Upstream %s speaks %s, not http", strconv.Quote(upstream), up.Spec.Protocol)
		}
	}
	return ""
}

// reached returns the Upstreams rt sends to, in spec order, each once: its
// upstreams entries, its composition steps' upstream, or those of the subgraphs
// of its supergraph.
func reached(rt *v1alpha1.Route) []string {
	var out []string
	add := func(name string) {
		if name != "" && !slices.Contains(out, name) {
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
	if g := rt.Spec.GraphQL; g != nil {
		for _, s := range g.Subgraphs {
			add(s.Upstream)
		}
	}
	return out
}

// routeMethods splits a Route's match.methods into the methods OpenAPI
// describes, in OpenAPI order, and the others, sorted; a Route without
// methods serves every method, so it gets all eight.
func routeMethods(set []string) (known, unknown []string) {
	if len(set) == 0 {
		return methods(), nil
	}
	for _, m := range methods() {
		if slices.Contains(set, m) {
			known = append(known, m)
		}
	}
	for _, m := range set {
		if methodRank(m) == len(methods()) && !slices.Contains(unknown, m) {
			unknown = append(unknown, m)
		}
	}
	slices.Sort(unknown)
	return known, unknown
}

// quoteMethod returns a method as a message shows it: bare when it is an
// RFC 9110 token, quoted otherwise.
func quoteMethod(m string) string {
	if !isToken(m) {
		return strconv.Quote(m)
	}
	return m
}

// isToken reports whether s is an RFC 9110 token.
func isToken(s string) bool {
	for i := range len(s) {
		if !isTChar(s[i]) {
			return false
		}
	}
	return s != ""
}

// isTChar reports whether c is an RFC 9110 tchar.
func isTChar(c byte) bool {
	switch {
	case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		return true
	default:
		return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
	}
}

// shapeOf returns the hierarchy of an OpenAPI path: every {name} capture
// written {}, so templates that differ only in their capture names, which
// OpenAPI holds to be one path, share it.
func shapeOf(path string) string {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		if _, verb, ok := cutCapture(s); ok {
			segs[i] = "{}" + verb
		}
	}
	return strings.Join(segs, "/")
}

// captures returns the names of path's {name} captures, in order.
func captures(path string) []string {
	var out []string
	for _, s := range strings.Split(path, "/") {
		if name, _, ok := cutCapture(s); ok {
			out = append(out, name)
		}
	}
	return out
}

// cutCapture returns the name of a path segment that is a {name} capture. In
// the path of a google.api.http rule a custom verb may stand behind it, which
// verb has with its colon, as in {name}:cancel.
func cutCapture(seg string) (name, verb string, ok bool) {
	if !strings.HasPrefix(seg, "{") {
		return "", "", false
	}
	name, verb, ok = strings.Cut(seg[1:], "}")
	return name, verb, ok && name != ""
}

// unique returns id, or id with the first of "-2", "-3", ... that ids
// lacks, and records it in ids, where each name has the last number that
// stood behind it, 1 for none.
func unique(ids map[string]int, id string) string {
	out := id
	for ids[out] > 0 {
		ids[id]++
		out = id + "-" + strconv.Itoa(ids[id])
	}
	ids[out] = 1
	return out
}

// schemaPath is the path of a validation.json-schema Policy's schema.
func schemaPath() diag.Path {
	return diag.Path{diag.Field("spec"), diag.Field("config"), diag.Field("schema")}
}

// firstPolicy returns the first Policy of type typ in route's effective client
// chain, in execution order: Phase by Phase, each Phase's Policies in order.
func firstPolicy(v *hub.Validated, route string, typ v1alpha1.PolicyType) (name string, ok bool) {
	c := v.Chains[route]
	if c == nil {
		return "", false
	}
	for p := phase.OnRequestHeaders; p < phase.Count; p++ {
		for _, e := range c.Client[p] {
			if e.Type == typ {
				return e.Policy, true
			}
		}
	}
	return "", false
}

// bodySchema returns the config.schema node of the first
// validation.json-schema Policy of route's effective client chain; nil
// without one.
func bodySchema(v *hub.Validated, route string) *tree.Node {
	name, ok := firstPolicy(v, route, v1alpha1.PolicyTypeValidationJSONSchema)
	if !ok {
		return nil
	}
	r, ok := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: name})
	if !ok {
		return nil
	}
	n, _ := r.Tree.At(schemaPath())
	return n
}

// clientPolicies returns the Policies of c's client leg in execution
// order, Phase by Phase, each once.
func clientPolicies(c *hub.Chain) []string {
	var out []string
	if c == nil {
		return out
	}
	for p := phase.OnRequestHeaders; p < phase.Count; p++ {
		for _, e := range c.Client[p] {
			if !slices.Contains(out, e.Policy) {
				out = append(out, e.Policy)
			}
		}
	}
	return out
}

// chainPolicies returns the Policies of route's effective client chain in
// execution order.
func chainPolicies(v *hub.Validated, route string) []*hub.Resource {
	var out []*hub.Resource
	for _, name := range clientPolicies(v.Chains[route]) {
		if r, ok := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: name}); ok {
			out = append(out, r)
		}
	}
	return out
}

// legPolicies returns the Policies of leg in execution order, Phase by
// Phase, each once.
func legPolicies(leg *hub.Leg) []string {
	var out []string
	for p := phase.OnRequestHeaders; p < phase.Count; p++ {
		for _, e := range leg.Phases[p] {
			if !slices.Contains(out, e.Policy) {
				out = append(out, e.Policy)
			}
		}
	}
	return out
}

// documentOrder returns ops in the order of the OpenAPI document: by path
// bytewise, then in method order.
func documentOrder(ops []Operation) []Operation {
	out := slices.Clone(ops)
	slices.SortStableFunc(out, func(a, b Operation) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(methodRank(a.Method), methodRank(b.Method)))
	})
	return out
}

// gatewayName returns the Gateway's metadata.name, or "" without one.
func gatewayName(b *hub.Bundle) string {
	if g := b.Gateway(); g != nil {
		return g.Metadata.Name
	}
	return ""
}
