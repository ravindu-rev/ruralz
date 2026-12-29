// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package restparam tells what the requests of a Route with a fixed GraphQL operation hold
// for it (docs/architecture/07-multi-protocol.md "Fixed operations"): the parameters, the
// header fields and the members of the body that the expressions of its variables read. A
// tool on the Route has its arguments from here, and an export of the Bundle its
// parameters.
package restparam

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Request is what the requests of a Route hold for its operation. It is only read once it
// is made.
type Request struct {
	// Mutation is set for a mutation. A query has no effect.
	Mutation bool
	// Path, Query and Header are the parameters that an expression names, in the order of
	// their names. A header field has its name in lower case.
	Path, Query, Header []Parameter
	// OpenQuery is the first variable whose expression takes the query as a whole, or
	// computes the name of a parameter: Query may lack some then. It is "" for none.
	OpenQuery string
	// Body is what the expressions read of the body, nil for nothing.
	Body *Body
	// Plugin is the first Policy of type plugin that runs before the expressions, "" for
	// none. It may write anything that they read.
	Plugin string
}

// Parameter is a parameter of the path or the query, or a header field.
type Parameter struct {
	Name string
	// Needed is set when the operation does not run without it.
	Needed bool
	// Schema is the JSON Schema of its value.
	Schema *tree.Node
}

// Body is the body of a request.
type Body struct {
	// Needed is set when the operation does not run without a body.
	Needed bool
	// Schema is the JSON Schema of the body, as far as the expressions tell: it has a
	// property for each member that they name.
	Schema *tree.Node
	// Open is the first variable whose expression takes the body as a whole, or computes
	// the name of a member of it: Schema may lack some then. It is "" for none.
	Open string
	// Rewrites is the first Policy that writes the body before the expressions read it,
	// "" for none. What the client sends is not known then, and Schema takes any JSON.
	Rewrites string
}

// Of returns what the requests of a Route hold whose graphql.operation is o. policies are
// the Policies that a request passes before the expressions of the variables read it, and
// references returns what such an expression reads (expr.Compiler.References).
//
//   - A parameter is text. One whose text an expression converts has the type that it is
//     converted to: int, uint, double or bool.
//   - A member of the body that is the value of a variable as it is has the type of the
//     variable, where GraphQL itself defines that. Nothing is said of the type of any
//     other member.
//   - What an expression always reads is needed, and what only a branch of it reads, or a
//     has or an in asks for, is not.
//   - A parameter or a header field that one of the policies writes or removes is not the
//     client's to give.
//
// The error is that of the document or of an expression, which validation refuses.
func Of(o *v1alpha1.GraphQLOperation, policies []*hub.Resource, references func(source string) (expr.Refs, error)) (*Request, error) {
	f, err := graphql.ParseFixed(o.Document)
	if err != nil {
		return nil, fmt.Errorf("restparam: %w", err)
	}
	operation := f.Operation().Definition
	r := &Request{Mutation: operation.Type == syntax.Mutation}
	texts, body := map[expr.Part]parameters{}, member{}
	reads := false
	for _, name := range slices.Sorted(maps.Keys(o.Variables)) {
		refs, err := references(o.Variables[name])
		if err != nil {
			return nil, fmt.Errorf("restparam: variable %s: %w", name, err)
		}
		of := typeOf(operation, name)
		for i := range refs.Reads {
			switch read := &refs.Reads[i]; {
			case read.Part == expr.PartBody:
				reads = true
				body.add(read, of)
				if r.Body == nil {
					r.Body = new(Body)
				}
				if whole(read) && r.Body.Open == "" {
					r.Body.Open = name
				}
			case len(read.Names) > 0:
				p := texts[read.Part]
				if p == nil {
					p = parameters{}
					texts[read.Part] = p
				}
				p.add(read)
			case read.Part == expr.PartQuery && whole(read) && r.OpenQuery == "":
				r.OpenQuery = name
			default:
			}
		}
	}
	w := writes(policies)
	r.Plugin = w.plugin
	r.Path = texts[expr.PartPath].list(nil)
	r.Query = texts[expr.PartQuery].list(w.query)
	r.Header = texts[expr.PartHeaders].list(w.header)
	if reads {
		r.Body.Rewrites, r.Body.Schema = w.body, object()
		if w.body == "" {
			r.Body.Needed, r.Body.Schema = body.needed, body.schema(maxDepth)
		}
	}
	return r, nil
}

// whole reports whether an expression takes all of a part, or looks for a name in it that
// it computes.
func whole(r *expr.Read) bool {
	return len(r.Names) == 0 && r.TakesValue() && r.As != expr.AsContainer
}

// typeOf returns the type of a variable of the operation, nil for one that it does not
// declare, which validation refuses.
func typeOf(o *syntax.Operation, variable string) *syntax.Type {
	for i := range o.Variables {
		if v := &o.Variables[i]; v.Name == variable {
			return v.Type
		}
	}
	return nil
}

// parameters are the parameters of one part by their names, each with what its reads say.
type parameters map[string]*parameter

type parameter struct {
	claims []claim
	needed bool
}

// add adds a read of one parameter.
func (p parameters) add(r *expr.Read) {
	name := r.Names[0]
	if r.Part == expr.PartHeaders {
		name = strings.ToLower(name)
	}
	one := p[name]
	if one == nil {
		one = new(parameter)
		p[name] = one
	}
	one.needed = one.needed || r.Always
	if r.TakesValue() {
		key, schema := converted(r.As)
		one.claims = append(one.claims, claim{key: key, schema: schema, always: r.Always})
	}
}

// list returns the parameters by name, without those that written has as gone for good.
func (p parameters) list(written map[string]bool) []Parameter {
	var out []Parameter
	for _, name := range slices.Sorted(maps.Keys(p)) {
		gone, touched := written[name]
		if gone {
			continue
		}
		schema := agreed(p[name].claims)
		if schema == nil {
			schema = typed("string")
		}
		out = append(out, Parameter{Name: name, Needed: p[name].needed && !touched, Schema: schema})
	}
	return out
}

// converted returns what a conversion says of the text that it reads.
func converted(as expr.ReadAs) (key string, schema *tree.Node) {
	switch as {
	case expr.AsInt:
		return "int", typed("integer")
	case expr.AsUint:
		return "uint", object(field("minimum", number("0")), field("type", text("integer")))
	case expr.AsDouble:
		return "double", typed("number")
	case expr.AsBool:
		return "bool", typed("boolean")
	default:
		return "", nil
	}
}

// claim is what one read of a value says of its type.
type claim struct {
	// key names what it says, "" for nothing: two claims with the same key say the same.
	key    string
	schema *tree.Node
	// always is set for a read of every run.
	always bool
}

// agreed returns the type that the reads of a value give it, nil where they do not say one:
// a value has to be what every run needs, and else what all of the reads take it for.
func agreed(claims []claim) *tree.Node {
	if sure := slices.DeleteFunc(slices.Clone(claims), func(c claim) bool { return !c.always || c.key == "" }); len(sure) > 0 {
		claims = sure
	}
	if len(claims) == 0 || slices.ContainsFunc(claims, func(c claim) bool { return c.key != claims[0].key }) {
		return nil
	}
	return claims[0].schema
}
