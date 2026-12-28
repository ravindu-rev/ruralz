// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"mime"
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

// TestMediaTypeParams: the parameters of a media type in their order, repeated
// ones too, their values as they are meant, and none of a value that is no
// media type, whatever stands before the place where it stops being one.
func TestMediaTypeParams(t *testing.T) {
	for v, want := range map[string]string{
		"text/plain":                         "",
		"text/plain; ; ":                     "",
		"text/plain;charset=utf-8":           "charset=utf-8|",
		`text/plain; Charset="UTF-8" ;a=b`:   "Charset=UTF-8|a=b|",
		"text/plain; a=1; a=2;A=3":           "a=1|a=2|A=3|",
		`text/plain; a=""; b="x, \"y\"; \\"`: `a=|b=x, "y"; \|`,
		`text/plain; charset="\u\t\f-7"`:     "charset=utf-7|",
	} {
		got := ""
		if ok := MediaTypeParams(v, func(name, value string) { got += name + "=" + value + "|" }); !ok || got != want {
			t.Errorf("MediaTypeParams(%q) gives %q, %t; want %q", v, got, ok, want)
		}
	}
	for _, v := range []string{"", "text", "text/plain; charset=utf-8, text/html", "text/plain; charset=utf-8; a", `text/plain; charset=utf-8; a="`} {
		if MediaTypeParams(v, func(name, value string) { t.Errorf("MediaTypeParams(%q) gives %s=%s", v, name, value) }) {
			t.Errorf("MediaTypeParams(%q) = true, want false", v)
		}
	}
}

// TestNamesOtherCharset: a media type names another charset when one of its
// charset parameters is not UTF-8, or stands in a form of RFC 2231, whichever
// place, letter case and quotes it has.
func TestNamesOtherCharset(t *testing.T) {
	for v, want := range map[string]bool{
		"application/json":                                        false,
		"application/json; charset=utf-8":                         false,
		`application/json; CharSet="UTF-8"`:                       false,
		"application/json; charset=utf8":                          false,
		"application/json; charset=utf-8; charset=UTF-8":          false,
		"application/json; v=utf-7; charsets=utf-7; x-charset=a":  false,
		"application/json; boundary*0=utf-7; version*=utf-7":      false,
		"application/json; charset=utf-7":                         true,
		"application/json; charset=utf-16":                        true,
		"application/json; charset=iso-8859-1":                    true,
		`application/json; charset=""`:                            true,
		`application/json; CHARSET="\u\t\f-7"`:                    true,
		"application/json; charset=utf-8; charset=utf-7":          true,
		"application/json; charset=utf-7; charset=utf-8":          true,
		"application/json; charset*=UTF-8''utf-7":                 true,
		"application/json; CharSet*=utf-8''utf-8":                 true,
		"application/json; charset*0=utf-7":                       true,
		"application/json; CHARSET*0=utf-8":                       true,
		"application/json; charset*0*=UTF-8''ut; charset*1=f-7":   true,
		"application/json; Charset*0*=utf-8''utf-8":               true,
		"application/json; charset*=utf-8":                        true,
		"application/json; charset*x=utf-8":                       true,
		"application/json; charset=utf-8; charset*=utf-8''utf-16": true,
		// A value that is no media type names nothing; its readers go by
		// MediaType.
		"application/json; charset=utf-7; a":  false,
		"application/json, text/x; charset=a": false,
		"":                                    false,
	} {
		if got := NamesOtherCharset(v); got != want {
			t.Errorf("NamesOtherCharset(%q) = %t, want %t", v, got, want)
		}
	}
}

// TestNamesOtherCharsetAsMime holds NamesOtherCharset to a reader that knows
// the forms of RFC 2231: whatever charset mime.ParseMediaType finds in a media
// type that names no other one is UTF-8.
func TestNamesOtherCharsetAsMime(t *testing.T) {
	for _, name := range []string{"charset", "CHARSET", "charset*", "Charset*", "charset*0", "charset*0*", "CHARSET*0*", "charset*1"} {
		for _, value := range []string{"utf-7", "utf-8", "UTF-8''utf-7", "utf-8'en'utf-16", "us-ascii''utf%2D7"} {
			v := "application/json; " + name + "=" + value
			_, params, err := mime.ParseMediaType(v)
			if err != nil || NamesOtherCharset(v) {
				continue
			}
			if c, ok := params["charset"]; ok && !strings.EqualFold(c, "utf-8") {
				t.Errorf("NamesOtherCharset(%q) = false, and mime reads the charset %q", v, c)
			}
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
