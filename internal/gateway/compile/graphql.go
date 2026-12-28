// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// graphQLServing returns the serving of a Route to graphql Upstreams: its fixed
// operation, or a PassThrough, which reads the operations of its clients as the
// Route's Decoder and sends them on as its Forwarder, with the documents that the
// clients of the Node have registered. A Route with a supergraph serves nothing.
func (b *build) graphQLServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	if len(rt.Spec.Upstreams) == 0 {
		return serving{}, nil
	}
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	if o := rt.Spec.GraphQL; o != nil && o.Operation != nil {
		return b.fixedServing(rt, res, o.Operation, f)
	}
	p, err := graphql.NewPassThrough(graphql.Config{Forward: f, Policies: b.operationPolicies(rt), Store: b.c.documents})
	if err != nil {
		return serving{}, &refusal{res: res, path: specPath("upstreams"), err: err}
	}
	return serving{forward: p, decoder: p}, nil
}

// fixedServing returns the serving of a Route with the fixed operation o, whose
// requests f sends to one of the Route's Upstreams. A variable whose expression
// reads request.body gates the client's body.
func (b *build) fixedServing(rt *v1alpha1.Route, res *hub.Resource, o *v1alpha1.GraphQLOperation, f graphql.Sender) (serving, *refusal) {
	at := func(field ...string) diag.Path {
		return specPath(append([]string{"graphql", "operation"}, field...)...)
	}
	op, err := gql.ParseFixed(o.Document)
	if err != nil {
		return serving{}, &refusal{res: res, path: at("document"), err: err}
	}
	var target jsonval.DotPath
	if o.Target != "" {
		if target, err = jsonval.ParseDotPath(o.Target); err != nil {
			return serving{}, &refusal{res: res, path: at("target"), err: err}
		}
	}
	gate := false
	variables := make([]graphql.Variable, 0, len(o.Variables))
	for _, name := range slices.Sorted(maps.Keys(o.Variables)) {
		prg, iss := b.builder.Compile(pipeline.RouteSite(rt, expr.PlaceOperationVariables, ""), o.Variables[name])
		if prg == nil {
			return serving{}, &refusal{res: res, path: at("variables", name), err: celError(iss)}
		}
		gate = gate || prg.Refs().RequestBody
		variables = append(variables, graphql.Variable{Name: name, Value: prg})
	}
	c, err := graphql.NewFixed(graphql.FixedConfig{
		Route: rt.Metadata.Name, Operation: op, Variables: variables, Target: target,
		Forward: f, Engine: b.c.d.Composition, Limits: b.limits,
	})
	if err != nil {
		return serving{}, &refusal{res: res, path: at("variables"), err: err}
	}
	return serving{forward: c, gate: gate}, nil
}

// operationPolicies returns the validation.graphql Policies of the effective
// chain of a Route, in the order in which they run.
func (b *build) operationPolicies(rt *v1alpha1.Route) []*snapshot.Policy {
	ch := b.v.Chains[rt.Metadata.Name]
	if ch == nil {
		return nil
	}
	var out []*snapshot.Policy
	for _, e := range ch.Client[phase.OnRequestBody] {
		if e.Type == v1alpha1.PolicyTypeValidationGraphQL {
			out = append(out, b.policyOf(e, len(out)))
		}
	}
	return out
}

// matchDocuments returns where the Node finds the document of a request that names
// it by its hash alone, while the Route of the request is not known
// (snapshot.Snapshot.Documents): among what the clients of the Node have
// registered, and in each map of trusted documents that a Route has. Without a
// Route that matches by the operation nobody asks, and it is nil.
func (b *build) matchDocuments() gql.Documents {
	if !slices.ContainsFunc(b.b.Routes(), func(rt *v1alpha1.Route) bool { return rt.Spec.Match.GraphQL != nil }) {
		return nil
	}
	docs := gql.AnyOf{b.c.documents}
	seen := map[*gql.Trusted]bool{nil: true}
	for _, a := range b.atts {
		f, ok := a.filter.(graphql.Ruled)
		if !ok {
			continue
		}
		if trusted := f.Rules().Trusted; !seen[trusted] {
			seen[trusted] = true
			docs = append(docs, trusted)
		}
	}
	return docs
}
