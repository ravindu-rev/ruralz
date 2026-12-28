// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import "unicode"

// class sorts characters as the split pattern of o200k_base tells them
// apart.
type class uint8

const (
	// symbol is every character that no other class holds, such as
	// punctuation and control characters, and a byte that is not valid
	// UTF-8.
	symbol class = iota
	// newline is a carriage return or a line feed.
	newline
	// space is any other White_Space.
	space
	// number is \p{N}.
	number
	// upper is \p{Lu} and \p{Lt}. It is the first of the classes that make
	// a word.
	upper
	// lower is \p{Ll}.
	lower
	// caseless is \p{Lm} and \p{Lo}, which the pattern takes for upper and
	// for lower case alike.
	caseless
	// combining is \p{M}, which is caseless in a word and a symbol among
	// symbols.
	combining
)

// inWord reports whether a character of the class c makes a word.
func (c class) inWord() bool { return c >= upper }

// classes tells the class of a character.
type classes struct {
	// tables are the Unicode tables that make up each class but symbol. No
	// character is in two of them.
	tables map[class][]*unicode.RangeTable
	// bmp is the class of every character of the Basic Multilingual Plane,
	// where almost all text is.
	bmp [1 << 16]class
}

func newClasses() *classes {
	cs := &classes{tables: map[class][]*unicode.RangeTable{
		space:     {unicode.White_Space},
		number:    {unicode.N},
		upper:     {unicode.Lu, unicode.Lt},
		lower:     {unicode.Ll},
		caseless:  {unicode.Lm, unicode.Lo},
		combining: {unicode.M},
	}}
	for c, tables := range cs.tables {
		for _, t := range tables {
			for _, r := range t.R16 {
				for char := uint32(r.Lo); char <= uint32(r.Hi); char += uint32(r.Stride) {
					cs.bmp[char] = c
				}
			}
		}
	}
	cs.bmp['\r'], cs.bmp['\n'] = newline, newline
	return cs
}

// of returns the class of char.
func (cs *classes) of(char rune) class {
	if char < 1<<16 {
		return cs.bmp[char]
	}
	for _, c := range []class{caseless, combining, number, upper, lower} {
		if unicode.In(char, cs.tables[c]...) {
			return c
		}
	}
	return symbol
}
