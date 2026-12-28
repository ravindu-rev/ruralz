// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestUnescaper checks that the pieces of a string make what AppendUnescaped
// makes of it, that each of them is whole characters, and that reading them
// takes no memory.
func TestUnescaper(t *testing.T) {
	for _, s := range []string{
		``, `plain`, `\n`, `\n\t\"\\\/\b\f\r`, `a~u0062c`, `~ud83d~ude00`, "\U0001F600~ud83d~ude00x", `~u00e9é~u20ac`, `x\\`,
		strings.Repeat(`ab~u0063\\`, 1000),
	} {
		raw := []byte(jsonEsc(s))
		var got []byte
		u := Unescaper{Raw: raw}
		for piece := u.Next(); piece != nil; piece = u.Next() {
			if len(piece) == 0 || !utf8.Valid(piece) {
				t.Errorf("%.20q has the piece %q", s, piece)
			}
			got = append(got, piece...)
		}
		want := AppendUnescaped(nil, raw)
		if !bytes.Equal(got, want) {
			t.Errorf("the pieces of %.20q make %.20q, want %.20q", s, got, want)
		}
		if !TextIs(raw, string(want)) || TextIs(raw, string(want)+"x") || len(want) > 0 && TextIs(raw, string(want[1:])) {
			t.Errorf("TextIs(%.20q) compares another text", s)
		}
		if n := UnescapedLen(raw); n != len(want) {
			t.Errorf("UnescapedLen(%.20q) = %d, want %d", s, n, len(want))
		}
	}
	raw := []byte(jsonEsc(strings.Repeat(`ab~u0063\\`, 1000)))
	n := 0
	if got := testing.AllocsPerRun(10, func() {
		u := Unescaper{Raw: raw}
		for piece := u.Next(); piece != nil; piece = u.Next() {
			n += len(piece)
		}
	}); got != 0 {
		t.Errorf("reading %d bytes takes %v allocations", n, got)
	}
}

// FuzzUnescaper checks the same for any string that a Scanner accepts.
func FuzzUnescaper(f *testing.F) {
	for _, s := range []string{`a`, `~u0061~n`, `~ud83d~ude00`, `\"\\\/\b\f\n\r\t`} {
		f.Add([]byte(jsonEsc(s)), []byte(`a`))
	}
	f.Fuzz(func(t *testing.T, a, b []byte) {
		quoted := func(raw []byte) bool {
			s := NewScanner([]byte(`"`+string(raw)+`"`), ScanOptions{})
			tok, err := s.Next()
			return err == nil && tok.End == len(raw)+2
		}
		if !quoted(a) || !quoted(b) {
			return
		}
		da, db := AppendUnescaped(nil, a), AppendUnescaped(nil, b)
		var got []byte
		u := Unescaper{Raw: a}
		for piece := u.Next(); piece != nil; piece = u.Next() {
			got = append(got, piece...)
		}
		if !bytes.Equal(got, da) || UnescapedLen(a) != len(da) {
			t.Fatalf("the pieces of %q make %q, want %q of length %d", a, got, da, UnescapedLen(a))
		}
		if same := bytes.Equal(da, db); TextIs(a, string(db)) != same || sameText(a, b) != same {
			t.Fatalf("%q and %q: same %v", a, b, same)
		}
	})
}
