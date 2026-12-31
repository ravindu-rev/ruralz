// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Planner plans the operations that the clients of one Route send, and has
// the ways to its subgraphs.
type Planner struct {
	engine *engine
	// legs are those of the subgraphs by their places.
	legs  []Leg
	cache *Cache
	// closed is guarded by the lock of cache.
	closed bool
}

// New returns a Planner for the operations on g, whose requests go by the legs
// of the subgraphs. The plans are kept in cache, which the Planners of one
// Graph share; with nil nothing is kept.
func New(g *Graph, legs func(*supergraph.Subgraph) Leg, cache *Cache) *Planner {
	graphs := g.engine.of.Subgraphs
	p := &Planner{engine: g.engine, legs: make([]Leg, len(graphs)), cache: cache}
	for i := range graphs {
		p.legs[i] = legs(&graphs[i])
	}
	if cache != nil {
		cache.open(p.engine)
	}
	return p
}

// Close says that no new request comes to p. Once all Planners of its Graph
// are closed the Cache forgets the plans of it. Requests that still have p go
// on.
func (p *Planner) Close() {
	if p.cache != nil {
		p.cache.close(p)
	}
}

// Call is what a request runs: a plan that it shares, and the values of its
// own. Resolve runs a query or a mutation, and Subscribe a subscription.
type Call struct {
	*Plan
	// Points is the complexity of the operation.
	Points int
	// Bytes is how many bytes the requests for one result have, without what
	// they take from the answers of others: for a subscription those that
	// every event takes anew.
	Bytes int64

	planner *Planner
	// variables are the JSON texts of the variables that have a value, and
	// introspected those of the fields __schema and __type, by their response
	// keys.
	variables, introspected map[string][]byte
}

// Plan checks the operation o of a request with the JSON object variables,
// nil for none, as supergraph.Supergraph.Prepare does, and returns how it
// runs. What it writes for the request, the requests to the subgraphs
// included, comes from b. The plan is in the Memory of the Cache, and b shares it
// with the other requests that run it until Free. What planning takes meanwhile is
// in neither: that is bounded by the workers of the Cache. Its error is a
// *graphql.Error, what one of the two memories returned, or that of ctx. A caller
// that has the limits of several Policies to hold o to takes the steps one by one,
// with Validate.
func (p *Planner) Plan(ctx context.Context, o *graphql.Operation, variables []byte, l graphql.Limits, b *graphql.Budget) (*Call, error) {
	if err := l.Check(o); err != nil {
		return nil, err
	}
	of, err := p.Validate(o, variables, b)
	if err != nil {
		return nil, err
	}
	if err := of.Check(l); err != nil {
		return nil, err
	}
	return of.Plan(ctx)
}

// Operation is an operation of one request that is valid on the supergraph, on
// its way to a Call: where several Policies have limits of their own, each holds
// it to these with Check, and Plan follows once all have. It belongs to one
// goroutine.
type Operation struct {
	planner *Planner
	of      *graphql.Operation
	valid   *supergraph.Valid
	budget  *graphql.Budget
}

// Validate is the part of Plan that knows no limits: it checks the operation o
// of a request, and the JSON object variables, nil for none, by the schema that
// clients see. It keeps nothing of variables. The Operation takes what it writes
// from b, and has it until the caller frees b. The error is that of Plan.
func (p *Planner) Validate(o *graphql.Operation, variables []byte, b *graphql.Budget) (*Operation, error) {
	valid, err := p.engine.of.Validate(o, variables, b)
	if err != nil {
		return nil, err
	}
	return &Operation{planner: p, of: o, valid: valid, budget: b}, nil
}

// Check refuses the operation when it costs more points than l allows. The other
// limits need no supergraph (graphql.Limits.Check). Its error is a
// *graphql.Error, or what the Memory of the budget returned.
func (o *Operation) Check(l graphql.Limits) error { return o.valid.Check(l) }

// Plan returns how the operation runs, whose Points are those that Check counted
// last. It is the last call, whatever comes of it. Its error is that of Planner.Plan.
func (o *Operation) Plan(ctx context.Context) (*Call, error) {
	p, b, of, valid := o.planner, o.budget, o.of, o.valid
	// The checks are over, and what they know of the operation goes once it has its plan.
	o.of, o.valid = nil, nil
	prepared, err := valid.Prepare()
	if err != nil {
		return nil, err
	}
	out, err := p.engine.planned(ctx, of, prepared, p.cache)
	prepared.Drop()
	if err != nil {
		return nil, err
	}
	made := out.plan
	opens, each := made.bytes(prepared.Variables)
	if err := b.Take(opens + each); err != nil {
		return nil, err
	}
	if err := p.hold(out, b); err != nil {
		return nil, err
	}
	keeps := jsonval.AllocSize(opens, false) - opens
	if n := int64(len(prepared.Introspected)); n > 0 {
		member := jsonval.SizeOf[string]() + jsonval.SizeOf[[]byte]()
		keeps += jsonval.MapSizeOf(n, member) + jsonval.MapSpare(n, member)
	}
	if err := b.Reserve(keeps); err != nil {
		return nil, err
	}
	c := &Call{Plan: made, Points: prepared.Points, Bytes: each, planner: p, variables: prepared.Variables}
	if len(prepared.Introspected) > 0 {
		c.introspected = make(map[string][]byte, len(prepared.Introspected))
		for _, f := range prepared.Introspected {
			c.introspected[f.Key] = f.Value
		}
	}
	return c, nil
}

// hold has b hold the plan of out: with the other requests that run it, or alone where
// no Cache has it for others.
func (p *Planner) hold(out *outcome, b *graphql.Budget) error {
	if p.cache == nil {
		return b.Reserve(out.size())
	}
	return b.Share(&out.usage)
}
