// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/validate"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/graphql"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
	"github.com/ravindu-rev/ruralz/internal/graphql/restparam"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// graphQLServing returns the serving of a graphql Route: its fixed operation, or
// what reads the operations of its clients as the Route's Decoder and runs them as
// its Forwarder, with the documents that the clients of the Node have registered.
// That is a Federated on the supergraph of the Route, or a PassThrough, which sends
// an operation on to one of its Upstreams.
func (b *build) graphQLServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	o := rt.Spec.GraphQL
	if o != nil && o.Supergraph != nil {
		return b.federatedServing(rt, res)
	}
	if len(rt.Spec.Upstreams) == 0 {
		return serving{}, nil
	}
	f, r := b.forwarderOf(rt, res)
	if r != nil {
		return serving{}, r
	}
	if o != nil && o.Operation != nil {
		return b.fixedServing(rt, res, graphql.FixedConfig{Forward: f})
	}
	p, err := graphql.NewPassThrough(graphql.Config{
		Route: rt.Metadata.Name, Forward: f, Policies: b.operationPolicies(rt), Store: b.c.documents,
		Engine: b.c.d.GraphQL, Sockets: b.c.webSockets, Limits: b.limits,
	})
	if err != nil {
		return serving{}, &refusal{res: res, path: specPath("upstreams"), err: err}
	}
	return serving{forward: p, decoder: p, upgrade: p.Sessions()}, nil
}

// hasSessions reports whether clients send the Route GraphQL operations on WebSocket
// sessions (docs/architecture/07-multi-protocol.md "Operations of a session"): it runs
// those of its clients and none of its own, and it matches the GET that opens a session.
func (b *build) hasSessions(rt *v1alpha1.Route) bool {
	if b.protocolOf(rt) != v1alpha1.UpstreamProtocolGraphQL || rt.Spec.GraphQL != nil && rt.Spec.GraphQL.Operation != nil {
		return false
	}
	return routematch.MethodMatch(rt.Spec.Match.Methods, http.MethodGet)
}

// federatedServing returns the serving of a Route with a supergraph.
func (b *build) federatedServing(rt *v1alpha1.Route, res *hub.Resource) (serving, *refusal) {
	on, err := b.supergraphOf(rt)
	if err != nil {
		return serving{}, &refusal{res: res, path: specPath("graphql", "supergraph"), err: err}
	}
	policies := b.operationPolicies(rt)
	if rt.Spec.GraphQL.Operation != nil {
		return b.fixedServing(rt, res, graphql.FixedConfig{On: on, Policies: policies})
	}
	f, err := graphql.NewFederated(graphql.FederatedConfig{On: on, Policies: policies, Store: b.c.documents})
	if err != nil {
		return serving{}, &refusal{res: res, path: specPath("graphql", "supergraph"), err: err}
	}
	return serving{forward: f, decoder: f, upgrade: f.Sessions()}, nil
}

// The faults of a Node that has a supergraph to serve and lacks what it takes.
var (
	errNoGraphQL = errors.New("compile: a graphql.supergraph needs Deps.GraphQL")
	errNoGraph   = errors.New("compile: no hook of the Pipeline has read the graphql.supergraph")
)

// supergraphOf returns the supergraph of a Route over the legs to the Upstreams of
// its subgraphs, which the snapshot closes. Routes that pin the same text share what
// the hook of the Pipeline made of it (internal/filter/builtin/checks.Pinned), and
// the plans on it.
func (b *build) supergraphOf(rt *v1alpha1.Route) (*graphql.Supergraph, error) {
	if b.c.d.GraphQL == nil {
		return nil, errNoGraphQL
	}
	v, _ := b.b.PinnedValue(hub.PinnedSupergraph, rt.Spec.GraphQL.Supergraph)
	graph, ok := v.(*planner.Graph)
	if !ok {
		return nil, errNoGraph
	}
	upstreams := make(map[string]string, len(rt.Spec.GraphQL.Subgraphs))
	for _, s := range rt.Spec.GraphQL.Subgraphs {
		upstreams[s.Name] = s.Upstream
	}
	on, err := graphql.NewSupergraph(graphql.SupergraphConfig{
		Route: rt.Metadata.Name, Engine: b.c.d.GraphQL, Graph: graph, Sockets: b.c.webSockets, Limits: b.limits,
		Upstream: func(subgraph string) (string, composition.Leg, bool) {
			name := upstreams[subgraph]
			u, ok := b.set.Upstream(name)
			if !ok {
				return "", nil, false
			}
			return name, u, true
		},
	})
	if err != nil {
		return nil, fmt.Errorf("compile: %w", err)
	}
	b.opened.graphs = append(b.opened.graphs, on)
	return on, nil
}

// fixedServing returns the serving of a Route with a fixed operation, which runs
// where c says: on an Upstream of the Route or on its supergraph. A variable whose
// expression reads request.body gates the client's body.
func (b *build) fixedServing(rt *v1alpha1.Route, res *hub.Resource, c graphql.FixedConfig) (serving, *refusal) {
	o := rt.Spec.GraphQL.Operation
	at := func(field ...string) diag.Path {
		return specPath(append([]string{"graphql", "operation"}, field...)...)
	}
	op, err := gql.ParseFixed(o.Document)
	if err != nil {
		return serving{}, &refusal{res: res, path: at("document"), err: err}
	}
	if o.Target != "" {
		if c.Target, err = jsonval.ParseDotPath(o.Target); err != nil {
			return serving{}, &refusal{res: res, path: at("target"), err: err}
		}
	}
	gate := false
	for _, name := range slices.Sorted(maps.Keys(o.Variables)) {
		prg, iss := b.builder.Compile(pipeline.RouteSite(rt, expr.PlaceOperationVariables, ""), o.Variables[name])
		if prg == nil {
			return serving{}, &refusal{res: res, path: at("variables", name), err: celError(iss)}
		}
		gate = gate || prg.Refs().RequestBody
		c.Variables = append(c.Variables, graphql.Variable{Name: name, Value: prg})
	}
	c.Route, c.Operation, c.Engine, c.Limits = rt.Metadata.Name, op, b.c.d.Composition, b.limits
	f, err := graphql.NewFixed(c)
	if err != nil {
		return serving{}, &refusal{res: res, path: at("variables"), err: err}
	}
	return serving{forward: f, gate: gate, mutates: op.Mutates()}, nil
}

// operation is what the requests of one Route hold for its fixed operation. The Filters
// that make requests for the Route share it, and the first that asks finds it.
type operation struct {
	once sync.Once
	of   *restparam.Request
	err  error
}

// operationOf is the filter.BuildEnv.Operation of every Filter.
func (b *build) operationOf(route string) (*restparam.Request, error) {
	o := b.operations[route]
	if o == nil {
		return nil, nil
	}
	o.once.Do(func() {
		rt, _ := b.b.Route(route)
		o.of, o.err = validate.Operation(b.b, b.c.reg, b.gw, rt, func(source string) (expr.Refs, error) {
			prg, iss := b.builder.Compile(pipeline.RouteSite(rt, expr.PlaceOperationVariables, ""), source)
			if prg == nil {
				return expr.Refs{}, celError(iss)
			}
			return prg.Refs(), nil
		})
	})
	return o.of, o.err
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
