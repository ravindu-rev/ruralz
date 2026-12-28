// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// generator writes documents of the grammar from a fixed seed: the tokens of
// a document, with ignored text of any kind between them.
type generator struct {
	r *rand.Rand
	b strings.Builder
	// word is set after a token that a name or number may not touch.
	word  bool
	names int
}

// gap writes what the grammar ignores, or nothing where a token may touch
// the last one.
func (g *generator) gap(needed bool) {
	switch g.r.IntN(12) {
	case 0:
		g.b.WriteString("\r\n\t")
	case 1:
		g.b.WriteString(",")
	case 2:
		g.b.WriteString(" # { \" é ( \n")
	case 3:
		g.b.WriteString(" ,\n, ")
	default:
		if needed || g.r.IntN(2) == 0 {
			g.b.WriteString(" ")
		}
	}
}

// token writes one token.
func (g *generator) token(s string) {
	word := isNameContinue(s[0]) || s[0] == '"' || s[0] == '-' || s[0] == '.'
	g.gap(g.word && word)
	g.b.WriteString(s)
	last := s[len(s)-1]
	g.word = isNameContinue(last) || last == '"'
}

// name returns a name, a keyword of the grammar now and then.
func (g *generator) name() string {
	switch g.r.IntN(6) {
	case 0:
		return []string{"query", "mutation", "subscription", "fragment", "on", "type", "input", "extend"}[g.r.IntN(8)]
	case 1:
		return "__" + string(rune('a'+g.r.IntN(26))) //nolint:gosec // G115: one of 26 letters.
	default:
		return string(rune('A'+g.r.IntN(26))) + strconv.Itoa(g.r.IntN(100)) //nolint:gosec // G115: one of 26 letters.
	}
}

// fresh returns a name no other call returned.
func (g *generator) fresh() string {
	g.names++
	return "n" + strconv.Itoa(g.names)
}

// value writes a value of at most depth more levels.
func (g *generator) value(depth int, constant bool) {
	n := g.r.IntN(10)
	if depth == 0 && n >= 8 {
		n = 0
	}
	switch n {
	case 0:
		g.token([]string{"0", "-0", "17", "-120", "9007199254740993"}[g.r.IntN(5)])
	case 1:
		// The engine reads no sign in an exponent without a point, which the
		// grammar allows and TestCanonicalText has.
		g.token([]string{"0.0", "-1.50", "1e9", "2.5E-3", "0.1e+10"}[g.r.IntN(5)])
	case 2, 3:
		// The engine keeps the indentation of a block string's lines, which
		// TestStrings has removed, so blocks have one line here.
		g.token([]string{
			`""`, `"a"`, `"é 😀 # , {"`, `"\"\\\/\b\f\n\r\t"`, `"\u0041\u00e9"`, "\"tab\there\"", `""""""`, `"""a "quoted" \""" word"""`,
		}[g.r.IntN(8)])
	case 4:
		g.token([]string{"true", "false", "null"}[g.r.IntN(3)])
	case 5, 6:
		if constant {
			g.token(g.fresh())
			return
		}
		// The engine takes no space after the $, which the grammar allows
		// and TestCanonicalText has.
		g.token("$" + g.name())
	case 7:
		g.token("RED")
	case 8:
		g.token("[")
		for range g.r.IntN(4) {
			g.value(depth-1, constant)
		}
		g.token("]")
	default:
		g.token("{")
		for range g.r.IntN(4) {
			g.token(g.fresh())
			g.token(":")
			g.value(depth-1, constant)
		}
		g.token("}")
	}
}

// arguments writes arguments, or none.
func (g *generator) arguments(constant bool) {
	n := g.r.IntN(5) - 2
	if n <= 0 {
		return
	}
	g.token("(")
	for range n {
		g.token(g.fresh())
		g.token(":")
		g.value(3, constant)
	}
	g.token(")")
}

// directives writes directives, or none.
func (g *generator) directives(constant bool) {
	for range max(0, g.r.IntN(5)-2) {
		g.token("@")
		g.token(g.name())
		g.arguments(constant)
	}
}

// typeRef writes a type.
func (g *generator) typeRef(depth int) {
	if depth > 0 && g.r.IntN(3) == 0 {
		g.token("[")
		g.typeRef(depth - 1)
		g.token("]")
	} else {
		g.token(g.name())
	}
	if g.r.IntN(3) == 0 {
		g.token("!")
	}
}

// selections writes a selection set of at most depth more levels.
func (g *generator) selections(depth int) {
	g.token("{")
	for range 1 + g.r.IntN(4) {
		switch n := g.r.IntN(8); {
		case n == 0:
			g.token("...")
			name := g.name()
			if name == "on" {
				name = "off"
			}
			g.token(name)
			g.directives(false)
		case n == 1 && depth > 0:
			g.token("...")
			if g.r.IntN(2) == 0 {
				g.token("on")
				g.token(g.name())
			}
			g.directives(false)
			g.selections(depth - 1)
		default:
			if g.r.IntN(4) == 0 {
				g.token(g.name())
				g.token(":")
			}
			g.token(g.name())
			g.arguments(false)
			g.directives(false)
			if depth > 0 && g.r.IntN(3) == 0 {
				g.selections(depth - 1)
			}
		}
	}
	g.token("}")
}

// document returns one document.
func (g *generator) document() string {
	n := 1 + g.r.IntN(3)
	for range n {
		if g.r.IntN(4) == 0 {
			g.token(`"about it"`)
		}
		g.token([]string{"query", "mutation", "subscription"}[g.r.IntN(3)])
		if n > 1 || g.r.IntN(2) == 0 {
			g.token(g.fresh())
		}
		if g.r.IntN(2) == 0 {
			g.token("(")
			for range 1 + g.r.IntN(3) {
				g.token("$" + g.fresh())
				g.token(":")
				g.typeRef(3)
				if g.r.IntN(2) == 0 {
					g.token("=")
					g.value(2, true)
				}
				g.directives(true)
			}
			g.token(")")
		}
		g.directives(false)
		g.selections(4)
	}
	for range g.r.IntN(3) {
		g.token("fragment")
		g.token(g.fresh())
		g.token("on")
		g.token(g.name())
		g.directives(false)
		g.selections(3)
	}
	g.gap(false)
	return g.b.String()
}

// TestReadsAsTheEngine: thousands of documents over the whole grammar read
// alike here and in the engine, as sent and in their canonical text, and
// their beginnings show their operations.
func TestReadsAsTheEngine(t *testing.T) {
	for seed := range uint64(4000) {
		g := generator{r: rand.New(rand.NewPCG(seed, 1))} //nolint:gosec // a fixed seed makes the documents, not a secret
		src := g.document()
		d, err := ParseExecutable(src, 0)
		if err != nil {
			t.Fatalf("seed %d: ParseExecutable(%q): %v", seed, src, err)
		}
		want := printDocument(d)
		again, err := ParseExecutable(want, 0)
		if err != nil || printDocument(again) != want {
			t.Fatalf("seed %d: the canonical text %q of %q reads differently: %v", seed, want, src, err)
		}
		for _, form := range []string{src, want} {
			if got, err := engineReading(form); err != nil || got != want {
				t.Fatalf("seed %d: the engine reads %q\nas   %q, %v\nwant %q", seed, form, got, err, want)
			}
		}
		all := make([]Head, len(d.Operations))
		for i := range d.Operations {
			all[i] = Head{d.Operations[i].Type, d.Operations[i].Name}
		}
		end := g.r.IntN(len(src) + 1)
		hs, err := headsOf(strings.ToValidUTF8(src[:end], ""))
		if err != nil || len(hs) > len(all) || !slices.Equal(hs, all[:len(hs)]) {
			t.Fatalf("seed %d: Heads of %q = %v, %v, of %v", seed, src[:end], hs, err, all)
		}
		if hs, err = headsOf(src); err != nil || !slices.Equal(hs, all) {
			t.Fatalf("seed %d: Heads of the whole %q = %v, %v, want %v", seed, src, hs, err, all)
		}
	}
}
