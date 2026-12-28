// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// readSecond reads the join directives of federation version 2, where every
// type and every field says which subgraphs have it.
func (r *reader) readSecond() {
	join := r.features.join
	on, unites := join.directive("type"), join.directive("unionMember")
	for _, name := range r.order {
		d := r.types[name].def
		for i := range d.Directives {
			if d.Directives[i].Name == on {
				r.joinType(name, &d.Directives[i])
			}
		}
		if syntax.FindDirective(d.Directives, on) == nil {
			if d.Kind != syntax.ScalarDefinition {
				r.report(d.Offset, "the type "+quote(name)+" is in no subgraph: it has no @"+on, "")
				continue
			}
			for _, g := range r.graphs {
				r.member(g, name)
			}
		}
		for i := range d.Directives {
			switch dir := &d.Directives[i]; dir.Name {
			case join.directive("implements"):
				if m := r.joined(name, dir, "graph", "interface"); m != nil {
					m.interfaces = append(m.interfaces, r.listed(dir, "interface", d.Interfaces, "implement"))
				}
			case unites:
				if m := r.joined(name, dir, "graph", "member"); m != nil {
					m.unites = append(m.unites, r.listed(dir, "member", d.Members, "have"))
				}
			case join.directive("directive"):
				r.joinDirective(dir)
			default:
			}
		}
		for i := range d.Fields {
			r.joinField(name, &d.Fields[i])
		}
		for i := range d.Values {
			v := &d.Values[i]
			for j := range v.Directives {
				if v.Directives[j].Name != join.directive("enumValue") {
					continue
				}
				if m := r.joined(name, &v.Directives[j], "graph"); m != nil {
					if m.values == nil {
						m.values = map[string]bool{}
					}
					m.values[v.Name] = true
				}
			}
		}
		// A supergraph of join v0.2 does not say which subgraph has which
		// member of a union.
		if d.Kind == syntax.UnionDefinition && syntax.FindDirective(d.Directives, unites) == nil {
			for _, g := range r.graphs {
				if m := g.members[name]; m != nil {
					m.unites = slices.Clone(m.objects)
				}
			}
		}
	}
	for i := range r.schema.Definitions {
		if d := &r.schema.Definitions[i]; d.Kind == syntax.SchemaDefinition {
			for j := range d.Directives {
				if d.Directives[j].Name == join.directive("directive") {
					r.joinDirective(&d.Directives[j])
				}
			}
		}
	}
}

// joined returns the type called name as the subgraph has it that the join
// directive d speaks of, whose arguments are names. It reports a subgraph
// without the type, and returns nil for it.
func (r *reader) joined(name string, d *syntax.Directive, names ...string) *member {
	r.known(d, names...)
	g := r.graph(d)
	if g == nil {
		return nil
	}
	m := g.members[name]
	if m == nil {
		r.report(d.Offset, "@"+d.Name+" speaks of "+quote(name)+" in the subgraph "+quote(g.name)+", which does not have the type", "")
	}
	return m
}

// listed returns the type that the argument of the join directive d names. It
// reports one that is not among those of the definition d is on, for then the
// graph as a whole and the subgraph do not say the same.
func (r *reader) listed(d *syntax.Directive, argument string, among []syntax.NamedType, does string) string {
	name := text(d, argument)
	if !slices.ContainsFunc(among, func(n syntax.NamedType) bool { return n.Name == name }) {
		r.report(d.Offset, "@"+d.Name+" names the type "+quote(name)+", which the type it is on does not "+does+" in the supergraph", "")
	}
	return name
}

// known reports an argument of d that is not among names: a newer composition
// may say with it what Ruralz would miss.
func (r *reader) known(d *syntax.Directive, names ...string) {
	for i := range d.Arguments {
		if a := &d.Arguments[i]; !slices.Contains(names, a.Name) {
			r.report(a.Offset, "@"+d.Name+" has the argument "+quote(a.Name)+", which Ruralz does not read", "")
		}
	}
}

// joinType reads a @join__type, which puts a type into a subgraph, with a key
// if it has one there.
func (r *reader) joinType(name string, d *syntax.Directive) {
	r.known(d, "graph", "key", "extension", "resolvable", "isInterfaceObject")
	g := r.graph(d)
	if g == nil {
		return
	}
	m := r.member(g, name)
	if boolean(d, "isInterfaceObject", false) {
		if m.def.Kind != syntax.InterfaceDefinition {
			r.report(d.Offset, quote(name)+" stands for an interface in the subgraph "+quote(g.name)+", and is none in the supergraph", "")
			return
		}
		m.standsIn = true
	}
	// Join v0.2 has no interface object, and with it no use for the key of
	// an interface, which a subgraph may have given and nothing resolves.
	if r.features.join.version == "v0.2" && m.def.Kind == syntax.InterfaceDefinition {
		return
	}
	if k, ok := r.readKey(name, g, d); ok {
		k.sourceOnly = !boolean(d, "resolvable", true)
		k.extension = boolean(d, "extension", false)
		if !slices.ContainsFunc(m.keys, func(o key) bool { return o.text == k.text }) {
			m.keys = append(m.keys, k)
		}
	}
}

// readKey reads the key that the join directive d gives the type name in g,
// if it gives one.
func (r *reader) readKey(name string, g *graph, d *syntax.Directive) (key, bool) {
	src := text(d, "key")
	if src == "" {
		return key{}, false
	}
	s := r.readSet("the key", name, g, src, d.Offset)
	return key{set: s, offset: d.Offset}, s != nil
}

// readSet reads a field set, and reports one that is none. what and owner say
// whose it is. That its fields are there is for checkSets to say, once every
// field is read.
func (r *reader) readSet(what, owner string, g *graph, src string, off int) *set {
	s, err := parseSet(src)
	if err != nil {
		r.reportSet(what, owner, g, off, err)
		return nil
	}
	return s
}

// reportSet reports a field set that is wrong by err.
func (r *reader) reportSet(what, owner string, g *graph, off int, err error) {
	r.report(off, what+" of "+quote(owner)+" in the subgraph "+quote(g.name)+" is no field set: "+err.Error(), "")
}

// joinField reads the join directives of a field. Without one it is in every
// subgraph that has its type.
func (r *reader) joinField(owner string, f *syntax.FieldDefinition) {
	join := r.features.join
	name := join.directive("field")
	where := quote(owner + "." + f.Name)
	joined := false
	for i := range f.Directives {
		d := &f.Directives[i]
		if d.Name == join.directive("directive") {
			r.joinDirective(d)
		}
		if d.Name != name {
			continue
		}
		joined = true
		r.known(d, "graph", "type", "requires", "provides", "external", "override", "usedOverridden", "overrideLabel", "contextArguments")
		if d.Argument("graph") == nil {
			// The field comes from an object type that stands for an
			// interface, and no subgraph has it on this type.
			continue
		}
		g := r.graph(d)
		if g == nil {
			continue
		}
		m := g.members[owner]
		if m == nil {
			r.report(d.Offset, where+" is in the subgraph "+quote(g.name)+", and its type is not", "")
			continue
		}
		v := &field{def: f, typ: f.Type, offset: d.Offset, external: boolean(d, "external", false)}
		if t := text(d, "type"); t != "" {
			typ, err := syntax.ParseType(t)
			if err != nil {
				r.report(d.Offset, where+" has a type in the subgraph "+quote(g.name)+" that is none: "+quote(t), "")
				continue
			}
			v.typ = typ
		}
		if !builtin(v.typ.Named()) && r.types[v.typ.Named()] == nil {
			r.report(d.Offset, where+" has the type "+quote(v.typ.Named())+" in the subgraph "+quote(g.name)+", which the supergraph does not define", "")
			continue
		}
		// A subgraph that uses a field which moved to another one still has
		// it. With a label the move is a gradual one, and the label says
		// who resolves the field.
		if label := text(d, "overrideLabel"); label != "" {
			v.external = v.external || r.overridden(d, label, where)
		} else if boolean(d, "usedOverridden", false) {
			v.external = true
		}
		if src := text(d, "requires"); src != "" {
			v.requires = r.readSet("@requires", owner+"."+f.Name, g, src, d.Offset)
		}
		if src := text(d, "provides"); src != "" {
			if t := r.types[v.typ.Named()]; t == nil || !t.composite() {
				r.report(d.Offset, where+" provides fields of its type, which has none", "")
			} else {
				v.provides = r.readSet("@provides", owner+"."+f.Name, g, src, d.Offset)
			}
		}
		if from := d.Argument("contextArguments"); from != nil && len(from.List) > 0 {
			r.report(d.Offset, where+" takes an argument from a context that a type above it sets, which Ruralz does not support", "give the field the value by an argument of clients or by @requires, in place of @fromContext")
		}
		m.fields[f.Name] = v
	}
	if joined {
		return
	}
	for _, g := range r.graphs {
		if m := g.members[owner]; m != nil {
			m.fields[f.Name] = &field{def: f, typ: f.Type}
		}
	}
}

// overridden reports whether another subgraph resolves the field that d is
// on, by the label of a progressive @override, which has a share of the
// requests move from one subgraph to another. Ruralz plans an operation once
// for every request, so it takes the labels that move none or all of them
// and reports any other.
func (r *reader) overridden(d *syntax.Directive, label, where string) bool {
	share, percent := strings.CutPrefix(label, "percent(")
	share, closed := strings.CutSuffix(share, ")")
	n, err := strconv.ParseFloat(strings.TrimSpace(share), 64)
	moved := n == 100
	if !percent || !closed || err != nil || !moved && n != 0 {
		r.report(d.Offset, where+" moves from one subgraph to another by the label "+quote(label)+", which Ruralz does not follow", "finish the move, with the label percent(100) or without a label, or take the @override back")
		return false
	}
	if text(d, "override") != "" {
		return !moved
	}
	return moved
}

// joinDirective reads a @join__directive, by which a composition hands on a
// directive it does not know: it is one that Ruralz does not know either.
func (r *reader) joinDirective(d *syntax.Directive) {
	name := text(d, "name")
	base := name
	if i := strings.LastIndex(name, "__"); i >= 0 {
		base = name[i+len("__"):]
	}
	switch base {
	case "link", "cacheTag":
		// What a subgraph links matters where it uses a directive of it.
	default:
		r.report(d.Offset, "a subgraph uses the directive "+quote("@"+name)+", which Ruralz does not obey", "")
	}
}
