// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"cmp"
	"math/bits"
	"slices"
	"strings"
	"unicode"
)

// phraseRows is what the rows of an automaton of phrases take beside the
// first one (target).
const phraseRows = 1 << 20

// phrases finds every occurrence of the phrases of all denyLists in one
// pass over a text, with the automaton of Aho and Corasick. Its nodes are
// the beginnings of the phrases, and it is at the longest one that the text
// read so far ends in.
//
// A phrase and a text compare character by character after the simple case
// folding of Unicode, which gives one character for one:
//
//   - All forms of a letter that differ in case alone are one, and so are
//     those Unicode folds beside them: k and the Kelvin sign U+212A, s and
//     the long s U+017F, σ and the final ς.
//   - Full case folding would also compare one character with several, such
//     as ß with ss, ﬁ with fi and İ with i and a dot above. Here ß folds
//     together with ẞ, and İ and ı with nothing.
//   - Characters that only look alike or mean the same stay apart: letters
//     of two scripts, the composed and the decomposed form of an accent,
//     and a word with a zero-width character in it and without.
//
// Nodes are numbered by how many characters they have, and those with as
// many in the order of their characters, so the nodes that follow one node
// are a run.
type phrases struct {
	// numbers gives characters the numbers of their foldings, from 1 on,
	// and 0 to those that no phrase has, a page of 256 characters after the
	// other. pages is where the page of a character starts, 0 for a page
	// without a number, as the first one is.
	numbers []uint32
	pages   [(unicode.MaxRune + 1) >> 8]uint32
	// symbols is how many numbers there are, 0 included.
	symbols int

	// symbol is the last character of each node. The nodes that follow
	// node n are those from first[n] up to first[n+1].
	symbol, first []uint32
	// shorter is the next longest node that each node ends in.
	shorter []uint32
	// chars is how many characters each node has.
	chars []uint16
	// ends is the longest phrase that each node ends in, 0 for none.
	ends []uint32
	// rows has the next node by symbol for each of the first rowed nodes,
	// with the shorter ones already tried.
	rows  []uint32
	rowed uint32

	// phrase holds the phrases, from 1 on, and one after the last.
	phrase    []phrase
	detectors []int
	// longest is how many characters the longest phrase has.
	longest int
}

// phrase is one phrase of a denyList, or of several.
type phrase struct {
	// shorter is the next longest phrase that this one ends in, 0 for none.
	shorter uint32
	// detectors is where the detectors of the phrase start in the list of
	// phrases. They go up to those of the next phrase.
	detectors uint32
	chars     uint16
}

// listed is a phrase of a detector.
type listed struct {
	detector int
	text     string
}

// fold returns the first of the characters that c folds together with.
func fold(c rune) rune {
	first := c
	for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
		first = min(first, f)
	}
	return first
}

// newPhrases returns the automaton of the phrases in list. One of nothing
// but markers is never found, and is left out.
func newPhrases(list []listed) *phrases {
	list = slices.DeleteFunc(list, func(l listed) bool { return strings.Trim(l.text, Marker) == "" })
	if len(list) == 0 {
		return nil
	}
	a := new(phrases)
	a.number(list)

	// Phrases with the same beginning are a run of the sorted ones.
	entries := make([]entry, len(list))
	for i, l := range list {
		symbols := make([]uint32, 0, len(l.text))
		for _, c := range l.text {
			symbols = append(symbols, a.of(c))
		}
		entries[i] = entry{symbols, l.detector}
		a.longest = max(a.longest, len(symbols))
	}
	slices.SortFunc(entries, func(x, y entry) int {
		return cmp.Or(slices.Compare(x.symbols, y.symbols), cmp.Compare(x.detector, y.detector))
	})
	a.add(entries)
	a.link()
	a.fill()
	return a
}

// entry is a phrase of a detector by the numbers of its characters.
type entry struct {
	symbols  []uint32
	detector int
}

// number gives numbers to the characters of list.
func (a *phrases) number(list []listed) {
	var chars []rune
	for _, l := range list {
		for _, c := range l.text {
			chars = append(chars, fold(c))
		}
	}
	slices.Sort(chars)
	chars = slices.Compact(chars)
	a.symbols = len(chars) + 1
	a.numbers = make([]uint32, 256)
	for i, first := range chars {
		for c := first; ; {
			page := &a.pages[c>>8]
			if *page == 0 {
				*page = index(len(a.numbers))
				a.numbers = append(a.numbers, make([]uint32, 256)...)
			}
			a.numbers[*page+index(int(c&255))] = index(i + 1)
			if c = unicode.SimpleFold(c); c == first {
				break
			}
		}
	}
	a.numbers = slices.Clip(a.numbers)
}

// add adds the nodes of the sorted entries, all those of one length before
// the longer ones, and the phrases.
func (a *phrases) add(entries []entry) {
	a.symbol = []uint32{0}
	a.phrase = make([]phrase, 1)
	level := [][]entry{entries}
	for chars := 0; len(level) > 0; chars++ {
		var longer [][]entry
		for _, run := range level {
			// Those that end here come first.
			n := 0
			for n < len(run) && len(run[n].symbols) == chars {
				n++
			}
			end := uint32(0)
			if n > 0 {
				end = index(len(a.phrase))
				a.phrase = append(a.phrase, phrase{
					detectors: index(len(a.detectors)),
					chars:     uint16(chars),
				})
				for i, e := range run[:n] {
					if i == 0 || e.detector != run[i-1].detector {
						a.detectors = append(a.detectors, e.detector)
					}
				}
			}
			a.ends = append(a.ends, end)
			a.chars = append(a.chars, uint16(chars))
			a.first = append(a.first, index(len(a.symbol)))
			for run = run[n:]; len(run) > 0; run = run[n:] {
				symbol := run[0].symbols[chars]
				n = 1
				for n < len(run) && run[n].symbols[chars] == symbol {
					n++
				}
				longer = append(longer, run[:n])
				a.symbol = append(a.symbol, symbol)
			}
		}
		level = longer
	}
	a.first = append(a.first, index(len(a.symbol)))
	a.phrase = append(a.phrase, phrase{detectors: index(len(a.detectors))})
	a.symbol, a.phrase, a.detectors = slices.Clip(a.symbol), slices.Clip(a.phrase), slices.Clip(a.detectors)
	a.ends, a.chars, a.first = slices.Clip(a.ends), slices.Clip(a.chars), slices.Clip(a.first)
}

// link finds what each node and each phrase ends in. What a node ends in
// follows what the node before it ends in, and has fewer characters, so it
// is known by then.
func (a *phrases) link() {
	a.shorter = make([]uint32, len(a.symbol))
	for n := range index(len(a.symbol)) {
		for to := a.first[n]; n > 0 && to < a.first[n+1]; to++ {
			for via := n; via > 0 && a.shorter[to] == 0; {
				via = a.shorter[via]
				if s, ok := a.follow(via, a.symbol[to]); ok {
					a.shorter[to] = s
				}
			}
		}
		if s := a.ends[a.shorter[n]]; a.ends[n] == 0 {
			a.ends[n] = s
		} else {
			a.phrase[a.ends[n]].shorter = s
		}
	}
}

// fill fills the rows of the first nodes, which a text is at most often.
func (a *phrases) fill() {
	a.rowed = index(min(len(a.symbol), 1+phraseRows/4/a.symbols))
	a.rows = make([]uint32, int(a.rowed)*a.symbols)
	for n := range a.rowed {
		row := a.rows[int(n)*a.symbols:][:a.symbols]
		if n > 0 {
			copy(row, a.rows[int(a.shorter[n])*a.symbols:])
		}
		for to := a.first[n]; to < a.first[n+1]; to++ {
			row[a.symbol[to]] = to
		}
	}
}

// of returns the number of the folding of c.
func (a *phrases) of(c rune) uint32 { return a.numbers[int(a.pages[c>>8])|int(c&255)] }

// follow returns the node that n and one more character make.
func (a *phrases) follow(n, symbol uint32) (uint32, bool) {
	lo, hi := a.first[n], a.first[n+1]
	end := hi
	for lo < hi {
		mid := (lo + hi) / 2
		if a.symbol[mid] < symbol {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, lo < end && a.symbol[lo] == symbol
}

// next returns the longest node that n and one more character end in.
func (a *phrases) next(n, symbol uint32) uint32 {
	if symbol == 0 {
		return 0
	}
	for n >= a.rowed {
		if to, ok := a.follow(n, symbol); ok {
			return to
		}
		n = a.shorter[n]
	}
	return a.rows[int(n)*a.symbols+int(symbol)]
}

// detectorsOf returns the detectors of the phrase n.
func (a *phrases) detectorsOf(n uint32) []int {
	return a.detectors[a.phrase[n].detectors:a.phrase[n+1].detectors]
}

// ring returns how many characters a tracker has to know the starts of, as
// a power of two.
func (a *phrases) ring() int { return 1 << bits.Len32(index(a.longest-1)) }
