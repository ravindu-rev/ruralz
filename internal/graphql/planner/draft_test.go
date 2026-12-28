// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
)

// draft is a supergraph that is made up from a seed, as composition would
// write it: a field has one type wherever it is, and from each subgraph that
// has an entity the keys lead to all others that resolve something of it, so
// each operation has a plan.
type draft struct {
	r *rand.Rand
	// alone is set where one subgraph alone resolves each field that has an
	// interface or a union.
	alone    bool
	graphs   int
	types    []*draftType
	entities []string
}

// draftType is an object type, an interface or a union.
type draftType struct {
	name string
	kind string // type, interface or union
	// in are the subgraphs that have an object type, and keys the keys of
	// each, none for a value type. stubs are those that resolve nothing but
	// the fields of a key by which they do not resolve the entity.
	in    []int
	keys  map[int][]string
	stubs map[int]bool
	// stands is the subgraph whose object type stands for the interface, or
	// -1.
	stands int
	// objects are the object types of an interface or a union in each
	// subgraph, and over the interfaces that an interface implements.
	objects map[int][]string
	over    []string
	fields  []*draftField
}

type draftField struct {
	name, arguments, to string
	// in are the subgraphs that resolve the field, external those that only
	// know it, and requires and provides what the subgraphs say of it. A
	// field that only a type in place of an interface has is in none.
	in       []int
	external []int
	requires map[int]string
	provides map[int]string
}

// has reports whether the subgraph g has the type.
func (t *draftType) has(g int) bool { return slices.Contains(t.in, g) || len(t.objects[g]) > 0 }

func (t *draftType) field(name string) *draftField {
	for _, f := range t.fields {
		if f.name == name {
			return f
		}
	}
	return nil
}

func (d *draft) of(name string) *draftType {
	for _, t := range d.types {
		if t.name == name {
			return t
		}
	}
	return nil
}

// chance is true for p of 100.
func (d *draft) chance(p int) bool { return d.r.IntN(100) < p }

// some returns those of in that a chance of p leaves.
func some[T any](d *draft, in []T, p int) []T {
	var out []T
	for _, v := range in {
		if d.chance(p) {
			out = append(out, v)
		}
	}
	return out
}

// leaves and links are the fields that types can have: each has one type
// wherever it is.
func leaves() []draftField {
	return []draftField{
		{name: "s0", to: "String"},
		{name: "s1", to: "String"},
		{name: "s2", to: "String!"},
		{name: "s3", to: "Int"},
		{name: "e0", to: "E"},
		{name: "e1", to: "[E!]"},
		{name: "a0", arguments: "(x: Int = 3, y: [String!])", to: "String"},
		{name: "a1", arguments: "(x: ID!)", to: "[String!]!"},
		{name: "a2", arguments: "(e: E = B, i: I)", to: "Float"},
	}
}

func links() []draftField {
	return []draftField{
		{name: "t0", to: "T0"},
		{name: "t1", to: "[T1!]!"},
		{name: "t2", arguments: "(x: Int)", to: "T2!"},
		{name: "t3", to: "[[T3]!]"},
		{name: "v0", to: "V"},
		{name: "v1", to: "[V]"},
		{name: "n0", to: "N"},
		{name: "n1", to: "[N!]!"},
		{name: "m0", arguments: "(x: Int = 1)", to: "M"},
		{name: "m1", to: "[M]"},
		{name: "l0", to: "L!"},
		{name: "l1", to: "[L]"},
		{name: "u0", to: "U"},
		{name: "u1", to: "[U!]"},
		{name: "q0", to: "Query"},
	}
}

// abstract are the names of the interfaces and the unions.
func abstract() []string { return []string{"L", "N", "M", "U"} }

func named(to string) string { return strings.Trim(to, "[]!") }

// newDraft makes a supergraph up.
func newDraft(r *rand.Rand, alone bool) *draft {
	d := &draft{r: r, alone: alone}
	d.graphs = 1 + r.IntN(4)
	for i := range 4 + r.IntN(2) {
		d.entity(fmt.Sprintf("T%d", i))
	}
	d.types = append(d.types, &draftType{name: "V", kind: "type", in: some(d, d.all(), 60), stands: -1})
	for _, name := range abstract() {
		d.over(name)
	}
	if n, l := d.of("N"), d.of("L"); d.chance(40) && len(n.objects) > 0 {
		// What N has in a subgraph is of L there too.
		n.over = []string{"L"}
		for g, os := range n.objects {
			l.objects[g] = append(slices.Clone(l.objects[g]), os...)
			slices.Sort(l.objects[g])
			l.objects[g] = slices.Compact(l.objects[g])
		}
	}
	d.value()
	for _, name := range d.entities {
		d.members(d.of(name))
	}
	for _, name := range d.entities {
		for _, f := range d.of(name).fields {
			d.provided(f)
		}
	}
	for _, name := range abstract() {
		if t := d.of(name); t.kind == "interface" {
			d.interfaces(t)
		}
	}
	d.implied()
	d.standIn()
	d.root("Query", "q")
	if d.chance(40) {
		d.root("Mutation", "do")
	}
	return d
}

func (d *draft) all() []int {
	all := make([]int, d.graphs)
	for i := range all {
		all[i] = i
	}
	return all
}

// entity makes an entity with its keys. One subgraph has every key that any
// has, so that each way goes through it at worst.
func (d *draft) entity(name string) {
	t := &draftType{name: name, kind: "type", in: some(d, d.all(), 65), keys: map[int][]string{}, stubs: map[int]bool{}, stands: -1}
	if len(t.in) == 0 {
		t.in = []int{d.r.IntN(d.graphs)}
	}
	kinds := []string{"id"}
	if d.chance(35) {
		kinds = append(kinds, []string{"code", "w { k }", "code w { k }"}[d.r.IntN(3)])
	}
	hub := t.in[d.r.IntN(len(t.in))]
	fields := map[string]*draftField{"id": {name: "id", to: "ID!"}, "code": {name: "code", to: "String!"}, "w": {name: "w", to: "W!"}}
	for _, g := range t.in {
		t.keys[g] = kinds
		if g != hub {
			if t.keys[g] = some(d, kinds, 60); len(t.keys[g]) == 0 {
				t.keys[g] = kinds[d.r.IntN(len(kinds)):][:1]
			}
			t.stubs[g] = len(t.keys[g]) == 1 && d.chance(8)
		}
		names := map[string]bool{}
		for _, k := range t.keys[g] {
			for f := range fields {
				names[f] = names[f] || slices.Contains(strings.Fields(k), f)
			}
		}
		for _, f := range [...]string{"id", "code", "w"} {
			// Some have the field of a key that is none of theirs.
			if names[f] || strings.Contains(strings.Join(kinds, " "), f) && !t.stubs[g] && d.chance(15) {
				fields[f].in = append(fields[f].in, g)
			}
		}
	}
	for _, f := range [...]string{"id", "code", "w"} {
		if len(fields[f].in) > 0 {
			t.fields = append(t.fields, fields[f])
		}
	}
	d.types = append(d.types, t)
	d.entities = append(d.entities, name)
}

// over makes the interface or the union called name over some entities.
// Subgraphs can have different ones of them.
func (d *draft) over(name string) {
	t := &draftType{name: name, kind: "interface", stands: -1, objects: map[int][]string{}}
	over := some(d, d.entities, 70)
	if name == "U" {
		t.kind = "union"
	}
	for g := range d.graphs {
		var here []string
		for _, of := range over {
			if d.of(of).has(g) && (name != "U" || len(here) == 0 || d.chance(75)) {
				here = append(here, of)
			}
		}
		if len(here) > 0 && d.chance(80) {
			t.objects[g] = here
		}
	}
	d.types = append(d.types, t)
}

// has reports whether the subgraph g has the type that a field returns.
func (d *draft) has(g int, to string) bool {
	switch name := named(to); name {
	case "String", "Int", "ID", "Float", "E", "W", "Query":
		return true
	default:
		t := d.of(name)
		return t != nil && t.has(g)
	}
}

// agree returns those of in that have an object type in common for a field of
// the type to, for one that several resolve has one value in all of them.
func (d *draft) agree(in []int, to string) []int {
	t := d.of(named(to))
	if t == nil || t.kind == "type" || len(in) == 0 {
		return in
	}
	all := t.objects[in[0]]
	var out []int
	for _, g := range in {
		left := slices.DeleteFunc(slices.Clone(all), func(of string) bool { return !slices.Contains(t.objects[g], of) })
		if len(left) > 0 {
			all = left
			out = append(out, g)
		}
	}
	return out
}

// single reports whether a field of the type to is for one subgraph alone.
func (d *draft) single(to string) bool { return d.alone && slices.Contains(abstract(), named(to)) }

// value gives the value type its fields, which are the same in all subgraphs.
func (d *draft) value() {
	t := d.of("V")
	if d.alone {
		t.in = t.in[:min(1, len(t.in))]
	}
	for _, f := range append([]draftField{{name: "a", to: "String"}, {name: "b", to: "String!"}, {name: "s0", to: "String"}}, some(d, links(), 20)...) {
		if named(f.to) == "V" || f.to == "Query" || slices.ContainsFunc(t.in, func(g int) bool { return !d.has(g, f.to) }) || len(d.agree(t.in, f.to)) < len(t.in) {
			continue
		}
		f.in = t.in
		t.fields = append(t.fields, &f)
	}
}

// members gives an entity its fields.
func (d *draft) members(t *draftType) {
	whole := slices.DeleteFunc(slices.Clone(t.in), func(g int) bool { return t.stubs[g] })
	for _, f := range append(some(d, leaves(), 45), some(d, links(), 35)...) {
		can := slices.DeleteFunc(slices.Clone(whole), func(g int) bool { return !d.has(g, f.to) })
		if len(can) == 0 || (f.to == "Query" || f.to == "[[T3]!]") && d.chance(90) {
			continue
		}
		f.in = []int{can[d.r.IntN(len(can))]}
		if d.chance(35) && !d.single(f.to) {
			f.in = append(some(d, can, 50), f.in...)
			slices.Sort(f.in)
			f.in = d.agree(slices.Compact(f.in), f.to)
		}
		t.fields = append(t.fields, &f)
	}
	for i := range 2 {
		d.required(t, whole, fmt.Sprintf("r%d", i))
	}
}

// set returns the text by which a field set names the field f, and "" for one
// that none can.
func (d *draft) set(f *draftField) string {
	to := d.of(named(f.to))
	switch {
	case to == nil && named(f.to) == "W":
		return f.name + " { k }"
	case to == nil && named(f.to) == "Query":
		return ""
	case to == nil:
		return f.name
	case to.kind != "type":
		return ""
	default:
		return f.name + " { " + to.fields[0].name + " }"
	}
}

// required gives t a field that needs others of another subgraph.
func (d *draft) required(t *draftType, in []int, name string) {
	g := in[d.r.IntN(len(in))]
	var from []*draftField
	for _, f := range t.fields {
		if f.arguments == "" && !slices.Contains(f.in, g) && d.has(g, f.to) && (len(f.requires) == 0 || d.chance(30)) && d.set(f) != "" {
			if to := d.of(named(f.to)); to == nil || slices.Contains(to.fields[0].in, g) {
				from = append(from, f)
			}
		}
	}
	if len(from) == 0 || d.chance(40) {
		return
	}
	var set []string
	for range 1 + d.r.IntN(2) {
		f := from[d.r.IntN(len(from))]
		if text := d.set(f); !slices.Contains(set, text) {
			set = append(set, text)
			if !slices.Contains(f.external, g) {
				f.external = append(f.external, g)
			}
		}
	}
	t.fields = append(t.fields, &draftField{name: name, to: "String", in: []int{g}, requires: map[int]string{g: strings.Join(set, " ")}})
}

// provided lets subgraphs that resolve the link f provide a field below it.
func (d *draft) provided(f *draftField) {
	t := d.of(named(f.to))
	if t == nil || len(t.keys) == 0 {
		return
	}
	for _, g := range f.in {
		for _, below := range t.fields {
			if below.to == "String" && below.arguments == "" && len(below.requires) == 0 && !slices.Contains(below.in, g) && t.has(g) && d.chance(25) {
				if !slices.Contains(below.external, g) {
					below.external = append(below.external, g)
				}
				if f.provides == nil {
					f.provides = map[int]string{}
				}
				f.provides[g] = below.name
				break
			}
		}
	}
}

// interfaces gives t the fields that all its object types have, and some
// subgraphs those that they only know from another one.
func (d *draft) interfaces(t *draftType) {
	over := map[string]bool{}
	for _, os := range t.objects {
		for _, o := range os {
			over[o] = true
		}
	}
	if len(over) == 0 {
		return
	}
	for _, f := range append(append([]draftField{{name: "id", to: "ID!"}, {name: "code", to: "String!"}}, leaves()...), links()...) {
		whole := true
		for o := range over {
			whole = whole && d.of(o).field(f.name) != nil
		}
		if !whole {
			continue
		}
		for g := range d.graphs {
			os := t.objects[g]
			here, known := len(os) > 0, true
			for _, o := range os {
				at := d.of(o).field(f.name)
				here = here && (slices.Contains(at.in, g) || slices.Contains(at.external, g) || d.chance(20))
				known = known && d.has(g, f.to)
			}
			if !here || !known || d.chance(15) {
				continue
			}
			f.in = append(f.in, g)
			for _, o := range os {
				if at := d.of(o).field(f.name); !slices.Contains(at.in, g) && !slices.Contains(at.external, g) {
					at.external = append(at.external, g)
				}
			}
		}
		if len(f.in) > 0 {
			t.fields = append(t.fields, &f)
		}
	}
	// A type without a field is in no schema.
	for g := range t.objects {
		if !slices.ContainsFunc(t.fields, func(f *draftField) bool { return slices.Contains(f.in, g) }) {
			delete(t.objects, g)
		}
	}
	if len(t.objects) == 0 {
		t.fields = nil
	}
}

// implied gives N the fields of L where it implements that, and drops what
// leads to an interface that a subgraph has no more.
func (d *draft) implied() {
	n, l := d.of("N"), d.of("L")
	if len(n.over) > 0 {
		for _, f := range l.fields {
			at := n.field(f.name)
			for _, g := range f.in {
				if len(n.objects[g]) == 0 {
					continue
				}
				if at == nil {
					at = &draftField{name: f.name, arguments: f.arguments, to: f.to}
					n.fields = append(n.fields, at)
				}
				if !slices.Contains(at.in, g) {
					at.in = append(at.in, g)
					slices.Sort(at.in)
				}
			}
		}
		if !slices.ContainsFunc(d.all(), func(g int) bool { return n.has(g) && l.has(g) }) {
			n.over = nil
		}
	}
	for again := true; again; {
		again = false
		for _, t := range d.types {
			for _, f := range t.fields {
				gone := func(g int) bool { return g >= 0 && !d.has(g, f.to) }
				f.in, f.external = slices.DeleteFunc(slices.Clone(f.in), gone), slices.DeleteFunc(slices.Clone(f.external), gone)
			}
			had := len(t.fields)
			t.fields = slices.DeleteFunc(t.fields, func(f *draftField) bool {
				// What a type of an interface has not, that has not either,
				// and a value type has each field wherever it is.
				return len(f.in) == 0 || t.name == "V" && len(f.in) < len(t.in) || t == l && len(n.over) > 0 && n.field(f.name) == nil ||
					t.kind == "interface" && slices.ContainsFunc(d.objects(t.name), func(of string) bool { return d.of(of).field(f.name) == nil })
			})
			again = again || len(t.fields) < had
			for g := range t.objects {
				if t.kind == "interface" && !slices.ContainsFunc(t.fields, func(f *draftField) bool { return slices.Contains(f.in, g) }) {
					delete(t.objects, g)
					again = true
				}
			}
			if t == n && slices.ContainsFunc(d.objects("N"), func(of string) bool { return !slices.Contains(d.objects("L"), of) }) {
				n.over = nil
			}
		}
	}
}

// standIn lets an object type of a subgraph stand for the interface N, with
// fields of its own that all object types of N then have.
func (d *draft) standIn() {
	t := d.of("N")
	if len(t.objects) == 0 || len(t.over) > 0 || t.field("id") == nil || d.chance(60) {
		return
	}
	free := -1
	for g := range d.graphs {
		if !slices.ContainsFunc(d.objects("N"), func(of string) bool { return d.of(of).has(g) }) && !t.has(g) {
			free = g
		}
	}
	if free < 0 {
		return
	}
	for g := range t.objects {
		// Every subgraph with the interface resolves all its object types by
		// its key.
		for _, of := range d.objects("N") {
			if o := d.of(of); !slices.Contains(t.objects[g], of) || !slices.Contains(o.keys[g], "id") || o.stubs[g] || !slices.Contains(t.field("id").in, g) {
				return
			}
		}
	}
	t.stands, t.keys = free, map[int][]string{free: {"id"}}
	for g := range t.objects {
		t.keys[g] = []string{"id"}
	}
	t.in = []int{free}
	t.field("id").in = append(t.field("id").in, free)
	for _, f := range [...]draftField{{name: "x0", to: "String"}, {name: "x1", arguments: "(x: Int)", to: "[Int]"}, {name: "x2", to: "V"}, {name: "x3", to: "N"}} {
		if !d.has(free, f.to) || d.chance(25) {
			continue
		}
		f.in = []int{free}
		t.fields = append(t.fields, &f)
		for _, of := range d.objects("N") {
			d.of(of).fields = append(d.of(of).fields, &draftField{name: f.name, arguments: f.arguments, to: f.to, in: []int{-1}})
		}
	}
}

// objects returns the object types of an interface or a union in the whole
// graph.
func (d *draft) objects(name string) []string {
	in := map[string]bool{}
	for _, os := range d.of(name).objects {
		for _, o := range os {
			in[o] = true
		}
	}
	return slices.Sorted(maps.Keys(in))
}

// root makes a root type, whose fields begin with prefix.
func (d *draft) root(name, prefix string) {
	t := &draftType{name: name, kind: "type", in: d.all(), stands: -1}
	for _, f := range links() {
		can := slices.DeleteFunc(d.all(), func(g int) bool { return !d.has(g, f.to) || f.to == "Query" || f.to == "[[T3]!]" && d.chance(90) })
		if len(can) == 0 {
			continue
		}
		f.in = []int{can[d.r.IntN(len(can))]}
		if (d.chance(30) || name == "Query" && named(f.to) == "V") && !d.single(f.to) {
			f.in = d.agree(can, f.to)
		}
		f.name = prefix + f.name
		if d.chance(40) {
			d.provided(&f)
		}
		t.fields = append(t.fields, &f)
	}
	t.in = slices.DeleteFunc(t.in, func(g int) bool {
		return name != "Query" && !slices.ContainsFunc(t.fields, func(f *draftField) bool { return slices.Contains(f.in, g) })
	})
	d.types = append(d.types, t)
}

// sdl writes the supergraph.
func (d *draft) sdl() string {
	var b strings.Builder
	b.WriteString("schema @link(url: \"https://specs.apollo.dev/link/v1.0\") @link(url: \"https://specs.apollo.dev/join/v0.5\", for: EXECUTION) { query: Query")
	if d.of("Mutation") != nil {
		b.WriteString(" mutation: Mutation")
	}
	b.WriteString(" }\nenum join__Graph {")
	everywhere := ""
	for g := range d.graphs {
		fmt.Fprintf(&b, " G%d @join__graph(name: \"g%d\", url: \"http://g%d.example/graphql\")", g, g, g)
		everywhere += fmt.Sprintf(" @join__type(graph: G%d)", g)
	}
	fmt.Fprintf(&b, " }\nenum E%s { A B C }\ninput I%s { n: Int = 2, l: [E!], i: I }\ntype W%s { k: String! }\n", everywhere, everywhere, everywhere)
	for _, t := range d.types {
		if heads, over := d.heads(t); len(heads) > 0 {
			b.WriteString(t.kind + " " + t.name)
			if len(over) > 0 {
				b.WriteString(" implements " + strings.Join(over, " & "))
			}
			b.WriteString(" " + strings.Join(heads, " "))
			if t.kind == "union" {
				b.WriteString(" = " + strings.Join(d.objects(t.name), " | ") + "\n")
				continue
			}
			b.WriteString(" {\n")
			for _, f := range t.fields {
				b.WriteString("  " + f.sdl() + "\n")
			}
			b.WriteString("}\n")
		}
	}
	return b.String()
}

// heads returns the directives of t and the interfaces that it implements.
func (d *draft) heads(t *draftType) (heads, over []string) {
	for g := range d.graphs {
		if !t.has(g) {
			continue
		}
		if len(t.keys[g]) == 0 {
			heads = append(heads, fmt.Sprintf("@join__type(graph: G%d)", g))
		}
		for _, k := range t.keys[g] {
			more := ""
			if t.stands == g {
				more = ", isInterfaceObject: true"
			}
			if t.stubs[g] {
				more = ", resolvable: false"
			}
			heads = append(heads, fmt.Sprintf("@join__type(graph: G%d, key: %q%s)", g, k, more))
		}
		for _, name := range abstract() {
			of := d.of(name)
			switch {
			case t.kind == "union" && t == of:
				for _, o := range t.objects[g] {
					heads = append(heads, fmt.Sprintf("@join__unionMember(graph: G%d, member: %q)", g, o))
				}
			case of.kind == "interface" && of.has(g) && (slices.Contains(of.objects[g], t.name) || slices.Contains(t.over, name)):
				heads = append(heads, fmt.Sprintf("@join__implements(graph: G%d, interface: %q)", g, name))
				if !slices.Contains(over, name) {
					over = append(over, name)
				}
			default:
			}
		}
	}
	return heads, over
}

// sdl writes the field.
func (f *draftField) sdl() string {
	var b strings.Builder
	b.WriteString(f.name + f.arguments + ": " + f.to)
	for _, g := range f.in {
		if g < 0 {
			b.WriteString(" @join__field")
			continue
		}
		fmt.Fprintf(&b, " @join__field(graph: G%d", g)
		if s := f.requires[g]; s != "" {
			fmt.Fprintf(&b, ", requires: %q", s)
		}
		if s := f.provides[g]; s != "" {
			fmt.Fprintf(&b, ", provides: %q", s)
		}
		b.WriteString(")")
	}
	for _, g := range f.external {
		if !slices.Contains(f.in, g) {
			fmt.Fprintf(&b, " @join__field(graph: G%d, external: true)", g)
		}
	}
	return b.String()
}
