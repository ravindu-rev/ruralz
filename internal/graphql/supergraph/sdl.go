// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// The planner is told that a union is an interface without fields. What an
// operation may select on it is the same, and so are the requests. But the
// planner has rules of its own for a union that several subgraphs return with
// other members: it asks for none of the fields of an object type that not all
// of them have, and says so to nobody. An interface it takes from the subgraph
// that it asks, which is what a client can expect of both.

// sdl returns the schema of g as SDL: the types it has, each with the fields
// it has there, external ones too, and no directive. A subgraph with a field
// that leads back to the queries and without a query has the type for them
// with no field.
func (r *reader) sdl(g *graph) string {
	unions := map[string][]syntax.NamedType{}
	for _, name := range r.order {
		if m := g.members[name]; m != nil {
			for _, o := range m.unites {
				unions[o] = append(unions[o], syntax.NamedType{Name: name})
			}
		}
	}
	var ds []syntax.Definition
	for _, name := range r.order {
		m := g.members[name]
		if m == nil {
			if name == r.roots[syntax.Query] && g.returns(name) {
				ds = append(ds, syntax.Definition{Kind: syntax.ObjectDefinition, Name: name})
			}
			continue
		}
		d := syntax.Definition{Kind: m.def.Kind, Name: name}
		switch {
		case m.standsIn:
			d.Kind = syntax.ObjectDefinition
		case d.Kind == syntax.UnionDefinition:
			d.Kind = syntax.InterfaceDefinition
		default:
		}
		for _, i := range m.interfaces {
			d.Interfaces = append(d.Interfaces, syntax.NamedType{Name: i})
		}
		d.Interfaces = append(d.Interfaces, unions[name]...)
		for i := range m.def.Fields {
			f := m.fields[m.def.Fields[i].Name]
			if f == nil {
				continue
			}
			d.Fields = append(d.Fields, syntax.FieldDefinition{Name: f.def.Name, Type: f.typ, Default: f.def.Default, Arguments: plain(f.def.Arguments)})
		}
		for i := range m.def.Values {
			if v := m.def.Values[i].Name; m.values == nil || m.values[v] {
				d.Values = append(d.Values, syntax.EnumValueDefinition{Name: v})
			}
		}
		ds = append(ds, d)
	}
	ds = append(ds, r.executable(false, func(name string) bool { return g.members[name] != nil })...)
	return string(syntax.AppendSchema(nil, ds))
}

// returns reports whether a field of g is of the type called name.
func (g *graph) returns(name string) bool {
	for _, m := range g.members {
		for _, f := range m.fields {
			if f.typ.Named() == name {
				return true
			}
		}
	}
	return false
}

// plain returns as without descriptions and directives.
func plain(as []syntax.FieldDefinition) []syntax.FieldDefinition {
	var out []syntax.FieldDefinition
	for i := range as {
		out = append(out, syntax.FieldDefinition{Name: as[i].Name, Type: as[i].Type, Default: as[i].Default})
	}
	return out
}

// executable returns the definitions of the directives that a client may give
// a field of an operation and that go to the subgraphs with it, but for one
// with an argument of a type that is not here. public is set for the schema
// that clients see, which has no argument that is @inaccessible. A directive
// on anything else of an operation has no place in the operations a plan
// sends, so it is no directive of the clients' schema. Those that GraphQL or
// the engine give a meaning of their own are left out too.
func (r *reader) executable(public bool, here func(string) bool) []syntax.Definition {
	var ds []syntax.Definition
	for i := range r.schema.Definitions {
		d := &r.schema.Definitions[i]
		if !forwarded(d) {
			continue
		}
		as := r.arguments(d.Arguments, public)
		if slices.ContainsFunc(as, func(a syntax.FieldDefinition) bool { return !builtin(a.Type.Named()) && !here(a.Type.Named()) }) {
			continue
		}
		ds = append(ds, syntax.Definition{
			Kind: d.Kind, Name: d.Name, Description: d.Description, Arguments: as,
			Repeatable: d.Repeatable, Locations: []string{locationField},
		})
	}
	return ds
}

// forwarded reports whether d defines a directive that goes to a subgraph
// with the field a client gives it.
func forwarded(d *syntax.Definition) bool {
	if d.Kind != syntax.DirectiveDefinition || !slices.Contains(d.Locations, locationField) || strings.HasPrefix(d.Name, "__") {
		return false
	}
	switch d.Name {
	case "skip", "include", "defer", "stream", "export":
		return false
	default:
		return true
	}
}

// definition returns the schema that operations are planned against, as SDL.
// It says which object types and enum values no answer may show, so the
// planner knows a value of theirs from one that the schema does not have.
func (r *reader) definition() string {
	hide := []syntax.Directive{{Name: "inaccessible"}}
	unions := map[string][]syntax.NamedType{}
	for _, name := range r.order {
		for _, o := range r.types[name].def.Members {
			unions[o.Name] = append(unions[o.Name], syntax.NamedType{Name: name})
		}
	}
	ds := []syntax.Definition{r.schemaDefinition(func(string) bool { return true })}
	for _, name := range r.order {
		t := r.types[name]
		d := syntax.Definition{Kind: t.def.Kind, Name: name, Interfaces: slices.Concat(t.def.Interfaces, unions[name])}
		if d.Kind == syntax.UnionDefinition {
			d.Kind = syntax.InterfaceDefinition
		}
		if t.hidden && t.def.Kind == syntax.ObjectDefinition {
			d.Directives = hide
		}
		for i := range t.def.Fields {
			f := &t.def.Fields[i]
			d.Fields = append(d.Fields, syntax.FieldDefinition{Name: f.Name, Type: f.Type, Default: f.Default, Arguments: plain(f.Arguments)})
		}
		for i := range t.def.Values {
			v := syntax.EnumValueDefinition{Name: t.def.Values[i].Name}
			if r.features.hides(t.def.Values[i].Directives) {
				v.Directives = hide
			}
			d.Values = append(d.Values, v)
		}
		ds = append(ds, d)
	}
	ds = append(ds, r.executable(false, func(name string) bool { return r.types[name] != nil })...)
	ds = append(ds, syntax.Definition{Kind: syntax.DirectiveDefinition, Name: "inaccessible", Locations: []string{"OBJECT", "ENUM_VALUE"}})
	return string(syntax.AppendSchema(nil, ds))
}

// schemaDefinition returns the schema definition with the root operation
// types that are here.
func (r *reader) schemaDefinition(here func(string) bool) syntax.Definition {
	d := syntax.Definition{Kind: syntax.SchemaDefinition}
	for _, op := range [...]syntax.OperationType{syntax.Query, syntax.Mutation, syntax.Subscription} {
		if name := r.roots[op]; name != "" && here(name) {
			d.Roots = append(d.Roots, syntax.RootType{Operation: op, Type: name})
		}
	}
	return d
}

// clientSchema returns the schema that clients see: without what is
// @inaccessible, what names it, and a type of which nothing is left.
func (r *reader) clientSchema() *schema {
	gone := map[string]bool{}
	for name, t := range r.types {
		gone[name] = t.hidden
	}
	var ds []syntax.Definition
	for again := true; again; {
		again, ds = false, nil
		for _, name := range r.order {
			if gone[name] {
				continue
			}
			d := r.visible(r.types[name], func(name string) bool { return gone[name] })
			if d == nil {
				gone[name], again = true, true
				continue
			}
			ds = append(ds, *d)
		}
	}
	here := func(name string) bool { return r.types[name] != nil && !gone[name] }
	if query := r.roots[syntax.Query]; gone[query] {
		r.report(r.types[query].def.Offset, "clients see no field of the query type: each one is @inaccessible", "")
	}
	r.checkVisible(func(name string) bool { return gone[name] })
	root := r.schemaDefinition(here)
	for i := range r.schema.Definitions {
		if d := &r.schema.Definitions[i]; d.Kind == syntax.SchemaDefinition {
			root.Description = d.Description
		}
	}
	s := newSchema(root, ds, r.executable(true, here))
	for name, t := range s.types {
		of := r.types[name]
		if of == nil {
			continue
		}
		t.sizes = of.sizes
		for _, l := range t.sizes {
			for _, field := range l.sized {
				s.sized[field] = true
			}
		}
	}
	return s
}

// visible returns the definition of t as clients see it, which hidden types
// are not named in, or nil when nothing is left of it. It keeps the
// directives that introspection shows.
func (r *reader) visible(t *typ, hidden func(string) bool) *syntax.Definition {
	d := &syntax.Definition{Kind: t.def.Kind, Name: t.def.Name, Description: t.def.Description, Directives: shown(t.def.Directives)}
	for _, i := range t.def.Interfaces {
		if !hidden(i.Name) {
			d.Interfaces = append(d.Interfaces, i)
		}
	}
	for _, m := range t.def.Members {
		if !hidden(m.Name) {
			d.Members = append(d.Members, m)
		}
	}
	for i := range t.def.Fields {
		f := &t.def.Fields[i]
		if t.hides[f.Name] || hidden(f.Type.Named()) {
			continue
		}
		v := *f
		v.Directives = shown(f.Directives)
		v.Arguments = slices.DeleteFunc(r.arguments(f.Arguments, true), func(a syntax.FieldDefinition) bool { return hidden(a.Type.Named()) })
		d.Fields = append(d.Fields, v)
	}
	for i := range t.def.Values {
		v := t.def.Values[i]
		if r.features.hides(v.Directives) {
			continue
		}
		v.Directives = shown(v.Directives)
		d.Values = append(d.Values, v)
	}
	if t.def.Kind != syntax.ScalarDefinition && len(d.Fields)+len(d.Members)+len(d.Values) == 0 {
		return nil
	}
	return d
}

// arguments returns as with the directives that introspection shows, and
// without those that clients do not see if public is set.
func (r *reader) arguments(as []syntax.FieldDefinition, public bool) []syntax.FieldDefinition {
	var out []syntax.FieldDefinition
	for _, a := range as {
		if public && r.features.hides(a.Directives) {
			continue
		}
		a.Directives = shown(a.Directives)
		out = append(out, a)
	}
	return out
}

// shown returns the directives of ds that introspection shows.
func shown(ds []syntax.Directive) []syntax.Directive {
	var out []syntax.Directive
	for _, d := range ds {
		if d.Name == "deprecated" || d.Name == "specifiedBy" || d.Name == "oneOf" {
			out = append(out, d)
		}
	}
	return out
}

// argumentFields returns the fields that take arguments.
func (r *reader) argumentFields() []ArgumentField {
	var out []ArgumentField
	for _, name := range r.order {
		d := r.types[name].def
		if d.Kind != syntax.ObjectDefinition && d.Kind != syntax.InterfaceDefinition {
			continue
		}
		for i := range d.Fields {
			f := &d.Fields[i]
			if len(f.Arguments) == 0 {
				continue
			}
			a := ArgumentField{Type: name, Field: f.Name}
			for j := range f.Arguments {
				a.Arguments = append(a.Arguments, f.Arguments[j].Name)
			}
			out = append(out, a)
		}
	}
	return out
}

// addedFields returns the names of the fields that a plan may select beside
// those of the operation: those of a key, by which a subgraph is asked for an
// entity, and of a @requires, and __typename.
func (r *reader) addedFields() map[string]bool {
	names := map[string]bool{"__typename": true}
	var add func(ss []syntax.Selection)
	add = func(ss []syntax.Selection) {
		for i := range ss {
			if ss[i].Kind == syntax.Field {
				names[ss[i].Name] = true
			}
			add(ss[i].Selections)
		}
	}
	for _, g := range r.graphs {
		for _, m := range g.members {
			for _, k := range m.keys {
				add(k.selections)
			}
			for _, f := range m.fields {
				if f.requires != nil {
					add(f.requires.selections)
				}
			}
		}
	}
	return names
}
