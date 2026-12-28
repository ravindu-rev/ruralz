// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// testClasses returns the classes that all tests share.
var testClasses = sync.OnceValue(newClasses)

// pattern compiles the split pattern of o200k_base as OpenAI publishes it.
// Package regexp prefers matches as the engine of the encoding does, but
// has an ASCII \s, for which White_Space is written out, and no \s+(?!\S),
// for which the caller looks at the group.
func pattern() *regexp.Regexp {
	const white = `\t\n\v\f\r\x{85}\p{Z}`
	return regexp.MustCompile(strings.NewReplacer(`\s`, white).Replace(`^(?:` +
		`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|` +
		`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|` +
		`\p{N}{1,3}|` +
		` ?[^\s\p{L}\p{N}]+[\r\n/]*|` +
		`[\s]*[\r\n]+|` +
		`([\s]+))`))
}

// matches returns the pieces of text that the pattern p finds one after
// another.
func matches(p *regexp.Regexp, text string) []string {
	var pieces []string
	for text != "" {
		m := p.FindStringSubmatchIndex(text)
		end := m[1]
		if m[2] >= 0 && end < len(text) {
			// \s+(?!\S) gives up the last character before a \S, unless it is
			// the only one.
			if _, size := utf8.DecodeLastRuneInString(text[:end]); size < end {
				end -= size
			}
		}
		pieces = append(pieces, text[:end])
		text = text[end:]
	}
	return pieces
}

// split returns the pieces that a splitter makes of a text that arrives in
// the slices given. A piece too long to be encoded is given by its size.
func split(slices ...string) []string {
	var pieces []string
	s := splitter{classes: testClasses(), piece: func(size int, content []byte) {
		if content == nil {
			pieces = append(pieces, strconv.Itoa(size)+" bytes")
			return
		}
		pieces = append(pieces, string(content))
	}}
	for _, text := range slices {
		s.write([]byte(text))
	}
	s.flush()
	return pieces
}

// TestSplit: the pieces of texts that take every turn of the split pattern.
func TestSplit(t *testing.T) {
	for _, tt := range []struct {
		name string
		text string
		want []string
	}{
		{"nothing", "", nil},
		{"a space joins the word after it", "Hello world", []string{"Hello", " world"}},
		{"so does a tab, a symbol or a no-break space", "a\tb(c\u00a0d", []string{"a", "\tb", "(c", "\u00a0d"}},
		{"a line break joins no word", "a\nb", []string{"a", "\n", "b"}},
		{"only one of several spaces joins it", "a   b", []string{"a", "  ", " b"}},
		{"only one of several symbols does not", "a((b", []string{"a", "((", "b"}},
		{"a word starts over at an upper-case letter after a lower-case one", "getHTTPServer", []string{"get", "HTTPServer"}},
		{"upper-case letters alone are a word", "HTTP 200", []string{"HTTP", " ", "200"}},
		{"caseless letters go with either case", "日本Go語ABC", []string{"日本Go語", "ABC"}},
		{"upper-case letters after the last caseless one are apart", "日ABC", []string{"日", "ABC"}},
		{"a mark is part of a word", "e\u0301a", []string{"e\u0301a"}},
		{"and of symbols", "!!\u0301?a", []string{"!!\u0301?", "a"}},
		{"and starts a word", "\u0301a", []string{"\u0301a"}},
		{"even after one symbol", "!\u0301a", []string{"!\u0301a"}},
		{"endings belong to their word", "it's I'LL we've you're can't I'm he'd", []string{"it's", " I'LL", " we've", " you're", " can't", " I'm", " he'd"}},
		{"with a long s too", "it'ſ", []string{"it'ſ"}},
		{"whatever follows them", "it'start", []string{"it's", "tart"}},
		{"other letters after an apostrophe are a word", "o'clock rock'n'roll l'été", []string{"o", "'clock", " rock", "'n", "'roll", " l", "'été"}},
		{"also when they start like an ending", "a'rx a'vx a'lx a'r", []string{"a", "'rx", " a", "'vx", " a", "'lx", " a", "'r"}},
		{"an apostrophe that ends a text is a symbol", "dogs'", []string{"dogs", "'"}},
		{"two apostrophes are symbols", "a''s", []string{"a", "''", "s"}},
		{"an ending needs a word before it", "1's", []string{"1", "'s"}},
		{"and no upper-case letter between", "日A's", []string{"日", "A's"}},
		{"digits go three at a time", "1234567", []string{"123", "456", "7"}},
		{"of any script, without a space", " १२३४५", []string{" ", "१२३", "४५"}},
		{"a space joins symbols", "a != b", []string{"a", " !=", " b"}},
		{"another blank does not", "a\t!=", []string{"a", "\t", "!="}},
		{"symbols take the line breaks after them", "a;\r\n\nb", []string{"a", ";\r\n\n", "b"}},
		{"and the slashes after those", "*/\n//\n\na", []string{"*/\n//\n\n", "a"}},
		{"but no other symbol", "}\n}", []string{"}\n", "}"}},
		{"nor a mark", "}\n\u0301", []string{"}\n", "\u0301"}},
		{"whitespace through the last line break is one piece", "a \n\t\n  b", []string{"a", " \n\t\n", " ", " b"}},
		{"and the rest of it at the end of a text another", "\n \t ", []string{"\n", " \t "}},
		{"whitespace before a digit gives up one character", "a   1", []string{"a", "  ", " ", "1"}},
		{"spaces at the end of a text stay together", "a   ", []string{"a", "   "}},
		{"an emoji is a symbol", "ok 👍🏽!", []string{"ok", " 👍🏽!"}},
		{"letters above the basic plane are letters", "a𝐀𠀀b 𞤀𞤢", []string{"a", "𝐀𠀀b", " 𞤀𞤢"}},
		{"bytes that are not UTF-8 are symbols", "a\xff\xfe\xe6\x97b", []string{"a", "\xff\xfe\xe6\x97", "b"}},
		{"a piece of 1 KiB is encoded", strings.Repeat("a", 1024) + "!", []string{strings.Repeat("a", 1024), "!"}},
		{"a longer one only measured", strings.Repeat("a", 1025) + "!", []string{"1025 bytes", "!"}},
		{"with its ending", strings.Repeat("a", 1023) + "'s!", []string{"1025 bytes", "!"}},
		{"both portions of a word may be long", strings.Repeat("日", 342) + strings.Repeat("A", 1025) + "'s", []string{"1026 bytes", "1027 bytes"}},
		{"or only the first", strings.Repeat("日", 342) + strings.Repeat("A", 1024), []string{"1026 bytes", strings.Repeat("A", 1024)}},
		{"or only the second", strings.Repeat("日", 341) + strings.Repeat("A", 1025), []string{strings.Repeat("日", 341), "1025 bytes"}},
		{"which a lower-case letter makes one", strings.Repeat("日", 341) + strings.Repeat("A", 1025) + "a", []string{"2049 bytes"}},
		{"both portions of a blank may be long", strings.Repeat("\n", 1025) + strings.Repeat(" ", 1026) + "a", []string{"1025 bytes", "1025 bytes", " a"}},
		{"and the character before a word is not among them", strings.Repeat(" ", 1025) + "a", []string{strings.Repeat(" ", 1024), " a"}},
		{"whatever its size", strings.Repeat(" ", 1022) + "\u3000\u3000a", []string{"1025 bytes", "\u3000a"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := split(tt.text); !slices.Equal(got, tt.want) {
				t.Errorf("pieces of %.40q = %.60q, want %.60q", tt.text, got, tt.want)
			}
		})
	}
}

// alphabet returns characters that take every turn of the split pattern.
func alphabet() []string {
	return []string{
		"\n", "\r", " ", "\t", "\u3000", "A", "a", "日", "ʰ", "\u0301", "ǅ", "1", "Ⅷ", "!", "/", "'", "s", "ſ", "R", "e", "l", "\xff", "😀",
	}
}

// TestSplitterMatchesPattern: a text of up to three characters, any, and
// longer random ones, split as the pattern of the encoding splits them.
func TestSplitterMatchesPattern(t *testing.T) {
	p := pattern()
	check := func(text string) {
		if got, want := split(text), matches(p, text); !slices.Equal(got, want) {
			t.Errorf("pieces of %q = %q, want %q", text, got, want)
		}
	}
	chars := alphabet()
	for _, a := range chars {
		check(a)
		for _, b := range chars {
			check(a + b)
			for _, c := range chars {
				check(a + b + c)
			}
		}
	}
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: reproducible test data
	for range 20_000 {
		var text strings.Builder
		for range 4 + r.IntN(12) {
			text.WriteString(chars[r.IntN(len(chars))])
		}
		check(text.String())
	}
}

// FuzzSplitter: any text splits as the pattern splits it, however it is
// sliced.
func FuzzSplitter(f *testing.F) {
	for _, text := range []string{
		"The quick brown fox can't jump over 1234567 lazy dogs' backs!\r\n\r\n\tif (x != nil) {\n\t\treturn\n\t}\n",
		"日本語のテキスト、ABC and HTTPServer's   1.5e-3 \n \n  ",
		"e\u0301 \u0301 !\u0301?? 👍🏽 𞤀𞤢 \xff\xe6\x97",
		strings.Repeat("日", 341) + strings.Repeat("A", 1025) + "'ll" + strings.Repeat(" ", 1030) + "\n\n x",
	} {
		f.Add(text, uint64(3))
	}
	p := pattern()
	f.Fuzz(func(t *testing.T, text string, seed uint64) {
		if len(text) > 1<<14 {
			t.Skip()
		}
		want := matches(p, text)
		for i, piece := range want {
			if len(piece) > maxPiece {
				want[i] = strconv.Itoa(len(piece)) + " bytes"
			}
		}
		if got := split(text); !slices.Equal(got, want) {
			t.Fatalf("pieces of %q = %q, want %q", text, got, want)
		}
		if got := split(sliced(text, seed)...); !slices.Equal(got, want) {
			t.Errorf("pieces of %q = %q, want %q", sliced(text, seed), got, want)
		}
	})
}

// sliced cuts text into slices whose lengths, some of them zero, seed
// decides.
func sliced(text string, seed uint64) []string {
	r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // G404: reproducible test data
	most := []int{1, 2, 4, 40, 4_000}[r.IntN(5)]
	var all []string
	for text != "" {
		n := min(r.IntN(most+1), len(text))
		all = append(all, text[:n])
		text = text[n:]
	}
	return all
}

// TestSplitterHoldsLittle: however long the open piece gets, the splitter
// holds no more of it than two portions of a piece.
func TestSplitterHoldsLittle(t *testing.T) {
	for name, text := range map[string]string{
		"a word":                     "a",
		"upper-case letters":         "A",
		"caseless letters":           "日",
		"caseless, then upper-case":  "日" + strings.Repeat("A", 1_000),
		"symbols":                    "!",
		"spaces":                     " ",
		"line breaks":                "\n",
		"line breaks between spaces": "\n" + strings.Repeat(" ", 1_000),
	} {
		s := splitter{classes: testClasses(), piece: func(int, []byte) {}}
		for range 1 << 20 / len(text) {
			s.write([]byte(text))
			if len(s.held) > 2*keep || cap(s.held) > 4*keep {
				t.Fatalf("%s: holds %d of %d bytes", name, len(s.held), s.head+s.tail)
			}
		}
	}
}
