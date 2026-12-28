// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/supergraph"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// facts are the types of a subgraph, or of the whole graph, as the proof of a
// plan needs them. They never change.
type facts struct {
	name  string
	types map[string]*fact
	// stands has the interface that an object type of the subgraph stands
	// for, by the name of each object type of it.
	stands map[string]string
}

// fact is an object type or an interface.
type fact struct {
	name string
	// hidden is set for an object type that clients do not see.
	hidden bool
	// objects are the object types of the whole graph that an object of the
	// type can be of, in order, and here the object types of the subgraph
	// that it can be of.
	objects []string
	here    []*fact
	fields  map[string]*fieldFact
	// known are the fields of each key, which the subgraph has even where it
	// does not resolve them, and enters the paths of each key that it
	// resolves entities by.
	known  [][]syntax.Selection
	enters []map[string]bool
}

// fieldFact is a field of a type.
type fieldFact struct {
	// to is the type of the field, nil for one without fields. lists is how
	// many lists its objects are in, one in another, and always is set for
	// one that has an object whatever happens.
	to     *fact
	lists  int
	always bool
	// resolves is set where the subgraph resolves the field, and for one of
	// an interface where it does so for each object type of it without more
	// than it has.
	resolves bool
	// requires is what the @requires of the field names, and paths has the
	// paths of that. provides is what its @provides names.
	requires, provides []syntax.Selection
	paths              map[string]bool
}

// factsOf returns the facts of the schema sdl.
func factsOf(name, sdl string) (*facts, error) {
	out := &facts{name: name, types: map[string]*fact{}, stands: map[string]string{}}
	if sdl == "" {
		return out, nil
	}
	schema, err := syntax.ParseSchema(sdl)
	if err != nil {
		return nil, err
	}
	of := func(d *syntax.Definition) bool {
		return d.Kind == syntax.ObjectDefinition || d.Kind == syntax.InterfaceDefinition
	}
	for i := range schema.Definitions {
		if d := &schema.Definitions[i]; of(d) {
			out.types[d.Name] = &fact{
				name: d.Name, hidden: syntax.FindDirective(d.Directives, "inaccessible") != nil, fields: make(map[string]*fieldFact, len(d.Fields)),
			}
		}
	}
	for i := range schema.Definitions {
		d := &schema.Definitions[i]
		if !of(d) {
			continue
		}
		t := out.types[d.Name]
		for j := range d.Fields {
			f := &fieldFact{to: out.types[d.Fields[j].Type.Named()]}
			for to := d.Fields[j].Type; to.Elem != nil; to = to.Elem {
				f.lists++
			}
			f.always = f.lists == 0 && d.Fields[j].Type.NonNull
			t.fields[d.Fields[j].Name] = f
		}
		if d.Kind != syntax.ObjectDefinition {
			continue
		}
		t.objects, t.here = []string{d.Name}, []*fact{t}
		for _, n := range d.Interfaces {
			if i := out.types[n.Name]; i != nil {
				i.here = append(i.here, t)
			}
		}
	}
	return out, nil
}

// subgraphFacts returns the facts of the subgraph g.
func subgraphFacts(g *supergraph.Subgraph) (*facts, error) {
	out, err := factsOf(g.Name, g.SDL)
	if err != nil {
		return nil, err
	}
	for _, a := range g.InterfaceObjects {
		if t := out.types[a.Interface]; t != nil {
			t.objects = slices.Sorted(slices.Values(a.Objects))
			for _, o := range a.Objects {
				out.stands[o] = a.Interface
			}
		}
	}
	for _, ns := range [...][]supergraph.Node{g.Roots, g.Children} {
		for _, n := range ns {
			for _, f := range n.Fields {
				if v := out.field(n.Type, f); v != nil {
					v.resolves = true
				}
			}
		}
	}
	for _, s := range g.Requires {
		if f := out.field(s.Type, s.Field); f != nil {
			if f.requires, err = selectionsOf(s.Set); err != nil {
				return nil, err
			}
			f.paths = pathsOf(f.requires)
		}
	}
	for _, s := range g.Provides {
		if f := out.field(s.Type, s.Field); f != nil {
			if f.provides, err = selectionsOf(s.Set); err != nil {
				return nil, err
			}
		}
	}
	for _, k := range g.Keys {
		t := out.types[k.Type]
		if t == nil {
			continue
		}
		set, err := selectionsOf(k.Set)
		if err != nil {
			return nil, err
		}
		if !k.Conditional {
			t.known = append(t.known, set)
		}
		if !k.SourceOnly {
			t.enters = append(t.enters, pathsOf(set))
		}
	}
	out.interfaces()
	return out, nil
}

// wholeFacts returns the facts of the whole graph with the schema sdl.
func wholeFacts(sdl string) (*facts, error) {
	out, err := factsOf("", sdl)
	if err == nil {
		out.interfaces()
	}
	return out, err
}

// interfaces works out what the interfaces of f are by the object types that
// they have.
func (f *facts) interfaces() {
	for _, t := range f.types {
		if t.object() {
			continue
		}
		t.objects = nil
		for _, o := range t.here {
			t.objects = append(t.objects, o.objects...)
		}
		slices.Sort(t.objects)
		t.objects = slices.Compact(t.objects)
		for name, field := range t.fields {
			field.resolves = !slices.ContainsFunc(t.here, func(o *fact) bool {
				own := o.fields[name]
				return own == nil || !own.resolves || own.requires != nil
			})
		}
	}
}

// possible returns the object types that clients see of each type.
func (f *facts) possible() map[string][]map[string]struct{} {
	out := make(map[string][]map[string]struct{}, len(f.types))
	for name, t := range f.types {
		can := make(map[string]struct{}, len(t.objects))
		for _, o := range t.objects {
			if !f.types[o].hidden {
				can[o] = struct{}{}
			}
		}
		out[name] = []map[string]struct{}{can}
	}
	return out
}

// object reports whether t is an object type.
func (t *fact) object() bool { return len(t.here) == 1 && t.here[0] == t }

func (f *facts) field(on, name string) *fieldFact {
	if t := f.types[on]; t != nil {
		return t.fields[name]
	}
	return nil
}

// local returns what the subgraph calls an object of the type of.
func (f *facts) local(of string) string {
	if name, ok := f.stands[of]; ok {
		return name
	}
	return of
}

// selectionsOf parses a field set.
func selectionsOf(set string) ([]syntax.Selection, error) {
	d, err := syntax.ParseExecutable("{"+set+"}", 0)
	if err != nil {
		return nil, err
	}
	return d.Operations[0].Selections, nil
}

// pathsOf returns the paths of the fields that ss select, that of a field b
// below a field a as ".a.b".
func pathsOf(ss []syntax.Selection) map[string]bool {
	paths := map[string]bool{}
	var walk func(under string, ss []syntax.Selection)
	walk = func(under string, ss []syntax.Selection) {
		for i := range ss {
			at := under
			if ss[i].Kind == syntax.Field {
				at += "." + ss[i].Name
				paths[at] = true
			}
			walk(at, ss[i].Selections)
		}
	}
	walk("", ss)
	return paths
}

// includes reports whether paths has all of those in some.
func includes(paths, some map[string]bool) bool {
	for path := range some {
		if !paths[path] {
			return false
		}
	}
	return true
}

// shared returns what the ordered lists a and b have both.
func shared(a, b []string) []string {
	if len(a) > len(b) {
		a, b = b, a
	}
	var out []string
	for _, name := range a {
		if _, ok := slices.BinarySearch(b, name); ok {
			out = append(out, name)
		}
	}
	return out
}
