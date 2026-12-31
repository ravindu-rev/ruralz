// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"math/bits"
	"strings"
	"unicode/utf8"

	"github.com/open-policy-agent/opa/v1/ast"
)

// texts returns the costs of the built-ins that go through texts. Most of these take a
// time that the lengths of the texts tell, with a part for each piece that they make.
func texts() map[string]cost {
	out := map[string]cost{
		"concat":                   concat,
		"internal.template_string": interpolate,
		"contains":                 search,
		"replace":                  replace,
		"sprintf":                  sprintf,
		"split":                    split,
		"substring":                func(b *budget, ops []*ast.Term) { b.spend(convertSteps(text(ops[0]))) },
		"strings.count":            countText,
		"strings.replace_n":        replaceAll,
		"strings.split_n":          split,
	}
	for _, name := range []string{"startswith", "endswith", "trim_prefix", "trim_suffix"} {
		out[name] = func(b *budget, ops []*ast.Term) { b.spend(copySteps(min(len(text(ops[0])), len(text(ops[1]))))) }
	}
	for _, name := range []string{"trim", "trim_left", "trim_right"} {
		out[name] = trim
	}
	for _, name := range []string{"lower", "upper", "strings.reverse", "trim_space"} {
		out[name] = func(b *budget, ops []*ast.Term) { b.spend(runeSteps(text(ops[0]))) }
	}
	for _, name := range []string{"strings.any_prefix_match", "strings.any_suffix_match"} {
		out[name] = affixes
	}
	return out
}

// finders returns the functions that take the place of OPA's own ones to find a text in
// another one, which compare it with what stands at each character.
func finders() map[string]own {
	return map[string]own{
		"indexof": func(b *budget, ops []*ast.Term) *ast.Term {
			first := -1
			if !b.find(ops, func(at int) bool { first = at; return false }) {
				return nil
			}
			return ast.InternedTerm(first)
		},
		"indexof_n": func(b *budget, ops []*ast.Term) *ast.Term {
			var all []*ast.Term
			if !b.find(ops, func(at int) bool { all = append(all, ast.InternedTerm(at)); return true }) {
				return nil
			}
			return ast.ArrayTerm(all...)
		},
	}
}

// text returns the text of an operand, and none for any other value.
func text(op *ast.Term) string {
	s, _ := op.Value.(ast.String)
	return string(s)
}

// ascii reports whether all characters of s are ASCII.
func ascii(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// runeSteps returns the steps to change or to look up each character of s.
func runeSteps(s string) int {
	if ascii(s) {
		return 1 + len(s)/5
	}
	return 1 + len(s)*3/4
}

// convertSteps returns the steps to make an array of the characters of s where these are
// not all ASCII.
func convertSteps(s string) int {
	if ascii(s) {
		return textSteps(len(s))
	}
	return 1 + len(s)/3
}

// search counts how a text is looked for in another one.
func search(b *budget, ops []*ast.Term) { b.spend(searchSteps(text(ops[0]), text(ops[1]))) }

// searchSteps returns the steps to look for sub in s, which are more where sub is longer
// than what the processor compares at once.
func searchSteps(s, sub string) int {
	if len(sub) < 32 {
		return textSteps(len(s))
	}
	return 1 + len(s)/6
}

// countText is strings.count, which takes most where the texts it finds are many and
// short, but no single characters.
func countText(b *budget, ops []*ast.Term) {
	s, sub := text(ops[0]), text(ops[1])
	steps := searchSteps(s, sub)
	if len(sub) != 1 {
		steps += len(s) / max(8, len(sub)) // The characters are the places of an empty text.
	}
	b.spend(steps)
}

// occurrences returns how often sub is in s, but at most most where that is not negative.
func (b *budget) occurrences(s, sub string, most int) int {
	b.spend(searchSteps(s, sub))
	n := 0
	switch len(sub) {
	case 0:
		b.spend(len(s) / 8)
		n = utf8.RuneCountInString(s) + 1
	case 1:
		n = strings.Count(s, sub)
	default:
		for n != most && b.spend(1) {
			i := strings.Index(s, sub)
			if i < 0 {
				break
			}
			n++
			s = s[i+len(sub):]
		}
	}
	if most >= 0 {
		return min(n, most)
	}
	return n
}

// find calls f with the place of each occurrence of the second operand in the first one,
// in characters, until f returns false. It reports whether these are texts that OPA looks
// for.
func (b *budget) find(ops []*ast.Term, f func(at int) bool) bool {
	s, sub := text(ops[0]), text(ops[1])
	if _, ok := ops[0].Value.(ast.String); !ok || sub == "" {
		return false
	}
	b.spend(searchSteps(s, sub) + convertSteps(s) + convertSteps(sub))
	if !ascii(s) || !ascii(sub) {
		// Each byte that is no UTF-8 is a character of its own, U+FFFD.
		s, sub = string([]rune(s)), string([]rune(sub))
	}
	for at := 0; b.spend(6 + len(sub)/4); at++ {
		i := strings.Index(s, sub)
		if i < 0 {
			break
		}
		at += utf8.RuneCountInString(s[:i])
		if !f(at) {
			break
		}
		_, n := utf8.DecodeRuneInString(s[i:])
		s = s[i+n:]
	}
	return true
}

// concat counts the elements and the length of the text that comes out.
func concat(b *budget, ops []*ast.Term) {
	n := times(max(0, length(ops[1].Value)-1), len(text(ops[0])))
	b.each(ops[1].Value, func(t *ast.Term) bool {
		n += len(text(t))
		return true
	})
	b.spend(textSteps(n))
}

// partSteps is what a part of a text takes that becomes a value of its own.
const partSteps = 4

// split counts the parts between the separators, of which strings.split_n makes as many as
// it is asked for, or all where the number is negative.
func split(b *budget, ops []*ast.Term) {
	most := -1
	if len(ops) > 2 {
		if n, ok := ops[2].Value.(ast.Number); ok {
			most, _ = n.Int()
		}
	}
	b.spend(times(1+b.occurrences(text(ops[0]), text(ops[1]), most), partSteps))
}

// replace counts the places of the text that is replaced and the length of what comes out.
func replace(b *budget, ops []*ast.Term) {
	s, from, to := text(ops[0]), text(ops[1]), text(ops[2])
	n := len(s) + 1 // OPA finds an empty text before each byte.
	if from != "" {
		n = b.occurrences(s, from, -1)
	}
	b.spend(times(n, 2+len(to)/readBytes) + textSteps(len(s)))
}

// keySteps is what OPA makes for a text that strings.replace_n replaces.
const keySteps = 80

// replaceAll is replace for strings.replace_n. OPA looks for a text to replace at each byte
// that one of them begins with. To count what comes out, Go writes it to a writer that
// only counts.
func replaceAll(b *budget, ops []*ast.Term) {
	all, ok := ops[0].Value.(ast.Object)
	if !ok || !b.order(all) || !b.spend(times(all.Len(), keySteps)) {
		return
	}
	var (
		pairs   []string
		begins  [256]int
		longest int
		s       = text(ops[1])
	)
	all.Until(func(name, value *ast.Term) bool {
		from := text(name)
		pairs = append(pairs, from, text(value))
		longest = max(longest, len(from))
		if from != "" {
			begins[from[0]] = 1
		}
		return !b.spend(textSteps(len(from)))
	})
	if len(pairs) == 2 && pairs[0] != "" {
		replace(b, []*ast.Term{ops[1], ast.StringTerm(pairs[0]), ast.StringTerm(pairs[1])})
		return
	}
	if !b.spend(1 + len(s)/8) {
		return
	}
	places := 0
	for i := range len(s) {
		places += begins[s[i]]
	}
	if b.spend(times(places, 2+longest/8)) {
		_, _ = strings.NewReplacer(pairs...).WriteString(counter{b}, s)
	}
}

// counter is a writer that counts what is written to it, and takes no more when the budget
// ends.
type counter struct{ b *budget }

// Write counts p.
func (c counter) Write(p []byte) (int, error) {
	c.b.spend(2 + len(p)/readBytes)
	return len(p), c.b.err()
}

// WriteString counts s.
func (c counter) WriteString(s string) (int, error) {
	c.b.spend(2 + len(s)/readBytes)
	return len(s), c.b.err()
}

// trim counts the characters of the text, each of which OPA looks for among the ones to
// trim.
func trim(b *budget, ops []*ast.Term) {
	s, set := text(ops[0]), text(ops[1])
	steps := runeSteps(s)
	if !ascii(set) {
		steps = 1 + times(len(s), 1+len(set)/readBytes)
	}
	b.spend(steps + textSteps(len(set)))
}

// affixes counts how OPA compares each text with each beginning or end. It sorts more
// than one text, and turns those round that it compares from the end.
func affixes(b *budget, ops []*ast.Term) {
	n, long, all := b.lengths(ops[0].Value)
	m, longest, more := b.lengths(ops[1].Value)
	if n < 2 {
		long = min(long, longest)
	}
	b.spend(times(n+m, bits.Len(uint(n)), 2+long/copyBytes) / 3)
	if length(ops[0].Value) >= 0 {
		b.spend((all + more) / 4)
	}
}

// lengths returns how many texts v is or has, the length of the longest one, and that of
// all.
func (b *budget) lengths(v ast.Value) (n, longest, all int) {
	if s, ok := v.(ast.String); ok {
		return 1, len(s), len(s)
	}
	b.each(v, func(t *ast.Term) bool {
		n++
		longest = max(longest, len(text(t)))
		all += len(text(t))
		return true
	})
	return n, longest, all
}

// maxPad is the largest width and precision that Go's fmt takes.
const maxPad = 1_000_000

// sprintf counts what Go's fmt writes: the characters that a width or a precision adds,
// and each argument once, or for each verb where the format has an index, such as %[1]s.
func sprintf(b *budget, ops []*ast.Term) {
	format := text(ops[0])
	args, ok := ops[1].Value.(*ast.Array)
	if !ok || !b.spend(textSteps(len(format))) {
		return
	}
	all, most, widest := 0, 0, 0
	b.each(args, func(t *ast.Term) bool {
		n := b.argument(t.Value, strings.ContainsAny(format, "qxX#+"))
		if v, ok := t.Value.(ast.Number); ok {
			if i, ok := v.Int(); ok && i >= -maxPad && i <= maxPad {
				widest = max(widest, i, -i)
			}
		}
		all += n
		most = max(most, n)
		return true
	})
	verbs, pad, indexed := b.verbs(format, widest)
	if indexed {
		all += times(verbs, most, 2)
	}
	b.spend(all + pad/5)
}

// verbs returns how many verbs a format has, how many characters their widths and
// precisions add, where a * stands for widest at most, and whether one has an index.
func (b *budget) verbs(format string, widest int) (verbs, pad int, indexed bool) {
	for {
		_, rest, ok := strings.Cut(format, "%")
		if !ok || !b.spend(10) {
			return verbs, pad, indexed
		}
		verbs++
		format = strings.TrimLeft(rest, "#0+- []*.123456789")
		number := 0
		for _, c := range []byte(rest[:len(rest)-len(format)]) {
			switch {
			case c >= '0' && c <= '9':
				number = min(10*number+int(c-'0'), maxPad)
				continue
			case c == '*':
				pad += widest
			case c == '[':
				indexed = true
			}
			pad, number = pad+number, 0
		}
		pad += number
		format = format[min(1, len(format)):]
	}
}

// argument returns the steps to write v once, which are more as a quoted text or as the
// digits of its bytes. It counts what OPA does once to make an argument of v.
func (b *budget) argument(v ast.Value, slow bool) int {
	n := 0
	switch v := v.(type) {
	case ast.String:
		n = len(v)
	case ast.Number:
		b.spend(number(v))
		if small(v) {
			return 3
		}
		return 20 + number(v)
	default:
		values, bytes := b.deep(v)
		n = 4*values + 6*bytes // A character may take six as an escape.
		b.spend(3*values + bytes/2)
	}
	if slow {
		return 1 + n
	}
	return textSteps(n)
}

// interpolate is internal.template_string, which joins the parts of a template of Rego. A part
// that is no text of the template is a set of its value.
func interpolate(b *budget, ops []*ast.Term) {
	part := func(t *ast.Term) bool { return b.spend(2 + b.argument(t.Value, false)) }
	b.each(ops[0].Value, func(t *ast.Term) bool {
		if s, ok := t.Value.(ast.Set); ok {
			return b.each(s, part)
		}
		return part(t)
	})
}
