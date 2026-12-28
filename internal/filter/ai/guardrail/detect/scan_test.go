// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// looks is a context that counts how often it is looked at, and is canceled
// from the look after the last on.
type looks struct{ n, last int }

func (c *looks) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *looks) Done() <-chan struct{}       { return nil }
func (c *looks) Value(any) any               { return nil }

func (c *looks) Err() error {
	if c.n++; c.n > c.last {
		return context.Canceled
	}
	return nil
}

// TestScanRedacts: under action redact every match of every detector goes,
// and one marker takes the place of those that overlap or touch, whichever
// detectors they are of.
func TestScanRedacts(t *testing.T) {
	for _, tt := range []struct {
		name      string
		detectors []string
		text      string
		want      string
		findings  []Finding
	}{
		{"every match", []string{"~[0-9]+"}, "1 and 22, 333", "█ and █, █", []Finding{{"d0", 0, 0, 1}}},
		{"matches that overlap", []string{"~abcd", "~cdef"}, "xabcdefx", "x█x", []Finding{{"d0", 0, 1, 5}, {"d1", 0, 3, 7}}},
		{"matches that touch", []string{"~ab", "cd"}, "abcd", "█", []Finding{{"d0", 0, 0, 2}, {"d1", 0, 2, 4}}},
		{"one inside another", []string{"b", "~a.*d"}, "xabcdx", "x█x", []Finding{{"d0", 0, 2, 3}, {"d1", 0, 1, 5}}},
		{"one that closes a gap", []string{"~a", "~c", "bc"}, "abc", "█", []Finding{{"d0", 0, 0, 1}, {"d1", 0, 2, 3}, {"d2", 0, 1, 3}}},
		{"a character between two", []string{"~a", "~c"}, "abc", "█b█", []Finding{{"d0", 0, 0, 1}, {"d1", 0, 2, 3}}},
		{"an empty text", []string{"~a"}, "", "", []Finding{}},
		{"findings in the order of config", []string{"zebra", "~ant"}, "ant, zebra", "█, █", []Finding{{"d0", 0, 5, 10}, {"d1", 0, 0, 3}}},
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

// TestScanTexts: each text is one of its own, that no match goes beyond and
// whose start and end the assertions see. A finding says which one it is in,
// and a text without a match comes back itself.
func TestScanTexts(t *testing.T) {
	scan := compiled(t, redact, "~4111 ?1111", "~^end|start$", "nightjar").Scan()
	for i, tt := range []struct{ text, want string }{
		{"card 4111", "card 4111"},
		{"1111 start", "1111 █"},
		{"", ""},
		{"end 41111111", "█ █"},
		{"start end", "start end"},
		{"Nightjar 4111 1111 NIGHTJAR", "█ █ █"},
	} {
		text := []byte(tt.text)
		out, changed, err := scan.Text(t.Context(), text)
		if string(out) != tt.want || changed != (tt.want != tt.text) || err != nil {
			t.Errorf("text %d: Text(%q) = %q, %v, %v, want %q", i, tt.text, out, changed, err, tt.want)
		}
		if string(text) != tt.text {
			t.Errorf("text %d is changed in place", i)
		}
		if len(text) > 0 && !changed && &out[0] != &text[0] {
			t.Errorf("text %d is copied without a match", i)
		}
	}
	want := []Finding{{"d0", 3, 4, 12}, {"d1", 1, 5, 10}, {"d2", 5, 0, 8}}
	if got := scan.Findings(); !slices.Equal(got, want) {
		t.Errorf("Findings() = %+v, want %+v", got, want)
	}
}

// TestScanNamesEveryDetector: under block and flag a scan leaves the texts
// alone and names every detector that finds something, however early another
// one has. Once all have, nothing that is left of the texts is looked at.
func TestScanNamesEveryDetector(t *testing.T) {
	long := strings.Repeat("- item\n", 1<<17)
	for _, action := range []v1alpha1.GuardrailAction{block, flag} {
		s := compiled(t, action, "~card [0-9]+", "nightjar|bluebird", "~none")
		scan := s.Scan()
		for i, text := range []string{"card 41 and card 42", "bluebird, nightjar" + long} {
			if out, changed, err := scan.Text(t.Context(), []byte(text)); string(out) != text || changed || err != nil {
				t.Errorf("%s: text %d: changed %v, %v", action, i, changed, err)
			}
			if scan.Done() {
				t.Errorf("%s: done after text %d with a detector that has found nothing", action, i)
			}
		}
		want := []Finding{{"d0", 0, 0, 7}, {"d1", 1, 0, 8}}
		if got := scan.Findings(); !slices.Equal(got, want) {
			t.Errorf("%s: Findings() = %+v, want %+v", action, got, want)
		}

		scan = compiled(t, action, "~card [0-9]+", "nightjar|bluebird").Scan()
		ctx := &looks{last: 1 << 30}
		for _, text := range []string{"the nightjar", "card 41 " + long, long} {
			if out, changed, err := scan.Text(ctx, []byte(text)); string(out) != text || changed || err != nil {
				t.Errorf("%s: changed %v, %v", action, changed, err)
			}
		}
		if !scan.Done() || ctx.n > 2 {
			t.Errorf("%s: done %v after %d looks at the context, want it done with the start of the second text", action, scan.Done(), ctx.n)
		}
	}
}

// TestScanRedactsToTheEnd: under redact a scan is never done, since a later
// match has to go as well.
func TestScanRedactsToTheEnd(t *testing.T) {
	scan := compiled(t, redact, "~[0-9]").Scan()
	text := "1" + strings.Repeat("a", 5*step) + "2"
	if out, _, err := scan.Text(t.Context(), []byte(text)); string(out) != Marker+text[1:len(text)-1]+Marker || err != nil || scan.Done() {
		t.Errorf("done %v, %v, or a match is left", scan.Done(), err)
	}
}

// TestFindingIsTheWholeMatch: a finding ends where the match does that RE2
// prefers, however much later than the first text that would match, and
// under flag too, where nothing else asks for it.
func TestFindingIsTheWholeMatch(t *testing.T) {
	digits := strings.Repeat("7", 3*step)
	for _, tt := range []struct {
		pattern, text string
		start, end    int
	}{
		{`[0-9]+`, "no. " + digits + ".", 4, 4 + len(digits)},
		{`[0-9]+?`, "no. " + digits + ".", 4, 5},
		{`a(?:.*z)?`, "xa" + strings.Repeat("b", 2*step) + "z a", 1, 2*step + 3},
		{`a(?:.*z)?`, "xa" + strings.Repeat("b", 2*step) + " a", 1, 2},
		{`(?:ab)+?c|a`, "xababab", 1, 2},
		{`(?:ab)+?c|a`, "xabababc", 1, 8},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			_, found := scanned(t, compiled(t, action, "~"+tt.pattern), tt.text)
			if want := []Finding{{Detector: "d0", Start: tt.start, End: tt.end}}; !slices.Equal(found, want) {
				t.Errorf("%s: %s finds %+v, want %+v", action, tt.pattern, found, want)
			}
		}
	}
}

// TestScanEndsWithItsContext: a scan looks at its context before each step
// of a text, and ends with its error, without a part of the text.
func TestScanEndsWithItsContext(t *testing.T) {
	s := compiled(t, redact, "~a", "b")
	text := []byte(strings.Repeat("a c", 100*step))
	for _, last := range []int{0, 1, 7} {
		ctx := &looks{last: last}
		if out, changed, err := s.Scan().Text(ctx, text); out != nil || changed || !errors.Is(err, context.Canceled) || ctx.n != last+1 {
			t.Errorf("canceled after %d looks: Text = %d bytes, %v, %v after %d looks", last, len(out), changed, err, ctx.n)
		}
	}
}

// TestWorkIsLinear: a text of twice the length takes twice the work, also
// for expressions that make a search that goes back take forever, and a scan
// looks at its context after about pauseVisits steps of that work, however
// short the text is that takes them.
func TestWorkIsLinear(t *testing.T) {
	for _, tt := range []struct {
		name      string
		detectors []string
		looks     int // The least that 2 KiB take beside one for each step.
	}{
		{"nested repetitions", []string{`~(?:(?:a+)+)+$`, `~(?:a|aa)+$`, `~(?:a*)*b`}, 0},
		{"optional parts", []string{`~(?:a?){300}a{300}b`}, 20},
		{"a match from each start", []string{`~a.{300}b`, `~a.{300}c`, `~a.{300}d`}, 20},
		{"many ways at once", []string{`~.{0,150}a.{0,150}c`, `~.{0,150}a.{0,150}d`}, 20},
		{"assertions in repetitions", []string{`~(?:\b|\B|a)*(?:$|a){300}b`}, 20},
	} {
		s, err := compile(config(redact, tt.detectors...), budget{})
		if err != nil {
			t.Fatal(err)
		}
		work := func(n int) int {
			ctx := &looks{last: 1 << 30}
			if _, _, err := s.Scan().Text(ctx, []byte(strings.Repeat("a", n))); err != nil {
				t.Fatal(err)
			}
			return ctx.n - (n+step-1)/step
		}
		// The first text has room for every start that a match can have at
		// once.
		one, two := work(step), work(2*step)
		if two < tt.looks || two > 2*one+one/2+2 {
			t.Errorf("%s: %d more looks at the context for %d bytes, and %d for twice as many", tt.name, one, step, two)
		}
	}
}

// TestMarkerIsNoFinding: a match of nothing but markers is no finding of
// any detector, so what has been redacted is not found again for what
// stands there. One that has other text beside them is.
func TestMarkerIsNoFinding(t *testing.T) {
	for _, tt := range []struct {
		detector, text, want string
	}{
		{`~.`, "█", "█"},
		{`~(?s).*`, "███", "███"},
		{`~\W+`, "a█b", "a█b"},
		{`~[^a-z ]{2,}`, "card ██ ok", "card ██ ok"},
		{`~\b\W\b`, "a█b", "a█b"},
		{`~█`, "a██", "a██"},
		{`~\S$`, "a █", "a █"},
		{"█", "a█b", "a█b"},
		{"██|█", "a██b", "a██b"},

		{`~key.{1,9}lock`, "a key█lock", "a █"},
		{`~\W+`, "a█-b", "a█b"},
		{"a█", "a█", "█"},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			s := compiled(t, action, tt.detector)
			out, found := scanned(t, s, tt.text)
			if tt.want == tt.text && len(found) != 0 || tt.want != tt.text && len(found) != 1 {
				t.Errorf("%s: %s in %q finds %+v", action, tt.detector, tt.text, found)
			}
			if action == redact && out != tt.want {
				t.Errorf("%s in %q leaves %q, want %q", tt.detector, tt.text, out, tt.want)
			}
			if _, inStream, _ := streamed(t, s, maxWindow, bytewise(tt.text)...); !slices.Equal(inStream, found) {
				t.Errorf("%s: %s in a stream of %q finds %+v, want %+v", action, tt.detector, tt.text, inStream, found)
			}
		}
	}
}

// TestRedactedTextIsNotFoundAgain: a conversation sends back what has been
// redacted in it, and nothing more goes from it then.
func TestRedactedTextIsNotFoundAgain(t *testing.T) {
	s := compiled(t, redact, typical(10)...)
	text := "Mail jo@example.com or call +49 40 5550 1234 about 4111 1111 1111 1111, and the ACME merger."
	once, found := scanned(t, s, text)
	if want := "Mail █ or call █ about █, and the █."; once != want || len(found) != 4 {
		t.Fatalf("Text(%q) = %q, %+v, want %q", text, once, found, want)
	}
	if twice, found := scanned(t, s, once); twice != once || len(found) != 0 {
		t.Errorf("Text(%q) = %q, %+v, want no finding", once, twice, found)
	}
}
