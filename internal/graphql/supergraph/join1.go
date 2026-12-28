// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// readFirst reads the join directives of federation version 1. They speak of
// entities alone: @join__owner names the subgraph that has every field of a
// type but those with a @join__field, and @join__type each subgraph with the
// type's keys there. A field of a root operation type names its subgraph. Any
// other type is the same in each subgraph that has it, and which those are the
// document does not say: it is in every subgraph that can return it.
func (r *reader) readFirst() {
	join := r.features.join
	owner, on := join.directive("owner"), join.directive("type")
	entities := map[string]*graph{}
	for _, name := range r.order {
		d := r.types[name].def
		if d.Kind != syntax.ObjectDefinition {
			continue
		}
		var own *graph
		for i := range d.Directives {
			switch dir := &d.Directives[i]; dir.Name {
			case owner:
				own = r.graph(dir)
			case on:
				r.known(dir, "graph", "key")
				g := r.graph(dir)
				if g == nil {
					continue
				}
				m := r.member(g, name)
				if k, ok := r.readKey(name, g, dir); ok {
					m.keys = append(m.keys, k)
				}
			default:
			}
		}
		switch keyed := syntax.FindDirective(d.Directives, on) != nil; {
		case own == nil && keyed:
			r.report(d.Offset, "the type "+quote(name)+" has a key, and no @"+owner+" names the subgraph it is of", "")
		case own != nil:
			entities[name] = own
			r.member(own, name)
		default:
		}
	}
	for _, name := range r.order {
		d := r.types[name].def
		root := r.isRoot(name)
		if entities[name] == nil && !root {
			for _, g := range r.graphs {
				if m := r.member(g, name); d.Kind == syntax.UnionDefinition {
					m.unites = slices.Clone(m.objects)
				}
			}
		}
		for i := range d.Fields {
			r.joinFirst(name, &d.Fields[i], entities[name], root)
		}
	}
	for _, g := range r.graphs {
		for _, m := range g.members {
			for _, i := range m.def.Interfaces {
				m.interfaces = append(m.interfaces, i.Name)
			}
		}
	}
}

// joinFirst reads the join directives of one field of the type called name,
// which is a root operation type, an entity of the subgraph owner or, with
// neither, the same everywhere.
func (r *reader) joinFirst(name string, f *syntax.FieldDefinition, owner *graph, root bool) {
	var in []*graph
	if owner != nil {
		in = []*graph{owner}
	} else {
		in = r.graphs
	}
	where := quote(name + "." + f.Name)
	d := syntax.FindDirective(f.Directives, r.features.join.directive("field"))
	if d == nil {
		if root && len(r.graphs) > 1 {
			r.report(f.Offset, "the supergraph does not say which subgraph has "+where, "")
			return
		}
		for _, g := range in {
			r.member(g, name).fields[f.Name] = &field{def: f, typ: f.Type}
		}
		return
	}
	r.known(d, "graph", "requires", "provides")
	if d.Argument("graph") != nil {
		g := r.graph(d)
		if g == nil {
			return
		}
		in = []*graph{g}
	}
	for _, g := range in {
		v := &field{def: f, typ: f.Type, offset: d.Offset}
		if src := text(d, "requires"); src != "" {
			v.requires = r.readSet("@requires", name+"."+f.Name, g, src, d.Offset)
		}
		if src := text(d, "provides"); src != "" {
			if t := r.types[f.Type.Named()]; t == nil || !t.composite() {
				r.report(d.Offset, where+" provides fields of its type, which has none", "")
				return
			}
			v.provides = r.readSet("@provides", name+"."+f.Name, g, src, d.Offset)
		}
		r.member(g, name).fields[f.Name] = v
	}
}

// reach drops the types that a subgraph cannot return or take: those that no
// root field and no entity leads to. An interface or union leads to every
// object type that it can be there.
func (r *reader) reach(g *graph) {
	seen := map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		m := g.members[name]
		if m == nil || seen[name] {
			return
		}
		seen[name] = true
		for _, f := range m.fields {
			visit(f.typ.Named())
			for i := range f.def.Arguments {
				visit(f.def.Arguments[i].Type.Named())
			}
		}
		if m.def.Kind == syntax.InterfaceDefinition || m.def.Kind == syntax.UnionDefinition {
			for _, o := range m.objects {
				visit(o)
			}
		}
	}
	for name, m := range g.members {
		if r.isRoot(name) || len(m.keys) > 0 {
			visit(name)
		}
	}
	for name := range g.members {
		if !seen[name] {
			delete(g.members, name)
		}
	}
	r.prune(g)
}
