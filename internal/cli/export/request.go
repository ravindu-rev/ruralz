// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package export

import (
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// In is where a request has a parameter, as OpenAPI names the place.
type In string

// The places of a Parameter.
const (
	InPath   In = "path"
	InQuery  In = "query"
	InHeader In = "header"
)

// Parameter is a parameter of an operation.
type Parameter struct {
	Name string
	In   In
	// Required is set when no request goes without it, as for each in the path.
	Required bool
	// Schema is the JSON Schema of its value. Read it, never change it: operations of one
	// Route share it.
	Schema *tree.Node
}

// request is what the requests of one Route hold.
type request struct {
	// fixed is what the variables of its fixed GraphQL operation read, nil for a Route
	// without one.
	fixed *restparam.Request
	// body is the JSON Schema of the body, nil for none, and optional is set when the
	// Route answers a request without a body too.
	body     *tree.Node
	optional bool
}

// requestOf returns what the requests of the Route rt hold, whose name is name. The body
// schema that a Policy of the Route has goes before what the expressions tell of the body.
// The error is that of a fixed operation that does not compile, which no validated Bundle
// has.
func requestOf(v *hub.Validated, name string, rt *v1alpha1.Route, cel expr.Compiler) (request, error) {
	r := request{body: bodySchema(v, name)}
	o := fixedOperation(rt)
	if o == nil {
		return r, nil
	}
	var policies []*hub.Resource
	for _, p := range clientPolicies(v.Chains[name]) {
		if res, ok := v.Bundle.Get(hub.ID{Kind: v1alpha1.KindPolicy, Name: p}); ok {
			policies = append(policies, res)
		}
	}
	of, err := restparam.Of(o, policies, func(source string) (expr.Refs, error) {
		return cel.References(expr.Site{Place: expr.PlaceOperationVariables}, source)
	})
	if err != nil {
		return request{}, fmt.Errorf("its GraphQL operation does not compile: %w", err)
	}
	if r.fixed = of; r.body == nil && of.Body != nil {
		r.body, r.optional = of.Body.Schema, !of.Body.Needed
	}
	return r, nil
}

// fixedOperation returns the fixed GraphQL operation of rt, nil for a Route without one.
func fixedOperation(rt *v1alpha1.Route) *v1alpha1.GraphQLOperation {
	if rt.Spec.GraphQL == nil {
		return nil
	}
	return rt.Spec.GraphQL.Operation
}

// parameters returns the parameters of the operations on path, whose captures are in the
// places of those of own, the path of the Route itself: the captures in order, then the
// parameters of the query and the header fields that a fixed operation reads, by name.
func (r request) parameters(path, own string) []Parameter {
	var out []Parameter
	names := captures(own)
	for i, name := range captures(path) {
		p := Parameter{Name: name, In: InPath, Required: true, Schema: mapping(member("type", str("string")))}
		if r.fixed != nil {
			if at := slices.IndexFunc(r.fixed.Path, func(p restparam.Parameter) bool { return p.Name == names[i] }); at >= 0 {
				p.Schema = r.fixed.Path[at].Schema
			}
		}
		out = append(out, p)
	}
	if r.fixed == nil {
		return out
	}
	for _, p := range r.fixed.Query {
		out = append(out, Parameter{Name: p.Name, In: InQuery, Required: p.Needed, Schema: p.Schema})
	}
	for _, p := range r.fixed.Header {
		if describes(p.Name) {
			out = append(out, Parameter{Name: p.Name, In: InHeader, Required: p.Needed, Schema: p.Schema})
		}
	}
	return out
}

// describes reports whether an operation has a parameter for the header field name, which is
// in lower case. OpenAPI says the media types and the credentials of a request elsewhere,
// and ignores a parameter with the name of one of their fields
// (https://spec.openapis.org/oas/v3.1.0.html#parameter-object). An expression finds nothing
// under host, and no request has a field whose name is no token.
func describes(name string) bool {
	switch name {
	case "accept", "authorization", "content-type", "host":
		return false
	default:
		return isToken(name)
	}
}

// hasContent reports whether HTTP gives the content of a request with a method a meaning
// (RFC 9110 section 9.3).
func hasContent(method string) bool {
	switch method {
	case "PATCH", "POST", "PUT":
		return true
	default:
		return false
	}
}
