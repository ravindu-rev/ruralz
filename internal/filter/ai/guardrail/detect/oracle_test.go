// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"cmp"
	"context"
	"iter"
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

// marked appends text to dst, with a marker in the place of each of the ranges.
// barred says that the text before ends with one, which stands for a range at the
// start too, and what it returns the same of this text.
func marked(dst, text []byte, ranges iter.Seq[Range], barred bool) ([]byte, bool) {
	if len(text) == 0 {
		return dst, barred
	}
	at := 0
	for r := range ranges {
		dst = append(dst, text[at:r.From]...)
		if r.From > 0 || !barred {
			dst = append(dst, Marker...)
		}
		at = r.To
	}
	return append(dst, text[at:]...), at == len(text)
}

// text takes c through the next text and returns that as it may go on.
func (c *Scan) text(ctx context.Context, text []byte) (out []byte, err error) {
	if err := c.Text(ctx, text); err != nil {
		return nil, err
	}
	out, _ = marked(nil, text, c.Ranges(), false)
	return out, nil
}

// scanned takes a scan of s through text and returns what is left of it.
func scanned(t *testing.T, s *Set, text string) (string, []Finding) {
	t.Helper()
	scan := s.Scan()
	out, err := scan.text(t.Context(), []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if found := scan.Findings(); len(found) != scan.Found() {
		t.Errorf("Found() = %d, Findings() = %+v", scan.Found(), found)
	}
	return string(out), scan.Findings()
}

// reader is a Stream with the text that it lets wait, as its caller holds it.
type reader struct {
	*Stream
	held []byte
	// barred is set while what has gone on ends with a marker, and fresh at the
	// start of a run.
	barred, fresh bool
	// keep, when not nil, says how much of what may go on does.
	keep func(text []byte) int
}

// reader returns a reader of a new stream.
func (s *Set) reader() *reader { return &reader{Stream: s.Stream()} }

// write gives the next piece of the run to the stream and appends to dst what
// goes on.
func (r *reader) write(ctx context.Context, dst, piece []byte) ([]byte, error) {
	r.held = append(r.held, piece...)
	return r.goOn(ctx, dst, false)
}

// end ends the run and appends to dst what is left of it.
func (r *reader) end(ctx context.Context, dst []byte) ([]byte, error) { return r.goOn(ctx, dst, true) }

func (r *reader) goOn(ctx context.Context, dst []byte, last bool) ([]byte, error) {
	n, err := r.Read(ctx, r.held, last)
	if r.keep != nil && err == nil && !last {
		n = r.keep(r.held[:n])
		r.Keep(n)
	}
	dst, r.barred = marked(dst, r.held[:n], r.Ranges(), r.barred && !r.fresh)
	r.fresh = last
	r.held = append(r.held[:0], r.held[n:]...)
	return dst, err
}

// streamed takes a stream of s through pieces and returns what it lets go
// on, with its findings and its error.
func streamed(t *testing.T, s *Set, window int, pieces ...string) (string, []Finding, error) {
	t.Helper()
	stream := s.reader()
	stream.window = window
	var out []byte
	var err error
	for _, piece := range pieces {
		if out, err = stream.write(t.Context(), out, []byte(piece)); err != nil {
			return string(out), stream.Findings(), err
		}
		if held := len(stream.held); held > min(window, s.Window())+utf8.UTFMax-1 {
			t.Fatalf("holds %d bytes with a window of %d, and Window() = %d", held, window, s.Window())
		}
	}
	out, err = stream.end(t.Context(), out)
	if found := stream.Findings(); len(found) != stream.Found() {
		t.Errorf("Found() = %d, Findings() = %+v", stream.Found(), found)
	}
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
