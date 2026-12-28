// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// listSize is what @listSize says of the lists a field returns.
type listSize struct {
	// slicing are the arguments that give the size, nil for the usual ones.
	slicing []string
	// assumed is the size without such an argument, 0 for none.
	assumed int
	// sized are the fields of the returned object whose lists have the
	// size, each once, nil for all.
	sized []string
}

// readListSize reads the @listSize of the field f of t, if it has one.
func (r *reader) readListSize(t *typ, f *syntax.FieldDefinition) {
	if r.features.cost == nil {
		return
	}
	d := syntax.FindDirective(f.Directives, r.features.cost.directive("listSize"))
	if d == nil {
		d = syntax.FindDirective(f.Directives, "listSize")
	}
	if d == nil {
		return
	}
	names := func(argument string) []string {
		v := d.Argument(argument)
		if v == nil || v.Kind != syntax.ListValue {
			return nil
		}
		out := []string{}
		for i := range v.List {
			out = append(out, v.List[i].Text)
		}
		return out
	}
	l := &listSize{slicing: names("slicingArguments"), sized: names("sizedFields")}
	slices.Sort(l.sized)
	l.sized = slices.Compact(l.sized)
	if v := d.Argument("assumedSize"); v != nil {
		l.assumed = size(v.Text)
	}
	if t.sizes == nil {
		t.sizes = map[string]*listSize{}
	}
	t.sizes[f.Name] = l
}

// size returns the number of elements that the number text asks for, at most
// graphql.MaxCount, or 0 when it is no whole number above zero.
func size(text string) int {
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || !(n >= 1) || n != math.Trunc(n) {
		return 0
	}
	return int(min(n, graphql.MaxCount))
}

// points are what a selection set costs for one object. The lists without a
// size of their own count apart, for one element of each, since a field above
// may give their size.
type points struct {
	fixed int64
	lists int64
	// sized are those of lists whose fields a @listSize names, by the names.
	// The points of each fragment are kept, so they hold no names that a
	// client alone chooses.
	sized map[string]int64
	// selections counts the fields, spreads and inline fragments that the
	// set holds once every fragment stands where it is spread, one each
	// however long a list is.
	selections int64
}

// add adds two counts, and mul multiplies them; both stop at
// graphql.MaxCount, whose square an int64 holds.
func add(a, b int64) int64 { return min(a+b, graphql.MaxCount) }
func mul(a, b int64) int64 { return min(a*b, graphql.MaxCount) }

// size adds each points for one element of the lists of the field that a
// @listSize names.
func (p *points) size(field string, each int64) {
	if p.sized == nil {
		p.sized = map[string]int64{}
	}
	p.sized[field] = add(p.sized[field], each)
}

// add adds what a fragment that stands in the set costs.
func (p *points) add(of *points) {
	p.fixed = add(p.fixed, of.fixed)
	p.lists = add(p.lists, of.lists)
	p.selections = add(p.selections, of.selections)
	for field, each := range of.sized {
		p.size(field, each)
	}
}

// total returns the points for one object whose lists have unsized elements,
// or as many as given says for those that sized names, or for every one of
// them with a nil sized. A given of 0 says nothing.
func (p *points) total(unsized, given int, sized []string) int64 {
	if given > 0 && sized == nil {
		return add(p.fixed, mul(p.lists, int64(given)))
	}
	n := p.fixed
	rest := p.lists
	if given > 0 {
		for _, field := range sized {
			rest -= p.sized[field]
			n = add(n, mul(p.sized[field], int64(given)))
		}
	}
	return add(n, mul(rest, int64(unsized)))
}

// counter works out the points of a valid operation. It walks each fragment
// once.
type counter struct {
	c       *checker
	unsized int
	// fragments holds the points of the fragments counted before.
	fragments map[string]*points
}

// complexity returns the points of the operation that c found valid
// (docs/architecture/07-multi-protocol.md "Complexity"): one for each time a
// field is read. A field in a list is read for each element, and a list has
// the size that its arguments first, last or limit or its @listSize give, or
// unsized elements. selections counts what the operation holds once every
// fragment stands where it is spread. Neither count needs that to be done,
// and either one stops at graphql.MaxCount.
func (c *checker) complexity(unsized int) (total int, selections int64) {
	n := &counter{c: c, unsized: max(unsized, 1), fragments: map[string]*points{}}
	def := c.o.Definition
	p := n.selections(c.schema.roots[def.Type], def.Selections)
	return int(p.total(n.unsized, 0, nil)), p.selections
}

// selections returns the points of a selection set on the type called on.
func (n *counter) selections(on string, ss []syntax.Selection) *points {
	p := &points{}
	for i := range ss {
		s := &ss[i]
		p.selections = add(p.selections, 1)
		var of *points
		switch s.Kind {
		case syntax.Field:
			n.field(p, on, s)
			continue
		case syntax.Spread:
			if of = n.fragments[s.Name]; of == nil {
				f := n.c.o.Fragment(s.Name)
				of = n.selections(f.On, f.Selections)
				n.fragments[s.Name] = of
			}
		default:
			to := on
			if s.Name != "" {
				to = s.Name
			}
			of = n.selections(to, s.Selections)
		}
		p.add(of)
	}
	return p
}

// field adds the points of the field s of the type called on to p.
func (n *counter) field(p *points, on string, s *syntax.Selection) {
	p.fixed = add(p.fixed, 1)
	if len(s.Selections) == 0 {
		return
	}
	f := n.c.schema.field(on, s.Name)
	of := n.selections(f.Type.Named(), s.Selections)
	p.selections = add(p.selections, of.selections)
	given, sized := n.given(n.c.schema.types[on].sizes[s.Name], f, s)
	// The lists in a list have no size of their own.
	depth, inner := 0, int64(1)
	for e := f.Type; e.Elem != nil; e = e.Elem {
		if depth++; depth > 1 {
			inner = mul(inner, int64(n.unsized))
		}
	}
	switch {
	case depth == 0:
		p.fixed = add(p.fixed, of.total(n.unsized, given, sized))
	case given > 0:
		p.fixed = add(p.fixed, mul(mul(int64(given), inner), of.total(n.unsized, 0, nil)))
	default:
		each := mul(inner, of.total(n.unsized, 0, nil))
		p.lists = add(p.lists, each)
		if n.c.schema.sized[s.Name] {
			p.size(s.Name, each)
		}
	}
}

// given returns the size that the arguments of s or the @listSize l give the
// list the field f returns, or the lists of the object it returns, 0 for
// none. sized are the fields of the object that have it, nil for all.
func (n *counter) given(l *listSize, f *syntax.FieldDefinition, s *syntax.Selection) (given int, sized []string) {
	slicing := []string{"first", "last", "limit"}
	if l != nil {
		if l.slicing != nil {
			slicing = l.slicing
		}
		sized = l.sized
	}
	for _, name := range slicing {
		if a := argument(f.Arguments, name); a != nil {
			given = max(given, n.number(s, a))
		}
	}
	if given == 0 && l != nil {
		given = l.assumed
	}
	return given, sized
}

// number returns the size that s gives the argument a, by the value it
// writes, by a variable or by a default value, or 0 for none.
func (n *counter) number(s *syntax.Selection, a *syntax.FieldDefinition) int {
	v := a.Default
	for i := range s.Arguments {
		if s.Arguments[i].Name == a.Name {
			v = &s.Arguments[i].Value
		}
	}
	if v != nil && v.Kind == syntax.VariableValue {
		if n.c.values != nil {
			if text, ok := n.c.values.get(v.Text); ok {
				// A scalar of the graph may write its number as a string.
				return size(strings.Trim(string(text), `"`))
			}
			v = a.Default
		} else if v = n.c.variables[v.Text].def.Default; v == nil {
			v = a.Default
		}
	}
	if v == nil {
		return 0
	}
	return size(v.Text)
}
