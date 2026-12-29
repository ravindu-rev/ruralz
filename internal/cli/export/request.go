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

// request is what the requests of operations hold that differ in the HTTP method alone.
type request struct {
	// path has the schema of each capture of the path, from left to right, and others are
	// the parameters of the query, then the header fields, each group by name.
	path   []*tree.Node
	others []Parameter
	// body is the JSON Schema of the body, nil for none, anyBody is set for a body of any
	// content, and optional where the Route answers a request without a body too.
	body              *tree.Node
	anyBody, optional bool
	// description says what the schemas do not, or is "".
	description string
	// bytes is about how many bytes the schemas have, for the calls of gRPC methods.
	bytes int
}

// operation returns the operation of a Route for an HTTP method on path, whose captures
// have the names of the document.
func (r *request) operation(route, method, path string) Operation {
	op := Operation{Route: route, Method: method, Path: path, Description: r.description}
	for i, name := range captures(path) {
		op.Params = append(op.Params, Parameter{Name: name, In: InPath, Required: true, Schema: r.path[i]})
	}
	op.Params = append(op.Params, r.others...)
	if !r.optional || hasContent(method) {
		op.Body, op.AnyBody, op.BodyOptional = r.body, r.anyBody, r.optional
	}
	return op
}

// requestOf returns what the requests of the Route rt hold, whose name is name and whose
// path is own. The body schema that a Policy of the Route has goes before what the
// expressions of a fixed GraphQL operation tell of the body. The error is that of one that
// does not compile, which no validated Bundle has.
func requestOf(v *hub.Validated, name, own string, rt *v1alpha1.Route, cel expr.Compiler) (*request, error) {
	r := &request{body: bodySchema(v, name)}
	for range captures(own) {
		r.path = append(r.path, mapping(member("type", str("string"))))
	}
	o := fixedOperation(rt)
	if o == nil {
		return r, nil
	}
	of, err := restparam.Of(o, chainPolicies(v, name), func(source string) (expr.Refs, error) {
		return cel.References(expr.Site{Place: expr.PlaceOperationVariables}, source)
	})
	if err != nil {
		return nil, fmt.Errorf("its GraphQL operation does not compile: %w", err)
	}
	for i, capture := range captures(own) {
		if at := slices.IndexFunc(of.Path, func(p restparam.Parameter) bool { return p.Name == capture }); at >= 0 {
			r.path[i] = of.Path[at].Schema
		}
	}
	for _, p := range of.Query {
		r.others = append(r.others, Parameter{Name: p.Name, In: InQuery, Required: p.Needed, Schema: p.Schema})
	}
	for _, p := range of.Header {
		if describes(p.Name) {
			r.others = append(r.others, Parameter{Name: p.Name, In: InHeader, Required: p.Needed, Schema: p.Schema})
		}
	}
	if r.body == nil && of.Body != nil {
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
