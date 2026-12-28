// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"regexp/syntax"
	"unicode"
	"unicode/utf8"
)

// maxWindow is how much text a Stream holds back at most (target).
const maxWindow = 4 << 10

// Window returns how many bytes of a text a Stream holds back at most: as
// many as the longest match of a detector has, up to 4 KiB (target), and
// none under action flag. The first bytes of a character whose last ones
// have not arrived, up to three, come on top.
func (s *Set) Window() int { return s.window }

// longest returns how many bytes the longest text has that re matches, or
// maxWindow if that is less.
func longest(re *syntax.Regexp) int {
	n := 0
	switch re.Op {
	case syntax.OpLiteral:
		for _, c := range re.Rune {
			if re.Flags&syntax.FoldCase != 0 {
				n += widest(c)
			} else {
				n += width(c)
			}
		}
	case syntax.OpCharClass:
		if len(re.Rune) > 0 {
			n = width(re.Rune[len(re.Rune)-1])
		}
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		n = utf8.UTFMax
	case syntax.OpAlternate:
		for _, sub := range re.Sub {
			n = max(n, longest(sub))
		}
	case syntax.OpStar, syntax.OpPlus, syntax.OpRepeat:
		n = longest(re.Sub[0])
		if re.Op == syntax.OpRepeat && re.Max >= 0 {
			n *= re.Max
		} else if n > 0 {
			n = maxWindow
		}
	default:
		// Of the others, a capture, ? and a concatenation have something in
		// them that takes characters.
		for _, sub := range re.Sub {
			n += longest(sub)
		}
	}
	return min(n, maxWindow)
}

// longestPhrase returns how many bytes the longest text has that is phrase
// after case folding. check.MaxPhraseBytes keeps that below maxWindow.
func longestPhrase(phrase string) int {
	n := 0
	for _, c := range phrase {
		n += widest(c)
	}
	return n
}

// widest returns how many bytes the longest of the characters has that c
// folds together with.
func widest(c rune) int {
	n := width(c)
	for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
		n = max(n, width(f))
	}
	return n
}

// width returns how many bytes c has. Unlike utf8.RuneLen it takes a
// surrogate, which a class may end with and no text has.
func width(c rune) int {
	switch {
	case c < utf8.RuneSelf:
		return 1
	case c < 0x800:
		return 2
	case c < 0x10000:
		return 3
	default:
		return 4
	}
}
