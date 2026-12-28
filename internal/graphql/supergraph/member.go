// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"cmp"
	"errors"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// graph is one subgraph while the supergraph is read.
type graph struct {
	// value is the enum value that the join directives call the subgraph
	// by, name what the world calls it and url where it is served.
	value  string
	name   string
	url    string
	offset int
	// members are the types the subgraph has, by name.
	members map[string]*member
}

// member is a type as one subgraph has it.
type member struct {
	*typ
	fields map[string]*field
	// interfaces and objects are the interfaces the type implements in the
	// subgraph and the members it has there as a union.
	interfaces []string
	unites     []string
	// values are the enum values the subgraph has, nil for all.
	values map[string]bool
	keys   []key
	// standsIn is set for an object type that stands for the interface of
	// its name in another subgraph (@interfaceObject).
	standsIn bool
}

// field is a field as one subgraph has it.
type field struct {
	def *syntax.FieldDefinition
	typ *syntax.Type
	// external is set for a field that the subgraph knows and does not
	// resolve.
	external bool
	requires *set
	provides *set
	// offset is the place of the directive that puts the field there.
	offset int
}

// key is a key of an entity in one subgraph.
type key struct {
	*set
	// sourceOnly is set for a key the subgraph resolves no entity by.
	sourceOnly bool
	// extension is set for the key of an extension of the type, whose
	// external fields the subgraph has all the same.
	extension bool
	offset    int
}

// member returns the member of g for the type called name, a new one if g
// has none yet.
func (r *reader) member(g *graph, name string) *member {
	m := g.members[name]
	if m == nil {
		m = &member{typ: r.types[name], fields: map[string]*field{}}
		g.members[name] = m
	}
	return m
}

// readGraphs reads the enum of the subgraphs.
func (r *reader) readGraphs() {
	join := r.features.join
	name, mark := join.prefix+"__Graph", join.directive("graph")
	var enum *syntax.Definition
	for i := range r.schema.Definitions {
		if d := &r.schema.Definitions[i]; d.Kind == syntax.EnumDefinition && d.Name == name {
			enum = d
		}
	}
	if enum == nil || len(enum.Values) == 0 {
		off := join.offset
		if enum != nil {
			off = enum.Offset
		}
		r.report(off, "the supergraph lists no subgraph in the enum "+quote(name), "")
		return
	}
	for i := range enum.Values {
		v := &enum.Values[i]
		g := &graph{value: v.Name, offset: v.Offset, members: map[string]*member{}}
		if d := syntax.FindDirective(v.Directives, mark); d != nil {
			g.name, g.url = text(d, "name"), text(d, "url")
		}
		switch {
		case g.name == "":
			r.report(v.Offset, "the subgraph "+quote(v.Name)+" has no name, which @"+mark+" gives", "")
		case slices.ContainsFunc(r.graphs, func(o *graph) bool { return o.name == g.name }):
			r.report(v.Offset, "two subgraphs are called "+quote(g.name), "")
		default:
		}
		r.graphs = append(r.graphs, g)
	}
}

// graph returns the subgraph that the argument graph of d gives by its enum
// value. It reports one that is not listed, and returns nil for it.
func (r *reader) graph(d *syntax.Directive) *graph {
	value := text(d, "graph")
	for _, g := range r.graphs {
		if g.value == value {
			return g
		}
	}
	r.report(d.Offset, "@"+d.Name+" names the subgraph "+quote(value)+", which the supergraph does not list", "")
	return nil
}

// readMembers works out which types and fields each subgraph has.
func (r *reader) readMembers() {
	if r.features.first {
		r.readFirst()
	} else {
		r.readSecond()
	}
	for _, g := range r.graphs {
		r.checkSets(g)
	}
	if len(r.findings) > 0 {
		return
	}
	for _, g := range r.graphs {
		r.complete(g)
		r.prune(g)
		if r.features.first {
			r.reach(g)
		}
	}
}

// checkSets reports the field sets of g that name what the types do not
// have, or that no plan could select as they are written.
func (r *reader) checkSets(g *graph) {
	check := func(what, owner, on string, s *set, off int, field func(on string, s *syntax.Selection) error) {
		if s == nil {
			return
		}
		var wrong error
		err := r.walkSet(g, on, s.selections, func(on string, s *syntax.Selection) {
			if wrong == nil {
				wrong = field(on, s)
			}
		})
		if err = cmp.Or(err, wrong); err != nil {
			r.reportSet(what, owner, g, off, err)
		}
	}
	for _, name := range r.order {
		m := g.members[name]
		if m == nil {
			continue
		}
		for _, k := range m.keys {
			check("the key", name, name, k.set, k.offset, r.withoutArguments)
		}
		for i := range m.def.Fields {
			if f := m.fields[m.def.Fields[i].Name]; f != nil {
				check("@requires", name+"."+f.def.Name, name, f.requires, f.offset, r.withArguments)
				check("@provides", name+"."+f.def.Name, f.typ.Named(), f.provides, f.offset, r.withoutArguments)
			}
		}
	}
}

// withoutArguments returns an error for a field of a key or a @provides that
// takes arguments: which of its values the subgraph has, the set does not say.
func (r *reader) withoutArguments(on string, s *syntax.Selection) error {
	if len(s.Arguments) > 0 || len(r.types[on].fields[s.Name].Arguments) > 0 {
		return errors.New("it names the field " + quote(s.Name) + ", which takes arguments")
	}
	return nil
}

// withArguments returns an error for a field of a @requires whose arguments
// are not those the field takes, and for one that another @requires names
// with arguments when this one names it without, or the other way around: a
// plan would take the one value for the other.
func (r *reader) withArguments(on string, s *syntax.Selection) error {
	takes := r.types[on].fields[s.Name].Arguments
	for i := range s.Arguments {
		if argument(takes, s.Arguments[i].Name) == nil {
			return errors.New("it gives the field " + quote(s.Name) + " the argument " + quote(s.Arguments[i].Name) + ", which it does not take")
		}
	}
	for i := range takes {
		if required(&takes[i]) && !gives(s.Arguments, takes[i].Name) {
			return errors.New("it leaves out the argument " + quote(takes[i].Name) + " of the field " + quote(s.Name))
		}
	}
	if r.asked == nil {
		r.asked = map[string]bool{}
	}
	at := on + "." + s.Name
	given, before := r.asked[at]
	if r.asked[at] = len(s.Arguments) > 0; before && given != r.asked[at] {
		return errors.New("it names the field " + quote(s.Name) + " with arguments and another @requires names it without, or the other way around, and Ruralz does not plan both")
	}
	return nil
}

// complete adds what a subgraph has and its supergraph does not say: the
// fields that a key, @requires or @provides of the subgraph names, and those
// that an interface of the subgraph asks its types to have. Only the fields of
// a key of an extension are the subgraph's own to resolve.
func (r *reader) complete(g *graph) {
	need := func(on, name string, external bool) {
		m := r.member(g, on)
		f := m.fields[name]
		if f == nil {
			def := m.typ.fields[name]
			m.fields[name] = &field{def: def, typ: def.Type, external: external}
		} else if !external {
			f.external = false
		}
	}
	names := func(external bool) func(on string, s *syntax.Selection) {
		return func(on string, s *syntax.Selection) { need(on, s.Name, external) }
	}
	for _, name := range r.order {
		m := g.members[name]
		if m == nil {
			continue
		}
		for _, k := range m.keys {
			_ = r.walkSet(g, name, k.selections, names(!k.extension && !r.features.first))
		}
		for i := range m.def.Fields {
			f := m.fields[m.def.Fields[i].Name]
			if f == nil {
				continue
			}
			if f.requires != nil {
				_ = r.walkSet(g, name, f.requires.selections, names(true))
			}
			if f.provides != nil {
				_ = r.walkSet(g, f.typ.Named(), f.provides.selections, names(true))
			}
		}
	}
	for _, name := range r.order {
		m := g.members[name]
		if m == nil {
			continue
		}
		for _, i := range m.interfaces {
			over := g.members[i]
			if over == nil || over.def.Kind != syntax.InterfaceDefinition {
				continue
			}
			for j := range over.def.Fields {
				if f := over.def.Fields[j].Name; over.fields[f] != nil && m.fields[f] == nil {
					need(name, f, true)
				}
			}
		}
	}
}

// prune drops what is left without a meaning in g: a field of a type that g
// does not have, a type without a field, a union without a member, and with
// each of them what names it, until nothing is left to drop. A field that leads
// back to the queries stays whatever g has of them, since each subgraph has the
// type.
func (r *reader) prune(g *graph) {
	here := func(name string) bool {
		return builtin(name) || g.members[name] != nil || name == r.roots[syntax.Query]
	}
	for again := true; again; {
		again = false
		for _, name := range r.order {
			m := g.members[name]
			if m == nil {
				continue
			}
			for f, v := range m.fields {
				if !here(v.typ.Named()) || slices.ContainsFunc(v.def.Arguments, func(a syntax.FieldDefinition) bool { return !here(a.Type.Named()) }) {
					delete(m.fields, f)
				}
			}
			m.unites = slices.DeleteFunc(m.unites, func(u string) bool { return !here(u) })
			m.interfaces = slices.DeleteFunc(m.interfaces, func(i string) bool { return !here(i) })
			empty := false
			switch m.def.Kind {
			case syntax.ObjectDefinition, syntax.InterfaceDefinition, syntax.InputDefinition:
				empty = len(m.fields) == 0
			case syntax.UnionDefinition:
				empty = len(m.unites) == 0
			default:
			}
			if empty {
				delete(g.members, name)
				again = true
			}
		}
	}
}

// checkMembers reports the fields that no subgraph resolves. A composed
// supergraph has none, and no operation that selects one has a plan.
func (r *reader) checkMembers() {
	for _, name := range r.order {
		t := r.types[name]
		if t.def.Kind != syntax.ObjectDefinition {
			continue
		}
		// A document of version 1 may have types that nothing leads to.
		if r.features.first && !slices.ContainsFunc(r.graphs, func(g *graph) bool { return g.members[name] != nil }) {
			continue
		}
		for i := range t.def.Fields {
			if f := &t.def.Fields[i]; !r.resolved(name, f.Name) {
				r.report(f.Offset, "no subgraph resolves the field "+quote(name+"."+f.Name), "")
			}
		}
	}
}

// resolved reports whether a subgraph resolves the field called field of the
// object type called name, itself or by an object type that stands for an
// interface of it.
func (r *reader) resolved(name, field string) bool {
	return slices.ContainsFunc(r.graphs, func(g *graph) bool {
		has := func(m *member) bool { return m != nil && m.fields[field] != nil && !m.fields[field].external }
		return has(g.members[name]) || slices.ContainsFunc(r.types[name].def.Interfaces, func(i syntax.NamedType) bool {
			m := g.members[i.Name]
			return has(m) && m.standsIn
		})
	})
}
