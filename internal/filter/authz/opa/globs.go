// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/open-policy-agent/opa/v1/ast"
)

// globs returns the functions that take the place of OPA's own ones for globs. The lengths
// of the globs and of the text do not tell what those take. These give the same answers,
// glob.match by a regular expression and regex.globs_match by a table of what it has found
// out, and count what they do.
func globs() map[string]own {
	return map[string]own{"glob.match": matchGlob, "regex.globs_match": matchGlobs}
}

// matchGlob is glob.match. It makes a regular expression of the glob.
func matchGlob(b *budget, ops []*ast.Term) *ast.Term {
	if !allTexts(ops[0], ops[2]) {
		return nil
	}
	glob, s := text(ops[0]), text(ops[2])
	p, valid := b.glob(ops[0], ops[1])
	switch {
	case !valid:
		return nil // OPA's own function has the error.
	case p == nil || strings.ContainsRune(glob, utf8.RuneError) && !utf8.ValidString(s):
		// Go takes no regular expression that is as deep, or a byte that is no UTF-8 is
		// U+FFFD for it and not for OPA. So OPA's own function has to answer, and this is
		// the most that it may do.
		ways := []int{4, len(glob) + 1, 1 << min(40, strings.Count(glob, "{")+strings.Count(glob, ","))}
		for range strings.Count(glob, "*") {
			ways = append(ways, len(s)+1)
		}
		b.spend(times(ways...))
		return nil
	default:
		return b.match(p, ops[2])
	}
}

// glob returns the pattern of a glob with its separators, or nil where Go does not take it.
// It reports false where OPA does not.
func (b *budget) glob(op, separators *ast.Term) (p *pattern, valid bool) {
	with, ok := globSeparators(separators.Value)
	if !ok || !allTexts(op) {
		return nil, false
	}
	valid = true
	p = b.pattern(source{kind: 'g', with: with, text: text(op)}, func() (regex string, ok bool) {
		b.spend(10 * len(text(op)))
		regex, valid = globRegex(text(op), with)
		return regex, valid
	})
	return p, valid
}

// globSeparators returns the characters that * and ? do not match: those of an array, of
// which an empty one stands for the dot, and none for null.
func globSeparators(v ast.Value) (string, bool) {
	all, ok := v.(*ast.Array)
	switch {
	case !ok:
		_, null := v.(ast.Null)
		return "", null
	case all.Len() == 0:
		return ".", true
	}
	var out strings.Builder
	bad := all.Until(func(t *ast.Term) bool {
		one := []rune(text(t))
		if len(one) == 1 {
			out.WriteRune(one[0])
		}
		return len(one) != 1
	})
	return out.String(), !bad
}

// globRegex returns a regular expression that matches what a glob does. It reports false
// where OPA does not take the glob.
func globRegex(glob, separators string) (string, bool) {
	if !utf8.ValidString(glob) {
		return "", false
	}
	one := `(?s:.)`
	if separators != "" {
		one = "[^" + classText([]rune(separators)...) + "]"
	}
	var out strings.Builder
	out.WriteByte('^')
	depth := 0
	for rest := []rune(glob); len(rest) > 0; {
		r := rest[0]
		rest = rest[1:]
		switch {
		case r == '\\':
			if len(rest) == 0 {
				return "", false
			}
			out.WriteString(regexp.QuoteMeta(string(rest[0])))
			rest = rest[1:]
		case r == '*' && len(rest) > 0 && rest[0] == '*':
			out.WriteString(`(?s:.*)`)
			rest = rest[1:]
		case r == '*':
			out.WriteString(one + "*")
		case r == '?':
			out.WriteString(one)
		case r == '[':
			class, after, ok := globClass(rest)
			if !ok {
				return "", false
			}
			out.WriteString(class)
			rest = after
		case r == '{':
			depth++
			out.WriteString("(?:")
		case r == ',' && depth > 0:
			out.WriteByte('|')
		case r == '}' && depth > 0:
			depth--
			out.WriteByte(')')
		default:
			out.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	out.WriteByte('$')
	return out.String(), depth == 0
}

// globClass returns the class of characters with which rest begins, after its [, and what
// follows it. A class is one range, such as [a-z], or a list of characters.
func globClass(rest []rune) (class string, after []rune, ok bool) {
	not := ""
	if len(rest) > 0 && rest[0] == '!' {
		not, rest = "^", rest[1:]
	}
	if len(rest) > 1 && rest[1] == '-' {
		if len(rest) < 4 || rest[3] != ']' || rest[2] < rest[0] {
			return "", nil, false
		}
		return "[" + not + classText(rest[0]) + "-" + classText(rest[2]) + "]", rest[4:], true
	}
	var all []rune
	for len(rest) > 0 && rest[0] != ']' {
		if rest[0] == '\\' {
			rest = rest[1:]
		}
		if len(rest) > 0 {
			all, rest = append(all, rest[0]), rest[1:]
		}
	}
	if len(all) == 0 || len(rest) == 0 {
		return "", nil, false
	}
	return "[" + not + classText(all...) + "]", rest[1:], true
}

// classText returns characters as they stand in a class of a regular expression.
func classText(all ...rune) string {
	var out strings.Builder
	for _, r := range all {
		_, _ = fmt.Fprintf(&out, `\x{%x}`, r)
	}
	return out.String()
}

// globToken is a part of a glob of regex.globs_match: a character, a dot for any or a set
// of them, with a plus or a star where it may repeat.
type globToken struct {
	kind rune // 'c', '.' or '['.
	// ranges are the characters, from the first to the last one of each range, in order.
	ranges [][2]rune
	flag   rune
}

// meets reports whether a character is one of both tokens. OPA's library says so for a dot
// and any set, even an empty one.
func (t globToken) meets(u globToken) bool {
	if t.kind == '.' || u.kind == '.' {
		return true
	}
	for x, y := t.ranges, u.ranges; len(x) > 0 && len(y) > 0; {
		switch {
		case x[0][1] < y[0][0]:
			x = x[1:]
		case y[0][1] < x[0][0]:
			y = y[1:]
		default:
			return true
		}
	}
	return false
}

// matchGlobs is regex.globs_match, which tells whether a text can match two globs.
func matchGlobs(b *budget, ops []*ast.Term) *ast.Term {
	if !allTexts(ops...) || !b.spend(8*(len(text(ops[0]))+len(text(ops[1])))) {
		return nil
	}
	m := meeting{b: b, known: map[[3]int]bool{}}
	for i, op := range ops {
		tokens, characters, ok := globTokens([]rune(text(op)))
		if !ok {
			b.spend(times(characters, insertSteps)) // OPA's library puts each into a map.
			return nil
		}
		m.globs[i] = tokens
	}
	return ast.InternedTerm(m.trim() && m.meet(0, 0, 0))
}

// globTokens reads a glob of regex.globs_match, and joins tokens that repeat the same one,
// such as a*a+. It returns how many characters the sets have as well, and false for what
// is no glob.
func globTokens(in []rune) (out []globToken, characters int, ok bool) {
	at := 0
	// next returns the next character, and whether it can have a special meaning.
	next := func() (r rune, special, ok bool) {
		if at < len(in) && in[at] != '\\' {
			at++
			return in[at-1], true, true
		}
		if at += 2; at > len(in) {
			return 0, false, false
		}
		return in[at-1], false, true
	}
	for at < len(in) {
		t := globToken{kind: 'c'}
		r, special, ok := next()
		switch {
		case !ok || special && (r == ']' || r == '+' || r == '*'):
			return nil, characters, false
		case special && r == '.':
			t.kind = '.'
		case special && r == '[':
			t.kind = '['
			for before := rune(-1); ; {
				if r, special, ok = next(); !ok {
					return nil, characters, false
				}
				if special && r == ']' {
					break
				}
				first := r
				if special && r == '-' {
					// A range needs a character before it and two after it, and its end
					// is no special one.
					first = before
					if first < 0 || at >= len(in)-1 {
						return nil, characters, false
					}
					if r, special, _ = next(); special && (r == ']' || r == '-') || r < first {
						return nil, characters, false
					}
					before = -1
				} else {
					before = r
				}
				t.ranges = append(t.ranges, [2]rune{first, r})
				characters += int(r-first) + 1
			}
			t.ranges = joined(t.ranges)
		default:
			t.ranges = [][2]rune{{r, r}}
		}
		if at < len(in) && (in[at] == '+' || in[at] == '*') {
			t.flag = in[at]
			at++
		}
		if n := len(out); n > 0 && t.flag != 0 && out[n-1].flag != 0 && t.kind == out[n-1].kind && slices.Equal(t.ranges, out[n-1].ranges) {
			out[n-1].flag = max(t.flag, out[n-1].flag) // Where one is a plus, both together are one.
			continue
		}
		out = append(out, t)
	}
	return out, characters, true
}

// joined returns ranges of characters in order, with those joined that touch each other.
func joined(all [][2]rune) [][2]rune {
	slices.SortFunc(all, func(x, y [2]rune) int { return cmp.Compare(x[0], y[0]) })
	out := all[:0]
	for _, r := range all {
		if n := len(out); n > 0 && r[0] <= out[n-1][1]+1 {
			out[n-1][1] = max(out[n-1][1], r[1])
			continue
		}
		out = append(out, r)
	}
	return out
}

// meeting looks for a text that two globs match. It goes the way of OPA's library, which
// does not find a text for each pair that has one, and remembers what it found out for
// each two places in the globs.
type meeting struct {
	b     *budget
	globs [2][]globToken
	known map[[3]int]bool
}

// trim cuts off the tokens without a plus or a star with which both globs begin and end,
// but for one. It returns false where two of them do not meet.
func (m *meeting) trim() bool {
	g, h := m.globs[0], m.globs[1]
	fixed := func(i, j int) bool { return g[i].flag == 0 && h[j].flag == 0 }
	first := 0
	for ; first < min(len(g), len(h)) && fixed(first, first); first++ {
		if !g[first].meets(h[first]) {
			return false
		}
	}
	first = max(0, first-1)
	i, j := len(g), len(h)
	for ; min(i, j) > first && fixed(i-1, j-1); i, j = i-1, j-1 {
		if !g[i-1].meets(h[j-1]) {
			return false
		}
	}
	if i < len(g) {
		i, j = i+1, j+1
	}
	m.globs = [2][]globToken{g[first:i], h[first:j]}
	return true
}

// meet reports whether a text matches the glob x from its token i on, and the other glob
// from its token j on.
func (m *meeting) meet(x, i, j int) bool {
	g, h := m.globs[x], m.globs[1-x]
	for ; i < len(g) && j < len(h); i, j = i+1, j+1 {
		switch {
		case g[i].flag != 0:
			return m.repeat(x, i, j)
		case h[j].flag != 0:
			return m.repeat(1-x, j, i)
		case !m.b.spend(1) || !g[i].meets(h[j]):
			return false
		}
	}
	return i == len(g) && j == len(h)
}

// repeat is meet for a token i that has a plus or a star.
func (m *meeting) repeat(x, i, j int) bool {
	g, h := m.globs[x], m.globs[1-x]
	if g[i].flag == '*' {
		return m.star(x, i, j)
	}
	return g[i].meets(h[j]) && (m.star(x, i, j+1) || h[j].flag != 0 && m.meet(x, i+1, j))
}

// star is repeat for a token i that may stand for any number of the other glob's tokens.
func (m *meeting) star(x, i, j int) (found bool) {
	g, h, at := m.globs[x], m.globs[1-x], j
	for ; ; at++ {
		if known, ok := m.known[[3]int{x, i, at}]; ok {
			found = known
			break
		}
		if at == len(h) {
			found = i+1 == len(g)
			break
		}
		if !m.b.spend(15 + len(g[i].ranges) + len(h[at].ranges)) {
			return false
		}
		if i+1 < len(g) && h[at].meets(g[i+1]) && m.meet(x, i+1, at) {
			found = true
			break
		}
		if !h[at].meets(g[i]) {
			break
		}
	}
	for ; at >= j; at-- {
		m.known[[3]int{x, i, at}] = found
	}
	return found
}
