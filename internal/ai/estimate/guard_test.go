// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// TestGuard: a stream ends at the first text that takes its count more than
// 10% past C, at the ratio of the attempted candidate.
func TestGuard(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ratio Ratio
		c     int64
		text  string // One event of the stream.
		want  int    // The event that ends it.
	}{
		// A word counts once the text after it settles that it has ended.
		{"10% past C is tolerated", One, 100, the(1), 112},
		{"a small C rounds the tolerance down", One, 9, the(1), 11},
		{"a ratio above 1 ends it earlier", 1_250_000_000, 100, the(1), 90}, // 88 × 1.25 = 110
		{"a ratio below 1 later", 500_000_000, 100, the(1), 222},            // 220 × 0.5 = 110
		{"the text of an event is counted whole", One, 100, the(50), 3},
		{"a word that never ends counts by its bytes", One, 100, "a", 1_025},
		{"so do spaces", One, 100, " ", 1_026},
		{"and line breaks", One, 100, "\n", 1_025},
		{"and upper-case letters", One, 100, "A", 1_025},
		{"and symbols", One, 100, "!", 1_025},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newEstimator(clocktest.New(epoch())).Guard(tt.ratio, tt.c)
			for event := 1; event <= tt.want+3; event++ {
				switch err := g.Text([]byte(tt.text)); {
				case event < tt.want && err != nil:
					t.Fatalf("event %d ends the stream at %d tokens: %v", event, g.Tokens(), err)
				case event >= tt.want && !errors.Is(err, ErrOutput):
					t.Fatalf("event %d does not end the stream at %d tokens: %v", event, g.Tokens(), err)
				}
			}
		})
	}
	if ErrOutput.Code() != "RZ-AI-008" {
		t.Errorf("Code() = %s", ErrOutput.Code())
	}
}

// TestGuardLargestC: neither the largest C nor a count beyond it overflows.
func TestGuardLargestC(t *testing.T) {
	e := newEstimator(clocktest.New(epoch()))
	if err := e.Guard(1<<62, jsonval.MaxSafeInteger).Text([]byte(the(1_000))); err != nil {
		t.Errorf("a stream that may use all of it: %v", err)
	}
	if err := e.Guard(1<<62, 1).Text([]byte(the(1_000))); !errors.Is(err, ErrOutput) {
		t.Errorf("a stream that may use 1 token: %v", err)
	}
}

// TestGuardJSONText: the text of a JSON event counts without its escapes.
func TestGuardJSONText(t *testing.T) {
	g := newEstimator(clocktest.New(epoch())).Guard(One, 10)
	for range 11 {
		if err := g.JSONText([]byte(`\u0020the`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.JSONText([]byte(`\n\n`)); err != nil {
		t.Fatalf("11 tokens: %v", err)
	}
	if err := g.JSONText([]byte(`\"`)); !errors.Is(err, ErrOutput) {
		t.Errorf("12 tokens: %v", err)
	}
}

// TestGuardBreak: a block of the output that ends counts whole, and the
// next one does not continue it.
func TestGuardBreak(t *testing.T) {
	g := newEstimator(clocktest.New(epoch())).Guard(One, 1)
	if err := errors.Join(g.Text([]byte("Hel")), g.Text([]byte("lo"))); err != nil || g.Tokens() != 0 {
		t.Fatalf("an open word counts %d, %v", g.Tokens(), err)
	}
	if err := g.Break(); err != nil || g.Tokens() != 1 {
		t.Fatalf("Hello counts %d, %v", g.Tokens(), err)
	}
	if err := g.Text([]byte("lo")); err != nil {
		t.Fatal(err)
	}
	if err := g.Break(); !errors.Is(err, ErrOutput) || g.Tokens() != 2 {
		t.Errorf("Hello and lo count %d, %v; want 2 and the end of the stream", g.Tokens(), err)
	}
}

// FuzzGuard: how the provider cuts its text into events changes neither the
// count at the end nor whether the stream ends, and the count never falls.
func FuzzGuard(f *testing.F) {
	f.Add("Hello, world! It's 1234567 o'clock.\n\n \n", uint64(1), int64(5))
	f.Add(strings.Repeat("A", 1_100)+"b"+strings.Repeat(" \n", 600)+strings.Repeat(" ", 1_100), uint64(2), int64(600))
	f.Add(strings.Repeat("日", 341)+strings.Repeat("A", 1_100)+"日", uint64(4), int64(700))
	f.Fuzz(func(t *testing.T, text string, seed uint64, c int64) {
		if len(text) > 1<<14 || c < 0 || c > jsonval.MaxSafeInteger {
			t.Skip()
		}
		e := newEstimator(clocktest.New(epoch()))
		whole, cut := e.Guard(One, c), e.Guard(One, c)
		ended := whole.Text([]byte(text))
		var last int64
		var err error
		for _, event := range sliced(text, seed) {
			err = cut.Text([]byte(event))
			if cut.Tokens() < last {
				t.Fatalf("the count fell from %d to %d at %q", last, cut.Tokens(), event)
			}
			last = cut.Tokens()
		}
		if whole.Tokens() != cut.Tokens() || !errors.Is(ended, err) {
			t.Errorf("%q: %d tokens, %v; in slices %d tokens, %v", text, whole.Tokens(), ended, cut.Tokens(), err)
		}
		before := whole.Tokens()
		_ = whole.Break()
		if whole.Tokens() < before {
			t.Errorf("%q: %d tokens at the end, %d before", text, whole.Tokens(), before)
		}
	})
}
