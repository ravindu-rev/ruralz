// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"cmp"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	block  = v1alpha1.GuardrailActionBlock
	redact = v1alpha1.GuardrailActionRedact
	flag   = v1alpha1.GuardrailActionFlag
)

// config returns the config with action and the detectors d0, d1 and so on:
// "~x" stands for the pattern x, and anything else for a denyList of the
// phrases between "|".
func config(action v1alpha1.GuardrailAction, detectors ...string) *v1alpha1.AIGuardrailConfig {
	cfg := &v1alpha1.AIGuardrailConfig{Action: &action}
	for i, text := range detectors {
		d := v1alpha1.GuardrailDetector{Name: "d" + strconv.Itoa(i)}
		if pattern, ok := strings.CutPrefix(text, "~"); ok {
			d.Pattern = pattern
		} else {
			d.DenyList = strings.Split(text, "|")
		}
		cfg.Detectors = append(cfg.Detectors, d)
	}
	return cfg
}

// compiled returns the Set of config.
func compiled(t testing.TB, action v1alpha1.GuardrailAction, detectors ...string) *Set {
	t.Helper()
	s, err := Compile(config(action, detectors...))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// matches returns every match in text by detector, each in the order in
// which they end: what a Set has to find. Patterns are matched by the regexp
// package, and phrases compared at every character.
func matches(cfg *v1alpha1.AIGuardrailConfig, text string) [][]Finding {
	all := make([][]Finding, len(cfg.Detectors))
	for i, d := range cfg.Detectors {
		add := func(start, end int) {
			if strings.Trim(text[start:end], Marker) != "" {
				all[i] = append(all[i], Finding{Detector: d.Name, Start: start, End: end})
			}
		}
		if d.Pattern != "" {
			for _, m := range regexp.MustCompile(d.Pattern).FindAllStringIndex(text, -1) {
				add(m[0], m[1])
			}
			continue
		}
		for start := range text {
			for _, phrase := range d.DenyList {
				if n := phraseLen(text[start:], phrase); n > 0 {
					add(start, start+n)
				}
			}
		}
		slices.SortFunc(all[i], func(a, b Finding) int {
			return cmp.Or(cmp.Compare(a.End, b.End), cmp.Compare(a.Start, b.Start))
		})
	}
	return all
}

// phraseLen returns how many bytes of the start of text are phrase after
// case folding, 0 for none.
func phraseLen(text, phrase string) int {
	n := 0
	for _, p := range phrase {
		c, width := utf8.DecodeRuneInString(text[n:])
		if width == 0 || !strings.EqualFold(string(p), string(c)) {
			return 0
		}
		n += width
	}
	return n
}

// first returns the first match of each detector.
func first(all [][]Finding) []Finding {
	out := []Finding{}
	for _, found := range all {
		if len(found) > 0 {
			out = append(out, found[0])
		}
	}
	return out
}

// redacted returns text with the matches replaced, those that overlap or
// touch by one marker.
func redacted(text string, all [][]Finding) string {
	covered := make([]bool, len(text))
	for _, found := range all {
		for _, f := range found {
			for i := f.Start; i < f.End; i++ {
				covered[i] = true
			}
		}
	}
	var out strings.Builder
	for i := range covered {
		switch {
		case !covered[i]:
			out.WriteByte(text[i])
		case i == 0 || !covered[i-1]:
			out.WriteString(Marker)
		}
	}
	return out.String()
}

// scanned takes a scan of s through text and returns what is left of it.
func scanned(t *testing.T, s *Set, text string) (string, []Finding) {
	t.Helper()
	scan := s.Scan()
	out, changed, err := scan.Text(t.Context(), []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if changed != (string(out) != text) {
		t.Errorf("Text(%q) = %q, changed %v", text, out, changed)
	}
	return string(out), scan.Findings()
}

// streamed takes a stream of s through pieces and returns what it lets go
// on, with its findings and its error.
func streamed(t *testing.T, s *Set, window int, pieces ...string) (string, []Finding, error) {
	t.Helper()
	stream := s.Stream()
	stream.window = window
	var out []byte
	var err error
	for _, piece := range pieces {
		if out, err = stream.Write(t.Context(), out, []byte(piece)); err != nil {
			return string(out), stream.Findings(), err
		}
		if held := len(stream.buf) - stream.head; held > min(window, s.Window())+utf8.UTFMax-1 {
			t.Fatalf("holds %d bytes with a window of %d, and Window() = %d", held, window, s.Window())
		}
	}
	out, err = stream.End(out)
	return string(out), stream.Findings(), err
}

// bytewise cuts text into its bytes.
func bytewise(text string) []string {
	pieces := make([]string, len(text))
	for i := range pieces {
		pieces[i] = text[i : i+1]
	}
	return pieces
}

// cuts cuts text into random pieces of up to n bytes, some of them empty.
func cuts(r *rand.Rand, text string, n int) []string {
	var pieces []string
	for text != "" {
		k := min(r.IntN(n+1), len(text))
		pieces = append(pieces, text[:k])
		text = text[k:]
	}
	return pieces
}

// pick returns one of the strings.
func pick(r *rand.Rand, of ...string) string { return of[r.IntN(len(of))] }

// expression returns a random RE2 expression. It is over few characters, so
// that its parts meet in a text of randomText.
func expression(r *rand.Rand, depth int) string {
	if depth == 0 || r.IntN(4) == 0 {
		return pick(r, "a", "b", "ab", "k", "s", "é", "1", " ", "\n", ".", "[ab]", "[^a]", `\w`, `\W`, `\d`, `\s`, `\b`, `\B`, "^", "$",
			"(?m)^", "(?m)$", `\z`, `\A`, "(?s).", "(?i)k", "(?i)[r-t]", `\pL`, "[a-é]", "", `\x{2588}`, `\x{FFFD}`, "aa", "ba")
	}
	x := func() string { return expression(r, depth-1) }
	switch r.IntN(10) {
	case 0, 1, 2, 3:
		return x() + x()
	case 4, 5:
		return "(?:" + x() + "|" + x() + ")"
	case 6:
		return "(" + x() + ")" + pick(r, "*", "+", "?", "*?", "+?", "??")
	case 7:
		return "(?:" + x() + ")" + pick(r, "{2}", "{1,3}", "{0,2}?", "{2,}", "{3,4}", "{1,}?")
	case 8:
		return "(?" + pick(r, "i", "m", "s", "U", "im", "sU") + ":" + x() + ")"
	default:
		return x() + x() + x()
	}
}

// randomText returns n random characters, some of them invalid bytes, others
// of several bytes or the same after case folding.
func randomText(r *rand.Rand, n int) string {
	var text strings.Builder
	for range n {
		text.WriteString(pick(r, "a", "a", "b", "b", "A", "k", "K", "\u212a", "s", "\u017f", "é", "É", "1", "2", "_", " ", "\n", "-",
			"\xff", "\xe2\x96", "\xc3", "世", Marker, "😀"))
	}
	return text.String()
}

// randomDetectors returns n random detectors.
func randomDetectors(r *rand.Rand, n int) []string {
	detectors := make([]string, n)
	for i := range detectors {
		if r.IntN(3) == 0 {
			phrases := make([]string, 1+r.IntN(4))
			for k := range phrases {
				phrases[k] = randomText(r, 1+r.IntN(4))
			}
			detectors[i] = strings.Join(phrases, "|")
		} else {
			detectors[i] = "~" + cmp.Or(expression(r, 1+r.IntN(3)), "a")
		}
	}
	return detectors
}
