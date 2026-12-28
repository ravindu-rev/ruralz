// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"cmp"
	"encoding/binary"
	"slices"
	"unicode/utf8"
)

// kind is what an assertion such as \b, ^ or $ sees of the character on one
// side of it.
type kind uint8

const (
	// other is a character that no assertion asks for.
	other kind = iota
	// edge is no character: the start or the end of the text.
	edge
	// newline is a line feed.
	newline
	// word is what RE2 calls a word character: an ASCII letter or digit, or
	// an underscore.
	word
	// kinds is how many there are.
	kinds
	// unknown is a character that has not arrived.
	unknown = kinds
)

// kindOf returns the kind of c.
func kindOf(c rune) kind {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '_':
		return word
	case c == '\n':
		return newline
	default:
		return other
	}
}

// classes maps every character to its class. The characters of one class
// are the same to every instruction of a pattern, so its table needs one
// column per class and not one per character.
type classes struct {
	ascii [utf8.RuneSelf]uint16
	// wide holds the other characters as ranges, in order, each up to the
	// first character of the next. The first starts at utf8.RuneSelf.
	wide []classRange
	// n is how many classes there are.
	n int
}

type classRange struct {
	first rune
	class uint16
}

// of returns the class of c.
func (c *classes) of(char rune) int {
	if char < utf8.RuneSelf {
		return int(c.ascii[char])
	}
	lo, hi := 1, len(c.wide)
	for lo < hi {
		mid := (lo + hi) / 2
		if c.wide[mid].first <= char {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return int(c.wide[lo-1].class)
}

// members says which sets of characters hold the characters of a class, a
// row of bits for each class.
type members struct {
	bits []uint64
	// words is how many words a row has.
	words int
}

// row returns the sets that hold class.
func (m *members) row(class int) []uint64 { return m.bits[class*m.words : (class+1)*m.words] }

// has reports whether the set is in row.
func has(row []uint64, set uint32) bool { return row[set>>6]>>(set&63)&1 != 0 }

// partition returns the classes that sets divide the characters into, and
// the members of each. A set is a list of ranges, each its first and its
// last character, that do not overlap.
func partition(sets [][]rune) (classes, members) {
	// Each range starts to hold at one character and ends to at another.
	type change struct {
		at  rune
		set int
	}
	var changes []change
	for i, set := range sets {
		for ; len(set) > 0; set = set[2:] {
			changes = append(changes, change{set[0], i}, change{set[1] + 1, i})
		}
	}
	slices.SortFunc(changes, func(a, b change) int { return cmp.Compare(a.at, b.at) })

	c := classes{wide: []classRange{{first: utf8.RuneSelf}}}
	m := members{words: (len(sets) + 63) / 64}
	row, key := make([]uint64, m.words), make([]byte, 0, 8*m.words)
	known := map[string]uint16{}
	for at := rune(0); at <= utf8.MaxRune; {
		for ; len(changes) > 0 && changes[0].at <= at; changes = changes[1:] {
			row[changes[0].set>>6] ^= 1 << (changes[0].set & 63)
		}
		end := rune(utf8.MaxRune + 1)
		if len(changes) > 0 {
			end = min(end, changes[0].at)
		}
		key = key[:0]
		for _, w := range row {
			key = binary.LittleEndian.AppendUint64(key, w)
		}
		class, ok := known[string(key)]
		if !ok {
			class = uint16(len(known)) //nolint:gosec // G115: a pattern of 1 KiB names far fewer than 65,536 classes.
			known[string(key)] = class
			m.bits = append(m.bits, row...)
		}
		for ; at < end && at < utf8.RuneSelf; at++ {
			c.ascii[at] = class
		}
		if at < end {
			switch last := &c.wide[len(c.wide)-1]; {
			case last.first == at:
				last.class = class
			case last.class != class:
				c.wide = append(c.wide, classRange{at, class})
			}
			at = end
		}
	}
	c.wide = slices.Clip(c.wide)
	c.n = len(known)
	return c, m
}
