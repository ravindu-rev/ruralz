// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// load is what the planner has to look at wherever an operation selects
// something of a type. It asks each subgraph it knows about each field, and
// notes down the jumps between all of them for each place, so an operation is
// planned with the subgraphs alone that it can need. These are given by their
// places in Subgraphs.
type load struct {
	// name is that of the type, and number its place among those of the
	// supergraph.
	name   string
	number int
	// always are the subgraphs that take part in a plan whatever is selected
	// of the type, and fields has what the plan takes for a field of it.
	always []int
	fields map[string]need
	// ways are the ways between all the subgraphs by the keys of the type,
	// and of each object type of an interface or a union.
	ways []*ways
	// lost is set for a type that some subgraph has without a way to a
	// second one that a third has a way to. The planner then looks through
	// the subgraphs that have the field above, and for each of them through
	// those that have the field above that. homes counts, for the fields
	// that lead to such a type, the subgraphs that have them.
	lost  bool
	homes map[string]int
	// objects are the object types that an interface or a union has in each
	// subgraph that has it, and among those it has in any, with the ones
	// that clients do not see. stands has the subgraphs where an object type
	// stands for it.
	objects map[int][]*load
	among   map[*load]bool
	stands  map[int]bool
	// returns are the subgraphs that the planner may ask for a field, for
	// those of an interface or a union, and itself those that resolve a
	// field of an interface by themselves, for it and for each object type
	// that they have of it.
	returns map[string][]returned
	itself  map[string]map[int]bool
	// nodes has the subgraphs that resolve each field, with true for those
	// that need no @requires for it.
	nodes map[string]map[int]bool
}

// returned is a subgraph that has a field with an interface or a union. object
// is the object type that the field has there instead, nil for none. root is
// set where a request to the subgraph can begin at the type with the field,
// and by has the fields of it that provide this one where it does not resolve
// it.
type returned struct {
	graph  int
	object *load
	root   bool
	by     []Coordinate
}

// need is what a plan takes for a field: the subgraphs in, which resolve it,
// on an interface also for any object type of it, with those that these need
// something of for that by a @requires. on are the types that have the fields.
type need struct {
	in []int
	on []asked
}

// asked says that the subgraphs in resolve fields of a type that a plan takes,
// and in how many selection sets of it that the operation does not have.
type asked struct {
	on   *load
	in   []int
	more int
}

// loader works out the loads of the types of a supergraph.
type loader struct {
	r     *reader
	loads map[string]*load
	ways  map[string]*ways
	// nodes are the subgraphs that resolve each field of each type, with
	// true for those that need no @requires for it.
	nodes map[string]map[string]map[int]bool
	// provided are the fields that a subgraph has below those that provide
	// them, and roots the types that a request to each can begin at.
	provided map[provided][]Coordinate
	roots    []map[string]bool
	// under are the types that implement each interface.
	under map[string][]string
	// with, all, astray and leads hold what has, always, lost and leadsAstray
	// worked out.
	with   map[string][]int
	all    map[string][]int
	astray map[string]bool
	leads  map[string]bool
}

// provided is a field of a type in a subgraph.
type provided struct {
	graph     int
	on, field string
}

// weigh works out the loads of the types with fields, and gives those that
// clients see in s theirs.
func (r *reader) weigh(s *Supergraph) {
	l := &loader{
		r: r, loads: map[string]*load{}, ways: map[string]*ways{}, nodes: nodes(s), provided: r.provided(), under: map[string][]string{},
		with: map[string][]int{}, all: map[string][]int{}, astray: map[string]bool{}, leads: map[string]bool{},
	}
	for i := range s.Subgraphs {
		roots := map[string]bool{}
		for _, n := range s.Subgraphs[i].Roots {
			roots[n.Type] = true
		}
		l.roots = append(l.roots, roots)
	}
	for number, name := range r.order {
		t := r.types[name]
		if !t.composite() {
			continue
		}
		for _, i := range t.def.Interfaces {
			l.under[i.Name] = append(l.under[i.Name], name)
		}
		l.loads[name] = &load{name: name, number: number, nodes: l.nodes[name]}
		if w := waysOf(s.Subgraphs, name, l.has(name)); len(w.stops) > 0 {
			l.ways[name] = w
		}
	}
	for name, of := range l.loads {
		of.always, of.lost = l.always(name), l.lost(name)
		l.spread(of)
		for _, on := range either(name, r.types[name]) {
			if w := l.ways[on]; w != nil {
				of.ways = append(of.ways, w)
			}
		}
		t := s.schema.types[name]
		if t == nil {
			continue
		}
		t.load = of
		for i := range t.def.Fields {
			f := &t.def.Fields[i]
			if n := l.need(name, f.Name); len(n.in) > 0 {
				if of.fields == nil {
					of.fields = map[string]need{}
				}
				of.fields[f.Name] = n
			}
			if l.leadsAstray(f.Type.Named()) {
				if of.homes == nil {
					of.homes = map[string]int{}
				}
				of.homes[f.Name] = l.homes(name, f.Name)
			}
		}
	}
}

// provided returns the fields that each subgraph has below others that provide
// them, those of an interface for each object type of it as well.
func (r *reader) provided() map[provided][]Coordinate {
	out := map[provided][]Coordinate{}
	for i, g := range r.graphs {
		for _, m := range g.members {
			for name, f := range m.fields {
				if f.provides == nil {
					continue
				}
				_ = r.walkSet(g, f.typ.Named(), f.provides.selections, func(on string, s *syntax.Selection) {
					for _, on := range either(on, r.types[on]) {
						at := provided{i, on, s.Name}
						out[at] = append(out[at], Coordinate{i, m.def.Name, name})
					}
				})
			}
		}
	}
	return out
}

// either returns the name of the type t with those of its objects, each once.
func either(name string, t *typ) []string {
	if t.def.Kind == syntax.ObjectDefinition {
		return t.objects
	}
	return append([]string{name}, t.objects...)
}

// members returns the types of g that say what it has of the type called
// name: that type, and each object type that stands for an interface of it.
func (l *loader) members(g *graph, name string) []*member {
	var out []*member
	if m := g.members[name]; m != nil {
		out = append(out, m)
	}
	if t := l.r.types[name]; t.def.Kind == syntax.ObjectDefinition {
		for _, i := range t.def.Interfaces {
			if m := g.members[i.Name]; m != nil && m.standsIn {
				out = append(out, m)
			}
		}
	}
	return out
}

// has returns the subgraphs that have something of the type called name.
func (l *loader) has(name string) []int {
	in, ok := l.with[name]
	if !ok {
		for i, g := range l.r.graphs {
			if len(l.members(g, name)) > 0 {
				in = append(in, i)
			}
		}
		l.with[name] = in
	}
	return in
}

// everywhere reports whether every subgraph that has the type called name
// resolves the leaf f of it, and by itself. Whichever subgraph returned the
// object has the value then, and no other one has to take part for it.
func (l *loader) everywhere(name string, f *syntax.FieldDefinition) bool {
	if t := l.r.types[f.Type.Named()]; t != nil && t.composite() || l.r.isRoot(name) {
		return false
	}
	for _, i := range l.has(name) {
		ms := l.members(l.r.graphs[i], name)
		if len(ms) != 1 || ms[0].standsIn {
			return false
		}
		if v := ms[0].fields[f.Name]; v == nil || v.external || v.requires != nil {
			return false
		}
	}
	t := l.r.types[name]
	return t.def.Kind != syntax.InterfaceDefinition || !slices.ContainsFunc(t.objects, func(object string) bool {
		return !l.everywhere(object, l.r.types[object].fields[f.Name])
	})
}

// need returns what a plan takes for the field called field of the type called
// name.
func (l *loader) need(name, field string) need {
	type place struct{ on, field string }
	seen := map[place]bool{}
	var n need
	of := func(on string) *asked {
		to := l.loads[on]
		i := slices.IndexFunc(n.on, func(a asked) bool { return a.on == to })
		if i < 0 {
			i = len(n.on)
			n.on = append(n.on, asked{on: to})
		}
		return &n.on[i]
	}
	next := []place{{name, field}}
	for len(next) > 0 {
		at := next[len(next)-1]
		next = next[:len(next)-1]
		if seen[at] {
			continue
		}
		seen[at] = true
		if at.on != name {
			n.in = append(n.in, l.always(at.on)...)
		}
		t := l.r.types[at.on]
		if l.everywhere(at.on, t.fields[at.field]) {
			continue
		}
		if t.def.Kind == syntax.InterfaceDefinition {
			for _, object := range t.objects {
				next = append(next, place{object, at.field})
			}
		}
		for _, i := range l.has(at.on) {
			g := l.r.graphs[i]
			needs := func(on string, s *syntax.Selection) {
				next = append(next, place{on, s.Name})
				if len(s.Selections) > 0 {
					of(l.r.types[on].fields[s.Name].Type.Named()).more++
				}
			}
			for _, m := range l.members(g, at.on) {
				v := m.fields[at.field]
				if v == nil || v.external {
					continue
				}
				n.in = append(n.in, i)
				asks := of(at.on)
				asks.in = append(asks.in, i)
				if v.requires != nil {
					_ = l.r.walkSet(g, at.on, v.requires.selections, needs)
				}
			}
		}
	}
	n.in = ascending(n.in)
	for i := range n.on {
		n.on[i].in = ascending(n.on[i].in)
	}
	return n
}

// ascending returns the numbers of in, each once, in their order.
func ascending(in []int) []int {
	slices.Sort(in)
	return slices.Clip(slices.Compact(in))
}

// always returns the subgraphs that take part in a plan wherever something of
// the type called name is selected. There are none for most types. Those that
// the ways between others go through take part, and all that have the type
// where some way takes a jump to a longer key, or where an object type stands
// for an interface, since the subgraph that has it does not know which type an
// object is of.
func (l *loader) always(name string) []int {
	in, ok := l.all[name]
	if ok {
		return in
	}
	if w := l.ways[name]; w != nil {
		hubs, longer := w.hubs()
		for i, is := range hubs {
			if is {
				in = append(in, w.stops[i].graph)
			}
		}
		if longer {
			in = append(in, l.has(name)...)
		}
	}
	t := l.r.types[name]
	over := []string{name}
	for _, i := range t.def.Interfaces {
		over = append(over, i.Name)
	}
	for _, i := range over {
		if slices.ContainsFunc(l.r.graphs, func(g *graph) bool { return g.members[i] != nil && g.members[i].standsIn }) {
			in = append(append(in, l.has(i)...), l.has(name)...)
		}
	}
	if t.def.Kind == syntax.InterfaceDefinition {
		for _, object := range t.objects {
			in = append(in, l.always(object)...)
		}
	}
	in = ascending(in)
	l.all[name] = in
	return in
}

// lost is load.lost for the type called name.
func (l *loader) lost(name string) bool {
	is, ok := l.astray[name]
	if ok {
		return is
	}
	if w := l.ways[name]; w != nil {
		into := make([]bool, len(w.stops))
		for _, jumps := range w.jumps() {
			for _, j := range jumps {
				into[j.to] = true
			}
		}
		is = len(w.others) > 0 && slices.Contains(into, true)
		for from := range w.stops {
			for to, jumped := range w.lengths(source{from, -1}, true, nil) {
				is = is || jumped == 0 && to != from && into[to]
			}
		}
	}
	l.astray[name] = is
	return is
}

// leadsAstray reports whether the type called name, or an object type of it,
// is lost.
func (l *loader) leadsAstray(name string) bool {
	is, ok := l.leads[name]
	if !ok {
		t := l.r.types[name]
		is = t != nil && slices.ContainsFunc(either(name, t), l.lost)
		l.leads[name] = is
	}
	return is
}

// homes returns how many subgraphs have the field called field of the type
// called name, on an interface that of any object type of it, whether or not
// they resolve it.
func (l *loader) homes(name, field string) int {
	n := 0
	for _, g := range l.r.graphs {
		if slices.ContainsFunc(either(name, l.r.types[name]), func(on string) bool {
			return slices.ContainsFunc(l.members(g, on), func(m *member) bool { return m.fields[field] != nil })
		}) {
			n++
		}
	}
	return n
}

// nodes returns which subgraphs resolve each field of each type, as the
// planner is told.
func nodes(s *Supergraph) map[string]map[string]map[int]bool {
	out := map[string]map[string]map[int]bool{}
	for i := range s.Subgraphs {
		g := &s.Subgraphs[i]
		for _, ns := range [...][]Node{g.Roots, g.Children} {
			for _, n := range ns {
				if out[n.Type] == nil {
					out[n.Type] = map[string]map[int]bool{}
				}
				for _, f := range n.Fields {
					if out[n.Type][f] == nil {
						out[n.Type][f] = map[int]bool{}
					}
					out[n.Type][f][i] = true
				}
			}
		}
		for _, r := range g.Requires {
			if in := out[r.Type][r.Field]; in[i] {
				in[i] = false
			}
		}
	}
	return out
}

// spread works out what says how the planner writes a selection on the type
// of the load of: what it is of, and where its fields come from.
func (l *loader) spread(of *load) {
	t := l.r.types[of.name]
	for i := range t.def.Fields {
		f := &t.def.Fields[i]
		to := l.r.types[f.Type.Named()]
		if to == nil || !to.composite() || to.def.Kind == syntax.ObjectDefinition {
			continue
		}
		if of.returns == nil {
			of.returns = map[string][]returned{}
		}
		for i := range l.r.graphs {
			_, resolves := of.nodes[f.Name][i]
			by := l.provided[provided{i, of.name, f.Name}]
			if !resolves && by == nil {
				continue
			}
			in := returned{graph: i, object: l.instead(i, of.name, f.Name), root: l.roots[i][of.name]}
			if !resolves {
				in.by = by
			}
			of.returns[f.Name] = append(of.returns[f.Name], in)
		}
	}
	if t.def.Kind == syntax.ObjectDefinition {
		return
	}
	of.objects, of.among, of.stands, of.itself = map[int][]*load{}, map[*load]bool{}, map[int]bool{}, map[string]map[int]bool{}
	for _, o := range t.objects {
		of.among[l.loads[o]] = true
	}
	for i, objects := range l.objects(of.name) {
		of.objects[i] = []*load{}
		for _, o := range objects {
			of.objects[i] = append(of.objects[i], l.loads[o])
		}
		of.stands[i] = l.r.graphs[i].members[of.name].standsIn
		for j := range t.def.Fields {
			f := t.def.Fields[j].Name
			_, here := of.nodes[f][i]
			if !here || slices.ContainsFunc(objects, func(on string) bool { return !l.nodes[on][f][i] }) {
				continue
			}
			if of.itself[f] == nil {
				of.itself[f] = map[int]bool{}
			}
			of.itself[f][i] = true
		}
	}
}

// instead returns the object type that the field called field of the type
// called on has in the subgraph i, or nil where it is not an object type.
func (l *loader) instead(i int, on, field string) *load {
	for _, m := range l.members(l.r.graphs[i], on) {
		if f := m.fields[field]; f != nil && l.r.types[f.typ.Named()].def.Kind == syntax.ObjectDefinition {
			return l.loads[f.typ.Named()]
		}
	}
	return nil
}

// objects returns the object types that the interface or union called name
// has in each subgraph.
func (l *loader) objects(name string) map[int][]string {
	t := l.r.types[name]
	out := map[int][]string{}
	for i, g := range l.r.graphs {
		m := g.members[name]
		switch {
		case m == nil:
		case m.standsIn:
			out[i] = t.objects
		case t.def.Kind == syntax.UnionDefinition:
			out[i] = m.unites
		default:
			var in []string
			for _, of := range l.under[name] {
				o := g.members[of]
				if o == nil || !slices.Contains(o.interfaces, name) {
					continue
				}
				// What stands for an interface of its own does so for each
				// object type of it.
				if o.standsIn {
					in = append(in, l.r.types[of].objects...)
				} else if o.object() {
					in = append(in, of)
				}
			}
			slices.Sort(in)
			out[i] = slices.Compact(in)
		}
	}
	return out
}
