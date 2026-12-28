// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// subgraph returns what the planner must know of g.
func (r *reader) subgraph(g *graph) Subgraph {
	path, err := callPath(g.url)
	if err != nil {
		r.report(g.offset, "the subgraph "+quote(g.name)+" has a URL that Ruralz cannot call: "+err.Error(), "")
	}
	s := Subgraph{Name: g.name, Path: path, Position: syntax.PositionOf(r.source, g.offset), SDL: r.sdl(g)}
	provides := g.provides()
	for _, name := range r.order {
		m := g.members[name]
		if m == nil {
			continue
		}
		switch m.def.Kind {
		case syntax.ObjectDefinition, syntax.InterfaceDefinition:
		case syntax.UnionDefinition:
			s.Children = append(s.Children, Node{Type: name})
			continue
		default:
			continue
		}
		keys := r.keysOf(g, m, provides)
		n := Node{Type: name}
		for i := range m.def.Fields {
			f := m.fields[m.def.Fields[i].Name]
			switch {
			case f == nil:
				continue
			case f.external:
				n.External = append(n.External, f.def.Name)
			default:
				n.Fields = append(n.Fields, f.def.Name)
			}
			if f.requires != nil {
				s.Requires = append(s.Requires, FieldSet{Type: name, Field: f.def.Name, Set: f.requires.text})
			}
			if f.provides != nil {
				s.Provides = append(s.Provides, FieldSet{Type: name, Field: f.def.Name, Set: f.provides.text})
			}
		}
		if len(keys) == 0 && !r.isRoot(name) {
			s.Children = append(s.Children, n)
			continue
		}
		s.Roots = append(s.Roots, n)
		s.Keys = append(s.Keys, keys...)
		if resolves := func(k FieldSet) bool { return !k.SourceOnly }; slices.ContainsFunc(keys, resolves) && m.object() {
			s.Entities = append(s.Entities, name)
		}
		if m.def.Kind != syntax.InterfaceDefinition {
			continue
		}
		a := Abstract{Interface: name}
		if !m.standsIn {
			for _, o := range m.objects {
				if t := g.members[o]; t != nil && slices.Contains(t.interfaces, name) {
					a.Objects = append(a.Objects, o)
				}
			}
			s.EntityInterfaces = append(s.EntityInterfaces, a)
			continue
		}
		// The planner asks a subgraph for the fields of an object type, so
		// one that stands for an interface is there under the name of each
		// type that implements it as well.
		a.Objects = slices.Clone(m.objects)
		s.InterfaceObjects = append(s.InterfaceObjects, a)
		for _, o := range a.Objects {
			s.Roots = append(s.Roots, Node{Type: o, Fields: n.Fields, External: n.External})
			for _, k := range keys {
				k.Type = o
				s.Keys = append(s.Keys, k)
			}
		}
	}
	return s
}

// object reports whether the type is an object type in its subgraph.
func (m *member) object() bool { return m.standsIn || m.def.Kind == syntax.ObjectDefinition }

// provides reports whether a field of g has a @provides.
func (g *graph) provides() bool {
	for _, m := range g.members {
		for _, f := range m.fields {
			if f.provides != nil {
				return true
			}
		}
	}
	return false
}

// keysOf returns the keys of the type m in g: those the subgraph declares,
// and those of the type in other subgraphs whose fields g has too. By such a
// key the planner goes on from what g returned to a subgraph that resolves the
// entity by it, whether or not g resolves entities of the type itself. A key
// with an external field is one only where g provides the field, which
// provides says it does somewhere.
func (r *reader) keysOf(g *graph, m *member, provides bool) []FieldSet {
	name := m.def.Name
	var out []FieldSet
	for _, k := range m.keys {
		_, external := r.has(g, name, k.set)
		out = append(out, FieldSet{Type: name, Set: k.text, SourceOnly: k.sourceOnly, Conditional: external})
	}
	if m.def.Kind != syntax.ObjectDefinition {
		return out
	}
	for _, other := range r.graphs {
		o := other.members[name]
		if o == nil || other == g {
			continue
		}
		for _, k := range o.keys {
			if k.sourceOnly || slices.ContainsFunc(out, func(s FieldSet) bool { return s.Set == k.text }) {
				continue
			}
			has, external := r.has(g, name, k.set)
			if !has || external && !provides {
				continue
			}
			out = append(out, FieldSet{Type: name, Set: k.text, SourceOnly: true, Conditional: external})
		}
	}
	return out
}

// has reports whether g has every field that the field set s names on the
// type called on, and whether one of them is external there.
func (r *reader) has(g *graph, on string, s *set) (all, external bool) {
	all = true
	err := r.walkSet(g, on, s.selections, func(on string, s *syntax.Selection) {
		m := g.members[on]
		if m == nil || m.fields[s.Name] == nil {
			all = false
			return
		}
		external = external || m.fields[s.Name].external
	})
	return all && err == nil, external
}
