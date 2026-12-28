// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reach

import (
	"regexp"
	"regexp/syntax"

	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

const (
	// maxProgram is how many instructions a regular expression has at the most
	// that is followed. One with more proves nothing.
	maxProgram = 1 << 14
	// maxSteps is how many states one [walk] looks at.
	maxSteps = 1 << 24
)

// automaton is a path.regex criterion: the states that the characters of a path
// lead through, up to one that ends a match.
type automaton struct {
	regex  *regexp.Regexp
	states []state
	start  int
}

// state is an instruction of the program of the expression.
type state struct {
	// takes are the characters that lead on to next.
	takes chars
	// next and other are the states behind this one.
	next, other int
	kind        stateKind
}

// stateKind says how a [state] leads on.
type stateKind uint8

const (
	// fails leads nowhere.
	fails stateKind = iota
	// takes leads to next over a character.
	takes
	// passes leads to next by itself. An assertion counts as one that holds, so
	// the paths that an automaton takes are those of the expression, and more
	// when it has an assertion inside.
	passes
	// forks leads to next and other by itself.
	forks
	// matches ends a match.
	matches
)

// chars is a set of ASCII characters, one bit for each.
type chars [2]uint64

// meets reports whether a character is in both sets.
func (c chars) meets(d chars) bool { return c[0]&d[0]|c[1]&d[1] != 0 }

// add adds the character b.
func (c *chars) add(b byte) { c[b/64] |= 1 << (b % 64) }

// char returns the set of b alone.
func char(b byte) chars {
	var c chars
	c.add(b)
	return c
}

// The characters that a normalized path is made of are printable ASCII
// characters: others are percent-encoded.
const firstChar, lastChar = '!', '~'

// pathChars returns the characters that a path may have, and those that one of
// its segments may have.
func pathChars() (all, inside chars) {
	for b := byte(firstChar); b <= lastChar; b++ {
		all.add(b)
		if b != '/' {
			inside.add(b)
		}
	}
	return all, inside
}

// newAutomaton compiles a path.regex criterion as the Router does. It returns
// nil for one that is not valid, and for one that is too large to follow.
func newAutomaton(expr string) *automaton {
	regex, err := routematch.CompileRegex(expr)
	if err != nil {
		return nil
	}
	tree, err := syntax.Parse(regex.String(), syntax.Perl)
	if err != nil {
		return nil
	}
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil || len(prog.Inst) > maxProgram {
		return nil
	}
	a := &automaton{regex: regex, states: make([]state, len(prog.Inst)), start: prog.Start}
	for i := range prog.Inst {
		in, s := &prog.Inst[i], &a.states[i]
		s.next = int(in.Out)
		switch in.Op {
		case syntax.InstFail:
			s.kind = fails
		case syntax.InstMatch:
			s.kind = matches
		case syntax.InstAlt, syntax.InstAltMatch:
			s.kind, s.other = forks, int(in.Arg)
		case syntax.InstCapture, syntax.InstNop, syntax.InstEmptyWidth:
			s.kind = passes
		case syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			s.kind = takes
			s.takes, _ = pathChars()
		case syntax.InstRune, syntax.InstRune1:
			s.kind = takes
			for b := byte(firstChar); b <= lastChar; b++ {
				if in.Op == syntax.InstRune1 && in.Rune[0] == rune(b) || in.Op == syntax.InstRune && in.MatchRune(rune(b)) {
					s.takes.add(b)
				}
			}
		}
	}
	return a
}

// walk follows paths through an automaton, all those of a template at once.
type walk struct {
	*automaton
	// now holds the states that the paths lead to so far, and before those that
	// they led to one character earlier.
	now, before states
	// all and inside are the pathChars.
	all, inside chars
	// steps is how many more states it looks at before it gives up.
	steps int
}

// states is a set of states in the order in which they came in.
type states struct {
	list []int
	// at says where in the list a state is, for one that is there.
	at []int
}

// add adds the state n.
func (s *states) add(n int) {
	if i := s.at[n]; i < len(s.list) && s.list[i] == n {
		return
	}
	s.at[n] = len(s.list)
	s.list = append(s.list, n)
}

// walk returns a walk through a, or nil when there is no automaton.
func (a *automaton) walk() *walk {
	if a == nil {
		return nil
	}
	w := &walk{
		automaton: a,
		now:       states{at: make([]int, len(a.states))},
		before:    states{at: make([]int, len(a.states))},
		steps:     maxSteps,
	}
	w.all, w.inside = pathChars()
	return w
}

// level says how many of the paths of t the expression matches.
func (w *walk) level(t *paths) Level {
	w.now.list = w.now.list[:0]
	w.now.add(w.start)
	w.spread(chars{})
	slash, wild := char('/'), false
	if len(t.segments) == 0 {
		w.take(slash)
	}
	for i, s := range t.segments {
		w.take(slash)
		switch s.Kind {
		case httprule.Rest:
			wild = true
			w.spread(w.all)
			if i > 0 {
				// It stands for no segment too, not even the slash.
				for _, n := range w.before.list {
					w.now.add(n)
				}
			}
		case httprule.One:
			wild = true
			w.take(w.inside)
			w.spread(w.inside)
		case httprule.Literal:
			w.text(s.Text)
		}
	}
	w.text(t.suffix())
	switch {
	case w.steps < 0:
		return Some
	case !w.ends():
		return None
	case wild:
		return Some
	case w.regex.MatchString(t.only()):
		return All
	default:
		// An assertion keeps the path away.
		return None
	}
}

// text goes on over the characters of a text.
func (w *walk) text(s string) {
	for i := 0; i < len(s) && len(w.now.list) > 0; i++ {
		w.take(char(s[i]))
	}
}

// take goes on over one character of c.
func (w *walk) take(c chars) {
	w.now, w.before = w.before, w.now
	w.now.list = w.now.list[:0]
	if w.steps -= len(w.before.list); w.steps < 0 {
		return
	}
	for _, n := range w.before.list {
		if s := &w.states[n]; s.kind == takes && s.takes.meets(c) {
			w.now.add(s.next)
		}
	}
	w.spread(chars{})
}

// spread goes on over any number of characters of c, and over none.
func (w *walk) spread(c chars) {
	for i := 0; i < len(w.now.list); i++ {
		switch s := &w.states[w.now.list[i]]; s.kind {
		case takes:
			if s.takes.meets(c) {
				w.now.add(s.next)
			}
		case passes:
			w.now.add(s.next)
		case forks:
			w.now.add(s.next)
			w.now.add(s.other)
		case fails, matches:
		}
	}
	w.steps -= len(w.now.list)
}

// ends reports whether a match ends here.
func (w *walk) ends() bool {
	for _, n := range w.now.list {
		if w.states[n].kind == matches {
			return true
		}
	}
	return false
}
