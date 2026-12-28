// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"encoding/binary"
	"regexp/syntax"
	"unicode"
)

// op is what an instruction does.
type op uint8

const (
	// opFail ends the thread.
	opFail op = iota
	// opMatch completes a match.
	opMatch
	// opRead takes a character of the set arg and goes on at out.
	opRead
	// opSplit goes on at out and, preferred less, at arg.
	opSplit
	// opAssert goes on at out where the assertion arg, a syntax.EmptyOp,
	// holds.
	opAssert
)

// inst is one instruction of a program.
type inst struct {
	op       op
	arg, out uint32
}

// pattern finds the matches of one RE2 expression in a text that arrives a
// character at a time, which the regexp package cannot do. What matches is
// exactly what regexp.Regexp.FindAllIndex returns: the leftmost match, of
// those the one the expression prefers, and then the next one from its end
// on. An empty match finds nothing.
//
// A thread is a place in the program that the text read so far leads to
// from some start. The threads are kept in the order of preference, in
// which an earlier start comes first. Of those at one instruction only the
// first counts, since the others could do nothing that it does not, so the
// instructions bound the threads, and the work for a character. A thread
// that completes a match ends every thread after it. The threads before it
// may still complete a match that is preferred, but that one starts no
// later and ends no earlier, so all the text of a match is certain to
// belong to a match once a thread completes it.
//
// The threads with one start are a group. The state of a pattern is its
// threads with their groups. Where each group starts is kept apart, so that
// states come back, and a table can hold what each character does to them.
type pattern struct {
	// detector is the position in config of the detector.
	detector int
	insts    []inst
	start    uint32
	classes  classes
	members  members
	// kinds is the kind of the characters of each class, and edge for the
	// end of the text, which is the class after the last. A kind that no
	// assertion of the pattern asks for is other.
	kinds []kind
	// before is what the assertions of the pattern tell apart of the
	// character before a position, by its kind.
	before [kinds]kind
	table
}

// newPattern returns the pattern of the program, without the instructions
// that do nothing here and those that no thread reaches.
func newPattern(detector int, prog *syntax.Prog) *pattern {
	p := &pattern{detector: detector}
	sets := setList{ids: map[string]uint32{}}
	var asks syntax.EmptyOp
	places := map[uint32]uint32{}
	var queue []uint32
	place := func(pc uint32) uint32 {
		for prog.Inst[pc].Op == syntax.InstNop || prog.Inst[pc].Op == syntax.InstCapture {
			pc = prog.Inst[pc].Out
		}
		at, ok := places[pc]
		if !ok {
			at = index(len(places))
			places[pc] = at
			queue = append(queue, pc)
		}
		return at
	}
	p.start = place(index(prog.Start))
	for ; len(queue) > 0; queue = queue[1:] {
		var to inst
		switch in := &prog.Inst[queue[0]]; in.Op {
		case syntax.InstMatch:
			to.op = opMatch
		case syntax.InstFail:
			to.op = opFail
		case syntax.InstAlt, syntax.InstAltMatch:
			to.op, to.out = opSplit, place(in.Out)
			to.arg = place(in.Arg)
		case syntax.InstEmptyWidth:
			asks |= syntax.EmptyOp(in.Arg) //nolint:gosec // G115: the argument of InstEmptyWidth is an EmptyOp.
			to = inst{opAssert, in.Arg, place(in.Out)}
		default:
			to = inst{opRead, sets.id(charsOf(in)), place(in.Out)}
		}
		p.insts = append(p.insts, to)
	}

	// What the assertions ask for divides the characters as well.
	const (
		line    = syntax.EmptyBeginLine | syntax.EmptyEndLine
		between = syntax.EmptyWordBoundary | syntax.EmptyNoWordBoundary
	)
	lines, words := noSet, noSet
	if asks&line != 0 {
		lines = sets.id([]rune{'\n', '\n'})
	}
	if asks&between != 0 {
		words = sets.id([]rune{'0', '9', 'A', 'Z', '_', '_', 'a', 'z'})
	}
	p.classes, p.members = partition(sets.sets)
	p.kinds = make([]kind, p.classes.n+1)
	p.kinds[p.end()] = edge
	for class := range p.classes.n {
		switch row := p.members.row(class); {
		case lines != noSet && has(row, lines):
			p.kinds[class] = newline
		case words != noSet && has(row, words):
			p.kinds[class] = word
		}
	}
	if asks&syntax.EmptyBeginLine != 0 {
		p.before[newline], p.before[edge] = newline, newline
	}
	if asks&syntax.EmptyBeginText != 0 {
		p.before[edge] = edge
	}
	if asks&between != 0 {
		p.before[word] = word
	}
	return p
}

// end is the class of the end of the text.
func (p *pattern) end() int { return p.classes.n }

// index converts a position in a list that belongs to a Set.
func index(n int) uint32 {
	return uint32(n) //nolint:gosec // G115: far below 2^32 with the limits of the offline check.
}

// noSet is no set of characters.
const noSet = ^uint32(0)

// setList numbers the sets of characters that the instructions of a
// program read.
type setList struct {
	sets [][]rune
	ids  map[string]uint32
	key  []byte
}

// id returns the number of set.
func (l *setList) id(set []rune) uint32 {
	l.key = l.key[:0]
	for _, c := range set {
		l.key = binary.AppendVarint(l.key, int64(c))
	}
	id, ok := l.ids[string(l.key)]
	if !ok {
		id = index(len(l.sets))
		l.ids[string(l.key)] = id
		l.sets = append(l.sets, set)
	}
	return id
}

// charsOf returns the characters that in reads, as ranges.
func charsOf(in *syntax.Inst) []rune {
	switch {
	case in.Op == syntax.InstRuneAny:
		return []rune{0, unicode.MaxRune}
	case in.Op == syntax.InstRuneAnyNotNL:
		return []rune{0, '\n' - 1, '\n' + 1, unicode.MaxRune}
	case len(in.Rune) != 1:
		return in.Rune
	}
	c := in.Rune[0]
	set := []rune{c, c}
	if syntax.Flags(in.Arg)&syntax.FoldCase != 0 { //nolint:gosec // G115: the argument of InstRune is a Flags.
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			set = append(set, f, f)
		}
	}
	return set
}

// holds reports whether the assertion ask holds between two characters of
// these kinds, and whether that is settled: it is not when it depends on a
// character that has not arrived.
func holds(ask syntax.EmptyOp, before, after kind) (ok, settled bool) {
	switch ask {
	case syntax.EmptyBeginText:
		return before == edge, true
	case syntax.EmptyBeginLine:
		return before == edge || before == newline, true
	case syntax.EmptyEndText:
		return after == edge, after != unknown
	case syntax.EmptyEndLine:
		return after == edge || after == newline, after != unknown
	case syntax.EmptyWordBoundary:
		return (before == word) != (after == word), after != unknown
	default: // syntax.EmptyNoWordBoundary
		return (before == word) == (after == word), after != unknown
	}
}

// thread is a place in the program and the group of its start.
type thread struct{ pc, group uint32 }

// opens marks the first thread of a group in a state.
const opens = 1 << 31

// none is no group.
const none = -1

// action is what a character does beside changing the state.
type action struct {
	// before is the group that completes a match which ends before the
	// character, and after one which ends after it, or none.
	before, after int
	// keep lists the groups that go on, by their number before the
	// character. The number after the last is the group that starts at it.
	keep []uint32
	// same is how many of the first groups are all kept.
	same int
}

// regroup returns the starts of the groups that go on, in the place of
// those before a character at pos.
func (a *action) regroup(starts []int, pos int) []int {
	had := len(starts)
	for to := min(a.same, had); to < len(a.keep); to++ {
		start := pos
		if from := int(a.keep[to]); from < had {
			start = starts[from]
		}
		if to < len(starts) {
			starts[to] = start // The group comes from here or further on.
		} else {
			starts = append(starts, start)
		}
	}
	return starts[:len(a.keep)]
}

// mover works out what a character does to a state. It holds only what it
// needs meanwhile, so one serves any number of patterns in turn.
type mover struct {
	// seen holds the last round that reached each instruction.
	seen  []uint32
	round uint32
	stack []uint32
	// ready are the threads that may read the character, and led those that
	// a thread leads to after it, as far as that is settled.
	ready, led []thread

	// state is the state after the character: the kind of the character,
	// and then every thread in four bytes, each at the instruction after
	// the one that has read the character.
	state []byte
	action
	// visits counts the instructions that threads have reached.
	visits int
}

// begin starts a round, in which each instruction of p counts once.
func (m *mover) begin(p *pattern) {
	m.round++
	if m.round == 0 || len(m.seen) < len(p.insts) {
		m.seen = make([]uint32, max(len(m.seen), len(p.insts)))
		m.round = 1
	}
}

// move works out what a character of class does to state.
func (m *mover) move(p *pattern, state []byte, class int) {
	before, after := kind(state[0]), p.kinds[class]
	m.action = action{before: none, after: none, keep: m.keep[:0]}

	// The character settles every assertion before it.
	m.begin(p)
	ready, groups, matched := m.ready[:0], 0, false
	for threads := state[1:]; len(threads) > 0; threads = threads[4:] {
		t := binary.LittleEndian.Uint32(threads)
		if t&opens != 0 {
			groups++
		}
		if matched {
			continue
		}
		if ready, matched = m.follow(p, ready, thread{t &^ opens, index(groups - 1)}, before, after); matched {
			m.before = groups - 1
			// The way that led to the match is open to a new start, which
			// is a search of its own.
			m.begin(p)
			for _, t := range ready {
				m.seen[t.pc] = m.round
			}
		}
	}
	m.state = append(m.state[:0], byte(p.before[after]))
	if class == p.end() {
		m.ready = ready
		return
	}

	// A match may start at the character. An empty one finds nothing, but
	// ends the threads after it like any other.
	ready, _ = m.follow(p, ready, thread{p.start, index(groups)}, before, after)
	m.ready = ready

	m.begin(p)
	row, last := p.members.row(class), index(groups+1)
	for _, t := range ready {
		in := &p.insts[t.pc]
		if !has(row, in.arg) {
			continue
		}
		// What the character settles is enough to see a match at once, and
		// a thread that leads nowhere another does not.
		m.led, matched = m.follow(p, m.led[:0], thread{in.out, t.group}, after, unknown)
		if len(m.led) > 0 {
			next := in.out
			if t.group != last {
				last = t.group
				next |= opens
				m.keep = append(m.keep, t.group)
			}
			m.state = binary.LittleEndian.AppendUint32(m.state, next)
		}
		if matched {
			m.after = int(t.group)
			break
		}
	}
}

// follow adds to list where t leads without reading a character, in order
// of preference: instructions that read one, and assertions that wait for
// one while after is unknown. It reports whether t leads to a match; what
// is preferred less than that is left out.
func (m *mover) follow(p *pattern, list []thread, t thread, before, after kind) ([]thread, bool) {
	matched := false
	m.stack = append(m.stack[:0], t.pc)
	stack := m.stack
	for len(stack) > 0 && !matched {
		pc := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if m.seen[pc] == m.round {
			continue
		}
		m.seen[pc] = m.round
		m.visits++
		switch in := &p.insts[pc]; in.op {
		case opFail:
		case opMatch:
			matched = true
		case opRead:
			list = append(list, thread{pc, t.group})
		case opSplit:
			stack = append(stack, in.arg, in.out)
		case opAssert:
			switch ok, settled := holds(syntax.EmptyOp(in.arg), before, after); { //nolint:gosec // G115: the argument of opAssert is an EmptyOp.
			case !settled:
				list = append(list, thread{pc, t.group})
			case ok:
				stack = append(stack, in.out)
			}
		}
	}
	m.stack = stack
	return list, matched
}
