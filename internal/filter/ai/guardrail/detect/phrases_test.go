// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/check"
)

// TestPhraseFolding: a phrase and a text compare after the simple case
// folding of Unicode, one character for one. The position of what is found
// is that in the text as it was given, however long its characters are.
func TestPhraseFolding(t *testing.T) {
	for _, tt := range []struct {
		name, phrase, text, want string
		start, end               int
	}{
		{"case", "Project NightJar", "the pROJECT nIGHTjAR team", "the █ team", 4, 20},
		{"case beyond ASCII", "éCOLE Жук", "École жУК", "█", 0, 13},
		{"k and the Kelvin sign", "k2", "a \u212a2 K2", "a █ █", 2, 6},
		{"the Kelvin sign and k", "x\u212ay", "a xky", "a █", 2, 5},
		{"both beside each other", "kk", "a\u212aKb", "a█b", 1, 5},
		{"s and the long s", "less", "le\u017fs", "█", 0, 5},
		{"every sigma", "ΣΑΣ", "σας", "█", 0, 6},
		{"ß and its capital letter", "Straße", "STRAẞE", "█", 0, 8},
		{"the Angstrom sign", "Ångström", "\u212bNGSTRÖM", "█", 0, 11},
		{"titlecase", "\u01c4", "\u01c5", "█", 0, 2},
		{"every theta", "θ", "\u03f4", "█", 0, 2},
		{"a letter whose capital one is shorter", "\u2c65", "\u023a", "█", 0, 2},
		{"Cherokee", "\u13a0", "\uab70", "█", 0, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config(redact, tt.phrase)
			s, err := Compile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			want := []Finding{{Detector: "d0", Start: tt.start, End: tt.end}}
			if got, found := scanned(t, s, tt.text); got != tt.want || !slices.Equal(found, want) {
				t.Errorf("Text(%q) = %q, %+v, want %q, %+v", tt.text, got, found, tt.want, want)
			}
			agree(t, s, cfg, tt.text, nil)
		})
	}
}

// TestPhraseDoesNotFold: what only full case folding would compare as equal,
// and what looks the same or means it, stays apart.
func TestPhraseDoesNotFold(t *testing.T) {
	for _, tt := range []struct{ name, phrase, text string }{
		{"ß in ss", "straße", "STRASSE"},
		{"ss in ß", "strasse", "straße"},
		{"a ligature in its letters", "ﬁnance", "finance"},
		{"İ in i", "İstanbul", "istanbul"},
		{"İ in i and a dot above", "i\u0307", "İ"},
		{"ı in i", "ısı", "ISI isi"},
		{"a composed accent in one of its own", "é", "e\u0301"},
		{"a word in one with a zero-width character", "secret", "sec\u200bret"},
		{"a letter in one of another script", "paypal", "p\u0430yp\u0430l"},
		{"a letter in a full-width one", "abc", "ａｂｃ"},
		{"a space in a line break", "a b", "a\nb"},
	} {
		cfg := config(redact, tt.phrase)
		s, err := Compile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got, found := scanned(t, s, tt.text); got != tt.text || len(found) != 0 {
			t.Errorf("%s: Text(%q) = %q, %+v, want no finding", tt.name, tt.text, got, found)
		}
		agree(t, s, cfg, tt.text, nil)
	}
}

// TestPhrases: a denyList finds each place where the text holds one of its
// phrases, whatever is around it and whatever else is found there.
func TestPhrases(t *testing.T) {
	for _, tt := range []struct {
		name      string
		detectors []string
		text      string
		want      string
		findings  []Finding
	}{
		{"inside a longer word", []string{"art"}, "a party", "a p█y", []Finding{{"d0", 0, 3, 6}}},
		{"a phrase of one character", []string{"x"}, "axxbxc", "a█b█c", []Finding{{"d0", 0, 1, 2}}},
		{"a phrase of one long character", []string{"世"}, "a世b", "a█b", []Finding{{"d0", 0, 1, 4}}},
		{"places that overlap", []string{"aba"}, "xababay", "x█y", []Finding{{"d0", 0, 1, 4}}},
		{"phrases that contain each other", []string{"he|hers|she|ushers"}, "xushersx", "x█x", []Finding{{"d0", 0, 2, 5}}},
		{"phrases of several detectors", []string{"hers", "he", "she|zebra"}, "ushers", "u█", []Finding{{"d0", 0, 2, 6}, {"d1", 0, 2, 4}, {"d2", 0, 1, 4}}},
		{"one phrase of two detectors", []string{"secret", "SECRET"}, "a Secret", "a █", []Finding{{"d0", 0, 2, 8}, {"d1", 0, 2, 8}}},
		{"twice in one detector", []string{"secret|SECRET"}, "a Secret", "a █", []Finding{{"d0", 0, 2, 8}}},
		{"the end of a longer one that is not there", []string{"abcde", "bc"}, "abcd", "a█d", []Finding{{"d1", 0, 1, 3}}},
		{"the start of a longer one", []string{"ab", "abc"}, "abd", "█d", []Finding{{"d0", 0, 0, 2}}},
		{"an invalid byte reads as U+FFFD", []string{"a\ufffdb"}, "a\xffb", "█", []Finding{{"d0", 0, 0, 3}}},
		{"no phrase", []string{"abc"}, "ab c", "ab c", []Finding{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config(redact, tt.detectors...)
			s, err := Compile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got, found := scanned(t, s, tt.text); got != tt.want || !slices.Equal(found, tt.findings) {
				t.Errorf("Text(%q) = %q, %+v, want %q, %+v", tt.text, got, found, tt.want, tt.findings)
			}
			agree(t, s, cfg, tt.text, nil)
		})
	}
}

// TestThousandsOfPhrases: one pass finds each of thousands of phrases, those
// beyond the rows of the automaton too, and no word that only starts like
// one.
func TestThousandsOfPhrases(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 1)) //nolint:gosec // G404: reproducible test data.
	phrases := make([]string, 60_000)
	for i := range phrases {
		phrases[i] = fmt.Sprintf("%08x-%d", r.Uint32(), i)
	}
	s := compiled(t, redact, strings.Join(phrases, "|"))
	if a := s.phrases; int(a.rowed) == len(a.symbol) {
		t.Fatalf("every one of %d nodes has a row: the test needs more phrases", len(a.symbol))
	}
	var text, want strings.Builder
	for i := 0; i < len(phrases); i += 7 {
		word, _, _ := strings.Cut(phrases[i], "-")
		fmt.Fprintf(&text, "%s- %s, ", word, strings.ToUpper(phrases[i]))
		fmt.Fprintf(&want, "%s- %s, ", word, Marker)
	}
	if got, _ := scanned(t, s, text.String()); got != want.String() {
		t.Error("not every phrase is found, or more than the phrases")
	}
}

// TestNestedPhrases: phrases that all end where the text is each name their
// detector once, and a text that ends in every one of them at every
// character takes no more work for that.
func TestNestedPhrases(t *testing.T) {
	const n = 300
	detectors := make([]string, n)
	for i := range detectors {
		detectors[i] = strings.Repeat("a", n-i)
	}
	s := compiled(t, flag, detectors...)
	_, found := scanned(t, s, strings.Repeat("a", n))
	if len(found) != n {
		t.Fatalf("%d detectors found something, want %d", len(found), n)
	}
	for i, f := range found {
		if want := (Finding{Detector: fmt.Sprint("d", i), End: n - i}); f != want {
			t.Errorf("found %+v, want %+v", f, want)
		}
	}
}

// TestLongestPhrase: a phrase of as many bytes as the offline check lets
// through, whose characters fold to the longest ones, is found whole in a
// stream.
func TestLongestPhrase(t *testing.T) {
	s := compiled(t, redact, strings.Repeat("k", check.MaxPhraseBytes))
	text := strings.Repeat("\u212a", check.MaxPhraseBytes)
	if got, _, err := streamed(t, s, maxWindow, "a", text[:1_000], text[1_000:], "b"); got != "a█b" || err != nil {
		t.Errorf("stream = %q, %v, want %q", got, err, "a█b")
	}
}
