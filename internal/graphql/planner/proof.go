// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/engine/resolve"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// maxProved is how much work it may take to show that a plan is right, in
// looks at a field or at a type (target).
const maxProved = 2_000_000

// errLongProof says that a plan was not shown to be right within maxProved.
var errLongProof = errors.New("it takes too long to show that the plan is right")

// typeName is the field with the name of an object's type.
const typeName = "__typename"

// proof shows that a plan gives what the operation selects. The engine does
// not look at that itself: it can plan the wrong thing or too little, and says
// nothing of it.
//
// The proof goes through the result from the top. At each place where objects
// can stand, and for each object type that they can be of, it knows which
// request gives which field, and shows that
//
//   - the result has the fields there that the operation selects for the type,
//     and no others,
//   - a request gives each of them, which asks for the field that the
//     operation names, with its arguments,
//   - each request for an entity there has the fields of a key by which the
//     subgraph resolves the type, and those that the fields it asks for
//     require, from requests that are answered before it is sent,
//   - no request asks a subgraph for a field that it does not resolve there,
//   - each field of a mutation runs once, and after the ones before it with all
//     that is selected of them.
type proof struct {
	whole  *facts
	graphs []*facts
	// narrows is set while the proof notes for which objects each request is.
	narrows bool
	steps   int
	// been has the places that the proof was at, by their keys, with the
	// notes from there and from below. The same place is there again for each
	// type of the objects around that has something else beside it. marks has
	// the numbers that the keys are made of.
	been  map[string][]note
	marks map[mark]int
	notes []note
}

// note says that an object which a request is for has all that the request
// needs of it, or that one lacks something.
type note struct {
	r     *request
	whole bool
}

// mark is a gift, a want or a request in the key of a place.
type mark struct {
	from   *request
	on     *fact
	first  *syntax.Selection
	many   int
	object *resolve.Object
	before int
}

// request is a request of a plan.
type request struct {
	graph int
	// turn says when it is sent: when all of lower turns are answered.
	turn int
	path []hop
	// given is what it says of an entity, nil for a request for the fields
	// of on, a root type.
	given   *resolve.Object
	on      string
	selects []syntax.Selection
	// variables are the operation's variables behind its own.
	variables map[string]string
}

// hop is a step on the way to the objects that a request is for: from those
// of the types, or from all without any, through the field with the key.
type hop struct {
	key   string
	types []string
	// element is what the engine has for the step, nil for none, and only
	// and not are the types from which it leads to objects that have what
	// the request needs of them, and those from which it leads to others.
	element   *resolve.FetchItemPathElement
	only, not map[string]bool
}

// gift is a selection set on the type on: of the answer to a request, or of
// the operation where from is nil.
type gift struct {
	from    *request
	on      *fact
	selects []syntax.Selection
}

// got is a field of a gift.
type got struct {
	*gift
	field *syntax.Selection
}

// want are fields that have to be there when the requests of all turns below
// before are answered: those of the result, or those that a request needs.
type want struct {
	object *resolve.Object
	before int
}

// place is where objects can stand.
type place struct {
	// at is the way there, and up has the types of the objects around, as
	// the data names them.
	at []string
	up []string
	// types are the object types that they can be of. lists is how many lists
	// they are in below the objects around, one in another, and always is set
	// for one that is there with these.
	types  []string
	lists  int
	always bool
	// asked are the selection sets of the operation there, and gifts those of
	// the requests that return the objects.
	asked, gifts []gift
	wants        []want
	// through are the requests that are for these objects or for some that
	// are further down.
	through []*request
}

// condition is what holds for some types alone: the fields of a selection
// set or a field that is wanted.
type condition struct {
	gift  *gift
	field *resolve.Field
	// want is the place of what wants the field among the wants.
	want int
}

// prove is show for a plan that it may correct. The engine does not say from
// which types a list leads to the objects of a request, and one that is meant
// for the objects below one type may be sent when those below another are
// there too, without what it needs of them. It is led to the former alone
// then.
func (p *proof) prove(on string, asked []syntax.Selection, data *resolve.Object, rs []*request) error {
	err := p.show(on, asked, data, rs)
	if err == nil {
		return nil
	}
	p.narrows = true
	no := p.show(on, asked, data, rs)
	p.narrows = false
	if no != nil || !narrow(rs) {
		return err
	}
	return p.show(on, asked, data, rs)
}

// narrow leads the requests rs to the objects alone that have what they need,
// where a type on the way tells these from the others. It reports whether it
// did so for one.
func narrow(rs []*request) bool {
	some := false
	for _, r := range rs {
		for i := range r.path {
			h := &r.path[i]
			tells := h.element != nil && len(h.not) > 0 && len(h.only) > 0 && !h.only[""]
			for name := range h.only {
				tells = tells && !h.not[name]
			}
			if tells {
				h.types = slices.Sorted(maps.Keys(h.only))
				h.element.TypeNames, some = h.types, true
				break
			}
		}
	}
	return some
}

// show returns why the plan does not give what the operation with the
// selection set asked on the root type on selects. data is its result and rs
// are its requests in their turns.
func (p *proof) show(on string, asked []syntax.Selection, data *resolve.Object, rs []*request) error {
	p.been, p.marks, p.notes = map[string][]note{}, map[mark]int{}, nil
	for _, r := range rs {
		var root *fact
		if r.given == nil {
			if root = p.graphs[r.graph].types[r.on]; root == nil {
				return p.wrong(nil, "it asks %s for a %s, which it does not have", p.graphs[r.graph].name, r.on)
			}
		}
		if err := p.answers(p.graphs[r.graph], root, r.selects, nil, r.given != nil); err != nil {
			return err
		}
	}
	if on == rootOf(syntax.Mutation) {
		if err := p.inTurn(asked, rs); err != nil {
			return err
		}
	}
	return p.place(&place{
		types: []string{on}, asked: []gift{{on: p.whole.types[on], selects: asked}}, wants: []want{{data, math.MaxInt}}, through: rs,
	})
}

// inTurn shows that the fields ss of a mutation run once each, one after the
// other, and that no other mutation runs with what is below them.
func (p *proof) inTurn(ss []syntax.Selection, rs []*request) error {
	if err := p.spend(len(ss) * len(rs)); err != nil {
		return err
	}
	done := -1
	for i := range ss {
		if ss[i].Name == typeName {
			continue
		}
		key, runs, last := ss[i].ResponseKey(), 0, done
		for _, r := range rs {
			switch {
			case len(r.path) > 0 && r.path[0].key == key:
				last = max(last, r.turn)
			case r.given == nil && slices.ContainsFunc(r.selects, func(s syntax.Selection) bool { return s.ResponseKey() == key }):
				if runs++; r.turn <= done {
					return p.wrong(nil, "it runs the mutation %s before it has what is selected of the one ahead", key)
				}
				last = max(last, r.turn)
			default:
			}
		}
		if runs > 1 {
			return p.wrong(nil, "it runs the mutation %s more than once", key)
		}
		done = last
	}
	for _, r := range rs {
		if r.given == nil && len(r.path) > 0 && r.on == rootOf(syntax.Mutation) {
			return p.wrong(nil, "it asks %s for a mutation below another", p.graphs[r.graph].name)
		}
	}
	return nil
}

// wrong returns what is wrong with the plan, at a place.
func (p *proof) wrong(at []string, format string, args ...any) error {
	for i, a := range args {
		if s, ok := a.(string); ok {
			args[i] = strconv.Quote(s)
		}
	}
	text := fmt.Sprintf(format, args...)
	if len(at) > 0 {
		text = "at " + strings.Join(at, ".") + " " + text
	}
	return errors.New("the engine has a wrong plan: " + text)
}

// spend counts work.
func (p *proof) spend(n int) error {
	if p.steps += n; p.steps > maxProved {
		return errLongProof
	}
	return nil
}

// answers shows that the subgraph g resolves what ss select on the type on,
// nil for any entity. known are the fields that it has there because another
// of its fields provides them. given is set where it is told what the fields
// require, which entity looks at.
func (p *proof) answers(g *facts, on *fact, ss []syntax.Selection, known [][]syntax.Selection, given bool) error {
	if err := p.spend(len(ss)); err != nil {
		return err
	}
	for i := range ss {
		s := &ss[i]
		if s.Kind != syntax.Field {
			to := g.types[s.Name]
			if to == nil {
				return p.wrong(nil, "it asks %s for the type %s, which it does not have", g.name, s.Name)
			}
			if err := p.answers(g, to, s.Selections, known, given); err != nil {
				return err
			}
			continue
		}
		if s.Name == typeName {
			continue
		}
		if on == nil || on.fields[s.Name] == nil {
			return p.wrong(nil, "it asks %s for the field %s, which it does not have", g.name, s.Name)
		}
		f := on.fields[s.Name]
		if !f.resolves || f.requires != nil {
			for _, o := range on.here {
				if err := p.answersFor(g, o, s.Name, known, given); err != nil {
					return err
				}
			}
		}
		var below [][]syntax.Selection
		for _, set := range slices.Concat(known, on.known) {
			for _, k := range find(set, s.Name, on.name) {
				below = append(below, k.Selections)
			}
		}
		if f.provides != nil && on.object() {
			below = append(below, f.provides)
		}
		if err := p.answers(g, f.to, s.Selections, below, false); err != nil {
			return err
		}
	}
	return nil
}

// answersFor is answers for the field called name of the object type o.
func (p *proof) answersFor(g *facts, o *fact, name string, known [][]syntax.Selection, given bool) error {
	if err := p.spend(1); err != nil {
		return err
	}
	known = slices.Concat(known, o.known)
	switch f := o.fields[name]; {
	case f == nil || !f.resolves && !covers(known, []syntax.Selection{{Kind: syntax.Field, Name: name}}, o.name):
		return p.wrong(nil, "it asks %s for %s, which it does not resolve", g.name, o.name+"."+name)
	case !given && !covers(known, f.requires, o.name):
		return p.wrong(nil, "it asks %s for %s without what that requires", g.name, o.name+"."+name)
	default:
		return nil
	}
}

// find returns the selections of the field called name in ss, for an object
// of the type of.
func find(ss []syntax.Selection, name, of string) []*syntax.Selection {
	var out []*syntax.Selection
	for i := range ss {
		switch s := &ss[i]; {
		case s.Kind == syntax.Field && s.Name == name:
			out = append(out, s)
		case s.Kind != syntax.Field && s.Name == of:
			out = append(out, find(s.Selections, name, of)...)
		default:
		}
	}
	return out
}

// covers reports whether the field sets known together have what ss select of
// an object of the type of.
func covers(known [][]syntax.Selection, ss []syntax.Selection, of string) bool {
	for i := range ss {
		var below [][]syntax.Selection
		found := false
		for _, set := range known {
			for _, s := range find(set, ss[i].Name, of) { //nolint:gosec // G602: i is an index of ss.
				found, below = true, append(below, s.Selections)
			}
		}
		if !found || !covers(below, ss[i].Selections, of) { //nolint:gosec // G602: as above.
			return false
		}
	}
	return true
}

// key returns what the proof looks at of a place, beside the types of the
// objects around it: where two places have one key, the same holds for both.
// The types of the objects there follow from the gifts.
func (p *proof) key(at *place) string {
	key := number(nil, len(at.at))
	add := func(m mark) {
		n, ok := p.marks[m]
		if !ok {
			n = len(p.marks)
			p.marks[m] = n
		}
		key = number(key, n)
	}
	for _, gs := range [...][]gift{at.asked, at.gifts} {
		key = number(key, len(gs))
		for _, g := range gs {
			m := mark{from: g.from, on: g.on, many: len(g.selects)}
			if m.many > 0 {
				m.first = &g.selects[0]
			}
			add(m)
		}
	}
	for _, w := range at.wants {
		add(mark{object: w.object, before: w.before})
	}
	for _, r := range at.through {
		add(mark{from: r})
	}
	return string(key)
}

// place shows that the objects at one place, and all below them, have what is
// wanted.
func (p *proof) place(at *place) error {
	if err := p.spend(1 + len(at.asked) + len(at.gifts) + len(at.wants) + len(at.through)); err != nil {
		return err
	}
	key := p.key(at)
	if notes, ok := p.been[key]; ok {
		for _, n := range notes {
			p.note(n, at.up)
		}
		return p.spend(len(notes))
	}
	since := len(p.notes)
	if err := p.objects(at); err != nil {
		return err
	}
	// One note of each kind says it all.
	kept := p.notes[since:since]
	for _, n := range p.notes[since:] {
		if !slices.Contains(kept, n) {
			kept = append(kept, n)
		}
	}
	p.notes = p.notes[:since+len(kept)]
	p.been[key] = slices.Clone(kept)
	return nil
}

// note notes n for the steps from the objects around a place, which are of
// the types up.
func (p *proof) note(n note, up []string) {
	for i, name := range up {
		n.r.path[i].leads(name, n.whole)
	}
	p.notes = append(p.notes, n)
}

// objects is place for each type of the objects there.
func (p *proof) objects(at *place) error {
	var ends []*request
	wants := slices.Clone(at.wants)
	var conditions []condition
	always, by := []int{}, map[string][]int{}
	work := len(at.types)
	split := func(g *gift) {
		var into func(g *gift, over []string, some bool)
		into = func(g *gift, over []string, some bool) {
			i := len(conditions)
			conditions = append(conditions, condition{gift: g})
			if work += 1 + len(over); !some {
				always = append(always, i)
			}
			for _, name := range over {
				by[name] = append(by[name], i)
			}
			for j := range g.selects {
				s := &g.selects[j]
				if s.Kind == syntax.Field {
					continue
				}
				on := p.of(g.from).types[s.Name]
				if on == nil {
					continue
				}
				to := on.objects
				if some {
					to = shared(on.objects, over)
				}
				if len(to) > 0 {
					into(&gift{g.from, on, s.Selections}, to, true)
				}
			}
		}
		into(g, nil, false)
	}
	for i := range at.asked {
		split(&at.asked[i])
	}
	for i := range at.gifts {
		split(&at.gifts[i])
	}
	for _, r := range at.through {
		if len(r.path) == len(at.at) {
			ends = append(ends, r)
			continue
		}
		for _, name := range r.path[len(at.at)].types {
			by[name] = append(by[name], len(conditions))
		}
		conditions = append(conditions, condition{})
	}
	slices.SortStableFunc(ends, func(a, b *request) int { return a.turn - b.turn })
	for _, r := range ends {
		g := &gift{from: r, selects: r.selects}
		if r.given == nil {
			g.on = p.graphs[r.graph].types[r.on]
		} else {
			wants = append(wants, want{r.given, r.turn})
		}
		split(g)
	}
	for i, w := range wants {
		for _, f := range w.object.Fields {
			if f.OnTypeNames == nil {
				always = append(always, len(conditions))
			}
			for _, name := range f.OnTypeNames {
				by[string(name)] = append(by[string(name)], len(conditions))
			}
			conditions = append(conditions, condition{field: f, want: i})
			work += 1 + len(f.OnTypeNames)
		}
	}
	if err := p.spend(work); err != nil {
		return err
	}
	v := &visit{proof: p, place: at, wants: wants, ends: ends, conditions: conditions, always: always, by: by}
	// Types for which the same holds are as one.
	seen := map[string]bool{}
	var key []byte
	for _, of := range at.types {
		key = key[:0]
		for _, i := range by[of] {
			key = number(key, i)
		}
		if seen[string(key)] {
			continue
		}
		seen[string(key)] = true
		if err := v.object(of); err != nil {
			return err
		}
	}
	return nil
}

// of returns the facts of the subgraph that r asks, or those of the whole
// graph.
func (p *proof) of(r *request) *facts {
	if r == nil {
		return p.whole
	}
	return p.graphs[r.graph]
}

// visit is the proof for one place.
type visit struct {
	*proof
	*place
	wants      []want
	ends       []*request
	conditions []condition
	// always are the conditions that hold for every type, and by those that
	// hold for one.
	always []int
	by     map[string][]int
}

// object shows that an object of the type of has what is wanted at the place.
func (v *visit) object(of string) error {
	asked, has := map[string][]got{}, map[string][]got{}
	take := func(g *gift) {
		into := has
		if g.from == nil {
			into = asked
		}
		for i := range g.selects {
			if s := &g.selects[i]; s.Kind == syntax.Field {
				into[s.ResponseKey()] = append(into[s.ResponseKey()], got{g, s})
			}
		}
	}
	late := map[*request][]*gift{}
	for i := range v.each(of) {
		switch g := v.conditions[i].gift; {
		case g == nil:
		case g.from != nil && len(g.from.path) == len(v.at):
			late[g.from] = append(late[g.from], g)
		default:
			take(g)
		}
	}
	wants := v.wants[:len(v.wants):len(v.wants)]
	runs := map[int]bool{}
	next := len(v.place.wants)
	for _, r := range v.ends {
		i := -1
		if r.given != nil {
			i = next
			next++
		}
		if len(v.at) > 0 && !slices.ContainsFunc(v.gifts, func(g gift) bool { return g.from.turn < r.turn }) {
			continue
		}
		if i >= 0 {
			gives, err := v.entity(r, i, of, has, late[r])
			if err != nil {
				return err
			}
			if !gives {
				continue
			}
			runs[i] = true
		}
		for _, g := range late[r] {
			take(g)
		}
	}
	for key, gs := range has {
		for _, g := range gs[1:] {
			if g.field.Name != gs[0].field.Name {
				return v.wrong(v.at, "one request asks for %s as %s and another for %s", gs[0].field.Name, key, g.field.Name)
			}
		}
	}
	name, err := v.named(has, of, math.MaxInt)
	if err != nil {
		return err
	}
	below := &children{visit: v, asked: asked, has: has, name: name, places: map[string]*place{}}
	for i, w := range wants {
		if i >= len(v.place.wants) && !runs[i] {
			continue
		}
		if err := v.want(i, w, of, below); err != nil {
			return err
		}
	}
	for _, r := range v.through {
		if len(r.path) == len(v.at) {
			continue
		}
		h := &r.path[len(v.at)]
		as, err := v.named(has, of, r.turn)
		if err != nil {
			return err
		}
		leads := (len(h.types) == 0 || as == "" || slices.Contains(h.types, as)) && before(has[h.key], r.turn)
		c := (*place)(nil)
		if leads {
			c = below.at(h.key)
		}
		switch {
		case c != nil && c.lists > 1:
			return v.wrong(c.at, "it asks %s for objects in a list of lists, where the engine finds none", v.graphs[r.graph].name)
		case r.given == nil && (c == nil || !c.always):
			// The engine puts the answer in place of the whole result where
			// there is no object that it is for.
			return v.wrong(v.at, "it asks %s for fields of the type %s below an object that may not be there", v.graphs[r.graph].name, r.on)
		case c != nil:
			c.through = append(c.through, r)
		default:
		}
	}
	for _, key := range slices.Sorted(maps.Keys(below.places)) {
		if err := v.proof.place(below.places[key]); err != nil {
			return err
		}
	}
	return nil
}

// each returns the conditions that hold for the type called name.
func (v *visit) each(name string) func(yield func(int) bool) {
	return func(yield func(int) bool) {
		for _, is := range [...][]int{v.always, v.by[name]} {
			for _, i := range is {
				if !yield(i) {
					return
				}
			}
		}
	}
}

// before reports whether one of gs is there before the turn.
func before(gs []got, turn int) bool {
	return slices.ContainsFunc(gs, func(g got) bool { return g.from.turn < turn })
}

// named returns the name of its type that an object of the type of has in the
// data before the turn, or "". That is another one where only a subgraph gave
// it that has one type in place of the interface.
func (v *visit) named(has map[string][]got, of string, turn int) (string, error) {
	name, last := "", -1
	for _, g := range has[typeName] {
		is, now := v.graphs[g.from.graph].local(of), g.from.turn
		switch {
		case now >= turn || now < last || g.field.Name != typeName:
		case now == last && is != name:
			return "", v.wrong(v.at, "two requests of one turn give an object of the type %s different names", of)
		default:
			name, last = is, now
		}
	}
	return name, nil
}

// entity reports whether the request r, whose representation is the want i,
// asks for an object of the type of, and shows that it does so rightly. gs
// are the fields that it asks for.
func (v *visit) entity(r *request, i int, of string, has map[string][]got, gs []*gift) (bool, error) {
	name, err := v.named(has, of, r.turn)
	if err != nil {
		return false, err
	}
	g := v.graphs[r.graph]
	paths, sent, whole := map[string]bool{}, "", true
	for j := range v.each(name) {
		c := v.conditions[j]
		if c.field == nil || c.want != i {
			continue
		}
		s, constant := c.field.Value.(*resolve.StaticString)
		if string(c.field.Name) == typeName {
			sent = name
			if constant {
				sent = s.Value
			}
		}
		if path := c.field.Value.NodePath(); !constant && len(path) == 1 && !before(has[path[0]], r.turn) {
			if !c.field.Value.NodeNullable() {
				// The engine leaves out an entity without a field that is
				// never null, for the object came by a way on which that has
				// served already.
				return false, nil
			}
			whole = false
		}
		under(paths, "", c.field)
	}
	if len(paths) == 0 {
		return false, nil
	}
	if v.narrows {
		if v.note(note{r, whole}, v.up); !whole {
			return false, nil
		}
	}
	to := g.types[sent]
	if to == nil || !slices.ContainsFunc(to.enters, func(key map[string]bool) bool { return includes(paths, key) }) {
		return false, v.wrong(v.at, "it asks %s for the entity %s by what is no key of it there", g.name, sent)
	}
	if _, ok := slices.BinarySearch(to.objects, of); !ok {
		return false, nil
	}
	for _, s := range gs {
		for j := range s.selects {
			f := g.field(g.local(of), s.selects[j].Name)
			if s.selects[j].Kind == syntax.Field && f != nil && !includes(paths, f.paths) {
				return false, v.wrong(v.at, "it asks %s for %s without what that requires", g.name, of+"."+s.selects[j].Name)
			}
		}
	}
	return true, nil
}

// leads notes whether the step leads from an object called name to one that
// has what the request needs.
func (h *hop) leads(name string, whole bool) {
	to := &h.not
	if whole {
		to = &h.only
	}
	if *to == nil {
		*to = map[string]bool{}
	}
	(*to)[name] = true
}

// want shows that an object of the type of has what the want i, w, wants, and
// notes what it wants below that.
func (v *visit) want(i int, w want, of string, below *children) error {
	result := w.before == math.MaxInt
	if _, ok := w.object.InaccessibleTypes[of]; ok && result {
		// Clients see nothing of such an object.
		return nil
	}
	if w.object.Unresolvable {
		return v.wrong(v.at, "no subgraph has something of what is selected of an object of the type %s", of)
	}
	name, err := v.named(below.has, of, w.before)
	if err != nil {
		return err
	}
	shown := map[string]bool{}
	for j := range v.each(name) {
		c := v.conditions[j]
		if c.field == nil || c.want != i {
			continue
		}
		f := c.field
		key, wanted := "", string(f.Name)
		if path := f.Value.NodePath(); len(path) == 1 {
			key = path[0]
		} else if len(path) > 1 {
			return v.wrong(v.at, "it takes %s from more than one field", wanted)
		}
		if result {
			if shown[wanted] {
				return v.wrong(v.at, "the result has %s twice", wanted)
			}
			shown[wanted] = true
			as := asked(below.asked, wanted)
			if as == nil || f.Info != nil && f.Info.Name != as.Name {
				return v.wrong(v.at, "the result has %s, which nobody asked for", wanted)
			}
			wanted = as.Name
		}
		if _, constant := f.Value.(*resolve.StaticString); constant {
			continue
		}
		found := false
		for _, g := range below.has[key] {
			if g.from.turn >= w.before {
				continue
			}
			found = true
			if g.field.Name != wanted {
				return v.wrong(v.at, "it takes %s from %s", wanted, g.field.Name)
			}
			if result && !sameArguments(g, asked(below.asked, key)) {
				return v.wrong(v.at, "it asks for %s with other arguments", wanted)
			}
		}
		if !found {
			return v.wrong(v.at, "nothing gives %s of an object of the type %s in time", wanted, of)
		}
		if result && wanted == typeName && name != of {
			return v.wrong(v.at, "an object of the type %s is called %s", of, name)
		}
		if o := objectOf(f.Value); o != nil {
			if c := below.at(key); c != nil {
				c.wants = append(c.wants, want{o, w.before})
			}
		}
	}
	if result {
		for key := range below.asked {
			if !shown[key] && key != placeholder {
				return v.wrong(v.at, "the result has no %s of an object of the type %s", key, of)
			}
		}
	}
	return nil
}

// placeholder is the key of a selection that stands in the operation in place
// of none, which the engine leaves out of the result.
const placeholder = "__internal_typename"

// asked returns the selection of the operation with the key, or nil.
func asked(by map[string][]got, key string) *syntax.Selection {
	if gs := by[key]; len(gs) > 0 {
		return gs[0].field
	}
	return nil
}

// sameArguments reports whether g gives the field its arguments as the
// operation does in s.
func sameArguments(g got, s *syntax.Selection) bool {
	if s == nil || len(g.field.Arguments) != len(s.Arguments) {
		return s == nil
	}
	for i := range s.Arguments {
		a := &s.Arguments[i]
		j := slices.IndexFunc(g.field.Arguments, func(b syntax.Argument) bool { return b.Name == a.Name })
		if j < 0 || a.Value.Kind == syntax.VariableValue && g.from.variables[g.field.Arguments[j].Value.Text] != a.Value.Text {
			return false
		}
	}
	return true
}

// objectOf returns the object in the node n, below its lists, or nil.
func objectOf(n resolve.Node) *resolve.Object {
	for {
		switch v := n.(type) {
		case *resolve.Array:
			n = v.Item
		case *resolve.Object:
			return v
		default:
			return nil
		}
	}
}

// children are the places below one, for objects of one type there.
type children struct {
	*visit
	asked, has map[string][]got
	name       string
	places     map[string]*place
}

// at returns the place of the objects in the field with the key, or nil if
// there are none.
func (c *children) at(key string) *place {
	below, ok := c.places[key]
	if ok {
		return below
	}
	for i, g := range c.has[key] {
		f := g.on.fields[g.field.Name]
		if f == nil || f.to == nil {
			return nil
		}
		if i == 0 {
			below = &place{
				at: append(c.visit.at[:len(c.visit.at):len(c.visit.at)], key), up: append(c.up[:len(c.up):len(c.up)], c.name),
				types: f.to.objects, lists: f.lists, always: f.always,
			}
		} else {
			below.types = shared(below.types, f.to.objects)
		}
		below.gifts = append(below.gifts, gift{g.from, f.to, g.field.Selections})
	}
	if below == nil {
		return nil
	}
	for _, g := range c.asked[key] {
		if f := g.on.fields[g.field.Name]; f != nil {
			below.asked = append(below.asked, gift{nil, f.to, g.field.Selections})
		}
	}
	c.places[key] = below
	return below
}
