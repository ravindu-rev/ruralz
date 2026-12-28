// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"strings"
	"testing"
)

// TestMediaType: a value is one media type as a whole, with its parameters
// well formed and its quoted strings closed, or none.
func TestMediaType(t *testing.T) {
	for v, want := range map[string]string{
		"text/plain":                             "text/plain",
		"Text/Plain":                             "Text/Plain",
		" \ttext/plain \t":                       "text/plain",
		"text/plain;charset=utf-8":               "text/plain",
		"text/plain \t; \tcharset=utf-8 ; q=1":   "text/plain",
		"text/plain;":                            "text/plain",
		"text/plain; ; a=b ;; ":                  "text/plain",
		`text/plain; a="b"`:                      "text/plain",
		`text/plain; a=""`:                       "text/plain",
		`text/plain; a="x, y; z=\"q\", \\";b=c`:  "text/plain",
		"text/plain; a=\"\u00e9\t\"":             "text/plain",
		"application/vnd.acme.v1+json; v=1":      "application/vnd.acme.v1+json",
		"":                                       "",
		"text":                                   "",
		"text/":                                  "",
		"/plain":                                 "",
		"text /plain":                            "",
		"text/ plain":                            "",
		"text/plain/x":                           "",
		"text/plain x":                           "",
		"text/plain, text/html":                  "",
		"text/plain,":                            "",
		",text/plain":                            "",
		"text/plain; a=b, text/html":             "",
		"text/plain; a":                          "",
		"text/plain; a=":                         "",
		"text/plain; =b":                         "",
		"text/plain; a =b":                       "",
		"text/plain; a= b":                       "",
		"text/plain; a=b c=d":                    "",
		`text/plain; a="b`:                       "",
		`text/plain; a="b\`:                      "",
		`text/plain; a="b\"`:                     "",
		`text/plain; a="b"c`:                     "",
		"text/plain; a=\"\x00\"":                 "",
		"text/plain; a=\"\\\x7f\"":               "",
		"text/pl\u00e4in":                        "",
		"text/plain; a=text/html":                "",
		"text/plain; " + strings.Repeat(";", 99): "text/plain",
	} {
		if got, ok := MediaType(v); got != want || ok != (want != "") {
			t.Errorf("MediaType(%q) = %q, %t; want %q", v, got, ok, want)
		}
	}
}

// TestNamesMediaType: one well-formed media type is the only one its field
// names; anything else names every type that stands between two commas,
// whichever recipient would take it, so a field reads the same as several
// lines and as the one line a proxy joins them into.
func TestNamesMediaType(t *testing.T) {
	is := func(essence string) bool { return strings.EqualFold(essence, "text/x") }
	for _, tc := range []struct {
		name  string
		lines []string
		want  bool
	}{
		{"none", nil, false},
		{"empty", []string{""}, false},
		{"the type", []string{"text/x"}, true},
		{"another type", []string{"text/y"}, false},
		{"another type with it in a quoted string", []string{`text/y; a="1, text/x"`}, false},
		{"another type with it in an open quoted string", []string{`text/y; a="1, text/x`}, true},
		{"another type with it as a parameter", []string{"text/y; text/x"}, false},
		{"junk behind it", []string{"text/x y"}, true},
		{"a longer type", []string{"text/xy z"}, false},
		{"an open quoted string behind it", []string{`text/x; a="1`}, true},
		{"first in a list", []string{"text/x, text/y"}, true},
		{"first line", []string{"text/x", "text/y"}, true},
		{"last in a list", []string{"text/y;a=1 ,\ttext/x"}, true},
		{"last line", []string{"text/y;a=1", "\ttext/x"}, true},
		{"twice in a list", []string{"text/x, text/x"}, true},
		{"twice", []string{"text/x", "text/x"}, true},
		{"an empty member", []string{"text/x,"}, true},
		{"an empty line", []string{"text/x", ""}, true},
		{"a list without it", []string{"text/y, text/z"}, false},
		{"lines without it", []string{"text/y", "text/z"}, false},
		{"only commas", []string{",,"}, false},
	} {
		if got := NamesMediaType(tc.lines, is); got != tc.want {
			t.Errorf("%s: NamesMediaType(%q) = %t, want %t", tc.name, tc.lines, got, tc.want)
		}
	}
}
