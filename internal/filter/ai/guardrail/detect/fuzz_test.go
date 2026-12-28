// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter/ai/guardrail/check"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// FuzzStream: whatever a pattern and a denyList look for in whatever text, a
// whole text loses what the regexp package and a comparison at every
// character find, and the pieces that a stream lets go on join to the same,
// for every way of cutting the text and every match within the window.
func FuzzStream(f *testing.F) {
	for _, seed := range []struct{ pattern, phrases, text string }{
		{`\b(?:[0-9][ -]?){13,16}\b`, "project nightjar|jar", "Card 4111 1111 1111 1111, for Project NIGHTJAR."},
		{`(?i)\b[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,24}\b`, "example.com is", "mail jo@example.com, jo@example.com is ok"},
		{`(?:(?:(?:$){0,2}?(?:\b|\s)|[a-é])){2,}`, "a b|b a|ab", " a ab\u00e9 b a\n"},
		{`(?m)^\W+|\z.*?$`, Marker + "|a" + Marker, "a" + Marker + Marker + "\n--" + Marker + "a"},
		{`(?s)<.*>|k{3}`, "K\u212ak|\u017f\u017f", "k\u212aKk <\xff\n\xe4\xb8> sS\u017f \xf0\x9f"},
		{`(?:a|ab)(?:c|bcd)*`, "é|É\u0301", "abcdbcd caf\u00e9 E\u0301 \u00c9\u0301"},
		{`.{3,40}x`, "x", strings.Repeat("ab ", 30) + "x" + strings.Repeat("世", 20) + "x"},
	} {
		f.Add(seed.pattern, seed.phrases, seed.text, uint64(1))
		f.Add(seed.pattern, seed.phrases, seed.text, uint64(2))
	}
	f.Fuzz(func(t *testing.T, pattern, phrases, text string, seed uint64) {
		r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // G404: reproducible test data.
		cfg := config(redact)
		if pattern != "" {
			cfg.Detectors = append(cfg.Detectors, v1alpha1.GuardrailDetector{Name: "pattern", Pattern: pattern})
		}
		list := slices.DeleteFunc(strings.Split(phrases, "|"), func(phrase string) bool { return phrase == "" })
		if len(list) > 0 {
			cfg.Detectors = append(cfg.Detectors, v1alpha1.GuardrailDetector{Name: "phrases", DenyList: list})
		}
		if check.Problem(cfg) != nil || len(text) > 1<<13 {
			t.Skip()
		}
		b := tables()
		if r.IntN(2) == 0 {
			b = budget{all: r.IntN(1 << 14), each: r.IntN(1 << 14), visits: r.IntN(1 << 14)}
		}
		s, err := compile(cfg, b)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.patterns) > 0 && len(s.patterns[0].insts)*len(text)*len(text) > 1<<26 {
			t.Skip("the regexp package may read the rest of the text once for each match, which takes too long")
		}
		pieces := cuts(r, text, 1<<r.IntN(12))
		agree(t, s, cfg, text, pieces)

		// A window too small for a match still gives one result for all cuts.
		window := 1 + r.IntN(40)
		want, found, err := streamed(t, s, window, text)
		if err != nil || !slices.Equal(found, first(matches(cfg, text))) {
			t.Fatalf("%q in %q with a window of %d finds %+v, %v", detectorsOf(cfg), text, window, found, err)
		}
		if got, _, err := streamed(t, s, window, pieces...); got != want || err != nil {
			t.Fatalf("%q in %q with a window of %d:\n got %q, %v\nwant %q", detectorsOf(cfg), pieces, window, got, err, want)
		}

		// Under block the text ends before the first match.
		action := block
		cfg.Action = &action
		if s, err = compile(cfg, b); err != nil {
			t.Fatal(err)
		}
		got, _, err := streamed(t, s, maxWindow, pieces...)
		before := len(text)
		for _, m := range found {
			before = min(before, m.Start)
		}
		if errors.Is(err, ErrBlocked) != (len(found) > 0) || len(got) > before || got != text[:len(got)] || len(found) == 0 && got != text {
			t.Fatalf("%q in %q: block leaves %q, %v, want an end before byte %d", detectorsOf(cfg), pieces, got, err, before)
		}
	})
}
