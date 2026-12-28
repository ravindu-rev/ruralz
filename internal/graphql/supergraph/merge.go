// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// selected is what a field of the document selects. It is worked out once for
// all the places that the fragment of the field is spread in. A client can
// make names and values as long as a request, so what is compared in each
// place are numbers, equal for equal texts.
type selected struct {
	field *syntax.Selection
	// on is the type that has the field, and def its definition there.
	on  *typ
	def *syntax.FieldDefinition
	// key is the number of its response key, what that of its name with its
	// arguments, and directives that of the directives which go to a
	// subgraph with it, 0 for none.
	key, what, directives int
}

// selected returns what the field s of the type on selects.
func (c *checker) selected(on *typ, s *syntax.Selection) *selected {
	if f := c.fields[s]; f != nil {
		return f
	}
	f := &selected{field: s, on: on, def: c.schema.field(on.def.Name, s.Name), key: c.number(s.ResponseKey())}
	if len(s.Arguments) == 0 {
		f.what = c.number(s.Name)
	} else {
		f.what = c.number(string(appendArguments([]byte(s.Name), s.Arguments)))
	}
	var with []byte
	for i := range s.Directives {
		if d := &s.Directives[i]; forwards(d) {
			with = appendArguments(append(append(with, '@'), d.Name...), d.Arguments)
		}
	}
	if with != nil {
		f.directives = c.number(string(with))
	}
	c.fields[s] = f
	return f
}

// number returns the number of text, which is above 0.
func (c *checker) number(text string) int {
	n, ok := c.numbers[text]
	if !ok {
		n = len(c.numbers) + 1
		c.numbers[text] = n
	}
	return n
}

// merger checks that the fields of one response key go together wherever they
// meet in one object (GraphQL specification, September 2025, "Field Selection
// Merging"). It walks the operation with each fragment in the place of its
// spreads, so its work grows with the selections of the operation, which the
// budget bounds, and not with the pairs of them.
type merger struct {
	c *checker
	// compared counts the uses that were compared, for a test.
	compared int
}

// use is a field in one place of an operation, whose fragments stand where
// they are spread. above is the field it is under, nil for a root field.
type use struct {
	*selected
	above *use
}

// merge checks the fields of the operation that c found valid otherwise. Its
// error is a *graphql.Error.
func (c *checker) merge() error { return newMerger(c).check() }

// newMerger returns a merger of the operation of c.
func newMerger(c *checker) *merger { return &merger{c: c} }

// check checks the fields of the operation.
func (m *merger) check() error {
	def := m.c.o.Definition
	var g groups
	m.collect(&g, m.c.schema.types[m.c.schema.roots[def.Type]], def.Selections, nil)
	return m.under(&g)
}

// groups are the uses at one path of response keys, by the next key, in the
// order of their first use.
type groups struct {
	at   map[int]int
	uses [][]*use
}

// add adds u to the uses of its key.
func (g *groups) add(u *use) {
	if g.at == nil {
		g.at = map[int]int{}
	}
	i, ok := g.at[u.key]
	if !ok {
		i = len(g.uses)
		g.at[u.key] = i
		g.uses = append(g.uses, nil)
	}
	g.uses[i] = append(g.uses[i], u)
}

// collect adds the fields that ss selects on the type on, below the use
// above.
func (m *merger) collect(g *groups, on *typ, ss []syntax.Selection, above *use) {
	for i := range ss {
		s := &ss[i]
		switch s.Kind {
		case syntax.Field:
			g.add(&use{selected: m.c.selected(on, s), above: above})
		case syntax.Spread:
			f := m.c.o.Fragment(s.Name)
			m.collect(g, m.c.schema.types[f.On], f.Selections, above)
		default:
			to := on
			if s.Name != "" {
				to = m.c.schema.types[s.Name]
			}
			m.collect(g, to, s.Selections, above)
		}
	}
}

// under checks each group of g and what lies under it.
func (m *merger) under(g *groups) error {
	for _, us := range g.uses {
		first := us[0]
		for _, u := range us[1:] {
			if !m.sameShape(first.def.Type, u.def.Type) {
				return m.c.refuse(u.field.Offset, messageMerge)
			}
		}
		if at := slices.IndexFunc(us, func(u *use) bool { return u.what != first.what }); at > 0 {
			steps := make([]step, len(us))
			for i, u := range us {
				steps[i] = step{u, u}
			}
			if m.within(steps) {
				return m.c.refuse(us[at].field.Offset, messageMerge)
			}
		}
		var next groups
		for _, u := range us {
			if len(u.field.Selections) > 0 {
				m.collect(&next, m.c.schema.types[u.def.Type.Named()], u.field.Selections, u)
			}
		}
		if err := m.under(&next); err != nil {
			return err
		}
	}
	return nil
}

// sameShape reports whether values of the types a and b look alike in a
// result: the same lists, null in the same places, and in them the same
// scalar or enum, or objects.
func (m *merger) sameShape(a, b *syntax.Type) bool {
	for {
		if a.NonNull != b.NonNull || (a.Elem == nil) != (b.Elem == nil) {
			return false
		}
		if a.Elem == nil {
			return a.Name == b.Name || m.c.schema.types[a.Name].composite() && m.c.schema.types[b.Name].composite()
		}
		a, b = a.Elem, b.Elem
	}
}

// step is a use on the way up from it: at is the use itself or one above it,
// whose type is compared next, and nil past the root.
type step struct{ use, at *use }

// apart reports whether two uses of us and vs together select different
// things.
func (m *merger) apart(us, vs []step) bool {
	m.compared += len(us) + len(vs)
	first := us[0].use.what
	for _, list := range [...][]step{us, vs} {
		for _, s := range list {
			if s.use.what != first {
				return true
			}
		}
	}
	return false
}

// split parts us by the object type that has the field a step is at, and
// moves each step up. The uses on an interface or a union meet those on any
// type.
func split(us []step) (objects map[string][]step, abstract []step) {
	for _, s := range us {
		up := step{s.use, s.at.above}
		if s.at.on.def.Kind != syntax.ObjectDefinition {
			abstract = append(abstract, up)
			continue
		}
		if objects == nil {
			objects = map[string][]step{}
		}
		objects[s.at.on.def.Name] = append(objects[s.at.on.def.Name], up)
	}
	return objects, abstract
}

// within reports whether two uses of us, all at one path, select different
// things and can meet in one object: at each level the types that have them
// are the same object type, or one of them is an interface or a union. Uses
// that never meet differ freely, as two fragments on two object types do.
func (m *merger) within(us []step) bool {
	if len(us) < 2 || !m.apart(us, nil) {
		return false
	}
	if us[0].at == nil {
		return true
	}
	objects, abstract := split(us)
	if m.within(abstract) {
		return true
	}
	for _, of := range objects {
		if m.within(of) || m.between(of, abstract) {
			return true
		}
	}
	return false
}

// between is within for one use of us and one of vs. Each pair of the two is
// in one of the calls it makes at most, and it makes none for uses that all
// select the same.
func (m *merger) between(us, vs []step) bool {
	if len(us) == 0 || len(vs) == 0 || !m.apart(us, vs) {
		return false
	}
	if us[0].at == nil {
		return true
	}
	uo, ua := split(us)
	vo, va := split(vs)
	if m.between(ua, va) {
		return true
	}
	for name, of := range uo {
		if m.between(of, vo[name]) || m.between(of, va) {
			return true
		}
	}
	for _, of := range vo {
		if m.between(ua, of) {
			return true
		}
	}
	return false
}

// appendArguments appends arguments in the order of their names, the fields
// of input objects in the order of theirs, so that what is the same is
// written the same.
func appendArguments(dst []byte, as []syntax.Argument) []byte {
	dst = append(dst, '(')
	for _, a := range sorted(as) {
		dst = append(dst, a.Name...)
		dst = append(dst, ':')
		dst = appendSorted(dst, &a.Value)
	}
	return append(dst, ')')
}

// appendSorted appends v with the fields of each input object in the order
// of their names.
func appendSorted(dst []byte, v *syntax.Value) []byte {
	switch v.Kind {
	case syntax.ListValue:
		dst = append(dst, '[')
		for i := range v.List {
			dst = append(appendSorted(dst, &v.List[i]), ' ')
		}
		return append(dst, ']')
	case syntax.ObjectValue:
		dst = append(dst, '{')
		for _, f := range sorted(v.Fields) {
			dst = append(dst, f.Name...)
			dst = append(dst, ':')
			dst = append(appendSorted(dst, &f.Value), ' ')
		}
		return append(dst, '}')
	default:
		return syntax.AppendValue(dst, v)
	}
}

// sorted returns as in the order of their names.
func sorted(as []syntax.Argument) []syntax.Argument {
	byName := func(a, b syntax.Argument) int { return strings.Compare(a.Name, b.Name) }
	if slices.IsSortedFunc(as, byName) {
		return as
	}
	as = slices.Clone(as)
	slices.SortFunc(as, byName)
	return as
}
