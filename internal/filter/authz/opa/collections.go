// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"unicode/utf8"

	"github.com/open-policy-agent/opa/v1/ast"
)

// collections returns the checks of the built-ins that go through the elements of arrays,
// sets and objects once.
func collections() map[string]cost {
	elements := func(b *budget, ops []*ast.Term) {
		for _, op := range ops {
			b.elements(op.Value)
		}
	}
	through := func(b *budget, ops []*ast.Term) {
		b.order(ops[0].Value)
		b.spend(1 + max(0, length(ops[0].Value))/4)
	}
	return map[string]cost{
		"all":           through,
		"any":           through,
		"array.concat":  elements,
		"array.reverse": elements,
		"array.slice":   through,
		"cast_array":    elements,
		"array.flatten": func(b *budget, ops []*ast.Term) {
			b.elements(ops[0].Value)
			b.each(ops[0].Value, func(t *ast.Term) bool {
				if a, ok := t.Value.(*ast.Array); ok {
					return b.elements(a)
				}
				return true
			})
		},
		"object.get": func(b *budget, ops []*ast.Term) {
			b.spend(1 + hashSteps(ops[1].Value))
			if path, ok := ops[1].Value.(*ast.Array); ok {
				b.each(path, func(t *ast.Term) bool { return b.spend(1 + hashSteps(t.Value)) })
			}
		},
	}
}

// builders returns the functions of the built-ins that make a set or an object, or that
// look for elements in one. How long it takes to find an element by its hash no length
// tells, so the functions look for the deadline at each one.
func builders() map[string]own {
	return map[string]own{
		"count": count,
		"cast_set": func(b *budget, ops []*ast.Term) *ast.Term {
			if a, ok := ops[0].Value.(*ast.Array); ok {
				return ast.NewTerm(b.set(a))
			}
			return nil
		},
		"and": func(b *budget, ops []*ast.Term) *ast.Term {
			if x, y, ok := sets(ops); ok {
				return ast.NewTerm(b.pick(x, y, true))
			}
			return nil
		},
		"or": func(b *budget, ops []*ast.Term) *ast.Term {
			if x, y, ok := sets(ops); ok && x.Len() > 0 && y.Len() > 0 {
				return ast.NewTerm(b.set(x, y))
			}
			return nil
		},
		"minus":    minus,
		"set_diff": minus,
		"intersection": func(b *budget, ops []*ast.Term) *ast.Term {
			var out ast.Set
			if !b.allSets(ops[0].Value) {
				return nil
			}
			b.each(ops[0].Value, func(t *ast.Term) bool {
				if out == nil {
					out = t.Value.(ast.Set)
				} else {
					out = b.pick(out, t.Value.(ast.Set), true)
				}
				return true
			})
			return ast.NewTerm(out)
		},
		"union": func(b *budget, ops []*ast.Term) *ast.Term {
			if !b.allSets(ops[0].Value) {
				return nil
			}
			var all []ast.Value
			b.each(ops[0].Value, func(t *ast.Term) bool { all = append(all, t.Value); return true })
			return ast.NewTerm(b.set(all...))
		},
		"object.keys": func(b *budget, ops []*ast.Term) *ast.Term {
			if o, ok := ops[0].Value.(ast.Object); ok {
				return ast.NewTerm(b.set(o))
			}
			return nil
		},
		"object.remove": func(b *budget, ops []*ast.Term) *ast.Term { return b.members(ops, false) },
		"object.filter": func(b *budget, ops []*ast.Term) *ast.Term { return b.members(ops, true) },
		"object.union": func(b *budget, ops []*ast.Term) *ast.Term {
			x, xok := ops[0].Value.(ast.Object)
			y, yok := ops[1].Value.(ast.Object)
			switch {
			case !xok || !yok || x.Len() == 0 || y.Len() == 0:
				return nil
			case b.equal(ops[0], ops[1]):
				return ops[0]
			default:
				return ast.NewTerm(b.merge(x, y))
			}
		},
		"object.union_n": func(b *budget, ops []*ast.Term) *ast.Term {
			all, ok := ops[0].Value.(*ast.Array)
			if !ok || all.Len() < 2 || !b.each(all, func(t *ast.Term) bool { _, ok := t.Value.(ast.Object); return ok }) {
				return nil
			}
			out, final := ast.NewObject(), map[*ast.Term]struct{}{}
			for i := all.Len() - 1; i >= 0; i-- {
				b.mergeInto(out, all.Elem(i).Value.(ast.Object), final)
			}
			return ast.NewTerm(out)
		},
		"json.filter": func(b *budget, ops []*ast.Term) *ast.Term {
			o, ok := ops[0].Value.(ast.Object)
			paths := b.paths(ops[1].Value)
			if !ok || paths == nil {
				return nil
			}
			return b.filter(ast.NewTerm(o), paths)
		},
		"json.remove": func(b *budget, ops []*ast.Term) *ast.Term {
			_, ok := ops[0].Value.(ast.Object)
			paths := b.paths(ops[1].Value)
			if !ok || paths == nil || paths.all {
				return nil
			}
			return b.remove(ops[0], paths)
		},
	}
}

// count is count. OPA's function makes the characters of a text to count them.
func count(b *budget, ops []*ast.Term) *ast.Term {
	if s, ok := ops[0].Value.(ast.String); ok && b.spend(textSteps(len(s))) {
		return ast.InternedTerm(utf8.RuneCountInString(string(s)))
	}
	return nil
}

// sets returns the two operands of a call where they are sets.
func sets(ops []*ast.Term) (x, y ast.Set, ok bool) {
	x, xok := ops[0].Value.(ast.Set)
	y, yok := ops[1].Value.(ast.Set)
	return x, y, xok && yok
}

// allSets reports whether v is a set with elements that are all sets.
func (b *budget) allSets(v ast.Value) bool {
	s, ok := v.(ast.Set)
	return ok && s.Len() > 0 && b.each(s, func(t *ast.Term) bool { _, ok := t.Value.(ast.Set); return ok })
}

// set returns the set of the elements of arrays and sets and of the names of objects.
func (b *budget) set(from ...ast.Value) ast.Set {
	n := 0
	for _, v := range from {
		n += length(v)
	}
	if !b.spend(n) {
		return ast.NewSet()
	}
	out := ast.NewSetWithCapacity(n)
	add := func(t *ast.Term) bool {
		if !b.spend(insertSteps + hashSteps(t.Value)) {
			return false
		}
		out.Add(t)
		return true
	}
	for _, v := range from {
		if o, ok := v.(ast.Object); ok {
			if b.order(o) {
				o.Until(func(name, _ *ast.Term) bool { return !add(name) })
			}
			continue
		}
		b.each(v, add)
	}
	return out
}

// pick returns the elements of x that are in y, or the ones that are not.
func (b *budget) pick(x, y ast.Set, in bool) ast.Set {
	if in && y.Len() < x.Len() {
		x, y = y, x
	}
	out := ast.NewSet()
	b.each(x, func(t *ast.Term) bool {
		if b.has(y, t) == in && b.spend(insertSteps+hashSteps(t.Value)) {
			out.Add(t)
		}
		return true
	})
	return out
}

// minus is minus for two sets, and set_diff.
func minus(b *budget, ops []*ast.Term) *ast.Term {
	x, y, ok := sets(ops)
	if !ok {
		for _, op := range ops {
			if n, ok := op.Value.(ast.Number); ok {
				b.spend(number(n))
			}
		}
		return nil
	}
	return ast.NewTerm(b.pick(x, y, false))
}

// members returns the members of an object whose names are among those of the second
// operand, or the ones whose names are not.
func (b *budget) members(ops []*ast.Term, in bool) *ast.Term {
	o, ok := ops[0].Value.(ast.Object)
	if !ok || length(ops[1].Value) < 0 {
		return nil
	}
	names, ok := ops[1].Value.(ast.Set)
	if !ok {
		names = b.set(ops[1].Value)
	}
	out := ast.NewObject()
	if in && o.Len() < names.Len() {
		// OPA goes through the names then, and takes them as they are written there.
		b.each(names, func(name *ast.Term) bool {
			if value := b.get(o, name); value != nil {
				b.insert(out, name, value)
			}
			return true
		})
		return ast.NewTerm(out)
	}
	if b.order(o) {
		o.Until(func(name, value *ast.Term) bool {
			if b.has(names, name) == in {
				b.insert(out, name, value)
			}
			return b.err() != nil
		})
	}
	return ast.NewTerm(out)
}

// insert puts a member into o, which has none of that name.
func (b *budget) insert(o ast.Object, name, value *ast.Term) {
	if b.spend(insertSteps + hashSteps(name.Value) + hashSteps(value.Value)) {
		o.Insert(name, value)
	}
}

// objects returns the values of two terms where they are objects.
func objects(x, y *ast.Term) (xo, yo ast.Object, ok bool) {
	xo, xok := x.Value.(ast.Object)
	yo, yok := y.Value.(ast.Object)
	return xo, yo, xok && yok
}

// merge returns the members of x and of y. Of two with one name, it merges the values that
// are objects both, and takes the one of y otherwise.
func (b *budget) merge(x, y ast.Object) ast.Object {
	out := ast.NewObject()
	if !b.order(x) || !b.order(y) {
		return out
	}
	x.Until(func(name, value *ast.Term) bool {
		if other := b.get(y, name); other != nil {
			if xo, yo, ok := objects(value, other); ok {
				value = ast.NewTerm(b.merge(xo, yo))
			} else {
				value = other
			}
		}
		b.insert(out, name, value)
		return b.err() != nil
	})
	y.Until(func(name, value *ast.Term) bool {
		if b.get(x, name) == nil {
			b.insert(out, name, value)
		}
		return b.err() != nil
	})
	return out
}

// mergeInto adds to out what o has beside it. It is called with the last object first, so
// that what is there stays, and final holds the values there to which an earlier object
// adds nothing, since a later one has something else than an object in their place.
func (b *budget) mergeInto(out, o ast.Object, final map[*ast.Term]struct{}) {
	if !b.order(o) {
		return
	}
	o.Until(func(name, value *ast.Term) bool {
		there := b.get(out, name)
		if there == nil {
			b.insert(out, name, b.fresh(value))
			return b.err() != nil
		}
		if _, ok := final[there]; ok {
			return false
		}
		if into, from, ok := objects(there, value); ok {
			b.mergeInto(into, from, final)
		} else {
			final[there] = struct{}{}
		}
		return b.err() != nil
	})
}

// fresh returns a value of which mergeInto may change the objects.
func (b *budget) fresh(t *ast.Term) *ast.Term {
	o, ok := t.Value.(ast.Object)
	if !ok || !b.order(o) {
		return t
	}
	out := ast.NewObject()
	o.Until(func(name, value *ast.Term) bool {
		b.insert(out, name, b.fresh(value))
		return b.err() != nil
	})
	return ast.NewTerm(out)
}

// path is where json.filter and json.remove have something to do in a value: at all of
// it, or in what stands under the names in its object.
type path struct {
	all bool
	in  map[*ast.Term]*path
	// names finds a name of in, which stands there with itself.
	names ast.Object
}

// at returns the path under name, or nil.
func (b *budget) at(p *path, name *ast.Term) *path {
	if p.names == nil {
		return nil
	}
	return p.in[b.get(p.names, name)]
}

// paths returns the paths of an array or a set, each of which is a text that separates its
// names by slashes, or an array of them. It returns nil where one is something else.
func (b *budget) paths(v ast.Value) *path {
	if _, ok := v.(ast.Object); ok || length(v) < 0 {
		return nil
	}
	root := &path{}
	if !b.each(v, func(t *ast.Term) bool {
		at := root
		step := func(name *ast.Term) bool {
			next := b.at(at, name)
			if next == nil && b.spend(insertSteps+hashSteps(name.Value)) {
				next = &path{}
				if at.names == nil {
					at.names, at.in = ast.NewObject(), map[*ast.Term]*path{}
				}
				at.names.Insert(name, name)
				at.in[name] = next
			}
			at = next
			return at != nil && !at.all
		}
		if _, ok := t.Value.(*ast.Array); !ok {
			if _, ok := t.Value.(ast.String); !ok {
				return false
			}
		}
		names := b.segments(t)
		if len(names) == 0 {
			at = nil
		}
		for _, name := range names {
			if !step(name) {
				break
			}
		}
		if at != nil {
			at.all = true
		}
		return true
	}) {
		return nil
	}
	return root
}

// filter returns what stands in t under the paths of p, an object, or t where p is all.
func (b *budget) filter(t *ast.Term, p *path) *ast.Term {
	if p.all {
		return t
	}
	switch v := t.Value.(type) {
	case *ast.Array:
		var out []*ast.Term
		b.indexed(v, func(i, t *ast.Term) {
			if under := b.at(p, i); under != nil && b.spend(elementSteps) {
				out = append(out, b.filter(t, under))
			}
		})
		return ast.ArrayTerm(out...)
	case ast.Set:
		out := ast.NewSet()
		b.each(v, func(t *ast.Term) bool {
			if under := b.at(p, t); under != nil && b.spend(insertSteps) {
				out.Add(b.filter(t, under))
			}
			return true
		})
		return ast.NewTerm(out)
	case ast.Object:
		out, from := ast.NewObject(), v
		if p.names != nil && v.Len() < p.names.Len() {
			from = p.names // As for object.filter.
		}
		if b.order(from) {
			from.Until(func(name, _ *ast.Term) bool {
				if under := b.at(p, name); under != nil {
					if value := b.get(v, name); value != nil {
						b.insert(out, name, b.filter(value, under))
					}
				}
				return b.err() != nil
			})
		}
		return ast.NewTerm(out)
	default:
		return t
	}
}

// remove returns t without what stands under the paths of p. It is nil where that is all.
func (b *budget) remove(t *ast.Term, p *path) *ast.Term {
	switch {
	case p == nil:
		return t
	case p.all:
		return nil
	}
	switch v := t.Value.(type) {
	case *ast.Array:
		var out []*ast.Term
		b.indexed(v, func(i, t *ast.Term) {
			if t = b.remove(t, b.at(p, i)); t != nil && b.spend(elementSteps+hashSteps(t.Value)) {
				out = append(out, t)
			}
		})
		return ast.ArrayTerm(out...)
	case ast.Set:
		out := ast.NewSet()
		b.each(v, func(t *ast.Term) bool {
			if t = b.remove(t, b.at(p, t)); t != nil && b.spend(insertSteps) {
				out.Add(t)
			}
			return true
		})
		return ast.NewTerm(out)
	case ast.Object:
		out := ast.NewObject()
		if b.order(v) {
			v.Until(func(name, value *ast.Term) bool {
				if value = b.remove(value, b.at(p, name)); value != nil {
					b.insert(out, name, value)
				}
				return b.err() != nil
			})
		}
		return ast.NewTerm(out)
	default:
		return t
	}
}

// indexed calls f for each element of a with its index as a text, which is its name in a
// path.
func (b *budget) indexed(a *ast.Array, f func(i, t *ast.Term)) {
	i := 0
	b.each(a, func(t *ast.Term) bool {
		if b.spend(elementSteps) {
			f(ast.InternedIntegerString(i), t)
		}
		i++
		return true
	})
}
