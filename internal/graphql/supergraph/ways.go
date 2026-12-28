// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"cmp"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

const (
	// maxJumps is how many subgraphs the planner goes through at most to
	// reach another one.
	maxJumps = 10
	// nearJumps is how many it may take where there was a shorter way that is
	// too much to search for. A way of more jumps than these is one the
	// planner can get wrong.
	nearJumps = 3
	// maxDetours is how much work goes into finding detours for one
	// operation, in steps of a few nanoseconds (target).
	maxDetours = 10_000_000
	// keyNotes is how much the planner notes down for a key of a subgraph
	// at one place, where a jump from one subgraph to another counts one.
	keyNotes = 7
)

// ways are the keys of one type, by which the planner goes from one subgraph
// to another. It looks for every order of subgraphs that leads there, so long
// as each step goes by another key than the step before. With two keys that
// ten subgraphs share there are millions of such ways, for each place of an
// operation that has the type, and all but a few of them are detours. A
// subgraph gives the same entity by whichever key it is asked, so keys can be
// left out where the ways are too many.
type ways struct {
	name  string
	sets  []keySet
	stops []stop
	// others are the subgraphs that have the type without a key of it, so
	// that no way leads to them.
	others []int
}

// keySet is a key, with the fields it names, inner ones by their paths. over
// are the keys that name all of these and more, by their places.
type keySet struct {
	text  string
	paths map[string]bool
	over  []int
}

// stop is a subgraph, by its place in the list of subgraphs, with its part in
// each of the keys, and the place of the key in the list of the subgraph.
type stop struct {
	graph int
	roles []role
	at    []int
}

// role is what a subgraph does with a key.
type role uint8

const (
	// leaves is set for a key that the subgraph returns, enters for one it
	// resolves entities by, and sometimes for one that it returns only below
	// a field that provides it. The planner goes on from a subgraph by each
	// key it returns, so one that resolves entities by a key and returns it
	// has both roles or loses the first.
	leaves role = 1 << iota
	enters
	sometimes
)

// waysOf returns the ways between the subgraphs gs by the keys of the type
// called name, which those of with have.
func waysOf(gs []Subgraph, name string, with []int) *ways {
	w := &ways{name: name}
	number := map[string]int{}
	for i := range gs {
		of := stop{graph: i}
		for place, k := range gs[i].Keys {
			if k.Type != name {
				continue
			}
			n, ok := number[k.Set]
			if !ok {
				n = len(w.sets)
				number[k.Set] = n
				w.sets = append(w.sets, keySet{text: k.Set, paths: pathsOf(k.Set)})
			}
			as := leaves
			if k.Conditional {
				as = sometimes
			}
			if !k.SourceOnly {
				as |= enters
			}
			more := max(0, n+1-len(of.roles))
			of.roles, of.at = append(of.roles, make([]role, more)...), append(of.at, make([]int, more)...)
			of.roles[n], of.at[n] = as, place
		}
		if of.roles != nil {
			w.stops = append(w.stops, of)
		}
	}
	for i := range w.stops {
		of := &w.stops[i]
		more := len(w.sets) - len(of.roles)
		of.roles, of.at = append(of.roles, make([]role, more)...), append(of.at, make([]int, more)...)
	}
	for _, i := range with {
		if !slices.ContainsFunc(w.stops, func(s stop) bool { return s.graph == i }) {
			w.others = append(w.others, i)
		}
	}
	for s := range w.sets {
		for t := range w.sets {
			if within(w.sets[s].paths, w.sets[t].paths) {
				w.sets[s].over = append(w.sets[s].over, t)
			}
		}
	}
	return w
}

// pathsOf returns the paths of the fields that the key set names, which
// appendSet wrote.
func pathsOf(set string) map[string]bool {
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
	if s, err := parseSet(set); err == nil {
		walk("", s.selections)
	}
	return paths
}

// within reports whether b has all the paths of a and more.
func within(a, b map[string]bool) bool {
	if len(a) >= len(b) {
		return false
	}
	for path := range a {
		if !b[path] {
			return false
		}
	}
	return true
}

// among returns the ways between the subgraphs of part alone, whose keys can
// be left out without a change to w.
func (w *ways) among(part []bool) *ways {
	out := &ways{name: w.name, sets: w.sets}
	for _, s := range w.stops {
		if part[s.graph] {
			out.stops = append(out.stops, stop{graph: s.graph, roles: slices.Clone(s.roles), at: s.at})
		}
	}
	for _, i := range w.others {
		if part[i] {
			out.others = append(out.others, i)
		}
	}
	return out
}

// jump is a step from a subgraph to another one, by the key that the other
// one resolves the entity by. longer is set where that has more fields than
// the key that the subgraph returns. The planner takes such a step only where
// no way leads to a subgraph without one, and collects the other fields first.
type jump struct {
	to, by int
	longer bool
}

// jumps returns the jumps from each subgraph as the planner lists them.
func (w *ways) jumps() [][]jump {
	all := make([][]jump, len(w.stops))
	for from := range w.stops {
		add := func(by int, longer bool) {
			for to := range w.stops {
				if to != from && w.stops[to].roles[by]&enters != 0 {
					all[from] = append(all[from], jump{to: to, by: by, longer: longer})
				}
			}
		}
		for s, as := range w.stops[from].roles {
			if as&(leaves|sometimes) == 0 {
				continue
			}
			add(s, false)
			for _, t := range w.sets[s].over {
				add(t, true)
			}
		}
	}
	return all
}

// most is how many steps the planner may take to find the ways from one
// subgraph to another (target). Asking each of the subgraphs costs it about as
// much.
func (w *ways) most() int { return max(200, 10*len(w.stops)) }

// exactly reports whether a way without a jump to a longer key leads to each
// subgraph of asked from every other one that has the type.
func (w *ways) exactly(asked []bool) bool {
	var ends []int
	for i, s := range w.stops {
		if asked[s.graph] {
			ends = append(ends, i)
		}
	}
	for _, i := range w.others {
		if asked[i] && len(w.stops)+len(w.others) > 1 || !asked[i] && len(ends) > 0 {
			return false
		}
	}
	for from := range w.stops {
		jumped := w.lengths(source{from, -1}, true, nil)
		if slices.ContainsFunc(ends, func(to int) bool { return to != from && jumped[to] == 0 }) {
			return false
		}
	}
	return true
}

// cost returns how much the planner notes down at one place of the type: the
// keys, the jumps, and the steps to find the ways from each subgraph, with
// longer set also those by jumps to longer keys. It reports false where the
// steps for one subgraph are more than it may take.
func (w *ways) cost(longer bool) (int64, bool) {
	jumps := w.jumps()
	n := int64(0)
	for _, from := range jumps {
		n += int64(len(from))
	}
	if len(w.sets) < 2 {
		// No step goes by the key of the step before it, so there is one for
		// each jump.
		return int64(len(w.stops))*keyNotes + 2*n, true
	}
	for _, s := range w.stops {
		for _, as := range s.roles {
			if as != 0 {
				n += keyNotes
			}
		}
	}
	most, steps := w.most(), 0
	seen := make([]bool, len(w.stops))
	var walk func(at, by, jumped int, longer bool)
	walk = func(at, by, jumped int, longer bool) {
		if steps++; steps > most || jumped == maxJumps {
			return
		}
		seen[at] = true
		for _, j := range jumps[at] {
			if j.by != by && !seen[j.to] && (longer || !j.longer) {
				walk(j.to, j.by, jumped+1, longer)
			}
		}
		seen[at] = false
	}
	for from := range w.stops {
		for _, all := range [...]bool{false, true} {
			if all && !longer {
				break
			}
			steps = 0
			if walk(from, -1, 0, all); steps > most {
				return 0, false
			}
			n += int64(steps)
		}
	}
	return n, true
}

// shorten leaves keys out until the planner's search for a way between two of
// the subgraphs is a short one: first the keys that no way needs which is as
// short as any, then those without which there is still a way of nearJumps. It
// returns the cost of what is left, and reports whether it came to that.
func (w *ways) shorten(longer bool, effort *int) (int64, bool) {
	n, ok := w.cost(longer)
	if ok {
		return n, true
	}
	w.cover()
	if n, ok = w.cost(longer); ok {
		return n, true
	}
	return w.detour(longer, effort)
}

// source is a subgraph to go from: by every key that it always returns, and by
// the key more, which it returns only at some places, unless that is -1.
type source struct{ at, more int }

// sources returns every subgraph by itself, and then with each of the keys
// that it returns at some places.
func (w *ways) sources() []source {
	var out []source
	for at := range w.stops {
		out = append(out, source{at, -1})
	}
	for at := range w.stops {
		for key, as := range w.stops[at].roles {
			if as&sometimes != 0 {
				out = append(out, source{at, key})
			}
		}
	}
	return out
}

// lengths returns how many jumps the shortest way takes from the source s to
// each subgraph, 0 for none, with those of hubs alone between them, or any
// subgraph for nil. Unless exact is set, it takes the jumps to longer keys as
// well.
func (w *ways) lengths(s source, exact bool, hubs []bool) []int {
	out := make([]int, len(w.stops))
	left, entered := make([]bool, len(w.sets)), make([]bool, len(w.sets))
	ends := []int{s.at}
	for jumped := 1; len(ends) > 0 && jumped <= maxJumps; jumped++ {
		var next []int
		enter := func(key int) {
			if entered[key] {
				return
			}
			entered[key] = true
			for to := range w.stops {
				if to != s.at && out[to] == 0 && w.stops[to].roles[key]&enters != 0 {
					out[to] = jumped
					if hubs == nil || hubs[to] {
						next = append(next, to)
					}
				}
			}
		}
		for _, at := range ends {
			for key, as := range w.stops[at].roles {
				if left[key] || as&leaves == 0 && (jumped > 1 || key != s.more) {
					continue
				}
				left[key] = true
				enter(key)
				if !exact {
					for _, more := range w.sets[key].over {
						enter(more)
					}
				}
			}
		}
		ends = next
	}
	return out
}

// hubs returns the subgraphs that the ways between all the others go through:
// with these alone between them, each way is as short as it can be. It reports
// whether some way takes a jump to a longer key, for which any subgraph may
// have the fields that are missing.
func (w *ways) hubs() (hubs []bool, longer bool) {
	hubs = make([]bool, len(w.stops))
	for _, s := range w.sources() {
		short := w.lengths(s, true, nil)
		for _, exact := range [...]bool{true, false} {
			want := short
			if !exact {
				want = w.lengths(s, false, nil)
				for to, jumped := range want {
					longer = longer || jumped != 0 && short[to] == 0
				}
			}
			for w.missing(s, exact, want, hubs) {
			}
		}
	}
	return hubs, longer
}

// missing adds a hub for the nearest subgraph that no way as short as the one
// in want leads to from s through hubs. It reports whether there was one.
func (w *ways) missing(s source, exact bool, want []int, hubs []bool) bool {
	to := -1
	for i, jumped := range w.lengths(s, exact, hubs) {
		if jumped != want[i] && (to < 0 || want[i] < want[to]) {
			to = i
		}
	}
	if to < 0 {
		return false
	}
	// The ways to all that are nearer are there, and one of these is the last
	// stop before it. The one with the most keys serves the most ways.
	last, most := -1, 0
	for at, jumped := range want {
		if jumped != want[to]-1 || at == s.at || !w.leads(at, to, exact) {
			continue
		}
		keys := 0
		for _, as := range w.stops[at].roles {
			if as&enters != 0 {
				keys++
			}
		}
		if keys > most {
			last, most = at, keys
		}
	}
	hubs[last] = true
	return true
}

// leads reports whether one jump by a key that the subgraph at always returns
// leads from it to the subgraph to.
func (w *ways) leads(at, to int, exact bool) bool {
	enter := func(key int) bool { return w.stops[to].roles[key]&enters != 0 }
	for key, as := range w.stops[at].roles {
		if as&leaves != 0 && (enter(key) || !exact && slices.ContainsFunc(w.sets[key].over, enter)) {
			return true
		}
	}
	return false
}

// ranked returns the keys, first those that most subgraphs resolve, and of
// these the ones with the fewest fields.
func (w *ways) ranked() []int {
	order, shared := make([]int, len(w.sets)), make([]int, len(w.sets))
	for key := range w.sets {
		order[key] = key
		for _, s := range w.stops {
			if s.roles[key]&enters != 0 {
				shared[key]++
			}
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(shared[b], shared[a]), cmp.Compare(len(w.sets[a].paths), len(w.sets[b].paths)))
	})
	return order
}

// cover leaves out what no way needs: of the keys by which one can jump from
// a subgraph to another it keeps one, the first in the order of ranked. A
// shortest way is made of such jumps, so each one stays as short as it was.
// Jumps to longer keys stay only where there is no way without one.
func (w *ways) cover() {
	order := w.ranked()
	kept := make([][]role, len(w.stops))
	for i := range kept {
		kept[i] = make([]role, len(w.sets))
	}
	for from := range w.stops {
		roles := w.stops[from].roles
		done := make([]bool, len(w.stops))
		done[from] = true
		// keep keeps the jumps by the key s to the subgraphs that resolve the
		// entity by the key t and are not done yet, and returns these.
		keep := func(s, t int, as role) []int {
			var to []int
			for i := range w.stops {
				if !done[i] && w.stops[i].roles[t]&enters != 0 {
					kept[from][s] |= as
					kept[i][t] |= enters
					to = append(to, i)
				}
			}
			return to
		}
		for _, key := range order {
			if roles[key]&leaves != 0 {
				for _, i := range keep(key, key, leaves) {
					done[i] = true
				}
			}
		}
		// Where the subgraph returns the one key, it may not return another.
		for _, key := range order {
			if roles[key]&sometimes != 0 {
				keep(key, key, sometimes)
			}
		}
		// The planner takes a jump to a longer key only where there is no
		// other way at all.
		for to, jumped := range w.lengths(source{from, -1}, true, nil) {
			done[to] = done[to] || jumped > 0
		}
		for _, more := range order {
			for _, key := range order {
				if !slices.Contains(w.sets[key].over, more) {
					continue
				}
				switch {
				case roles[key]&leaves != 0:
					for _, i := range keep(key, more, leaves) {
						done[i] = true
					}
				case roles[key]&sometimes != 0:
					keep(key, more, sometimes)
				default:
				}
			}
		}
	}
	for i := range w.stops {
		w.stops[i].roles = homely(order, w.stops[i].roles, kept[i])
	}
}

// homely returns the roles kept of a subgraph that had those of had, with
// what goes with them: a key that it resolves entities by is one it returns
// where it did. A subgraph may have to be asked for an entity that it returned
// itself, for a field with a @requires, so it keeps a key that it both returns
// and resolves the entity by. One that no way goes through keeps what it had.
func homely(order []int, had, kept []role) []role {
	const home = leaves | enters
	for key, as := range kept {
		if as&enters != 0 {
			kept[key] = had[key]
		}
	}
	at := func(roles []role) int {
		return slices.IndexFunc(order, func(key int) bool { return roles[key]&home == home })
	}
	if !slices.ContainsFunc(kept, func(as role) bool { return as != 0 }) {
		return had
	}
	if i := at(had); i >= 0 && at(kept) < 0 {
		kept[order[i]] |= home
	}
	return kept
}

// detour leaves out keys that some shortest way needs, those that the fewest
// subgraphs share first, until no search is long. A subgraph stops to resolve
// entities by such a key, and then to return it. detour returns the cost of
// what is left, and reports whether it came to that with a way left wherever
// there was one, none of more than nearJumps that was not as long before. It
// takes what it does from effort, and gives up once that is used up.
func (w *ways) detour(longer bool, effort *int) (int64, bool) {
	sources := w.sources()
	roles := len(w.stops) * len(w.sets)
	before := make([][2][]int, len(sources))
	for i, s := range sources {
		before[i] = [2][]int{w.lengths(s, true, nil), w.lengths(s, false, nil)}
	}
	keeps := func() bool {
		for i, s := range sources {
			*effort -= 2 * roles
			for j, was := range before[i] {
				for to, is := range w.lengths(s, j == 0, nil) {
					if was[to] != 0 && (is == 0 || is > max(was[to], nearJumps)) {
						return false
					}
				}
			}
		}
		return true
	}
	// The subgraph with the most keys is the last to lose one, and so stays
	// the one that ways lead through.
	order := make([]int, len(w.stops))
	keys := make([]int, len(w.stops))
	for i := range w.stops {
		order[i] = i
		for _, as := range w.stops[i].roles {
			if as&enters != 0 {
				keys[i]++
			}
		}
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(keys[a], keys[b]) })
	ranked := w.ranked()
	for _, key := range slices.Backward(ranked) {
		// The ways are many because they go on from where they enter.
		for _, less := range [...]role{enters, leaves | sometimes} {
			for _, i := range order {
				had := slices.Clone(w.stops[i].roles)
				if had[key] == 0 || had[key]&enters != less&enters {
					continue
				}
				w.stops[i].roles[key] &^= less
				if w.stops[i].roles = homely(ranked, had, w.stops[i].roles); w.stops[i].roles[key] == had[key] {
					continue
				}
				if !keeps() {
					w.stops[i].roles = had
				} else {
					*effort -= w.most() * len(w.stops)
					if n, ok := w.cost(longer); ok {
						return n, true
					}
				}
				if *effort < 0 {
					return 0, false
				}
			}
		}
	}
	return 0, false
}

// unused returns the keys that w does without, of those that all has.
func (w *ways) unused(all *ways) []UnusedKey {
	var out []UnusedKey
	next := 0
	for _, s := range w.stops {
		for all.stops[next].graph != s.graph {
			next++
		}
		for key, had := range all.stops[next].roles {
			if s.roles[key] != had {
				out = append(out, UnusedKey{Subgraph: s.graph, Key: s.at[key], Returned: s.roles[key] != 0})
			}
		}
	}
	return out
}
