// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"math"
	"math/bits"
	"slices"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// pauseVisits is how many instructions threads may reach outside the tables
// before reading pauses, so that a caller looks at its context again after
// about 1 ms (target).
const pauseVisits = 1 << 17

// tracker follows the detectors of a Set through one text after another. A
// text arrives in slices that may end anywhere, even inside a character,
// and how it is sliced changes nothing.
type tracker struct {
	set *Set
	// redact and block are the actions that take more than the first match
	// of each detector: every match, and the end of the text.
	redact, block bool

	// pos is how many bytes of the text are read, all of them whole
	// characters, and prev is the kind of the last one.
	pos  int
	prev kind
	// part holds the first cut bytes of a character whose last ones have
	// not arrived.
	part [utf8.UTFMax]byte
	cut  int
	// stop is where reading pauses: after the first character that ends
	// beyond it.
	stop int

	// wanted and live have a bit for each pattern: whether it is still
	// looked for, and whether it has threads. moving counts those that do.
	wanted, live []uint64
	moving       int
	lanes        []lane
	mover        *mover

	// phrases is nil once no phrase is looked for.
	phrases *phrases
	// node is the longest beginning of a phrase that the text read so far
	// ends in, 0 for none. starts is a ring of where the last characters
	// start, and chars the place in it of the next one.
	node   uint32
	starts []int
	chars  int
	// heard has a bit for each phrase that has been found, and unheard
	// counts the detectors none of whose phrases have.
	heard   []uint64
	unheard int

	// The last run of markers goes from bar to barEnd, and onBar is set
	// while the character that is read is one.
	bar, barEnd int
	onBar       bool

	// cover collects the matches under action redact.
	cover cover
	// blocked is where the match starts that ends the text under action
	// block, or math.MaxInt.
	blocked int

	// text counts the texts. hits holds the first match of each detector
	// that has one, and named has their bits. unsettled counts the
	// detectors that may still get one, or a better one.
	text      int
	hits      []hit
	named     []uint64
	unsettled int
}

// lane is where one pattern is in the text.
type lane struct {
	// row is the row of its state, or away for one that the table does not
	// hold, which is then state.
	row uint32
	// hit is the number, from 1 on, of the pattern's first match while one
	// that it prefers may take its place.
	hit   uint32
	state []byte
	// starts is where each group of threads starts.
	starts []int
}

// hit is the first match of a detector.
type hit struct{ detector, text, start, end int }

// newTracker returns a tracker at the start of the first text.
func newTracker(s *Set) *tracker {
	words := (len(s.names) + 63) / 64
	marks := make([]uint64, 2*s.words+words)
	t := &tracker{
		set: s, redact: s.action == v1alpha1.GuardrailActionRedact,
		wanted: marks[:s.words], live: marks[s.words : 2*s.words], named: marks[2*s.words:],
		lanes: make([]lane, len(s.patterns)), unsettled: len(s.patterns) + s.lists,
		phrases: s.phrases, unheard: s.lists,
		prev: edge, stop: math.MaxInt, blocked: math.MaxInt,
	}
	groups := 0
	for _, p := range s.patterns {
		groups += p.groups
	}
	starts := make([]int, groups)
	for i, p := range s.patterns {
		set(t.wanted, i)
		t.lanes[i].starts, starts = starts[:0:p.groups], starts[p.groups:]
	}
	if s.phrases != nil {
		t.starts = make([]int, s.phrases.ring())
		t.heard = make([]uint64, len(s.phrases.phrase)/64+1)
	}
	return t
}

// fork returns a tracker that has read what t has, in storage of its own. t is
// between two calls.
func (t *tracker) fork() *tracker {
	f := *t
	marks, words := slices.Concat(t.wanted, t.live, t.named), len(t.wanted)
	f.wanted, f.live, f.named = marks[:words:words], marks[words:2*words:2*words], marks[2*words:]
	f.lanes = slices.Clone(t.lanes)
	for i := range f.lanes {
		l := &f.lanes[i]
		l.state = slices.Clone(l.state)
		// A lane never has more groups than its pattern, so it never grows.
		l.starts = append(make([]int, 0, cap(l.starts)), l.starts...)
	}
	f.starts, f.heard = slices.Clone(t.starts), slices.Clone(t.heard)
	f.cover.bits, f.hits = slices.Clone(t.cover.bits), slices.Clone(t.hits)
	return &f
}

// set sets the bit i, unset clears it and isSet returns it.
func set(b []uint64, i int)        { b[i>>6] |= 1 << (i & 63) }
func unset(b []uint64, i int)      { b[i>>6] &^= 1 << (i & 63) }
func isSet(b []uint64, i int) bool { return b[i>>6]>>(i&63)&1 != 0 }

// read moves the detectors over text, to its end or to where reading
// pauses, and returns how many bytes of it are read.
func (t *tracker) read(text []byte) int {
	n := 0
	for t.cut > 0 && n < len(text) && t.pos <= t.stop {
		n += t.complete(text[n:])
	}
	for n < len(text) && t.pos <= t.stop {
		if t.moving == 0 && t.node == 0 {
			// Most of a text is nothing that a detector looks for.
			from, prev := n, t.prev
			for n < len(text) {
				after := t.set.quiet[prev][text[n]]
				if after == loud {
					break
				}
				prev = after
				n++
			}
			t.pos, t.prev = t.pos+n-from, prev
			if n == len(text) {
				break
			}
		}
		c, width := rune(text[n]), 1
		if c >= utf8.RuneSelf {
			if c, width = utf8.DecodeRune(text[n:]); width == 1 && !utf8.FullRune(text[n:]) {
				t.cut = copy(t.part[:], text[n:])
				return len(text)
			}
		}
		t.char(c, width)
		n += width
	}
	return n
}

// complete adds the start of text to the character in part and moves the
// detectors over that once it is all there, or can be none. It returns how
// many bytes of text are read.
func (t *tracker) complete(text []byte) int {
	had := t.cut
	n := had + copy(t.part[had:], text)
	if !utf8.FullRune(t.part[:n]) {
		t.cut = n
		return n - had
	}
	c, width := utf8.DecodeRune(t.part[:n])
	t.char(c, width)
	if width < had {
		// The first byte is no character, and the others start anew.
		t.cut = copy(t.part[:], t.part[width:had])
		return 0
	}
	t.cut = 0
	return width - had
}

// char moves the detectors over the character c, which has width bytes.
func (t *tracker) char(c rune, width int) {
	t.onBar = c == marker
	patterns, starting := t.set.patterns, t.set.starting(t.prev, c)
	for w, live := range t.live {
		fresh := starting[w] & t.wanted[w] &^ live
		for ; live != 0; live &= live - 1 {
			i := w<<6 | bits.TrailingZeros64(live)
			p, l := patterns[i], &t.lanes[i]
			class := p.classes.of(c)
			switch m := p.moves[int(l.row)+class]; m.action {
			case nothing:
				l.row = m.to
			case opening:
				l.row, l.starts = m.to, append(l.starts, t.pos)
			default:
				t.act(i, m, class, width)
			}
		}
		for ; fresh != 0; fresh &= fresh - 1 {
			i := w<<6 | bits.TrailingZeros64(fresh)
			p, l := patterns[i], &t.lanes[i]
			class := p.classes.of(c)
			l.row = p.idle[t.prev]
			switch m := p.moves[int(l.row)+class]; m.action {
			case nothing:
			case opening:
				set(t.live, i)
				t.moving++
				l.row, l.starts = m.to, append(l.starts[:0], t.pos)
			default:
				set(t.live, i)
				t.moving++
				t.act(i, m, class, width)
			}
		}
	}
	if t.phrases != nil {
		t.hear(c, width)
	}
	if t.onBar {
		if t.barEnd != t.pos {
			t.bar = t.pos
		}
		t.barEnd = t.pos + width
	}
	t.pos += width
	t.prev = kindOf(c)
}

// act makes the move m of the pattern i, one that does more than change its
// state, over a character of class.
func (t *tracker) act(i int, m move, class, width int) {
	p, l := t.set.patterns[i], &t.lanes[i]
	a := &p.actions[m.action]
	if m.action == outside {
		a, m.to = t.moveOutside(p, l, class)
	}
	if a.before != none {
		t.match(p, l, l.starts[a.before], t.pos)
	}
	if a.after != none {
		start := t.pos
		if a.after < len(l.starts) {
			start = l.starts[a.after]
		}
		t.match(p, l, start, t.pos+width)
	}
	l.row = m.to
	l.starts = a.regroup(l.starts, t.pos)
	if l.hit != 0 && (len(l.starts) == 0 || l.starts[0] > t.hits[l.hit-1].start) {
		// No thread that is left started early enough for a better match.
		l.hit = 0
		t.unsettled--
		if !t.redact {
			unset(t.wanted, i)
			l.row, l.starts = rest, l.starts[:0]
		}
	}
	if l.row == rest {
		unset(t.live, i)
		t.moving--
	}
}

// moveOutside works out a move that the table of p does not hold.
func (t *tracker) moveOutside(p *pattern, l *lane, class int) (*action, uint32) {
	if t.mover == nil {
		t.mover = t.set.movers.Get().(*mover)
		t.mover.visits = 0
	}
	if l.row != away {
		l.state = append(l.state[:0], p.states[int(l.row)/p.width-1]...)
	}
	m := t.mover
	m.move(p, l.state, class)
	if m.visits > pauseVisits {
		m.visits, t.stop = 0, -1
	}
	if len(m.state) == 1 {
		return &m.action, rest
	}
	if row, ok := p.rows[string(m.state)]; ok {
		return &m.action, row
	}
	l.state = append(l.state[:0], m.state...)
	return &m.action, away
}

// match takes a match of the pattern p. One of nothing but markers is none,
// so what is redacted is not found again.
func (t *tracker) match(p *pattern, l *lane, start, end int) {
	if t.bare(start, end) {
		return
	}
	t.found(start, end)
	switch {
	case l.hit != 0:
		if h := &t.hits[l.hit-1]; start <= h.start {
			h.start, h.end = start, end
		}
	case !isSet(t.named, p.detector):
		t.name(p.detector, start, end)
		l.hit = index(len(t.hits))
	}
}

// bare reports whether the text from start to end, which ends before or
// after the character that is read, is nothing but markers.
func (t *tracker) bare(start, end int) bool {
	before := t.barEnd == t.pos && t.bar <= start
	if end == t.pos {
		return before
	}
	return t.onBar && (before || start == t.pos)
}

// found does what the action asks for with a match.
func (t *tracker) found(start, end int) {
	if t.redact {
		t.cover.add(start, end)
	}
	if t.block {
		t.blocked, t.stop = min(t.blocked, start), -1
	}
}

// name notes the first match of a detector.
func (t *tracker) name(detector, start, end int) {
	set(t.named, detector)
	t.hits = append(t.hits, hit{detector, t.text, start, end})
}

// hear moves the automaton of the phrases over the character c.
func (t *tracker) hear(c rune, width int) {
	a := t.phrases
	t.node = a.next(t.node, a.of(c))
	if t.node == 0 {
		return
	}
	t.starts[t.chars&(len(t.starts)-1)] = t.pos
	t.chars++
	n := a.ends[t.node]
	if n == 0 {
		return
	}
	// The longest phrase that ends here covers the others.
	end := t.pos + width
	t.found(t.start(int(a.phrase[n].chars)), end)
	for ; n != 0 && !isSet(t.heard, int(n)); n = a.phrase[n].shorter {
		set(t.heard, int(n))
		for _, d := range a.detectorsOf(n) {
			if !isSet(t.named, d) {
				t.name(d, t.start(int(a.phrase[n].chars)), end)
				t.unsettled--
				t.unheard--
			}
		}
	}
	if t.unheard == 0 && !t.redact {
		t.phrases, t.node = nil, 0
	}
}

// start returns where the last chars characters of node start.
func (t *tracker) start(chars int) int { return t.starts[(t.chars-chars)&(len(t.starts)-1)] }

// pending returns where the text starts that a match may still be in which
// the text to come completes, or pos.
func (t *tracker) pending() int {
	at := t.pos
	for w, live := range t.live {
		for ; live != 0; live &= live - 1 {
			at = min(at, t.lanes[w<<6|bits.TrailingZeros64(live)].starts[0])
		}
	}
	if t.node != 0 {
		at = min(at, t.start(int(t.phrases.chars[t.node])))
	}
	return at
}

// finish ends the text, which settles the assertions that wait for more of
// it. A character that has not arrived as a whole reads as its bytes, none
// of which is one.
func (t *tracker) finish() {
	for ; t.cut > 0 && t.blocked == math.MaxInt; t.cut-- {
		t.char(utf8.RuneError, 1)
	}
	for w, live := range t.live {
		for ; live != 0; live &= live - 1 {
			i := w<<6 | bits.TrailingZeros64(live)
			p := t.set.patterns[i]
			t.act(i, p.moves[int(t.lanes[i].row)+p.end()], p.end(), 0)
		}
	}
}

// reset starts the next text.
func (t *tracker) reset() {
	for w, live := range t.live {
		for ; live != 0; live &= live - 1 {
			l := &t.lanes[w<<6|bits.TrailingZeros64(live)]
			l.starts, l.hit = l.starts[:0], 0
		}
		t.live[w] = 0
	}
	t.moving, t.node, t.chars = 0, 0, 0
	t.pos, t.prev, t.cut = 0, edge, 0
	t.bar, t.barEnd = 0, 0
	t.stop, t.blocked = math.MaxInt, math.MaxInt
	t.cover.reset()
	t.text++
}

// release gives the mover back at the end of a call.
func (t *tracker) release() {
	if t.mover != nil {
		t.set.movers.Put(t.mover)
		t.mover = nil
	}
}
