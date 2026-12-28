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
// included, comes from b, and so does the memory of the plan. The memory that
// planning takes meanwhile does not: that is bounded by the workers of the Cache.
// Its error is a *graphql.Error, what the Memory of b returned, or that of ctx.
func (p *Planner) Plan(ctx context.Context, o *graphql.Operation, variables []byte, l graphql.Limits, b *graphql.Budget) (*Call, error) {
	prepared, err := p.engine.of.Prepare(o, variables, l, b)
	if err != nil {
		return nil, err
	}
	made, err := p.engine.planned(ctx, o, prepared, p.cache)
	prepared.Drop()
	if err != nil {
		return nil, err
	}
	opens, each := made.bytes(prepared.Variables)
	if err := b.Take(opens + each); err != nil {
		return nil, err
	}
	// Others may share the plan, but the Cache can let go of it while this request
	// goes on.
	keeps := made.size + jsonval.AllocSize(opens, false) - opens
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
