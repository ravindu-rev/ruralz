// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transform

import (
	"bytes"
	"regexp"
	"regexp/syntax"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/filter/transform/dotpath"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// literalReplacer replaces every occurrence of old by repl, as
// bytes.ReplaceAll does: an empty old matches at the start and after each UTF-8
// sequence. It takes nothing beside dst.
type literalReplacer struct {
	old, repl []byte
}

var _ dotpath.Replacer = (*literalReplacer)(nil)

// Replace appends s with every occurrence of old replaced to dst and
// reports whether the result differs from s; it appends nothing if not.
func (r *literalReplacer) Replace(dst *jsonval.Buffer, s []byte, escaped bool) bool {
	n := bytes.Count(s, r.old)
	if n == 0 || bytes.Equal(r.old, r.repl) {
		return false
	}
	put := dst.Append
	if escaped {
		put = dst.AppendEscaped
	}
	dst.Grow(len(s) + n*(len(r.repl)-len(r.old)))
	if len(r.old) == 0 {
		put(r.repl)
		for len(s) > 0 {
			_, size := utf8.DecodeRune(s)
			put(s[:size])
			put(r.repl)
			s = s[size:]
		}
		return true
	}
	for i := bytes.Index(s, r.old); i >= 0; i = bytes.Index(s, r.old) {
		put(s[:i])
		put(r.repl)
		s = s[i+len(r.old):]
	}
	put(s)
	return true
}

// patternReplacer replaces every match of an RE2 pattern as
// regexp.Regexp.ReplaceAll does: $1 and $name in the replacement expand
// to the groups of each match. A string without a match costs no
// allocation; one with a match allocates as the regexp package does. That
// builds the result in an array of its own, so what this one takes at most is
// reserved before, and given back when the result is in dst.
type patternReplacer struct {
	re   *regexp.Regexp
	repl []byte
	// A match has shortest bytes at least. Its replacement has literal bytes, and
	// groups times the text of a group, which is no longer than the match.
	shortest, literal, groups int
}

var _ dotpath.Replacer = (*patternReplacer)(nil)

// newPatternReplacer returns the replacer of an RE2 pattern, or why that is none.
func newPatternReplacer(pattern, replacement string) (*patternReplacer, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, err
	}
	r := &patternReplacer{re: re, repl: []byte(replacement), shortest: shortest(tree)}
	// Expanded with groups without text, and with groups of one byte, the
	// replacement tells what it is made of.
	groups := make([]int, 2*(re.NumSubexp()+1))
	r.literal = len(re.Expand(nil, r.repl, []byte("x"), groups))
	for i := 1; i < len(groups); i += 2 {
		groups[i] = 1
	}
	r.groups = len(re.Expand(nil, r.repl, []byte("x"), groups)) - r.literal
	return r, nil
}

// shortest returns how many bytes a match of re has at least.
func shortest(re *syntax.Regexp) int {
	n := 0
	switch re.Op {
	case syntax.OpLiteral:
		for _, c := range re.Rune {
			if re.Flags&syntax.FoldCase != 0 || c == utf8.RuneError {
				// The other case of a letter may be shorter, and one byte that
				// is not UTF-8 reads as the replacement character.
				n++
				continue
			}
			n += utf8.RuneLen(c)
		}
	case syntax.OpCharClass, syntax.OpAnyCharNotNL, syntax.OpAnyChar:
		n = 1
	case syntax.OpCapture, syntax.OpPlus:
		n = shortest(re.Sub[0])
	case syntax.OpRepeat:
		n = re.Min * shortest(re.Sub[0])
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			n += shortest(sub)
		}
	case syntax.OpAlternate:
		n = shortest(re.Sub[0])
		for _, sub := range re.Sub[1:] {
			n = min(n, shortest(sub))
		}
	default:
		// An empty match, a place in the text, or what may be left out.
	}
	return n
}

// countFrom is how long the bound of a result has to be, and countFactor how many
// times as long as the text, for its matches to be counted, which takes as long as
// replacing them.
const (
	countFrom   = 256 << 10
	countFactor = 2
)

// Replace appends s with every match replaced to dst and reports whether
// the result differs from s; it appends nothing if not.
func (r *patternReplacer) Replace(dst *jsonval.Buffer, s []byte, escaped bool) bool {
	if !r.re.Match(s) {
		return false
	}
	most := r.longest(len(s))
	if most > countFrom && most > countFactor*len(s) {
		var err error
		if most, err = r.count(dst, s); err != nil {
			dst.Fail(err)
			return true
		}
	}
	held := growing(most)
	if err := dst.Reserve(held); err != nil {
		dst.Fail(err)
		return true
	}
	out := r.re.ReplaceAll(s, r.repl)
	kept := jsonval.AllocSize(int64(cap(out)), false)
	dst.Release(held - kept)
	changed := !bytes.Equal(out, s)
	switch {
	case !changed:
	case escaped:
		dst.AppendEscaped(out)
	default:
		dst.Append(out)
	}
	dst.Release(kept)
	return changed
}

// longest returns how long the result gets at most for any text of size bytes.
func (r *patternReplacer) longest(size int) int {
	n := size + 1
	if r.shortest > 0 {
		n = size / r.shortest
	}
	if r.groups > 0 {
		return n*r.literal + r.groups*size
	}
	return size + n*max(r.literal-r.shortest, 0)
}

// count returns how long the result gets at most for s, from the matches in it: just
// that without groups. A result that cannot fit into dst is jsonval.ErrOutputTooLarge.
func (r *patternReplacer) count(dst *jsonval.Buffer, s []byte) (int, error) {
	// The text beside the matches is copied on the way.
	held := growing(len(s))
	if err := dst.Reserve(held); err != nil {
		return 0, err
	}
	n, matched := 0, 0
	_ = r.re.ReplaceAllFunc(s, func(m []byte) []byte {
		n++
		matched += len(m)
		return nil
	})
	dst.Release(held)
	least := len(s) - matched + n*r.literal
	if least > dst.Left() {
		return 0, jsonval.ErrOutputTooLarge
	}
	return least + r.groups*matched, nil
}

// growing returns what the regexp package takes at most to build a result of n
// bytes: when append moves it for the last time, the old array is nearly as long as
// the result, and the new one up to a quarter longer.
func growing(n int) int64 { return int64(n)*9/4 + 16<<10 }
