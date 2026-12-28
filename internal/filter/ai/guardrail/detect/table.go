// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
)

// budget is what the tables of a Set may take: bytes together, bytes of one
// pattern, and instructions that threads reach while they are filled.
type budget struct{ all, each, visits int }

// tables is the budget of a Set (target). Filling them takes 100 ms at
// most (target).
func tables() budget { return budget{all: 4 << 20, each: 256 << 10, visits: 16 << 20} }

// fill fills the tables of patterns. Each first gets an equal share. What
// some leave goes to the others, in their order.
func (b budget) fill(patterns []*pattern) {
	if len(patterns) == 0 {
		return
	}
	m := new(mover)
	fillers := make([]*filler, len(patterns))
	for i, p := range patterns {
		fillers[i] = newFiller(p, m)
	}
	bytes, share := 0, min(b.each, b.all/len(patterns))
	for i, f := range fillers {
		visits := b.visits / len(patterns) * (i + 1)
		for f.bytes < share && m.visits < visits {
			if !f.fill() {
				break
			}
		}
		bytes += f.bytes
	}
	for _, f := range fillers {
		for had := f.bytes; had < b.each && bytes < b.all && m.visits < b.visits && f.fill(); had = f.bytes {
			bytes += f.bytes - had
		}
		f.finish()
	}
}

// table holds what a character of each class does to the states of a
// pattern, as far as they fit. A state it does not hold is worked out by a
// mover whenever it comes up.
type table struct {
	// moves has a row for each state, of a move for each class and one for
	// the end of the text. The first row, away, stands for every state that
	// has none, and all its moves are outside the table.
	moves []move
	// width is the length of a row.
	width int
	// idle is the row of the state without threads, by the kind of the
	// character before.
	idle    [kinds]uint32
	actions []action
	// states holds the state of each row, and rows the row of each state,
	// unless the table holds every state.
	states []string
	rows   map[string]uint32
	// groups is the most groups of a state in the table.
	groups int
}

// move is what a character does to a state: the row of the next one, and
// what happens meanwhile.
type move struct{ to, action uint32 }

const (
	// away is the row of a state that the table does not hold.
	away = 0
	// rest is no row: no thread is left.
	rest = math.MaxUint32
	// nothing is the action of a move that completes no match and keeps
	// every group, and opening that of one that also starts another group.
	// outside is that of a move the table does not hold.
	nothing, opening, outside = 0, 1, 2
)

// filler fills the table of a pattern, the states that are likely to come
// up first.
type filler struct {
	p *pattern
	m *mover
	// states are those found, ids numbers them, and rows holds the row of
	// each that has one.
	states []string
	ids    map[string]uint32
	rows   []uint32
	// open lists the states to fill by how unlikely a way to them is, and
	// rarity says by how much a character of each class adds to that.
	open   [][]uint32
	rarity []int
	// actions numbers the actions by their content.
	actions map[string]uint32
	key     []byte
	// bytes is what the table takes so far.
	bytes int
}

// newFiller starts the table of p with the rows of the states without
// threads, which it holds whatever they take.
func newFiller(p *pattern, m *mover) *filler {
	p.width = p.classes.n + 1
	p.actions = make([]action, outside+1)
	p.moves = make([]move, p.width)
	for class := range p.moves {
		p.moves[class] = move{away, outside}
	}
	f := &filler{p: p, m: m, rarity: rarities(p), ids: map[string]uint32{}, actions: map[string]uint32{}}
	for _, before := range p.before {
		f.id([]byte{byte(before)}, 0)
	}
	for range len(f.states) {
		f.fill()
	}
	return f
}

// sample is text as detectors see it, to tell common characters from rare
// ones.
const sample = `Hello, thank you for your message about order 48213. The parcel left our store in Hamburg on
2026-03-14 and should reach you within three days. If it does not, please write to help@example.com or call us
at +49 40 5550 1234 between 9:00 and 17:00.

- The café’s invoice (no. 7731) is attached: it lists every item, its price and the discount we have agreed on.
- To change the address, set "city" and "street" in your profile, or run: update_profile --id=512 --city=Bonn
`

// rarities returns for each class of p how rare its characters are, in
// halvings.
func rarities(p *pattern) []int {
	rarity := make([]int, p.width)
	for _, c := range sample {
		rarity[p.classes.of(c)]++
	}
	for class, n := range rarity {
		rarity[class] = bits.Len32(index(len(sample) / (n + 1)))
	}
	return rarity
}

// id returns the number of state, after noting that a way of this rarity
// leads to it.
func (f *filler) id(state []byte, rarity int) uint32 {
	id, ok := f.ids[string(state)]
	if !ok {
		id = index(len(f.states))
		s := string(state)
		f.ids[s] = id
		f.states = append(f.states, s)
		f.rows = append(f.rows, away)
		f.bytes += len(s) + 64 // The state, and its place in two lists and a map.
	}
	if f.rows[id] == away {
		for len(f.open) <= rarity {
			f.open = append(f.open, nil)
		}
		f.open[rarity] = append(f.open[rarity], id)
	}
	return id
}

// next returns the state to fill next and how unlikely the way to it is.
func (f *filler) next() (id uint32, rarity int, ok bool) {
	for rarity, open := range f.open {
		for len(open) > 0 {
			id, open = open[0], open[1:]
			if f.open[rarity] = open; f.rows[id] == away {
				return id, rarity, true
			}
		}
	}
	return 0, 0, false
}

// fill adds the row of the next state and reports whether there is one.
func (f *filler) fill() bool {
	id, rarity, ok := f.next()
	if !ok {
		return false
	}
	p, state := f.p, []byte(f.states[id])
	f.rows[id] = index(len(p.moves))
	groups := groupsOf(state)
	p.groups = max(p.groups, groups)
	for class := range p.width {
		f.m.move(p, state, class)
		to := uint32(rest)
		if len(f.m.state) > 1 {
			to = f.id(f.m.state, rarity+f.rarity[class])
		}
		p.moves = append(p.moves, move{to, f.action(groups)})
	}
	f.bytes += 8 * p.width
	return true
}

// action returns the number of the action that the mover has worked out
// for a state of so many groups.
func (f *filler) action(groups int) uint32 {
	a := f.m.action
	for a.same < len(a.keep) && a.keep[a.same] == index(a.same) {
		a.same++
	}
	if a.before == none && a.after == none && a.same == len(a.keep) {
		switch len(a.keep) - groups {
		case 0:
			return nothing
		case 1:
			return opening
		}
	}
	f.key = binary.AppendVarint(f.key[:0], int64(a.before))
	f.key = binary.AppendVarint(f.key, int64(a.after))
	for _, g := range a.keep {
		f.key = binary.AppendUvarint(f.key, uint64(g))
	}
	n, ok := f.actions[string(f.key)]
	if !ok {
		n = index(len(f.p.actions))
		f.actions[string(f.key)] = n
		a.keep = slices.Clone(a.keep)
		f.p.actions = append(f.p.actions, a)
		f.bytes += 48 + 4*len(a.keep)
	}
	return n
}

// groupsOf returns how many groups state has.
func groupsOf(state []byte) int {
	n := 0
	for threads := state[1:]; len(threads) > 0; threads = threads[4:] {
		if binary.LittleEndian.Uint32(threads)&opens != 0 {
			n++
		}
	}
	return n
}

// finish leaves the table to the pattern. A move to a state without a row
// is outside the table.
func (f *filler) finish() {
	p := f.p
	for k, before := range p.before {
		p.idle[k] = f.rows[f.ids[string([]byte{byte(before)})]]
	}
	whole := true
	for i := range p.moves[p.width:] {
		m := &p.moves[p.width+i]
		if m.to == rest {
			continue
		}
		if m.to = f.rows[m.to]; m.to == away {
			m.action, whole = outside, false
		}
	}
	p.moves = slices.Clip(p.moves)
	if whole {
		return
	}
	p.states = make([]string, len(p.moves)/p.width-1)
	p.rows = make(map[string]uint32, len(p.states))
	for id, row := range f.rows {
		if row != away {
			p.states[int(row)/p.width-1] = f.states[id]
			p.rows[f.states[id]] = row
		}
	}
}
