// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"cmp"
	"slices"
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
)

// comparisons returns the functions of the built-ins that compare values. How far they go
// into two values depends on where these differ, so they count as they go.
func comparisons() map[string]own {
	order := func(is func(c int) bool) own {
		return func(b *budget, ops []*ast.Term) *ast.Term {
			return ast.InternedTerm(is(b.compare(ops[0].Value, ops[1].Value)))
		}
	}
	return map[string]own{
		"equal": func(b *budget, ops []*ast.Term) *ast.Term { return ast.InternedTerm(b.equal(ops[0], ops[1])) },
		"neq":   func(b *budget, ops []*ast.Term) *ast.Term { return ast.InternedTerm(!b.equal(ops[0], ops[1])) },
		"lt":    order(func(c int) bool { return c < 0 }),
		"lte":   order(func(c int) bool { return c <= 0 }),
		"gt":    order(func(c int) bool { return c > 0 }),
		"gte":   order(func(c int) bool { return c >= 0 }),

		"internal.member_2": member,
		"internal.member_3": memberAt,

		"sort": sorted,
		"max": func(b *budget, ops []*ast.Term) *ast.Term {
			return b.extreme(ops[0].Value, func(best, t *ast.Term) bool { return b.compare(best.Value, t.Value) <= 0 })
		},
		"min": func(b *budget, ops []*ast.Term) *ast.Term {
			return b.extreme(ops[0].Value, func(best, t *ast.Term) bool { return b.compare(best.Value, t.Value) >= 0 })
		},

		"object.subset": func(b *budget, ops []*ast.Term) *ast.Term {
			if in, ok := b.subset(ops[0].Value, ops[1].Value); ok {
				return ast.InternedTerm(in)
			}
			return nil
		},
	}
}

// compare orders x and y as ast.Compare does. When the budget ends it returns 0.
func (b *budget) compare(x, y ast.Value) int {
	switch x := x.(type) {
	case ast.String:
		if y, ok := y.(ast.String); ok {
			if !b.spend(copySteps(min(len(x), len(y)))) {
				return 0
			}
			return strings.Compare(string(x), string(y))
		}
	case ast.Number:
		if y, ok := y.(ast.Number); ok {
			if x == y {
				b.spend(copySteps(len(x)))
				return 0
			}
			if !b.spend(number(x) + number(y)) {
				return 0
			}
			return ast.NumberCompare(x, y)
		}
	case *ast.Array:
		if y, ok := y.(*ast.Array); ok {
			if x == y {
				return 0
			}
			for i := range min(x.Len(), y.Len()) {
				if c := b.compareTerms(x.Elem(i), y.Elem(i)); c != 0 {
					return c
				}
			}
			return cmp.Compare(x.Len(), y.Len())
		}
	case ast.Object:
		if y, ok := y.(ast.Object); ok {
			return b.objects(x, y)
		}
	case ast.Set:
		if y, ok := y.(ast.Set); ok {
			if x == y || !b.order(x) || !b.order(y) {
				return 0
			}
			return slices.CompareFunc(x.Slice(), y.Slice(), b.compareTerms)
		}
	}
	b.spend(1)
	return ast.Compare(x, y) // null, two booleans, or two types.
}

// compareTerms is compare for terms.
func (b *budget) compareTerms(x, y *ast.Term) int {
	if !b.spend(1) || x == y {
		return 0
	}
	return b.compare(x.Value, y.Value)
}

// objects is compare for objects, which differ at the first member of their orders with
// another name or another value.
func (b *budget) objects(x, y ast.Object) int {
	if x == y || !b.order(x) || !b.order(y) {
		return 0
	}
	names, c := y.KeysIterator(), 0
	x.Until(func(name, value *ast.Term) bool {
		other, ok := names.Next()
		if !ok || !b.spend(2) {
			return true
		}
		if c = b.compareTerms(name, other); c == 0 {
			c = b.compareTerms(value, y.Get(other))
		}
		return c != 0
	})
	if c != 0 {
		return c
	}
	return cmp.Compare(x.Len(), y.Len())
}

// equal reports whether x and y are equal, as Term.Equal does.
func (b *budget) equal(x, y *ast.Term) bool {
	if n := length(x.Value); n >= 0 && n != length(y.Value) {
		b.spend(1)
		return false
	}
	return b.compareTerms(x, y) == 0
}

// length returns the length of an array, an object or a set, and -1 for any other value.
func length(v ast.Value) int {
	switch v := v.(type) {
	case *ast.Array:
		return v.Len()
	case ast.Object:
		return v.Len()
	case ast.Set:
		return v.Len()
	default:
		return -1
	}
}

// has reports whether s holds t.
func (b *budget) has(s ast.Set, t *ast.Term) bool {
	// Whether t is there ends with a comparison of t with an equal element.
	if length(t.Value) >= 0 {
		b.deep(t.Value)
	}
	return b.spend(findSteps+hashSteps(t.Value)) && s.Contains(t)
}

// member is x in xs.
func member(b *budget, ops []*ast.Term) *ast.Term {
	in := false
	if s, ok := ops[1].Value.(ast.Set); ok {
		in = b.has(s, ops[0])
	} else {
		b.each(ops[1].Value, func(t *ast.Term) bool {
			in = b.equal(ops[0], t)
			return !in
		})
	}
	return ast.InternedTerm(in)
}

// memberAt is k, x in xs.
func memberAt(b *budget, ops []*ast.Term) *ast.Term {
	var at *ast.Term
	switch xs := ops[2].Value.(type) {
	case ast.Set:
		return ast.InternedTerm(b.has(xs, ops[0]) && b.equal(ops[0], ops[1]))
	case *ast.Array:
		at = xs.Get(ops[0])
	case ast.Object:
		at = b.get(xs, ops[0])
	}
	return ast.InternedTerm(at != nil && b.equal(ops[1], at))
}

// get returns the value of the member name of o, or nil.
func (b *budget) get(o ast.Object, name *ast.Term) *ast.Term {
	if length(name.Value) >= 0 {
		b.deep(name.Value)
	}
	if !b.spend(findSteps + hashSteps(name.Value)) {
		return nil
	}
	return o.Get(name)
}

// sorted is sort.
func sorted(b *budget, ops []*ast.Term) *ast.Term {
	switch v := ops[0].Value.(type) {
	case *ast.Array:
		if !b.elements(v) {
			return nil
		}
		out := make([]*ast.Term, 0, v.Len())
		v.Foreach(func(t *ast.Term) { out = append(out, t) })
		slices.SortFunc(out, b.compareTerms) // The same as Array.Sorted, whose order of equal numbers depends on how it sorts.
		return ast.ArrayTerm(out...)
	case ast.Set:
		if b.elements(v) {
			return ast.ArrayTerm(slices.Clone(v.Slice())...)
		}
	}
	return nil
}

// extreme returns the element of an array or a set that wins last against the best one
// before it.
func (b *budget) extreme(v ast.Value, wins func(best, t *ast.Term) bool) *ast.Term {
	if _, ok := v.(ast.Object); ok {
		return nil
	}
	var best *ast.Term
	b.each(v, func(t *ast.Term) bool {
		if best == nil || wins(best, t) {
			best = t
		}
		return true
	})
	return best
}

// subset is object.subset: whether sub is a part of super, and whether these are two
// values that it can tell this of.
func (b *budget) subset(super, sub ast.Value) (in, ok bool) {
	switch super := super.(type) {
	case ast.Object:
		if sub, ok := sub.(ast.Object); ok {
			return b.objectSubset(super, sub), true
		}
	case ast.Set:
		if sub, ok := sub.(ast.Set); ok {
			return b.each(sub, func(t *ast.Term) bool { return b.has(super, t) }), true
		}
	case *ast.Array:
		switch sub := sub.(type) {
		case *ast.Array:
			return b.arraySubset(super, sub), true
		case ast.Set:
			return b.arraySetSubset(super, sub), true
		}
	}
	return false, false
}

// objectSubset reports whether super has each member of sub, with an equal value or one
// that the value of sub is a part of. A set is no part of an array there.
func (b *budget) objectSubset(super, sub ast.Object) bool {
	return b.order(sub) && !sub.Until(func(name, value *ast.Term) bool {
		other := b.get(super, name)
		if other == nil {
			return true
		}
		if b.equal(value, other) {
			return false
		}
		_, set := value.Value.(ast.Set)
		if _, ok := other.Value.(ast.Set); set && !ok {
			return true
		}
		in, _ := b.subset(other.Value, value.Value)
		return !in
	})
}

// arraySubset reports whether sub stands somewhere in super as it is.
func (b *budget) arraySubset(super, sub *ast.Array) bool {
	for from := range super.Len() - sub.Len() + 1 {
		n := 0
		for n < sub.Len() && b.equal(super.Elem(from+n), sub.Elem(n)) && b.err() == nil {
			n++
		}
		if n == sub.Len() || b.err() != nil {
			return true
		}
	}
	return false
}

// arraySetSubset reports whether super holds each element of sub.
func (b *budget) arraySetSubset(super *ast.Array, sub ast.Set) bool {
	if sub.Len() > super.Len() {
		return false
	}
	found := ast.NewSet()
	b.each(super, func(t *ast.Term) bool {
		if found.Len() < sub.Len() && b.has(sub, t) && b.spend(insertSteps) {
			found.Add(t)
		}
		return found.Len() < sub.Len()
	})
	return found.Len() == sub.Len()
}
