// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/check"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// agree checks that s finds in text what the regexp package and a
// comparison at every character find: in the whole text, and in pieces of
// it, for which nil stands for its bytes.
func agree(t *testing.T, s *Set, cfg *v1alpha1.AIGuardrailConfig, text string, pieces []string) {
	t.Helper()
	all := matches(cfg, text)
	want, findings := redacted(text, all), first(all)
	if got, found := scanned(t, s, text); got != want || !slices.Equal(found, findings) {
		t.Fatalf("%q in %q:\n got %q, %+v\nwant %q, %+v", detectorsOf(cfg), text, got, found, want, findings)
	}
	if pieces == nil {
		pieces = bytewise(text)
	}
	if got, found, err := streamed(t, s, maxWindow, pieces...); got != want || !slices.Equal(found, findings) || err != nil {
		t.Fatalf("%q in %q:\n got %q, %+v, %v\nwant %q, %+v", detectorsOf(cfg), pieces, got, found, err, want, findings)
	}
}

// detectorsOf returns the patterns and phrases of cfg for a message.
func detectorsOf(cfg *v1alpha1.AIGuardrailConfig) []string {
	var all []string
	for _, d := range cfg.Detectors {
		if d.Pattern != "" {
			all = append(all, "~"+d.Pattern)
		} else {
			all = append(all, d.DenyList...)
		}
	}
	return all
}

// TestPattern: a pattern finds what RE2 matches, and its assertions see the
// text around a match, in a whole text and in one that arrives byte by byte.
func TestPattern(t *testing.T) {
	kib := strings.Repeat("a", check.MaxPatternBytes)
	for _, tt := range []struct{ name, pattern, text, want string }{
		{"a card number", `\b(?:[0-9][ -]?){13,16}\b`, "card 4111 1111-1111 1111, ok", "card █, ok"},
		{"a longer number is none", `\b(?:[0-9][ -]?){13,16}\b`, "41111111111111111", "41111111111111111"},
		{"the leftmost match, then the next from its end on", `aba`, "ababa aba", "█ba █"},
		{"matches that touch are one", `ab`, "xababy", "x█y"},
		{"the longest where a repetition is greedy", `<.+>`, "<a> <b> c", "█ c"},
		{"the shortest where it is not", `<.+?>`, "<a> <b> c", "█ █ c"},
		{"the first alternative that leads to a match", `(?:a|ab)(?:c|bcd)?`, "abcd", "█"},
		{"of two alternatives the first", `a|ab`, "ab", "█b"},

		{"a pattern of 1 KiB, a byte short", kib, kib[1:], kib[1:]},
		{"a pattern of 1 KiB", kib, "b" + kib + "a", "b█a"},
		{"an empty match is no finding", `a*`, "baab", "b█b"},
		{"nor is one that is always empty", `(?:)`, "ab", "ab"},
		{"nor is an assertion alone", `\b|$`, "ab cd", "ab cd"},

		{"^ at the start of the text alone", `^a`, "aa\na", "█a\na"},
		{`\A as well`, `\Aa`, "aa\na", "█a\na"},
		{"^ at the start of a line under (?m)", `(?m)^a`, "aa\na\nba", "█a\n█\nba"},
		{"$ at the end of the text alone", `a$`, "a\naa", "a\na█"},
		{`\z as well`, `a\z`, "a\naa", "a\na█"},
		{"$ before a line break at the end is no end", `a$`, "a\n", "a\n"},
		{"$ at the end of a line under (?m)", `(?m)a$`, "aa\nab\na", "a█\nab\n█"},
		{"no text has both", `^$`, "a", "a"},
		{". takes no line break", `a.b`, "a\nb a.b", "a\nb █"},
		{". takes one under (?s)", `(?s)a.b`, "a\nb", "█"},
		{`\b at the edges of a word`, `\bcat\b`, "cat concat cats (cat) cat", "█ concat cats (█) █"},
		{`\B inside a word`, `\Bcat\B`, "cat concats cat", "cat con█s cat"},
		{`\b sees ASCII word characters alone`, `\bt\b`, "été", "é█é"},

		{"(?i) folds letters as Unicode does", `(?i)kiss`, "KISS \u212ai\u017fs", "█ █"},
		{"without it none", `kiss`, "KISS kiss", "KISS █"},
		{"a class beyond ASCII", `[à-ü]+`, "l'été", "l'█t█"},
		{"a class of Unicode", `\p{Han}+`, "abc 世界 def", "abc █ def"},
		{"an invalid byte is one character", `a.b`, "a\xffb a\xe4\xb8b", "█ a\xe4\xb8b"},
		{"which reads as U+FFFD", `\x{FFFD}`, "a\xffb\ufffd", "a█b█"},
		{"a character without its last byte is as many as it has bytes", `a..b`, "a\xe4\xb8b", "█"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config(redact, "~"+tt.pattern)
			s, err := Compile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := scanned(t, s, tt.text); got != tt.want {
				t.Errorf("Text(%q) = %q, want %q", tt.text, got, tt.want)
			}
			agree(t, s, cfg, tt.text, nil)
		})
	}
}

// TestPatternInEveryText: expressions that test how preferences, repetitions
// and assertions meet find what RE2 matches in every text of up to five
// characters. An assertion inside a repetition is settled only by the
// character after it, which must not lose what the repetition has already
// tried, nor take a way from a match that starts there.
func TestPatternInEveryText(t *testing.T) {
	texts := []string{""}
	for n, longer := 0, texts; n < 5; n++ {
		var next []string
		for _, text := range longer {
			for _, c := range []string{"a", "b", " ", "\n", "é"} {
				next = append(next, text+c)
			}
		}
		texts, longer = append(texts, next...), next
	}
	if raceEnabled {
		texts = texts[:1+5+25+125] // Up to three: the other build reads all.
	}
	for _, pattern := range []string{
		`a|ab`, `ab|a`, `a+?`, `a*?b`, `a{2,3}`, `a{2,3}?`, `(?:a{0,2}b){2}`, `(?:a|ab)(?:b|ba)?`, `(?:a|ba|b\n){2,}?`, `.*b`, `(?s).+`, `[^a]a`,
		`a\b`, `\Ba|b\B`, `(?m)^.|.$`, `\b.\b`, `a(?:$|\b.)`, `a\b|\b.a`, `(?:a\b|b)+?\B`,
		`(?:$|a)+`, `(?:\b|a)+b`, `(?:\b|\B|a)*b`, `(?:^|b)+a`, `(?m)(?:^|$|a)+b`, `a(?:\b|$|b)*`, `(?m)(?:$\s|a\b.)+`,
		`(?:(?:(?:$){0,2}?(?:\b|\s)|[a-é])){2,}`, `(?:(?:\b|$)*?(?:a|\B)){2,}`, `(?:\b??(?:[ab]|\b)){3}`,
	} {
		for _, b := range []budget{tables(), {}} {
			cfg := config(redact, "~"+pattern)
			s, err := compile(cfg, b)
			if err != nil {
				t.Fatal(err)
			}
			for _, text := range texts {
				agree(t, s, cfg, text, nil)
			}
		}
	}
}

// TestRandomDetectors: any detectors find in any text what the regexp
// package and a comparison at every character find, however the text is cut,
// whether their tables hold all of their states, some or none.
func TestRandomDetectors(t *testing.T) {
	n := uint64(30_000)
	if raceEnabled {
		n = 3_000
	}
	for seed := range n {
		r := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // G404: reproducible test data.
		cfg := config(redact, randomDetectors(r, 1+r.IntN(3))...)
		b := tables()
		if r.IntN(2) == 0 {
			b = budget{all: r.IntN(1_500), each: r.IntN(1_500), visits: r.IntN(1_000)}
		}
		s, err := compile(cfg, b)
		if err != nil {
			t.Fatalf("%q: %v", detectorsOf(cfg), err)
		}
		for range 3 {
			text := randomText(r, r.IntN(30))
			agree(t, s, cfg, text, cuts(r, text, 1+r.IntN(6)))
		}
	}
}

// TestManyDetectorsInLongTexts: the same holds for more detectors than a
// word has bits, and for texts that take many steps and pieces.
func TestManyDetectorsInLongTexts(t *testing.T) {
	n := uint64(40)
	if raceEnabled {
		n = 4
	}
	for seed := range n {
		r := rand.New(rand.NewPCG(seed, 5)) //nolint:gosec // G404: reproducible test data.
		cfg := config(redact, randomDetectors(r, 1+50*r.IntN(4))...)
		s, err := Compile(cfg)
		if err != nil {
			t.Fatalf("%q: %v", detectorsOf(cfg), err)
		}
		text := prose(r.IntN(3*step)) + randomText(r, r.IntN(2*step)) + prose(r.IntN(3*step))
		agree(t, s, cfg, text, cuts(r, text, 2*step))
	}
}
