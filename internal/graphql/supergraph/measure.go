// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// Bounds on the work of the planner, which grows faster than the operation
// (docs/architecture/07-multi-protocol.md "What a request becomes").
const (
	// MaxFields is how many fields an operation may select as the planner
	// gets it (target). A selection on an interface or a union can stand in
	// it once for each object type, and every such selection in it once in
	// each of these, so this counts more fields than the client asked for.
	MaxFields = 10_000
	// maxText is how long the operation may be then, in bytes (target).
	maxText = 2 << 20
	// maxNoted is how much the planner may note down about the ways between
	// subgraphs for all places of an operation together: each jump between
	// two of them, each step of the search for the ways from one, and more
	// for each key (target). It holds some 150 bytes for each.
	maxNoted = 600_000
	// maxTries is how many subgraphs the planner may look through, for all
	// fields together, to find one whose objects have a key (target).
	maxTries = 1_000_000
	// maxCompared is how many object types the planner may compare with one
	// another to know which of them a fragment is for (target). It does so
	// anew for each field in a fragment on an interface.
	maxCompared = 100_000_000
	// maxListed is how many names of object types the planner may write down
	// (target): all those of an interface for each field that is selected on
	// it, and again for each field that has an interface or a union, and for
	// each in a fragment on an interface, where a name takes listMore times
	// the memory. It holds some 60 bytes for each.
	maxListed = 1_000_000
	listMore  = 3
	// maxWithin is how many fragments on interfaces the planner takes one in
	// another. For what stands in more of them it only looks at the types of
	// the last two.
	maxWithin = 2
)

// messagePlan refuses an operation that is within every limit and still too
// much to plan.
const messagePlan = "the operation takes more work to plan than one may"

// Participants are what to plan an operation with. The planner asks each
// subgraph it knows about each field, and looks through every way between
// them, so it is told of those alone that the operation can need, and of no
// more keys than it takes to go from one to another.
type Participants struct {
	// Subgraphs are the subgraphs by their places in the Supergraph's.
	Subgraphs []int
	Unused    []UnusedKey
	// Text is the operation as the planner takes it: that of the Prepared,
	// where a selection on an interface or a union stands once for each
	// object type if a subgraph that the planner may ask for the objects
	// does not resolve all of it by itself. Fields is how many fields it
	// selects, MaxFields at most.
	Text   string
	Fields int
	// Elsewhere are fields that a subgraph resolves and the planner is not
	// told of, for another one is asked for them, and Unprovided those
	// whose @provides it is not told of. Only Settled has them.
	Elsewhere  []Coordinate
	Unprovided []Coordinate
}

// Coordinate is a field of a type in a subgraph, that by its place.
type Coordinate struct {
	Subgraph    int
	Type, Field string
}

// UnusedKey is a key that the planner is not told of, by the place of its
// subgraph and by its own in the Keys of that. With Returned set the planner
// is told that the subgraph returns it, and not that it resolves entities by
// it.
type UnusedKey struct {
	Subgraph int
	Key      int
	Returned bool
}

// Participants returns what to plan the operation with. Its error is a
// *graphql.Error that refuses one which takes more work to plan than one may.
// A caller that has a plan for PlanKey needs none of this.
func (p *Prepared) Participants() (Participants, error) { return p.measure.operation() }

// Settled returns what to plan the operation with once the planner found no
// plan that is right with what Participants returned, with those subgraphs or
// with all. It settles for the planner what that makes too much of. Where the
// subgraphs that resolve a field return objects of different types for it, one
// alone is left to ask, that with the most, since the planner drops what is
// selected of a type that one of them does not have. The same holds for a
// field of the operation under which it selects nothing but names of types,
// since the planner does not choose between them then. And what a field
// provides that another subgraph resolves as well is left out, since the
// planner takes it for provided even where the object came from the other.
// Settled reports false where that comes to nothing new, and where it is too
// much work.
func (p *Prepared) Settled(all bool) (Participants, bool) { return p.measure.settled(all) }

// measure writes an operation for the planner, and works out meanwhile what
// it takes to plan.
type measure struct {
	s *Supergraph
	c *checker
	// The operation is head with the selection set root on the type on, and
	// texts has its fields without what is under them.
	head  string
	root  *level
	on    *typ
	texts map[*selected]string
	// text is the operation as the planner gets it.
	text tokens
	// part says which subgraphs take part, and places has the selection sets
	// on each type.
	part   []bool
	places map[*load]*places
	// first are the subgraphs that take part in what operation returned, and
	// among those between which it is settled whom to ask for a field, nil
	// for none. left has the ones that are left, by the first of those that
	// return the field, and elsewhere and unprovided who is not.
	first, among          []bool
	left                  map[*returned][]returned
	elsewhere, unprovided map[Coordinate]bool
	// shared are the fields of root types in the operation that several
	// subgraphs resolve, once it is settled whom to ask.
	shared map[Coordinate]*below
	// named counts the fields without others under them that are written, but
	// for the names of types.
	named int
	// fields counts the fields that are written. most is how many of them
	// the largest selection has that is written for each object type, and
	// spread the interface or union that this is on.
	fields int
	most   int
	spread string
	// tries counts the subgraphs that the planner looks through at most,
	// compared the object types that it compares, and listed those that it
	// writes down.
	tries    int64
	compared int64
	listed   int64
	// covers says whether all the object types that a subgraph has of one
	// type are of another there, for the pairs that came up, and choices has
	// the object types that a field can have, by the first subgraph of its
	// returns.
	covers  map[pair]bool
	choices map[*returned]*choice
}

// pair is two types in a subgraph.
type pair struct {
	graph  int
	of, by *load
}

// places are the selection sets on one type: how many there are, and which
// subgraphs resolve something that is selected in one.
type places struct {
	n     int
	asked []bool
}

// below are the selection sets under a field, and none is set where one of them
// has nothing but names of types.
type below struct {
	sets []*level
	none bool
}

// above is the field whose objects a selection set is on: the subgraphs that
// may be asked for it, how many have it, and how many the planner looks
// through to know whether one of them can be asked for it.
type above struct {
	returns []returned
	homes   int
	tries   int64
}

// choice are the object types that some subgraphs return for a field, with
// the place of each, in the order of the supergraph, and these places.
type choice struct {
	types []*typ
	at    map[*load]int
	all   []int
}

// group is what a selection set has for the objects of one type, in the order
// of the first places.
type group struct {
	parts []merged
	at    map[id]int
}

// merged is a field or a fragment, with the selection sets of all those that
// came together in it.
type merged struct {
	id
	// field is nil for a fragment.
	field *selected
	under []*level
}

// operation returns what to plan the operation with at first.
func (m *measure) operation() (Participants, error) {
	m.among = nil
	if err := m.write(); err != nil {
		return Participants{}, err
	}
	m.first = m.part
	return m.participants()
}

// settled is operation once it is settled between the first or all subgraphs
// whom to ask, and false for nothing else than before.
func (m *measure) settled(all bool) (Participants, bool) {
	every := slices.Repeat([]bool{true}, len(m.first))
	if m.among = m.first; all {
		if slices.Equal(m.first, every) {
			return Participants{}, false
		}
		m.among = every
	}
	if m.write() != nil {
		return Participants{}, false
	}
	if all {
		m.part = every
	}
	m.settle()
	p, err := m.participants()
	return p, err == nil && (all || len(p.Elsewhere) > 0 || len(p.Unprovided) > 0)
}

// write writes the operation for the planner. Its error refuses one that is
// too large.
func (m *measure) write() error {
	m.part = make([]bool, len(m.s.Subgraphs))
	m.places, m.covers, m.choices = map[*load]*places{}, map[pair]bool{}, map[*returned]*choice{}
	m.left, m.elsewhere, m.unprovided = map[*returned][]returned{}, map[Coordinate]bool{}, map[Coordinate]bool{}
	m.shared, m.named = map[Coordinate]*below{}, 0
	m.text = tokens{output: newOutput(graphql.NewBudget(maxText, nil))}
	m.fields, m.most, m.spread, m.tries, m.compared, m.listed = 0, 0, "", 0, 0, 0
	m.text.text(m.head)
	m.set([]*level{m.root}, m.on, above{})
	size := strconv.Itoa(MaxFields) + " fields"
	if m.text.err() != nil {
		size = strconv.Itoa(maxText) + " bytes"
	}
	switch {
	case m.compared > maxCompared:
		return m.refuse("it has too many fragments on interfaces with many object types")
	case m.listed > maxListed:
		return m.refuse("it has too many fields on interfaces with many object types")
	case (m.fields > MaxFields || m.text.err() != nil) && m.spread != "":
		return m.refuse("it has more than " + size + " once what it selects on " + quote(m.spread) + " is written for each object type")
	case m.fields > MaxFields || m.text.err() != nil:
		return m.refuse("it has more than " + size)
	case m.tries > maxTries:
		return m.refuse("it nests types that some subgraphs return without a key")
	default:
		return nil
	}
}

// participants returns the subgraphs that take part, with the keys that they
// do without. Its error refuses an operation for which it is too much to look
// for the ways between them.
func (m *measure) participants() (Participants, error) {
	p := Participants{Text: string(m.text.written()), Fields: m.fields, Elsewhere: coordinates(m.elsewhere), Unprovided: coordinates(m.unprovided)}
	for i, takes := range m.part {
		if takes {
			p.Subgraphs = append(p.Subgraphs, i)
		}
	}
	// some are the ways between those that take part, once for each type
	// with a key, and all the ones they are of.
	var some, all []*ways
	at := map[*ways]*places{}
	for _, l := range slices.SortedFunc(maps.Keys(m.places), func(a, b *load) int { return cmp.Compare(a.number, b.number) }) {
		of := m.places[l]
		for _, w := range l.ways {
			if at[w] == nil {
				some, all = append(some, w.among(m.part)), append(all, w)
				at[w] = &places{asked: make([]bool, len(m.part))}
			}
			at[w].add(of.n, of.asked)
		}
	}
	// Once the planner has found no way without a jump to a longer key, it
	// looks for one with such jumps wherever it looks for a way.
	longer := false
	for i, w := range some {
		longer = longer || !w.exactly(at[all[i]].asked)
	}
	noted, effort := int64(0), maxDetours
	for i, w := range some {
		cost, ok := w.shorten(longer, &effort)
		if !ok {
			return Participants{}, m.refuse(strconv.Itoa(len(w.stops)) + " subgraphs have the type " + quote(w.name) + ", with too many ways between them by its keys")
		}
		noted = add(noted, mul(int64(at[all[i]].n), cost))
		p.Unused = append(p.Unused, w.unused(all[i])...)
	}
	if noted > maxNoted {
		return Participants{}, m.refuse("it has too many places of types that several of " + strconv.Itoa(len(p.Subgraphs)) + " subgraphs have")
	}
	slices.SortFunc(p.Unused, func(a, b UnusedKey) int {
		return cmp.Or(cmp.Compare(a.Subgraph, b.Subgraph), cmp.Compare(a.Key, b.Key))
	})
	return p, nil
}

// coordinates returns what is in the set of, in order.
func coordinates(of map[Coordinate]bool) []Coordinate {
	return slices.SortedFunc(maps.Keys(of), func(a, b Coordinate) int {
		return cmp.Or(cmp.Compare(a.Subgraph, b.Subgraph), cmp.Compare(a.Type, b.Type), cmp.Compare(a.Field, b.Field))
	})
}

// settle settles whom to ask for those fields of the types in places that the
// operation itself does not have, since the planner may add them, and for
// those with nothing but names of types under them, and which @provides the
// planner is not told of because another subgraph resolves the field with it.
func (m *measure) settle() {
	for l := range m.places {
		if t := m.c.schema.types[l.name]; t != nil && t.def.Kind == syntax.ObjectDefinition {
			for name := range l.returns {
				m.ask(t, name)
			}
		}
	}
	for at, under := range m.shared {
		if !under.none {
			continue
		}
		t := m.c.schema.types[at.Type]
		one, most := -1, -1
		var in []int
		for i := range m.among {
			if _, resolves := t.load.nodes[at.Field][i]; !resolves || !m.among[i] || m.elsewhere[Coordinate{i, at.Type, at.Field}] {
				continue
			}
			in = append(in, i)
			if n := m.resolved(i, under.sets, m.c.schema.types[t.fields[at.Field].Type.Named()]); n > most {
				one, most = i, n
			}
		}
		for _, i := range in {
			if i != one {
				m.elsewhere[Coordinate{i, at.Type, at.Field}] = true
			}
		}
	}
	for i := range m.s.Subgraphs {
		for _, p := range m.s.Subgraphs[i].Provides {
			t := m.c.schema.types[p.Type]
			if t == nil || t.load == nil || !m.among[i] {
				continue
			}
			for j := range t.load.nodes[p.Field] {
				if j != i && m.among[j] {
					m.unprovided[Coordinate{i, p.Type, p.Field}] = true
				}
			}
		}
	}
}

// resolved returns how many of the fields that the selection sets ls on the
// type t select, with those below, the subgraph g resolves.
func (m *measure) resolved(g int, ls []*level, t *typ) int {
	n := 0
	for _, l := range ls {
		for _, s := range l.nodes {
			to := m.c.schema.types[s.on]
			if s.field != nil {
				if _, resolves := t.load.nodes[s.field.def.Name][g]; resolves {
					n++
				}
				to = m.c.schema.types[s.field.def.Type.Named()]
			}
			if to != nil && to.load != nil {
				n += m.resolved(g, []*level{&s.under}, to)
			}
		}
	}
	return n
}

// ask returns the subgraphs that the planner may ask for the field called name
// of the object type t, which has an interface or a union.
func (m *measure) ask(t *typ, name string) []returned {
	returns := t.load.returns[name]
	if m.among == nil || len(returns) < 2 {
		return returns
	}
	if left, ok := m.left[&returns[0]]; ok {
		return left
	}
	to := m.c.schema.types[t.fields[name].Type.Named()].load
	left := slices.DeleteFunc(slices.Clone(returns), func(r returned) bool { return !m.among[r.graph] })
	one := -1
	differ := false
	for i, r := range left {
		differ = differ || !slices.Equal(to.of(left[0]), to.of(r))
		if r.root && r.by == nil && (one < 0 || len(to.of(r)) > len(to.of(left[one]))) {
			one = i
		}
		m.compared += int64(len(to.of(r)))
	}
	if differ && one >= 0 {
		asked := left[one].graph
		left = slices.DeleteFunc(left, func(r returned) bool {
			for _, by := range r.by {
				m.unprovided[by] = true
			}
			if r.graph != asked && r.root && r.by == nil {
				m.elsewhere[Coordinate{r.graph, t.load.name, name}] = true
			}
			return r.graph != asked && (r.root || r.by != nil)
		})
	}
	m.left[&returns[0]] = left
	return left
}

// of returns the object types that the subgraph of r has for a field with the
// type of l.
func (l *load) of(r returned) []*load {
	if r.object != nil {
		return []*load{r.object}
	}
	return l.objects[r.graph]
}

// refuse returns the refusal of the operation. A client learns no more than
// that it asks for too much, and cause is for the log.
func (m *measure) refuse(cause string) error {
	def := m.c.o.Definition
	return &graphql.Error{
		Code: graphql.CodeRefused, Message: messagePlan, Position: syntax.PositionOf(m.c.o.Document.Source, def.Offset),
		Cause: errors.New(cause),
	}
}

// take makes the subgraphs of in take part.
func (m *measure) take(in []int) {
	for _, i := range in {
		m.part[i] = true
	}
}

// at returns the places of the type with the load l.
func (m *measure) at(l *load) *places {
	p := m.places[l]
	if p == nil {
		p = &places{asked: make([]bool, len(m.part))}
		m.places[l] = p
	}
	return p
}

// add adds n places where the subgraphs asked resolve something.
func (p *places) add(n int, asked []bool) {
	p.n += n
	for i, is := range asked {
		p.asked[i] = p.asked[i] || is
	}
}

// takes notes what a plan takes for the field called field of the type t.
func (m *measure) takes(t *typ, field string) {
	n := t.load.fields[field]
	m.take(n.in)
	for _, a := range n.on {
		p := m.at(a.on)
		p.n += a.more
		for _, i := range a.in {
			p.asked[i] = true
		}
	}
}

// full reports whether the operation is more than what is planned already.
func (m *measure) full() bool {
	return m.fields > MaxFields || m.compared > maxCompared || m.listed > maxListed || m.text.err() != nil
}

// set writes the selection sets ls, which are one on objects of the type t
// that the field from returns. On an interface or a union they stay as they
// are where each subgraph that may be asked for these objects resolves all of
// it by itself, and are written for each object type otherwise. The planner
// would do the latter as well, but by rules that take some fields for resolved
// that are not, and find none for others.
func (m *measure) set(ls []*level, t *typ, from above) {
	m.at(t.load).n++
	m.take(t.load.always)
	tries := int64(1)
	if t.load.lost && from.homes > 1 {
		tries = add(1, mul(int64(from.homes-1), from.tries))
	}
	first := m.fields
	m.text.token("{")
	switch {
	case t.def.Kind == syntax.ObjectDefinition:
		m.object(m.groups(ls, choiceOf(t))[0], t, tries)
	case m.stays(ls, t, from.returns):
		m.stand(ls, t, nil, tries)
	default:
		of := m.choice(t, from.returns)
		gs := m.groups(ls, of)
		m.compared += int64(len(gs)) * int64(len(of.types))
		// A subgraph with one type in place of the interface does not know of
		// which type an object is, and the planner asks another one for that
		// only where the operation selects the name of the type.
		stands := slices.ContainsFunc(from.returns, func(r returned) bool { return t.load.stands[r.graph] })
		for i, to := range of.types {
			if m.full() {
				break
			}
			if gs[i] == nil && !stands {
				continue
			}
			m.at(to.load).n++
			m.take(to.load.always)
			m.text.fragment(to.def.Name)
			if stands {
				m.text.token(placeholder + ":" + typename)
				m.fields++
			}
			m.object(gs[i], to, tries)
			m.text.token("}")
		}
		if n := m.fields - first; n > m.most {
			m.most, m.spread = n, t.def.Name
		}
	}
	if m.fields == first {
		m.text.token(placeholder + ":" + typename)
		m.fields++
	}
	m.text.token("}")
}

// object writes the fields that g selects of an object of the type t, nil for
// none.
func (m *measure) object(g *group, t *typ, tries int64) {
	if g == nil {
		return
	}
	for i := range g.parts {
		if m.full() {
			return
		}
		m.field(&g.parts[i], t, tries)
	}
}

// stand writes the selection sets ls on the type t as they are. around is the
// type around the fragment that they are in, nil for none.
func (m *measure) stand(ls []*level, t, around *typ, tries int64) {
	var g group
	for _, l := range ls {
		for _, n := range l.nodes {
			g.add(n)
		}
	}
	for i := range g.parts {
		if m.full() {
			return
		}
		p := &g.parts[i]
		if p.field != nil {
			switch objects := int64(len(t.load.among)); {
			case around == nil:
				m.listed += objects
			case objects > 0:
				m.listed += listMore * objects
				m.compared += objects * int64(len(around.load.among))
			default:
			}
			m.field(p, t, tries)
			continue
		}
		to := m.c.schema.types[p.on]
		m.at(to.load).n++
		m.take(to.load.always)
		m.text.fragment(p.on)
		m.stand(p.under, to, t, tries)
		m.text.token("}")
	}
}

// field writes the field f of the type t with what is under it.
func (m *measure) field(f *merged, t *typ, tries int64) {
	m.fields++
	m.text.token(m.texts[f.field])
	if t.load.lost {
		m.tries = add(m.tries, tries)
	}
	name := f.field.def.Name
	m.takes(t, name)
	// The field may have been selected on an interface that t implements,
	// and have a type of its own on t.
	def := t.fields[name]
	if def == nil {
		def = f.field.def
	}
	if to := m.c.schema.types[def.Type.Named()]; to.load != nil {
		m.listed += listMore * int64(len(to.load.among))
		returns := t.load.returns[name]
		if t.def.Kind == syntax.ObjectDefinition {
			returns = m.ask(t, name)
		}
		named := m.named
		m.set(f.under, to, above{returns: returns, homes: t.load.homes[name], tries: tries})
		if m.among != nil && m.c.schema.isRoot(t.load.name) && len(t.load.nodes[name]) > 1 {
			at := Coordinate{Type: t.load.name, Field: name}
			if m.shared[at] == nil {
				m.shared[at] = &below{}
			}
			m.shared[at].sets = append(m.shared[at].sets, f.under...)
			m.shared[at].none = m.shared[at].none || m.named == named
		}
	} else if name != typename {
		m.named++
	}
}

// add adds the node n.
func (g *group) add(n *node) {
	i, ok := g.at[n.id]
	if g.at == nil {
		i = slices.IndexFunc(g.parts, func(p merged) bool { return p.id == n.id })
		ok = i >= 0
	}
	if ok {
		g.parts[i].under = append(g.parts[i].under, &n.under)
		return
	}
	g.parts = append(g.parts, merged{id: n.id, field: n.field, under: []*level{&n.under}})
	switch {
	case g.at != nil:
		g.at[n.id] = len(g.parts) - 1
	case len(g.parts) > few:
		g.at = make(map[id]int, 2*len(g.parts))
		for i := range g.parts {
			g.at[g.parts[i].id] = i
		}
	default:
	}
}

// groups returns what the selection sets ls have for objects of the types of,
// by the places of those that they have something for.
func (m *measure) groups(ls []*level, of *choice) map[int]*group {
	gs := map[int]*group{}
	var visit func(l *level, in []int)
	visit = func(l *level, in []int) {
		for _, n := range l.nodes {
			if n.field != nil {
				for _, i := range in {
					if gs[i] == nil {
						gs[i] = &group{}
					}
					gs[i].add(n)
				}
				continue
			}
			to := m.c.schema.types[n.on].load
			var some []int
			if i, ok := of.at[to]; to.among == nil && ok {
				if _, ok := slices.BinarySearch(in, i); ok {
					some = []int{i}
				}
			} else if to.among != nil {
				m.compared += int64(len(in))
				for _, i := range in {
					if to.among[of.types[i].load] {
						some = append(some, i)
					}
				}
			}
			if len(some) > 0 {
				visit(&n.under, some)
			}
		}
	}
	for _, l := range ls {
		visit(l, of.all)
	}
	return gs
}

// choice returns the object types that the subgraphs of returns have for a
// field of the type t, but for those that clients do not see.
func (m *measure) choice(t *typ, returns []returned) *choice {
	c := m.choices[&returns[0]]
	if c != nil {
		return c
	}
	in := map[*typ]bool{}
	for _, r := range returns {
		for _, o := range t.load.of(r) {
			if to := m.c.schema.types[o.name]; to != nil {
				in[to] = true
			}
		}
	}
	c = choiceOf(slices.SortedFunc(maps.Keys(in), func(a, b *typ) int { return cmp.Compare(a.load.number, b.load.number) })...)
	m.choices[&returns[0]] = c
	return c
}

// choiceOf returns the choice of the object types ts.
func choiceOf(ts ...*typ) *choice {
	c := &choice{types: ts, at: make(map[*load]int, len(ts)), all: make([]int, len(ts))}
	for i, t := range ts {
		c.at[t.load], c.all[i] = i, i
	}
	return c
}

// stays reports whether the planner takes the selection sets ls on the
// interface or the union t as they are, whichever of the subgraphs in returns
// it asks for the objects.
func (m *measure) stays(ls []*level, t *typ, returns []returned) bool {
	return !slices.ContainsFunc(returns, func(r returned) bool {
		return r.object != nil || !m.resolves(r.graph, ls, t, t.load, 0)
	})
}

// resolves reports whether the subgraph g answers all that ls select on the
// type t for each object that it can return, but for the fields of object
// types, which the planner may get elsewhere. of is the interface or the union
// that the selection is on, and t the same or an interface that a fragment in
// it is on, the one of that number within others.
func (m *measure) resolves(g int, ls []*level, t *typ, of *load, within int) bool {
	for _, l := range ls {
		for _, n := range l.nodes {
			if n.field != nil {
				if name := n.field.def.Name; name != typename && (!t.load.itself[name][g] || m.differs(t, name)) {
					return false
				}
				continue
			}
			to := m.c.schema.types[n.on]
			m.compared += int64(len(of.objects[g]))
			if to.def.Kind == syntax.ObjectDefinition {
				// Where an object type stands for the interface, the subgraph
				// does not know the type of an object.
				if of.stands[g] || !slices.Contains(of.objects[g], to.load) {
					return false
				}
				continue
			}
			m.compared += int64(len(of.objects[g])) * int64(len(to.load.among))
			if within == maxWithin || !m.covered(g, of, to.load) || !m.resolves(g, []*level{&n.under}, to, of, within+1) {
				return false
			}
		}
	}
	return true
}

// differs reports whether it was settled whom to ask for the field called name
// of an object type of the interface t.
func (m *measure) differs(t *typ, name string) bool {
	return m.among != nil && t.load.returns[name] != nil && slices.ContainsFunc(t.objects, func(of string) bool {
		o := m.c.schema.types[of]
		return o != nil && len(m.ask(o, name)) < len(o.load.returns[name])
	})
}

// covered reports whether each object that the subgraph g has of the type of
// is of the type by there as well.
func (m *measure) covered(g int, of, by *load) bool {
	key := pair{g, of, by}
	is, ok := m.covers[key]
	if !ok {
		in := map[*load]bool{}
		for _, o := range by.objects[g] {
			in[o] = true
		}
		is = !slices.ContainsFunc(of.objects[g], func(o *load) bool { return !in[o] })
		m.covers[key] = is
	}
	return is
}
