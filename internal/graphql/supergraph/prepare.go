// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"crypto/sha256"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// Prepared is an operation that is valid against the supergraph, in the form
// the planner takes it, with what one request brings to it.
//
// Its text holds nothing but names, types and structure. Every fragment
// stands where it was spread, what @skip and @include leave out is gone, what
// a selection set asks for twice stands in it once, and each value the client
// wrote became a variable, so that requests which differ in values alone
// share a plan, and no text of a client's comes to stand in one.
type Prepared struct {
	// Type is what the operation does.
	Type syntax.OperationType
	// Text is the operation, without a name.
	Text string
	// Variables are the values of the variables that Text declares, as JSON
	// texts by the names of these. One without a value is not there, and none
	// is from PrepareAny.
	Variables map[string][]byte
	// Renames are the response keys of Text that are not those the client
	// asked for, in the order of the text. A plan selects the fields of keys
	// under their own names, where a client may have put another field.
	Renames []Rename
	// Introspected are the root fields of Text that stand for a __schema or
	// a __type.
	Introspected []Introspected
	// Points is the complexity of the operation.
	Points int

	measure measure
}

// Rename says that Text has the response key Key for the client's Client.
type Rename struct {
	Key    string
	Client string
}

// Introspected says that Text has a __typename under the response key Key for
// a field that reads the schema, whose value is the JSON text Value, nil from
// PrepareAny.
type Introspected struct {
	Key   string
	Value []byte
}

// PlanKey returns the SHA-256 of what two operations have in common that one
// plan of a supergraph serves.
func (p *Prepared) PlanKey() [sha256.Size]byte {
	h := sha256.New()
	// A hash never fails. No text has a line end, so no two of them run
	// into each other.
	line := func(parts ...string) {
		for _, s := range parts {
			_, _ = io.WriteString(h, s)
		}
		_, _ = io.WriteString(h, "\n")
	}
	line(p.Text)
	for _, r := range p.Renames {
		line(r.Key, ":", r.Client)
	}
	for _, f := range p.Introspected {
		line(f.Key)
	}
	return [sha256.Size]byte(h.Sum(nil))
}

const (
	// placeholder is the response key of the __typename that stands in a
	// selection set of which nothing else is left. The planner selects it
	// and leaves it out of the result.
	placeholder = "__internal_typename"
	// selectionBytes is what each field, spread and inline fragment of an
	// operation takes from the budget, once for each place it stands in when
	// every fragment does where it is spread: about what comparing it and
	// writing it anew hold of it (target).
	selectionBytes = 128
	// longName is the length from which a name that the client made up, a
	// response key or that of a variable, has another one in the text. The
	// planner writes the keys on the way to a field into the place of each.
	longName = 64
)

// Prepare checks o against the supergraph and the limits l, with the JSON
// object variables that the request gives, nil for none, and returns it as
// the planner takes it. It checks everything that needs no subgraph: the
// limits that hold in both modes, the rules of the GraphQL specification, the
// types of the variables and the complexity. What it writes for the request
// it takes from b first. Its error is a *graphql.Error, or what the reserve
// function of b returned.
func (s *Supergraph) Prepare(o *graphql.Operation, variables []byte, l graphql.Limits, b *graphql.Budget) (*Prepared, error) {
	c := newChecker(s.schema, o, b)
	if err := l.Check(o); err != nil {
		return nil, err
	}
	if err := c.document(); err != nil {
		return nil, err
	}
	if err := c.coerce(variables); err != nil {
		return nil, err
	}
	return s.prepare(c, l)
}

// PrepareAny returns o as Prepare does before there is a request: with every
// selection that a variable could leave out, and with the size of a list that
// a variable without a default gives taken for unsized. A document of a
// Bundle that it takes is one that Prepare takes with variables of the right
// types that ask for no more. Its error is that of Prepare.
func (s *Supergraph) PrepareAny(o *graphql.Operation, l graphql.Limits, b *graphql.Budget) (*Prepared, error) {
	c := newChecker(s.schema, o, b)
	if err := l.Check(o); err != nil {
		return nil, err
	}
	if err := c.document(); err != nil {
		return nil, err
	}
	return s.prepare(c, l)
}

// prepare returns the operation that c found valid, with its values unless
// there are none yet.
func (s *Supergraph) prepare(c *checker, l graphql.Limits) (*Prepared, error) {
	points, selections := c.complexity(l.DefaultListSize)
	if err := l.CheckComplexity(c.o, points); err != nil {
		return nil, err
	}
	// The work from here on is on the operation with its fragments in their
	// places, which may be far larger than its document and, by fragments
	// that hold hardly a field, than its points.
	if err := c.budget.Take(selections * selectionBytes); err != nil {
		return nil, err
	}
	if err := c.merge(); err != nil {
		return nil, err
	}
	b := &builder{
		c: c, keys: s.renames(c.o), told: map[string]bool{}, left: map[*syntax.Selection]bool{}, texts: map[*selected]string{},
		scopes: map[*typ]*scope{}, given: map[string]int{}, taken: map[string]bool{}, body: tokens{output: output{budget: c.budget}},
	}
	for name := range c.variables {
		b.taken[name] = true
	}
	def := c.o.Definition
	on := c.schema.types[c.schema.roots[def.Type]]
	var root level
	b.collect(&root, b.scope(on), def.Selections)
	b.write(&root)
	head := output{budget: c.budget, err: b.body.err}
	b.head(&head, def.Type)
	if head.err != nil {
		return nil, head.err
	}
	p := &Prepared{
		Type: def.Type, Text: string(head.buf) + string(b.body.buf), Renames: b.renamed, Points: points,
		measure: measure{s: s, c: c, texts: b.texts, head: string(head.buf), root: &root, on: on},
	}
	for _, n := range b.introspected {
		p.Introspected = append(p.Introspected, Introspected{Key: b.key(n.field)})
	}
	if c.values == nil {
		return p, nil
	}
	if err := b.introspect(p.Introspected); err != nil {
		return nil, err
	}
	p.Variables = make(map[string][]byte, len(b.declared))
	for _, d := range b.declared {
		if text, ok := c.values.get(d.value); ok {
			p.Variables[d.name] = text
		}
	}
	return p, nil
}

// renames returns the response keys of o that Text does not have, with those
// it has instead. The planner adds fields to an operation, such as those of a
// key, under their own names, so a client must not have another field under
// one of these names, or the same with arguments. Long keys have short ones.
func (s *Supergraph) renames(o *graphql.Operation) map[string]string {
	keys, clash := map[string]bool{}, map[string]string{}
	var order []string
	var visit func(ss []syntax.Selection)
	visit = func(ss []syntax.Selection) {
		for i := range ss {
			f := &ss[i]
			if f.Kind == syntax.Field {
				key := f.ResponseKey()
				keys[key] = true
				alias, same := key != f.Name, key == f.Name && len(f.Arguments) == 0
				if _, ok := clash[key]; !ok && (!same && s.added[key] || alias && (strings.HasPrefix(key, "__") || len(key) > longName)) {
					clash[key] = ""
					order = append(order, key)
				}
			}
			visit(f.Selections)
		}
	}
	visit(o.Definition.Selections)
	for _, f := range o.Fragments {
		visit(f.Selections)
	}
	// numbers has the last number that went to a name, so that many keys of
	// one name do not count up from the first each.
	numbers := map[string]int{}
	for _, key := range order {
		base := strings.TrimLeft(key, "_") + "_"
		if len(base) > longName {
			base = "k_"
		}
		n := numbers[base] + 1
		for keys[base+strconv.Itoa(n)] || s.added[base+strconv.Itoa(n)] {
			n++
		}
		numbers[base] = n
		clash[key] = base + strconv.Itoa(n)
		keys[clash[key]] = true
	}
	return clash
}

// scope says for which objects of a level a selection is: those that are of
// each of its types. The first is the type of the level, and the last one has
// the fields that are selected, so in the text it is the innermost fragment.
// Fragments can repeat each other's conditions without end, and a scope has
// each at most once.
type scope struct {
	types []*typ
	// within are the scopes of the fragments met in this one, by their
	// types.
	within map[*typ]*scope
}

// scope returns the scope of all objects of a level of the type t.
func (b *builder) scope(t *typ) *scope {
	s := b.scopes[t]
	if s == nil {
		s = &scope{types: []*typ{t}}
		b.scopes[t] = s
	}
	return s
}

// fragment returns the scope of what a fragment on the type to selects in s,
// nil when no object is of all the types.
func (b *builder) fragment(s *scope, to *typ) *scope {
	in, ok := s.within[to]
	if !ok {
		in = b.narrow(s, to)
		if s.within == nil {
			s.within = map[*typ]*scope{}
		}
		s.within[to] = in
	}
	return in
}

// narrow works out fragment.
func (b *builder) narrow(s *scope, to *typ) *scope {
	level, last := s.types[0], s.types[len(s.types)-1]
	if to == last || last.implements(to) {
		return s
	}
	some, all := false, true
	for _, object := range level.objects {
		if slices.ContainsFunc(s.types, func(t *typ) bool { return !t.among[object] }) {
			continue
		}
		if to.among[object] {
			some = true
		} else {
			all = false
		}
	}
	switch {
	case !some:
		return nil
	case all && to.def.Kind == syntax.UnionDefinition:
		// A union has no field that has to be selected on it.
		return s
	default:
	}
	in := &scope{types: []*typ{level}}
	if to.def.Kind != syntax.ObjectDefinition {
		// The conditions that go on beside to, but for those it implies.
		for _, t := range s.types[1:] {
			if t != to && t != level && !to.implements(t) && !level.implements(t) {
				in.types = append(in.types, t)
			}
		}
		slices.SortFunc(in.types[1:], func(a, b *typ) int { return strings.Compare(a.def.Name, b.def.Name) })
	}
	if to != level || len(in.types) > 1 {
		in.types = append(in.types, to)
	}
	return in
}

// implements reports whether t is of the type to wherever it stands, with
// all the fields of it.
func (t *typ) implements(to *typ) bool {
	if t.def.Kind == syntax.ObjectDefinition {
		return to.among[t.def.Name]
	}
	return slices.ContainsFunc(t.def.Interfaces, func(i syntax.NamedType) bool { return i.Name == to.def.Name })
}

// level is a selection set of the text. What is in it has the order of its
// first places in the operation.
type level struct {
	nodes []*node
	// at finds a node once there are more than a few.
	at map[id]*node
}

// node is a field or a fragment of the text, with what is under it.
type node struct {
	id
	// field is what the first of the fields that came together here selects,
	// nil for a fragment.
	field *selected
	under level
}

// id tells the nodes of a level apart: the fields by their response keys and
// by the directives that go to a subgraph with them, and the fragments by
// their types.
type id struct {
	key, directives int
	on              string
}

// few is how many nodes of a level are looked through one by one.
const few = 8

// node returns the node i of l, which is new if there was none.
func (l *level) node(i id) *node {
	if n := l.at[i]; n != nil {
		return n
	}
	if l.at == nil {
		for _, n := range l.nodes {
			if n.id == i {
				return n
			}
		}
	}
	n := &node{id: i}
	l.nodes = append(l.nodes, n)
	switch {
	case l.at != nil:
		l.at[i] = n
	case len(l.nodes) > few:
		l.at = make(map[id]*node, 2*len(l.nodes))
		for _, of := range l.nodes {
			l.at[of.id] = of
		}
	default:
	}
	return n
}

// field returns the node of the field f in the scope in of l.
func (l *level) field(in *scope, f *selected) *node {
	for _, t := range in.types[1:] {
		l = &l.node(id{on: t.def.Name}).under
	}
	n := l.node(id{key: f.key, directives: f.directives})
	if n.field == nil {
		n.field = f
	}
	return n
}

// builder writes the operation of a Prepared: collect puts the selections
// that are left of it together, and write writes them.
type builder struct {
	c *checker
	// keys holds the response keys that are renamed, with those they have in
	// the text, renamed those that the text has, and told which these are.
	keys    map[string]string
	renamed []Rename
	told    map[string]bool
	// left says whether the directives of a selection leave it in, for those
	// that have directives, and texts holds the texts of the fields without
	// what is under them. Both are worked out once.
	left  map[*syntax.Selection]bool
	texts map[*selected]string
	// scopes are the scopes of whole levels, by their types.
	scopes map[*typ]*scope
	// introspected are the fields that read the schema.
	introspected []*node
	// declared are the variables of the text, given finds one by what it
	// stands for, taken holds the names that are in use, and numbered is the
	// last number that went into one.
	declared []declared
	given    map[string]int
	taken    map[string]bool
	numbered int
	// body is the root selection set as it is written. An error of the
	// operation ends it as well.
	body tokens
}

// declared is a variable of the text. Its value, if it has one, is that of
// the values of the request called value.
type declared struct {
	name, value string
	typ         *syntax.Type
}

// included reports whether the directives of the selection s leave it in.
func (b *builder) included(s *syntax.Selection) bool {
	if len(s.Directives) == 0 {
		return true
	}
	in, ok := b.left[s]
	if !ok {
		in = b.leaves(s.Directives)
		b.left[s] = in
	}
	return in
}

// leaves reports whether the directives ds leave a selection in.
func (b *builder) leaves(ds []syntax.Directive) bool {
	for i := range ds {
		d := &ds[i]
		if d.Name != "skip" && d.Name != "include" {
			continue
		}
		v := d.Argument("if")
		text := v.Text
		if v.Kind == syntax.VariableValue {
			if b.c.values == nil {
				continue
			}
			// A variable of a type with null has a default here, which a
			// null of the request takes the place of.
			value, _ := b.c.values.get(v.Text)
			if text = string(value); text == "null" {
				b.body.fail(b.c.refuse(v.Offset, messageVariableNull))
				return false
			}
		}
		if (text == "true") == (d.Name == "skip") {
			return false
		}
	}
	return true
}

// collect adds to l what is left of ss in the scope in.
func (b *builder) collect(l *level, in *scope, ss []syntax.Selection) {
	on := in.types[len(in.types)-1]
	for i := range ss {
		s := &ss[i]
		if !b.included(s) {
			continue
		}
		to, under := on, s.Selections
		switch s.Kind {
		case syntax.Field:
			f := b.c.selected(on, s)
			if n := l.field(in, f); len(under) > 0 {
				b.collect(&n.under, b.scope(b.c.schema.types[f.def.Type.Named()]), under)
			}
			continue
		case syntax.Spread:
			f := b.c.o.Fragment(s.Name)
			to, under = b.c.schema.types[f.On], f.Selections
		default:
			if s.Name != "" {
				to = b.c.schema.types[s.Name]
			}
		}
		if of := b.fragment(in, to); of != nil {
			b.collect(l, of, under)
		}
	}
}

// tokens is the text of an operation while it is written.
type tokens struct {
	output
	// word is set after a name, which needs a space before another one and
	// before a spread.
	word bool
}

// token writes t, one token or several that belong together, after a space if
// the grammar needs one.
func (w *tokens) token(t string) {
	if w.word && (word(t[0]) || t[0] == '.') {
		w.text(" ")
	}
	w.text(t)
	w.word = word(t[len(t)-1])
}

// fragment begins an inline fragment on the type called on.
func (w *tokens) fragment(on string) {
	w.token("...")
	w.token("on")
	w.token(on)
	w.token("{")
}

// word reports whether c is a character of a name.
func word(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// write writes the selection set l.
func (b *builder) write(l *level) {
	b.body.token("{")
	if len(l.nodes) == 0 {
		b.body.token(placeholder + ":" + typename)
	}
	b.nodes(l)
	b.body.token("}")
}

// nodes writes what is in l.
func (b *builder) nodes(l *level) {
	for i := 0; i < len(l.nodes) && b.body.err == nil; i++ {
		n := l.nodes[i]
		if n.field == nil {
			b.body.fragment(n.on)
			b.nodes(&n.under)
			b.body.token("}")
			continue
		}
		b.body.token(b.text(n.field))
		switch {
		case b.c.schema.reads(n.field.def):
			b.introspected = append(b.introspected, n)
		case len(n.field.field.Selections) > 0:
			b.write(&n.under)
		default:
		}
	}
}

// reads reports whether def is that of a field that reads the schema.
func (s *schema) reads(def *syntax.FieldDefinition) bool {
	return def == s.meta["__schema"] || def == s.meta["__type"]
}

// key returns the response key that f has in the text.
func (b *builder) key(f *selected) string {
	key := f.field.ResponseKey()
	to, ok := b.keys[key]
	if !ok {
		return key
	}
	if !b.told[key] {
		b.told[key] = true
		b.renamed = append(b.renamed, Rename{Key: to, Client: key})
	}
	return to
}

// text returns the text of f without what is under it. For a field that reads
// the schema another one stands: no subgraph is asked for the __typename of
// the query type.
func (b *builder) text(f *selected) string {
	text, ok := b.texts[f]
	if ok {
		return text
	}
	key := b.key(f)
	if b.c.schema.reads(f.def) {
		text = key + ":" + typename
	} else {
		var t strings.Builder
		if key != f.field.Name {
			t.WriteString(key + ":")
		}
		t.WriteString(f.field.Name)
		b.arguments(&t, f.field.Arguments, f.def.Arguments)
		for i := range f.field.Directives {
			if d := &f.field.Directives[i]; forwards(d) {
				t.WriteString("@" + d.Name)
				b.arguments(&t, d.Arguments, b.c.schema.directive(d.Name).Arguments)
			}
		}
		text = t.String()
	}
	b.texts[f] = text
	return text
}

// forwards reports whether the directive d of a field goes to the subgraph
// with it.
func forwards(d *syntax.Directive) bool { return d.Name != "skip" && d.Name != "include" }

// arguments writes the arguments given, in the order of their names, with a
// variable for each value.
func (b *builder) arguments(t *strings.Builder, given []syntax.Argument, defined []syntax.FieldDefinition) {
	if len(given) == 0 {
		return
	}
	sep := "("
	for _, a := range sorted(given) {
		t.WriteString(sep + a.Name + ":$" + b.variable(&a.Value, argument(defined, a.Name)))
		sep = " "
	}
	t.WriteString(")")
}

// variable returns the name of the variable that has the value v of the
// argument def. A variable of the client keeps its name, unless that is a
// long one, and its type. Equal values of one type are one variable, so that
// two fields that were the same are the same still.
func (b *builder) variable(v *syntax.Value, def *syntax.FieldDefinition) string {
	if v.Kind == syntax.VariableValue {
		return b.client(v, def)
	}
	key := def.Type.String() + " " + string(appendSorted(nil, v))
	if i, ok := b.given[key]; ok {
		return b.declared[i].name
	}
	name := b.free()
	if vs := b.c.values; vs != nil {
		vs.open(name)
		b.c.literal(&vs.out, v, def.Type)
		vs.close()
		b.body.fail(vs.out.err)
	}
	b.given[key] = len(b.declared)
	b.declared = append(b.declared, declared{name: name, value: name, typ: def.Type})
	return name
}

// free returns a name that no variable has.
func (b *builder) free() string {
	for {
		b.numbered++
		if name := "v" + strconv.Itoa(b.numbered); !b.taken[name] {
			b.taken[name] = true
			return name
		}
	}
}

// client returns the name of the client's variable v, the value of the
// argument def, and declares it once.
func (b *builder) client(v *syntax.Value, def *syntax.FieldDefinition) string {
	of := b.c.variables[v.Text].def
	key := "$" + v.Text
	i, ok := b.given[key]
	if !ok {
		name := v.Text
		if len(name) > longName {
			name = b.free()
		}
		i = len(b.declared)
		b.given[key] = i
		b.declared = append(b.declared, declared{name: name, value: v.Text, typ: of.Type})
	}
	d := &b.declared[i]
	if !def.Type.NonNull || d.typ.NonNull {
		return d.name
	}
	if b.c.values != nil {
		if text, _ := b.c.values.get(v.Text); string(text) == "null" {
			b.body.fail(b.c.refuse(v.Offset, messageVariableNull))
		}
	}
	// With a default of the variable there is always a value. With one of
	// the argument alone there may be none, and then the argument has its
	// default.
	if of.Default != nil {
		d.typ = &syntax.Type{Name: d.typ.Name, Elem: d.typ.Elem, NonNull: true}
	}
	return d.name
}

// head writes what stands before the root selection set of an operation of
// the type t: the type and the variables of the text.
func (b *builder) head(w *output, t syntax.OperationType) {
	w.text(string(t))
	for i, d := range b.declared {
		if i == 0 {
			w.text("(")
		}
		w.text("$" + d.name + ":" + d.typ.String())
	}
	if len(b.declared) > 0 {
		w.text(")")
	}
}
