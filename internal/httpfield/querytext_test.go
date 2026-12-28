// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"
)

// queryTexts are names and values as they may stand in a query.
func queryTexts() []string {
	return []string{
		"", "a", "a-z_0.9~", "a+b", "+", "a%2Bb%2fc", "%61", "a;b=c", "é", "%C3%A9", "%c3%a9", "\xc3%A9", "%C3\xa9", "%F0%9F%98%80", "😀",
		"%EF%BF%BD", "\uFFFD", "%00", "%25", "%2525", "%7F%C2%80",
		strings.Repeat("%F0%9F%98%80+b", 99), "x" + strings.Repeat("%61", 700), strings.Repeat("%61", 700) + "%6", strings.Repeat("%C3%A9", 700) + "%C3",
		"%", "%4", "a%4", "a%zz", "a%4gb", "%C3%", "%C3%A", "%C3%zz",
		"%ff", "\xff", "%C3", "\xc3", "%C3a", "%C3%C3%A9", "%A9", "%C0%80", "%ED%A0%80", "%F0%9F%98", "%F0%9F%98a", "%F5%80%80%80", "%E2%82%AC%E2%82",
	}
}

// TestQueryText holds what a QueryText says of itself to url.QueryUnescape, for each
// text and for each two of them.
func TestQueryText(t *testing.T) {
	t.Parallel()
	texts := queryTexts()
	for _, s := range texts {
		want, err := url.QueryUnescape(s)
		valid := err == nil && utf8.ValidString(want)
		if got := QueryText(s).Valid(); got != valid {
			t.Errorf("QueryText(%q).Valid() = %t, want %t for %q, %v", s, got, valid, want, err)
		}
		if !valid {
			continue
		}
		if got := QueryText(s).Len(); got != len(want) {
			t.Errorf("QueryText(%q).Len() = %d, want %d", s, got, len(want))
		}
		var got strings.Builder
		for rest := QueryText(s); rest != ""; {
			var r rune
			r, rest = rest.Cut()
			got.WriteRune(r)
		}
		if got.String() != want {
			t.Errorf("QueryText(%q) reads as %q, want %q", s, got.String(), want)
		}
		if got := QueryText(s).Text(); got != want {
			t.Errorf("QueryText(%q).Text() = %q, want %q", s, got, want)
		}
		if got := string(QueryText(s).Append([]byte("ahead "))); got != "ahead "+want {
			t.Errorf("QueryText(%q).Append(%q) = %q, want %q", s, "ahead ", got, "ahead "+want)
		}
		if got := QueryText(s).Plain(); got != (want == s) {
			t.Errorf("QueryText(%q).Plain() = %t for %q", s, got, want)
		}
		for _, other := range texts {
			also, err := url.QueryUnescape(other)
			if err != nil || !utf8.ValidString(also) {
				continue
			}
			if got := QueryText(s).Same(QueryText(other)); got != (want == also) {
				t.Errorf("QueryText(%q).Same(%q) = %t", s, other, got)
			}
		}
	}
}

// TestQueryTextIsNotCopied checks that a long text is read without a copy of it.
func TestQueryTextIsNotCopied(t *testing.T) {
	a, b := QueryText(strings.Repeat("%61+é", 1<<12)), QueryText(strings.Repeat("a%20%C3%A9", 1<<12))
	if n := testing.AllocsPerRun(10, func() {
		if !a.Valid() || !b.Valid() || a.Len() != b.Len() || !a.Same(b) {
			t.Error("two spellings of a text are not the same")
		}
	}); n != 0 {
		t.Errorf("%v allocations, want none", n)
	}
}
