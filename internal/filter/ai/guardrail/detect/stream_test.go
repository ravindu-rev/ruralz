// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// write writes piece to s and returns what goes on.
func write(t *testing.T, s *Stream, piece string) (string, error) {
	t.Helper()
	out, err := s.Write(t.Context(), nil, []byte(piece))
	return string(out), err
}

// end ends the run of s and returns what goes on.
func end(t *testing.T, s *Stream) (string, error) {
	t.Helper()
	out, err := s.End(nil)
	return string(out), err
}

const card = `~\b(?:[0-9][ -]?){13,16}\b`

// TestStreamRedacts: under redact each piece lets go on what can no longer
// become part of a match, and a marker as soon as a match is certain. The
// rest waits.
func TestStreamRedacts(t *testing.T) {
	for _, tt := range []struct {
		name      string
		detectors []string
		in, out   []string // The last of out is what the end lets go on.
	}{
		{
			"a text that starts no match",
			[]string{card, "nightjar"},
			[]string{"He", "llo ", "", "world"},
			[]string{"He", "llo ", "", "world", ""},
		},
		{
			"a card number over three pieces",
			[]string{card},
			[]string{"My card is 4111 11", "11 1111 1", "111", ", ok?"},
			[]string{"My card is ", "", "", "█, ok?", ""},
		},
		{
			"a number that gets too long for one",
			[]string{card},
			[]string{"411111111111", "1111", "9", " x"},
			[]string{"", "", "41111111111111119", " x", ""},
		},
		{
			"a number that the end completes",
			[]string{card},
			[]string{"4111 1111 ", "1111 1111"},
			[]string{"", "", "█"},
		},
		{
			"a phrase split inside a character",
			[]string{"café crème"},
			[]string{"a caf\xc3", "\xa9 cr\xc3\xa8", "me!"},
			[]string{"a ", "", "█!", ""},
		},
		{
			"a phrase that goes on as another text",
			[]string{"café crème"},
			[]string{"a caf\xc3", "\xa8 cr", "ème"},
			[]string{"a ", "cafè cr", "ème", ""},
		},
		{
			"the first bytes of a character",
			[]string{"nightjar"},
			[]string{"a\xf0", "\x9f\x98", "\x80b"},
			[]string{"a", "", "😀b", ""},
		},
		{
			"the first bytes of a character that never comes",
			[]string{"nightjar"},
			[]string{"a\xf0\x9f", "b\xf0", ""},
			[]string{"a", "\xf0\x9fb", "", "\xf0"},
		},
		{
			"a match that is certain and may go on",
			[]string{`~[0-9]{3,}`},
			[]string{"no 12", "3", "4", "56 or", " 7"},
			[]string{"no ", "█", "", " or", " ", "7"},
		},
		{
			"a match that touches one",
			[]string{"~[0-9]{3}", "abc"},
			[]string{"x123", "ab", "cab"},
			[]string{"x█", "", "", "ab"},
		},
		{
			"overlapping matches of two detectors",
			[]string{"alpha beta", "beta gamma"},
			[]string{"alpha b", "eta", " gam", "ma beta"},
			[]string{"", "█", "", " ", "beta"},
		},
		{
			"a phrase whose end starts it again",
			[]string{"abab"},
			[]string{"aba", "c aba", "bab", "a"},
			[]string{"", "abac ", "█", "", "a"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := compiled(t, redact, tt.detectors...).Stream()
			for i, piece := range tt.in {
				if out, err := write(t, s, piece); out != tt.out[i] || err != nil {
					t.Errorf("piece %d: Write(%q) = %q, %v, want %q", i, piece, out, err, tt.out[i])
				}
			}
			if out, err := end(t, s); out != tt.out[len(tt.in)] || err != nil {
				t.Errorf("End() = %q, %v, want %q", out, err, tt.out[len(tt.in)])
			}
		})
	}
}

// TestStreamAssertions: the edge of a piece is no edge of the text: only
// what comes next, or the end of the run, settles an assertion there.
func TestStreamAssertions(t *testing.T) {
	for _, tt := range []struct {
		name, pattern string
		in, out       []string
	}{
		{"^ at the start of a piece", `^a`, []string{"a", "a", "\na"}, []string{"█", "a", "\na", ""}},
		{"$ at the end of a piece", `a$`, []string{"a", "a"}, []string{"", "a", "█"}},
		{`\z at the end of a piece`, `a\z`, []string{"a", ""}, []string{"", "", "█"}},
		{"(?m)^ after a line break in the piece before", `(?m)^a`, []string{"ba\n", "aa"}, []string{"ba\n", "█a", ""}},
		{"(?m)$ before a line break in the next piece", `(?m)a$`, []string{"a", "\nab"}, []string{"", "█\nab", ""}},
		{"(?s). over a line break between pieces", `(?s)a.b`, []string{"a", "\n", "b"}, []string{"", "", "█", ""}},
		{`\b before a word that goes on`, `\bcat\b`, []string{"cat", "s cat", " con", "cat"}, []string{"", "cats ", "█ con", "cat", ""}},
		{`\b at the end of the run`, `\bcat\b`, []string{"a ", "ca", "t"}, []string{"a ", "", "", "█"}},
		{`\B at the end of a piece`, `cat\B`, []string{"cat", "s cat"}, []string{"", "█s ", "cat"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := compiled(t, redact, "~"+tt.pattern).Stream()
			for i, piece := range tt.in {
				if out, err := write(t, s, piece); out != tt.out[i] || err != nil {
					t.Errorf("piece %d: Write(%q) = %q, %v, want %q", i, piece, out, err, tt.out[i])
				}
			}
			if out, err := end(t, s); out != tt.out[len(tt.in)] || err != nil {
				t.Errorf("End() = %q, %v, want %q", out, err, tt.out[len(tt.in)])
			}
		})
	}
}

// TestStreamWindow: a match as long as the window goes as a whole, wherever
// the pieces end. Of a longer one, the text that the window has no room for
// has gone on by the time the match is certain, and the rest of it goes.
func TestStreamWindow(t *testing.T) {
	// The match is certain only with the character after it, so all of it
	// has to be held.
	s := compiled(t, redact, `~<\w+\b`)
	if s.Window() != maxWindow {
		t.Fatalf("Window() = %d, want %d", s.Window(), maxWindow)
	}
	for _, before := range []string{"", "ab ", strings.Repeat("ab ", 500)} {
		for _, length := range []int{2, maxWindow - 1, maxWindow, maxWindow + 1, maxWindow + 2, 3 * maxWindow} {
			match := "<" + strings.Repeat("x", length-1)
			want := before + match[:max(0, length-maxWindow)] + Marker + ". cd"
			for _, n := range []int{1, 7, 1_000, maxWindow, 1 << 20} {
				var pieces []string
				for text := before + match + ". cd"; text != ""; {
					k := min(n, len(text))
					pieces, text = append(pieces, text[:k]), text[k:]
				}
				if got, found, err := streamed(t, s, maxWindow, pieces...); got != want || len(found) != 1 || err != nil {
					t.Errorf("a match of %d bytes after %d, in pieces of %d: %d bytes go on, %+v, %v, want %d", length, len(before), n, len(got), found, err, len(want))
				}
			}
		}
	}
}

// TestStreamWindowHoldsWholeCharacters: the text that leaves the window
// before a match is certain ends at a whole character.
func TestStreamWindowHoldsWholeCharacters(t *testing.T) {
	s := compiled(t, redact, `~<世+>`)
	long := strings.Repeat("世", maxWindow/3+10)
	stream, out := s.Stream(), ""
	for _, piece := range bytewise("a<" + long) {
		next, err := write(t, stream, piece)
		if err != nil || !utf8.ValidString(next) {
			t.Fatalf("Write = %q, %v", next, err)
		}
		out += next
	}
	if held := 2 + len(long) - len(out); held > maxWindow || held <= maxWindow-3 {
		t.Errorf("%d bytes are held", held)
	}
	last, err := write(t, stream, ">b")
	if last != Marker+"b" || err != nil {
		t.Errorf("the end of the match lets %q go on, %v", last, err)
	}
}

// TestStreamFindsBeyondTheWindow: a match of any length ends a stream under
// block, and is a finding of its whole length under flag.
func TestStreamFindsBeyondTheWindow(t *testing.T) {
	text := "a <" + strings.Repeat("x", 5*maxWindow) + "> b"
	want := []Finding{{Detector: "d0", Start: 2, End: len(text) - 2}}
	got, found, err := streamed(t, compiled(t, block, `~<x+>`), maxWindow, cuts(rand.New(rand.NewPCG(1, 1)), text, 700)...) //nolint:gosec // G404: reproducible test data.
	if !errors.Is(err, ErrBlocked) || !slices.Equal(found, want) || got != text[:len(text)-2-maxWindow-1] {
		t.Errorf("block: %d bytes go on, %+v, %v", len(got), found, err)
	}
	if got, found, err := streamed(t, compiled(t, flag, `~<x+>`), maxWindow, bytewise(text)...); got != text || !slices.Equal(found, want) || err != nil {
		t.Errorf("flag: %d bytes go on, %+v, %v", len(got), found, err)
	}
}

// TestStreamBlocks: under block a stream ends at the character that makes a
// match certain. No text of the match has gone on by then, nor any that a
// match may still have become part of, and nothing goes on afterwards.
func TestStreamBlocks(t *testing.T) {
	for _, tt := range []struct {
		name      string
		detectors []string
		in, out   []string // The last of out comes with the error.
		findings  []Finding
	}{
		{"in one piece", []string{"nightjar"}, []string{"say nightjar now"}, []string{"say "}, []Finding{{"d0", 0, 4, 12}}},
		{"over three", []string{"nightjar"}, []string{"say night", "", "jar now"}, []string{"say ", "", ""}, []Finding{{"d0", 0, 4, 12}}},
		{"certain at its first character", []string{`~[0-9]+`}, []string{"no ", "123"}, []string{"no ", ""}, []Finding{{"d0", 0, 3, 4}}},
		{"certain after its last one", []string{`~\b[0-9]{3}\b`}, []string{"no 123", "4 567", ","}, []string{"no ", "1234 ", ""}, []Finding{{"d0", 0, 8, 11}}},
		{"certain at the end", []string{`~\b[0-9]{3}\b`}, []string{"no 123"}, []string{"no ", ""}, []Finding{{"d0", 0, 3, 6}}},
		{"in what may be a longer one", []string{`~key [0-9]+ end`, "~[0-9]{3}"}, []string{"a key 12", "34 end"}, []string{"a ", ""}, []Finding{{"d1", 0, 6, 9}}},
		{"of two detectors at once", []string{"jar", "~night.*r"}, []string{"a nightjar"}, []string{"a "}, []Finding{{"d0", 0, 7, 10}, {"d1", 0, 2, 10}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := compiled(t, block, tt.detectors...).Stream()
			last := len(tt.out) - 1
			for i, want := range tt.out {
				got, err := "", error(nil)
				if i < len(tt.in) {
					got, err = write(t, s, tt.in[i])
				} else {
					got, err = end(t, s)
				}
				if got != want || errors.Is(err, ErrBlocked) != (i == last) {
					t.Errorf("piece %d: %q goes on, %v, want %q", i, got, err, want)
				}
			}
			if found := s.Findings(); !slices.Equal(found, tt.findings) {
				t.Errorf("Findings() = %+v, want %+v", found, tt.findings)
			}
			if out, err := write(t, s, "more"); out != "" || !errors.Is(err, ErrBlocked) {
				t.Errorf("Write after the end = %q, %v", out, err)
			}
			if out, err := end(t, s); out != "" || !errors.Is(err, ErrBlocked) {
				t.Errorf("End after the end = %q, %v", out, err)
			}
		})
	}
	s := compiled(t, block, "nightjar").Stream()
	for _, piece := range [][2]string{{"a nigh", "a "}, {"t is ", "night is "}, {"n", ""}} {
		if out, err := write(t, s, piece[0]); out != piece[1] || err != nil {
			t.Errorf("Write(%q) = %q, %v, want %q", piece[0], out, err, piece[1])
		}
	}
	if out, err := end(t, s); out != "n" || err != nil {
		t.Errorf("End without a match = %q, %v", out, err)
	}
	if ErrBlocked.Code() != "RZ-AI-010" {
		t.Errorf("Code() = %s", ErrBlocked.Code())
	}
}

// TestStreamFlags: under flag each piece goes on as it is, a part of a
// character too, and a finding is there with the piece that makes it
// certain.
func TestStreamFlags(t *testing.T) {
	s := compiled(t, flag, "café crème", `~\b[0-9]{3}\b`)
	if s.Window() != 0 {
		t.Errorf("Window() = %d, want 0", s.Window())
	}
	stream := s.Stream()
	for i, tt := range []struct {
		piece string
		found []Finding
	}{
		{"a caf\xc3", []Finding{}},
		{"\xa9 crème", []Finding{{"d0", 0, 2, 14}}},
		{" 123", []Finding{{"d0", 0, 2, 14}}},
		{" café crème ", []Finding{{"d0", 0, 2, 14}, {"d1", 0, 15, 18}}},
		{"456", []Finding{{"d0", 0, 2, 14}, {"d1", 0, 15, 18}}},
	} {
		if out, err := write(t, stream, tt.piece); out != tt.piece || err != nil {
			t.Errorf("piece %d: Write(%q) = %q, %v", i, tt.piece, out, err)
		}
		if found := stream.Findings(); !slices.Equal(found, tt.found) {
			t.Errorf("piece %d: Findings() = %+v, want %+v", i, found, tt.found)
		}
	}
	if out, err := end(t, stream); out != "" || err != nil {
		t.Errorf("End() = %q, %v", out, err)
	}
}

// TestStreamsSideBySide: two runs of text that arrive in turns, such as two
// choices of an answer, do not see each other's text.
func TestStreamsSideBySide(t *testing.T) {
	s := compiled(t, redact, card, "nightjar")
	a, b := s.Stream(), s.Stream()
	for i, tt := range []struct {
		stream     *Stream
		piece, out string
	}{
		{a, "no 4111 1111", "no "},
		{b, "1111 1111, night", "1111 1111, "},
		{a, " 1111", ""},
		{b, "fall", "nightfall"},
		{a, " 1111, night", "█, "},
		{b, "jar", "jar"},
		{a, "jar", "█"},
	} {
		if out, err := write(t, tt.stream, tt.piece); out != tt.out || err != nil {
			t.Errorf("piece %d: Write(%q) = %q, %v, want %q", i, tt.piece, out, err, tt.out)
		}
	}
	if found := b.Findings(); len(found) != 0 {
		t.Errorf("Findings() of the second run = %+v, want none", found)
	}
}

// TestStreamRuns: the end of a run is the end of its text, and the next
// piece starts one of its own, whatever the last one was in the middle of.
func TestStreamRuns(t *testing.T) {
	s := compiled(t, redact, "~^start|end$", "nightjar", "~[0-9]{4}").Stream()
	for i, tt := range []struct{ piece, out, rest string }{
		{"a night", "a ", "night"},
		{"jar 41", "jar ", "41"},
		{"11 \xe4\xb8", "11 ", "\xe4\xb8"},
		{"\x96", "\x96", ""},
		{"start, the end", "█, the ", "█"},
		{"4111", "█", ""},
		{"", "", ""},
		{"11, a nightjar", "11, a █", ""},
	} {
		if out, err := write(t, s, tt.piece); out != tt.out || err != nil {
			t.Errorf("run %d: Write(%q) = %q, %v, want %q", i, tt.piece, out, err, tt.out)
		}
		if out, err := end(t, s); out != tt.rest || err != nil {
			t.Errorf("run %d: End() = %q, %v, want %q", i, out, err, tt.rest)
		}
	}
	want := []Finding{{"d0", 4, 0, 5}, {"d1", 7, 6, 14}, {"d2", 5, 0, 4}}
	if found := s.Findings(); !slices.Equal(found, want) {
		t.Errorf("Findings() = %+v, want %+v", found, want)
	}
}

// TestStreamEndsWithItsContext: a stream looks at its context before each
// step of a piece, and what it lets go on by then has no part of a match.
func TestStreamEndsWithItsContext(t *testing.T) {
	text := strings.Repeat("ab 1234 ", 100*step/8)
	for _, action := range []v1alpha1.GuardrailAction{redact, flag} {
		for _, last := range []int{0, 1, 7} {
			ctx := &looks{last: last}
			out, err := compiled(t, action, "~[0-9]{4}", "never").Stream().Write(ctx, nil, []byte(text))
			if !errors.Is(err, context.Canceled) || ctx.n != last+1 {
				t.Errorf("%s: canceled after %d looks: %v after %d", action, last, err, ctx.n)
			}
			want := strings.Repeat("ab █ ", last*step/8)
			if action == flag {
				want = text
			}
			if string(out) != want {
				t.Errorf("%s: canceled after %d looks: %d bytes go on, want %d", action, last, len(out), len(want))
			}
		}
	}
}

// TestStreamAnyCut: however a text is cut, and however small the window is,
// the same goes on, in whole characters, and it is the whole text redacted
// when no match is longer than the window.
func TestStreamAnyCut(t *testing.T) {
	n, longer := uint64(20_000), 0
	if raceEnabled {
		n = 2_000
	}
	for seed := range n {
		r := rand.New(rand.NewPCG(seed, 2)) //nolint:gosec // G404: reproducible test data.
		cfg := config(redact, randomDetectors(r, 1+r.IntN(3))...)
		s, err := Compile(cfg)
		if err != nil {
			t.Fatalf("%q: %v", detectorsOf(cfg), err)
		}
		for range 3 {
			text, window := randomText(r, r.IntN(30)), 1+r.IntN(12)
			all := matches(cfg, text)
			want := redacted(text, all)
			for _, found := range all {
				for _, f := range found {
					if f.End-f.Start > window {
						want, _, _ = streamed(t, s, window, text)
						longer++
					}
				}
			}
			pieces := cuts(r, text, 1+r.IntN(6))
			if got, found, err := streamed(t, s, window, pieces...); got != want || !slices.Equal(found, first(all)) || err != nil {
				t.Fatalf("%q in %q with a window of %d:\n got %q, %+v, %v\nwant %q, %+v", detectorsOf(cfg), pieces, window, got, found, err, want, first(all))
			}
			if !utf8.ValidString(text) {
				continue
			}
			stream := s.Stream()
			stream.window = window
			for _, piece := range pieces {
				if out, err := write(t, stream, piece); !utf8.ValidString(out) || err != nil {
					t.Fatalf("%q in %q with a window of %d: Write(%q) = %q, %v", detectorsOf(cfg), pieces, window, piece, out, err)
				}
			}
		}
	}
	if longer == 0 {
		t.Error("no match is longer than the window")
	}
}

// TestStreamActions: whatever the detectors and however a text is cut, under
// flag it goes on unchanged and every detector that finds something has its
// first match named, and under block the text ends before the first match, at
// the same place for every cut.
func TestStreamActions(t *testing.T) {
	n := uint64(20_000)
	if raceEnabled {
		n = 2_000
	}
	for seed := range n {
		r := rand.New(rand.NewPCG(seed, 3)) //nolint:gosec // G404: reproducible test data.
		detectors := randomDetectors(r, 1+r.IntN(3))
		flags, blocks := compiled(t, flag, detectors...), compiled(t, block, detectors...)
		for range 3 {
			text := randomText(r, r.IntN(30))
			all := matches(config(flag, detectors...), text)
			want := first(all)
			for _, s := range []*Set{flags, blocks} {
				if got, found := scanned(t, s, text); got != text || !slices.Equal(found, want) {
					t.Fatalf("%q in %q: a scan leaves %q and finds %+v, want %+v", detectors, text, got, found, want)
				}
			}
			pieces := cuts(r, text, 1+r.IntN(6))
			if got, found, err := streamed(t, flags, maxWindow, pieces...); got != text || !slices.Equal(found, want) || err != nil {
				t.Fatalf("%q in %q: flag leaves %q and finds %+v, %v, want %+v", detectors, pieces, got, found, err, want)
			}
			got, found, err := streamed(t, blocks, maxWindow, pieces...)
			if whole, _, _ := streamed(t, blocks, maxWindow, text); got != whole {
				t.Fatalf("%q in %q: block leaves %q, and %q of the text as one piece", detectors, pieces, got, whole)
			}
			if len(want) == 0 {
				if got != text || len(found) != 0 || err != nil {
					t.Fatalf("%q in %q: block leaves %q and finds %+v, %v, want no finding", detectors, pieces, got, found, err)
				}
				continue
			}
			start := len(text)
			for _, f := range want {
				start = min(start, f.Start)
			}
			if !errors.Is(err, ErrBlocked) || len(found) == 0 || len(got) > start || got != text[:len(got)] {
				t.Fatalf("%q in %q: block leaves %q and finds %+v, %v, want an end before byte %d", detectors, pieces, got, found, err, start)
			}
			for _, f := range found {
				if !slices.ContainsFunc(want, func(w Finding) bool { return w.Detector == f.Detector && w.Start <= f.Start }) {
					t.Fatalf("%q in %q: block finds %+v, want one of %+v", detectors, pieces, f, want)
				}
			}
		}
	}
}
