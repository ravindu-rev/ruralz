// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

// textOf returns the text that a source reads from raw, and its longest run.
func textOf(raw string, next source) (string, int) {
	var (
		buf  [utf8.UTFMax]byte
		all  strings.Builder
		most int
	)
	for rest := []byte(raw); len(rest) > 0; {
		var text []byte
		text, rest = next(rest, &buf)
		all.Write(text)
		most = max(most, len(text))
	}
	return all.String(), most
}

// TestUnquoted: every escape of a JSON string counts as the character it
// stands for, and what is no JSON is text.
func TestUnquoted(t *testing.T) {
	for _, tt := range []struct{ raw, want string }{
		{`plain text`, "plain text"},
		{`\"\\\/\b\f\n\r\t`, "\"\\/\b\f\n\r\t"},
		{`a\nb`, "a\nb"},
		{`\u0041\u00e9\u65e5`, "Aé日"},
		{`\u00E9`, "é"},
		{`\ud83d\ude00!`, "😀!"},
		{`\ud83d`, "\ufffd"},
		{`\ud83d\u0041`, "\ufffdA"},
		{`\ude00\ud83d`, "\ufffd\ufffd"},
		{`\ud83d\ud83d\ude00`, "\ufffd😀"},
		{`\\u0041`, `\u0041`},
		{`日本語`, "日本語"},
		{`\`, `\`},
		{`\x41`, `\x41`},
		{`\u00`, `\u00`},
		{`\u00zz`, `\u00zz`},
	} {
		if got, _ := textOf(tt.raw, unquoted); got != tt.want {
			t.Errorf("text of %s = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

// TestSourcesAreStepped: a long text arrives in runs between which the
// caller looks at the clock.
func TestSourcesAreStepped(t *testing.T) {
	long := strings.Repeat("a", 10*step+1)
	for name, next := range map[string]source{"plain": plain, "unquoted": unquoted} {
		if got, most := textOf(long, next); got != long || most != step {
			t.Errorf("%s: %d bytes in runs of up to %d, want %d and %d", name, len(got), most, len(long), step)
		}
	}
}

// FuzzUnquoted: a JSON string reads as package json reads it.
func FuzzUnquoted(f *testing.F) {
	f.Add(`a\u0020b\n\ud83d\ude00\ud83d`)
	f.Fuzz(func(t *testing.T, raw string) {
		var want string
		if !utf8.ValidString(raw) || json.Unmarshal([]byte(`"`+raw+`"`), &want) != nil {
			t.Skip()
		}
		if got, _ := textOf(raw, unquoted); got != want {
			t.Errorf("text of %s = %q, want %q", raw, got, want)
		}
	})
}
