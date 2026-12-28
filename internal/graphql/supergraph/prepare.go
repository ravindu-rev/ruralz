// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"crypto/sha256"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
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

// Drop lets go of all but Variables and Introspected and gives back the memory of it,
// for a caller that has the plan of the operation. It is called once.
func (p *Prepared) Drop() {
	m := p.measure.c.mem
	p.Text, p.Renames, p.measure = "", nil, measure{}
	m.backTo(0)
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
	// A hash never fails, and takes a copy of what it gets. No text has a line end,
	// so no two of them run into each other.
	var piece [512]byte
	line := func(parts ...string) {
		for _, s := range parts {
			for s != "" {
				n := copy(piece[:], s)
				_, _ = h.Write(piece[:n])
				s = s[n:]
			}
		}
		_, _ = h.Write([]byte("\n"))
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
	// operation counts toward the bound of the budget, once for each place it
	// stands in when every fragment does where it is spread: about what
	// comparing it and writing it anew hold of it (target).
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
// counts toward the bound of b first, and b has the memory for it and for the
// work, until it is freed or Drop has given back what is over with the plan.
// Its error is a *graphql.Error, or that of the Memory of b.
func (s *Supergraph) Prepare(o *graphql.Operation, variables []byte, l graphql.Limits, b *graphql.Budget) (*Prepared, error) {
	if err := l.Check(o); err != nil {
		return nil, err
	}
	v, err := s.Validate(o, variables, b)
	if err != nil {
		return nil, err
	}
	return v.within(l)
}

// PrepareAny returns o as Prepare does before there is a request: with every
// selection that a variable could leave out, and with the size of a list that
// a variable without a default gives taken for unsized. A document of a
// Bundle that it takes is one that Prepare takes with variables of the right
// types that ask for no more. Its error is that of Prepare.
func (s *Supergraph) PrepareAny(o *graphql.Operation, l graphql.Limits, b *graphql.Budget) (*Prepared, error) {
	if err := l.Check(o); err != nil {
		return nil, err
	}
	v, err := s.validate(o, b)
	if err != nil {
		return nil, err
	}
	return v.within(l)
}

// Valid is an operation of a request that is valid on the supergraph with the
// values of its variables. Check holds it to the limits of one Policy after the
// other, which price it each in its own way, and Prepare writes it for the
// planner once. The budget that it was read with has the memory for it, until that
// is freed. It belongs to one goroutine.
type Valid struct {
	s *Supergraph
	c *checker
	// points and selections are what complexity counted last, both 0 before.
	points     int
	selections int64
}

// Validate checks o against the supergraph as Prepare does, without any limit:
// by the rules of the GraphQL specification, and the JSON object variables that
// the request gives, nil for none, by the types of the variables. It keeps
// nothing of variables. Its error is that of Prepare.
func (s *Supergraph) Validate(o *graphql.Operation, variables []byte, b *graphql.Budget) (*Valid, error) {
	v, err := s.validate(o, b)
	if err != nil {
		return nil, err
	}
	if err := v.c.coerce(variables); err != nil {
		return nil, err
	}
	return v, nil
}

// validate is Validate before there are variables.
func (s *Supergraph) validate(o *graphql.Operation, b *graphql.Budget) (*Valid, error) {
	c := newChecker(s.schema, o, b)
	if err := c.document(); err != nil {
		return nil, err
	}
	return &Valid{s: s, c: c}, nil
}

// Check refuses the operation when it costs more points than l allows, where a
// list without a size has as many elements as l says. The other limits need no
// supergraph (graphql.Limits.Check). Its error is a *graphql.Error, or that of the
// Memory of the budget.
func (v *Valid) Check(l graphql.Limits) error {
	if err := v.count(l.DefaultListSize); err != nil {
		return err
	}
	return l.CheckComplexity(v.c.o, v.points)
}

// count counts the points and the selections, with unsized elements in a list
// without a size.
func (v *Valid) count(unsized int) (err error) {
	v.points, v.selections, err = v.c.complexity(unsized)
	return err
}

// within returns the operation as the planner takes it, if l allows it.
func (v *Valid) within(l graphql.Limits) (*Prepared, error) {
	if err := v.Check(l); err != nil {
		return nil, err
	}
	return v.Prepare()
}

// Prepare returns the operation as the planner takes it, with its values unless
// there are none yet, and with the points that Check counted last. It holds the
// operation to no limit of its own, and may be called once. Its error is that of
// Supergraph.Prepare.
func (v *Valid) Prepare() (*Prepared, error) {
	s, c := v.s, v.c
	if v.selections == 0 {
		// Every operation selects something, so nothing has counted it.
		if err := v.count(1); err != nil {
			return nil, err
		}
	}
	// The work from here on is on the operation with its fragments in their
	// places, which may be far larger than its document and, by fragments
	// that hold hardly a field, than its points.
	if err := c.budget.Count(v.selections * selectionBytes); err != nil {
		return nil, err
	}
	if err := c.merge(); err != nil {
		return nil, err
	}
	b := &builder{c: c, keys: s.renames(c), body: tokens{output: newOutput(c.budget)}}
	b.line.Reset(&c.mem, 0)
	for name := range c.variables {
		b.taken.set(&c.mem, name, true)
	}
	def := c.o.Definition
	on := c.schema.types[c.schema.roots[def.Type]]
	root := &level{}
	b.collect(root, b.scope(on), def.Selections)
	b.write(root)
	head := newOutput(c.budget)
	head.fail(b.failure())
	b.head(&head, def.Type)
	head.fail(b.failure())
	text, before := b.join(&head)
	if err := head.err(); err != nil {
		return nil, err
	}
	p := &Prepared{
		Type: def.Type, Text: text, Renames: b.renamed, Points: v.points,
		measure: measure{s: s, c: c, texts: b.texts.at, head: text[:before], root: root, on: on},
	}
	for _, n := range b.introspected {
		p.Introspected = push(&c.kept, p.Introspected, Introspected{Key: c.own(b.key(n.field))})
	}
	if c.values != nil {
		if err := b.introspect(p.Introspected); err != nil {
			return nil, err
		}
		p.Variables = b.values()
	}
	c.scratch.Drop()
	c.scratch = jsonval.Buffer{}
	if err := c.mem.failure(); err != nil {
		return nil, err
	}
	return p, nil
}

// own returns a copy of s that the request keeps, which refers to nothing of the
// document, or nothing without the memory for it.
func (c *checker) own(s string) string {
	if !c.kept.take(jsonval.StringSize(int64(len(s)))) {
		return ""
	}
	return strings.Clone(s)
}

// join returns the text of the operation, whose first before bytes are those of
// head, in the place of head and of the body that they were written into.
func (b *builder) join(head *output) (text string, before int) {
	first, rest := head.written(), b.body.written()
	if head.err() == nil && b.c.mem.take(jsonval.StringSize(int64(len(first)+len(rest)))) {
		var t strings.Builder
		t.Grow(len(first) + len(rest))
		t.Write(first)
		t.Write(rest)
		text, before = t.String(), len(first)
	}
	head.fail(b.c.mem.failure())
	b.line.Drop()
	b.body.buf.Drop()
	if head.err() == nil {
		head.buf.Drop()
	}
	b.line, b.body = jsonval.Buffer{}, tokens{}
	return text, before
}

// values returns the values of the variables of the text by their names.
func (b *builder) values() map[string][]byte {
	if !b.c.kept.take(mapSize[string, []byte](len(b.declared))) {
		return nil
	}
	out := make(map[string][]byte, len(b.declared))
	for _, d := range b.declared {
		if text, ok := b.c.values.get(d.value); ok {
			out[d.name] = text
		}
	}
	return out
}

// renames returns the response keys of the operation of c that Text does not
// have, with those it has instead. The planner adds fields to an operation, such
// as those of a key, under their own names, so a client must not have another
// field under one of these names, or the same with arguments. Long keys have
// short ones.
func (s *Supergraph) renames(c *checker) map[string]string {
	var keys table[string, bool]
	var clash table[string, string]
	var order []string
	mem := c.mem.beside()
	defer mem.backTo(0)
	var visit func(ss []syntax.Selection)
	visit = func(ss []syntax.Selection) {
		for i := range ss {
			f := &ss[i]
			if f.Kind == syntax.Field {
				key := f.ResponseKey()
				keys.set(&mem, key, true)
				alias, same := key != f.Name, key == f.Name && len(f.Arguments) == 0
				if _, ok := clash.at[key]; !ok && (!same && s.added[key] || alias && (strings.HasPrefix(key, "__") || len(key) > longName)) {
					clash.set(&c.mem, key, "")
					order = push(&mem, order, key)
				}
			}
			visit(f.Selections)
		}
	}
	visit(c.o.Definition.Selections)
	for _, f := range c.o.Fragments {
		visit(f.Selections)
	}
	// numbers has the last number that went to a name, so that many keys of
	// one name do not count up from the first each.
	var numbers table[string, int]
	for _, key := range order {
		base := "k_"
		if name := strings.TrimLeft(key, "_"); len(name) < longName {
			base = name + "_"
		}
		n := numbers.at[base] + 1
		for keys.at[base+strconv.Itoa(n)] || s.added[base+strconv.Itoa(n)] {
			n++
		}
		to := base + strconv.Itoa(n)
		if !mem.take(jsonval.StringSize(int64(len(base)))) || !c.kept.take(jsonval.StringSize(int64(len(to)))) {
			break
		}
		numbers.set(&mem, base, n)
		clash.set(&c.mem, key, to)
		keys.set(&mem, to, true)
	}
	return clash.at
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
	within table[*typ, *scope]
}

// newScope returns a scope without types and with the memory for n of them, or
// nil without the memory.
func (b *builder) newScope(n int) *scope {
	s := made[scope](&b.c.mem)
	if s == nil || !b.c.mem.take(jsonval.ListSize[*typ](n)) {
		return nil
	}
	s.types = make([]*typ, 0, n)
	return s
}

// scope returns the scope of all objects of a level of the type t, or nil without
// the memory for it.
func (b *builder) scope(t *typ) *scope {
	s := b.scopes.at[t]
	if s == nil {
		if s = b.newScope(1); s != nil {
			s.types = append(s.types, t)
			b.scopes.set(&b.c.mem, t, s)
		}
	}
	return s
}

// fragment returns the scope of what a fragment on the type to selects in s,
// nil when no object is of all the types.
func (b *builder) fragment(s *scope, to *typ) *scope {
	in, ok := s.within.at[to]
	if !ok {
		in = b.narrow(s, to)
		s.within.set(&b.c.mem, to, in)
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
	in := b.newScope(len(s.types) + 1)
	if in == nil {
		return nil
	}
	in.types = append(in.types, level)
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
	// by finds a node once there are more than a few.
	by *table[id, *node]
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

// node returns the node i of l, which is new if there was none, or nil without the
// memory for it.
func (l *level) node(m *memory, i id) *node {
	if l.by == nil {
		for _, n := range l.nodes {
			if n.id == i {
				return n
			}
		}
	} else if n := l.by.at[i]; n != nil {
		return n
	}
	n := made[node](m)
	if n == nil {
		return nil
	}
	n.id = i
	l.nodes = push(m, l.nodes, n)
	if l.by != nil {
		l.by.set(m, i, n)
	} else if len(l.nodes) > few {
		if l.by = made[table[id, *node]](m); l.by != nil {
			for _, of := range l.nodes {
				l.by.set(m, of.id, of)
			}
		}
	}
	return n
}

// field returns the node of the field f in the scope in of l, or nil without the
// memory for it.
func (l *level) field(m *memory, in *scope, f *selected) *node {
	for _, t := range in.types[1:] {
		n := l.node(m, id{on: t.def.Name})
		if n == nil {
			return nil
		}
		l = &n.under
	}
	n := l.node(m, id{key: f.key, directives: f.directives})
	if n != nil && n.field == nil {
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
	told    table[string, bool]
	// left says whether the directives of a selection leave it in, for those
	// that have directives, and texts holds the texts of the fields without
	// what is under them. Both are worked out once.
	left  table[*syntax.Selection, bool]
	texts table[*selected, string]
	// scopes are the scopes of whole levels, by their types.
	scopes table[*typ, *scope]
	// introspected are the fields that read the schema.
	introspected []*node
	// declared are the variables of the text. given finds one by the value that it
	// stands for, with its type, and clients one of the client's by its name there.
	// taken holds the names that are in use, and numbered is the last number that
	// went into one.
	declared       []declared
	given, clients table[string, int]
	taken          table[string, bool]
	numbered       int
	// line is the text of one field while it is written.
	line jsonval.Buffer
	// body is the root selection set as it is written. An error of the
	// operation ends it as well.
	body tokens
}

// failure returns why the text of the operation is not whole, or nil.
func (b *builder) failure() error {
	b.body.fail(b.c.mem.failure())
	return b.body.err()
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
	in, ok := b.left.at[s]
	if !ok {
		in = b.leaves(s.Directives)
		b.left.set(&b.c.mem, s, in)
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

// collect adds to l what is left of ss in the scope in, nil without the memory for
// one.
func (b *builder) collect(l *level, in *scope, ss []syntax.Selection) {
	if in == nil {
		return
	}
	on := in.types[len(in.types)-1]
	for i := 0; i < len(ss) && !b.c.mem.failed(); i++ {
		s := &ss[i]
		if !b.included(s) {
			continue
		}
		to, under := on, s.Selections
		switch s.Kind {
		case syntax.Field:
			f := b.c.selected(on, s)
			if f == nil {
				return
			}
			if n := l.field(&b.c.mem, in, f); n != nil && len(under) > 0 {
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

// token writes t, one token or several that belong together and never none, after
// a space if the grammar needs one.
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
	for i := 0; i < len(l.nodes) && b.body.err() == nil; i++ {
		n := l.nodes[i]
		if n.field == nil {
			b.body.fragment(n.on)
			b.nodes(&n.under)
			b.body.token("}")
			continue
		}
		text := b.text(n.field)
		if b.failure() != nil {
			return
		}
		b.body.token(text)
		switch {
		case b.c.schema.reads(n.field.def):
			b.introspected = push(&b.c.mem, b.introspected, n)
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
	if !b.told.at[key] {
		b.told.set(&b.c.mem, key, true)
		b.renamed = push(&b.c.mem, b.renamed, Rename{Key: to, Client: key})
	}
	return to
}

// text returns the text of f without what is under it. For a field that reads
// the schema another one stands: no subgraph is asked for the __typename of
// the query type.
func (b *builder) text(f *selected) string {
	text, ok := b.texts.at[f]
	if !ok {
		text = b.spell(f)
		b.texts.set(&b.c.mem, f, text)
	}
	return text
}

// spell works out text, which is nothing without the memory for it.
func (b *builder) spell(f *selected) string {
	key, name, reads := b.key(f), f.field.Name, b.c.schema.reads(f.def)
	if reads {
		name = typename
	}
	if key == name && len(f.field.Arguments) == 0 && f.directives == 0 {
		return name
	}
	b.line.Clear()
	if key != name {
		b.line.AppendText(key)
		b.line.AppendByte(':')
	}
	b.line.AppendText(name)
	if !reads {
		b.arguments(f.field.Arguments, f.def.Arguments)
		for i := range f.field.Directives {
			if d := &f.field.Directives[i]; forwards(d) {
				b.line.AppendByte('@')
				b.line.AppendText(d.Name)
				b.arguments(d.Arguments, b.c.schema.directive(d.Name).Arguments)
			}
		}
	}
	b.c.mem.fail(b.line.Err())
	text := b.line.Bytes()
	if !b.c.mem.take(jsonval.StringSize(int64(len(text)))) {
		return ""
	}
	return string(text)
}

// forwards reports whether the directive d of a field goes to the subgraph
// with it.
func forwards(d *syntax.Directive) bool { return d.Name != "skip" && d.Name != "include" }

// arguments writes the arguments given into line, in the order of their names,
// with a variable for each value.
func (b *builder) arguments(given []syntax.Argument, defined []syntax.FieldDefinition) {
	if len(given) == 0 {
		return
	}
	sep := byte('(')
	b.c.sorted(given, func(a *syntax.Argument) {
		b.line.AppendByte(sep)
		b.line.AppendText(a.Name)
		b.line.AppendText(":$")
		b.line.AppendText(b.variable(&a.Value, argument(defined, a.Name)))
		sep = ' '
	})
	b.line.AppendByte(')')
}

// variable returns the name of the variable that has the value v of the
// argument def. A variable of the client keeps its name, unless that is a
// long one, and its type. Equal values of one type are one variable, so that
// two fields that were the same are the same still.
func (b *builder) variable(v *syntax.Value, def *syntax.FieldDefinition) string {
	if v.Kind == syntax.VariableValue {
		return b.client(v, def)
	}
	c := b.c
	c.scratch.Clear()
	c.scratch.AppendText(def.Type.String())
	c.scratch.AppendByte(' ')
	c.arrangeValue(v)
	if c.mem.failed() {
		return ""
	}
	if i, ok := b.given.at[string(c.scratched())]; ok {
		return b.declared[i].name
	}
	b.given.set(&c.mem, c.taken(), len(b.declared))
	name := b.free()
	if vs := c.values; vs != nil {
		vs.open(name)
		c.literal(&vs.out, v, def.Type)
		vs.close()
		b.body.fail(vs.out.err())
	}
	b.declared = push(&c.mem, b.declared, declared{name: name, value: name, typ: def.Type})
	return name
}

// free returns a name that no variable has.
func (b *builder) free() string {
	for {
		b.numbered++
		if name := "v" + strconv.Itoa(b.numbered); !b.taken.at[name] {
			name = b.c.own(name)
			b.taken.set(&b.c.mem, name, true)
			return name
		}
	}
}

// client returns the name of the client's variable v, the value of the
// argument def, and declares it once.
func (b *builder) client(v *syntax.Value, def *syntax.FieldDefinition) string {
	of := b.c.variables[v.Text].def
	i, ok := b.clients.at[v.Text]
	if !ok {
		var name string
		if len(v.Text) > longName {
			name = b.free()
		} else {
			name = b.c.own(v.Text)
		}
		i = len(b.declared)
		b.clients.set(&b.c.mem, v.Text, i)
		b.declared = push(&b.c.mem, b.declared, declared{name: name, value: v.Text, typ: of.Type})
	}
	if b.c.mem.failed() {
		return ""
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
		if t := made[syntax.Type](&b.c.mem); t != nil {
			t.Name, t.Elem, t.NonNull = d.typ.Name, d.typ.Elem, true
			d.typ = t
		}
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
		w.text("$")
		w.text(d.name)
		w.text(":")
		w.text(d.typ.String())
	}
	if len(b.declared) > 0 {
		w.text(")")
	}
}
