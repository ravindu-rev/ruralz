// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package validate

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Supergraph returns the supergraph that the graphql object g of a Route of b
// pins, the value that the hook of hub.PinnedSupergraph gave, or nil for a
// Route without one and while its content is not at hand
// (hub.Bundle.PinnedValue). A hook that gives a value which is no
// graphql.Federation leaves the content as one without a hook does: held
// against its pin, no more.
func Supergraph(b *hub.Bundle, g *v1alpha1.RouteGraphQL) graphql.Federation {
	if g == nil {
		return nil
	}
	v, _ := b.PinnedValue(hub.PinnedSupergraph, g.Supergraph)
	s, _ := v.(graphql.Federation)
	return s
}

// subgraphs checks the entries of g.subgraphs, at at, beside the supergraph
// of g, RZ-CFG-062: one for each of its subgraphs and no other once its
// content is at hand, and at least one before.
func (u *unit) subgraphs(at diag.Path, g *v1alpha1.RouteGraphQL) {
	s := Supergraph(u.ix.bundle, g)
	if s == nil {
		if len(g.Subgraphs) == 0 {
			u.report(CodeSupergraph, at, "graphql.supergraph has no subgraphs entry that maps a subgraph to its Upstream", "", nil)
		}
		return
	}
	names := make([]string, len(g.Subgraphs))
	for i := range g.Subgraphs {
		u.w.charge(1)
		names[i] = g.Subgraphs[i].Name
	}
	for _, f := range s.Mapping(names) {
		p := at
		if slices.Contains(names, f.Subgraph) {
			p = at.Append(diag.Keyed("name", f.Subgraph))
		}
		u.report(f.Code, p, f.Message, f.Hint, nil)
	}
}
