// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// Graph is a supergraph that operations can be planned on. It depends on the
// text alone, so one serves the checks of a Bundle and all Routes that pin the
// text.
type Graph struct{ engine *engine }

var _ graphql.Federation = (*Graph)(nil)

// Open reads sdl, the text of a supergraph. Each finding has supergraph.Code
// and its place in the text, and with one there is no Graph.
func Open(sdl []byte) (*Graph, []graphql.Finding) {
	s, findings := supergraph.Read(string(sdl))
	if s == nil {
		return nil, findings
	}
	return configured(s)
}

// configured returns the Graph of s, or what of it the engine does not take,
// each finding with the place of a subgraph.
func configured(s *supergraph.Supergraph) (*Graph, []graphql.Finding) {
	e, findings := configure(s)
	if len(findings) > 0 {
		return nil, findings
	}
	return &Graph{engine: e}, nil
}

// Supergraph returns what the text says.
func (g *Graph) Supergraph() *supergraph.Supergraph { return g.engine.of }

// Mapping returns a finding with supergraph.Code for each subgraph that is not
// among mapped, the keys of graphql.subgraphs, and for each of these that names
// no subgraph. It has the name in Finding.Subgraph.
func (g *Graph) Mapping(mapped []string) []graphql.Finding { return g.engine.of.Check(mapped) }

// Check returns nil when some request can run the operation o, a document of
// the Bundle, under the limits l and with most bytes of memory, and otherwise
// why none can: a *graphql.Error, or the error of ctx. The memory is
// graphql.BudgetBytes of the Gateway's limits.maxRequestBodyBytes.
func (g *Graph) Check(ctx context.Context, o *graphql.Operation, l graphql.Limits, most int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	prepared, err := g.engine.of.PrepareAny(o, l, graphql.NewBudget(most, nil))
	if err != nil {
		return err
	}
	_, err = g.engine.planned(ctx, o, prepared, nil)
	return err
}

// planned returns the plan for prepared, which is what the operation o of a
// request or of a Bundle comes to: that of the cache if there is one. Its error
// is a *graphql.Error for an operation without a plan, or that of ctx.
func (e *engine) planned(ctx context.Context, o *graphql.Operation, prepared *supergraph.Prepared, cache *Cache) (*Plan, error) {
	work := func() (*outcome, error) {
		made, err := e.plan(ctx, prepared, &meter{over: ctx.Done()})
		if no := (*refused)(nil); errors.As(err, &no) {
			return &outcome{refused: no}, nil
		} else if err != nil {
			return nil, err
		}
		return &outcome{plan: made}, nil
	}
	var out *outcome
	var err error
	if cache == nil {
		out, err = work()
	} else {
		out, err = cache.get(ctx, key{e, prepared.PlanKey()}, work)
	}
	if err != nil {
		return nil, err
	}
	if no := out.refused; no != nil {
		// Two documents that share a plan differ in where the operation is.
		return nil, &graphql.Error{
			Code: graphql.CodeRefused, Message: no.message, Cause: no.cause,
			Position: syntax.PositionOf(o.Document.Source, o.Definition.Offset),
		}
	}
	return out.plan, nil
}
