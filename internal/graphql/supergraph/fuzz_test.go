// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// expand returns ss with each fragment of o in the places that spread it, or
// false where that takes more than most selections.
func expand(o *graphql.Operation, ss []syntax.Selection, most *int) ([]syntax.Selection, bool) {
	out := make([]syntax.Selection, len(ss))
	for i, s := range ss {
		if *most--; *most < 0 {
			return nil, false
		}
		if s.Kind == syntax.Spread {
			f := o.Fragment(s.Name)
			s = syntax.Selection{Kind: syntax.Inline, Name: f.On, Directives: s.Directives, Selections: f.Selections}
		}
		var ok bool
		if s.Selections, ok = expand(o, s.Selections, most); !ok {
			return nil, false
		}
		out[i] = s
	}
	return out, true
}

// FuzzComplexity: the points of an operation, which are worked out without
// expanding it, are those of the operation with every fragment in its places,
// so maxComplexity holds after fragment expansion; it lets through what costs
// just as much and nothing that costs more.
func FuzzComplexity(f *testing.F) {
	for _, document := range []string{
		`{ one { ...F ...F } } fragment F on Item { all { id } }`,
		`{ items(first: 4) { ...F } } fragment F on Items { edges { cursor } ...G } fragment G on Items { nodes { id } }`,
		`query ($n: Int = 5) { first(first: $n) { ...F } } fragment F on Item { first(first: $n) { id name } }`,
		`{ page(take: 3) { ...F edges { cursor } } } fragment F on Items { nodes { id } edges { item { id } } }`,
		`{ grid(first: 3) { ...F } sliced(take: 3) { ...F } } fragment F on Item { all { one { id } } }`,
		`{ node { id ... on Item { name ...F } } } fragment F on Node { id }`,
		`{ __schema { types { ...F } } } fragment F on __Type { name fields { name } }`,
	} {
		f.Add(document)
	}
	f.Fuzz(func(t *testing.T, document string) {
		s, l := sizes(t), limits()
		l.MaxDepth, l.MaxAliases, l.MaxComplexity = graphql.MaxCount, graphql.MaxCount, graphql.MaxCount
		o, err := (&graphql.Request{Query: document}).Operation()
		if err != nil {
			return
		}
		p, err := s.PrepareAny(o, l, budget())
		if err != nil {
			return
		}
		most := 2_000
		op := *o.Definition
		var ok bool
		if op.Selections, ok = expand(o, op.Selections, &most); !ok {
			return
		}
		text := string(syntax.AppendOperation(nil, &op, nil))
		all, err := s.PrepareAny(mustOperation(t, text), l, budget())
		if err != nil || all.Points != p.Points || all.Text != p.Text {
			t.Fatalf("PrepareAny(%q) has %d points for %q, and with its fragments in their places %+v, %v", document, p.Points, p.Text, all, err)
		}
		l.MaxComplexity = p.Points
		if _, err := s.PrepareAny(o, l, budget()); err != nil {
			t.Fatalf("PrepareAny(%q) = %v at its own %d points, want none", document, err, p.Points)
		}
		if l.MaxComplexity--; p.Points > 0 {
			if _, err := s.PrepareAny(o, l, budget()); err == nil {
				t.Fatalf("PrepareAny(%q) passes a limit of one point less than its %d", document, p.Points)
			}
		}
	})
}
