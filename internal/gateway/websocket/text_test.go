// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"testing"
	"unicode/utf8"
)

// texts returns texts with characters of every length, and what is no UTF-8 in
// each of the ways there are.
func texts() []string {
	return []string{
		"", "a", "plain", "é", "aéb", "κόσμε", "日本語", "\U0001f600", "a\U0010ffffb", "\ufffd", "\x00", "a\u07ff\u0800\uffff\U00010000",
		"\x80", "\xbf", "a\x80", "é\x80", "\xc0\xaf", "\xc1\xbf", "\xe0\x80\xaf", "\xe0\x9f\xbf", "\xf0\x80\x80\xaf", "\xf0\x8f\xbf\xbf",
		"\xed\xa0\x80", "\xed\xbf\xbf", "\xf4\x90\x80\x80", "\xf5\x80\x80\x80", "\xfe", "\xff", "\xc3", "\xe2\x82", "\xf0\x9f\x98",
		"a\xc3b", "\xe2\x82b", "\xf0\x9f\x98b", "κόσμε\xed\xa0\x80edited",
	}
}

// TestTextCheckWhereverCut checks that a text is judged as a whole, whatever
// parts it comes in: every way to cut it in three, and byte by byte.
func TestTextCheckWhereverCut(t *testing.T) {
	check := func(parts ...string) bool {
		var c textCheck
		for _, p := range parts {
			if !c.add([]byte(p)) {
				return false
			}
		}
		return c.whole()
	}
	for _, s := range texts() {
		want := utf8.ValidString(s)
		for i := range len(s) + 1 {
			for j := i; j <= len(s); j++ {
				if got := check(s[:i], s[i:j], s[j:]); got != want {
					t.Errorf("%q cut at %d and %d is text: %t, want %t", s, i, j, got, want)
				}
			}
		}
		bytewise := make([]string, len(s))
		for i := range len(s) {
			bytewise[i] = s[i : i+1]
		}
		if got := check(bytewise...); got != want {
			t.Errorf("%q byte by byte is text: %t, want %t", s, got, want)
		}
	}
}

// TestTextCheckFailsAtOnce checks that a message fails at the first byte that
// cannot be in one, and not only once its character should be over: that is
// when its sender learns it.
func TestTextCheckFailsAtOnce(t *testing.T) {
	for _, tt := range []struct {
		name, text string
		// at is the byte that cannot follow.
		at int
	}{
		{"a surrogate", "\xce\xba\xed\xa0\x80", 3},
		{"past the last character", "\xce\xba\xf4\x90\x80\x80", 3},
		{"no lead byte", "\xce\xba\xf5\x80", 2},
		{"a long form", "\xe0\x80\x80", 1},
		{"a continuation missing", "\xe2\x82a", 2},
		{"a continuation alone", "a\x80", 1},
	} {
		for from := range tt.at + 1 {
			var c textCheck
			if from > 0 && !c.add([]byte(tt.text[:from])) {
				t.Errorf("%s: the first %d bytes fail", tt.name, from)
				continue
			}
			ok := true
			for i := from; i < len(tt.text) && ok; i++ {
				if ok = c.add([]byte{tt.text[i]}); !ok && i != tt.at {
					t.Errorf("%s: byte %d fails, want %d", tt.name, i, tt.at)
				}
			}
			if ok {
				t.Errorf("%s: nothing fails", tt.name)
			}
		}
	}
}
