// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer/codec"
)

// testVocabulary returns the vocabulary that all tests share.
var testVocabulary = sync.OnceValue(func() *vocabulary {
	v, err := loadVocabulary()
	if err != nil {
		panic(err)
	}
	return v
})

// TestVocabulary: every token of the library is there under its rank.
func TestVocabulary(t *testing.T) {
	v := testVocabulary()
	if len(v.ranks) != vocabularySize {
		t.Fatalf("%d tokens, want %d", len(v.ranks), vocabularySize)
	}
	lib := codec.NewO200kBase()
	for _, token := range []string{"!", "a", "\xff", " the", " world", "日本", strings.Repeat(" ", 128)} {
		ids, _, err := lib.Encode(token)
		if err != nil {
			t.Fatal(err)
		}
		if token == "\xff" {
			// The library encodes a string of characters, not of bytes.
			continue
		}
		if rank, ok := v.ranks[token]; !ok || len(ids) != 1 || uint(rank) != ids[0] {
			t.Errorf("rank of %q = %d, %v; the library encodes it as %v", token, rank, ok, ids)
		}
	}
	if _, err := lib.Decode([]uint{vocabularySize}); err == nil {
		t.Errorf("the library has a token %d, which is not in the vocabulary", vocabularySize)
	}
}

// TestCountPiece: pieces of known token counts.
func TestCountPiece(t *testing.T) {
	v := testVocabulary()
	for _, tt := range []struct {
		piece string
		want  int
	}{
		{"a", 1},
		{" world", 1},
		{"\xff", 1},
		{"\xff\xfe", 2},
		{"111", 1},
		{strings.Repeat("a", 1_000), 125},
		{strings.Repeat(" ", 1_000), 9},
	} {
		got, _ := v.count([]byte(tt.piece), nil)
		if got != tt.want {
			t.Errorf("%.20q… of %d bytes is %d tokens, want %d", tt.piece, len(tt.piece), got, tt.want)
		}
	}
}

// FuzzCountPiece: a piece encodes to as many tokens as the library makes of
// it, on scratch space that another piece used before.
func FuzzCountPiece(f *testing.F) {
	for _, piece := range []string{
		"Donaudampfschifffahrtsgesellschaft", " antidisestablishmentarianism", "日本語のテキストを数える", "ความหลากหลายทางชีวภาพ",
		"!?!?#$%^&*()_+{}|:<>", strings.Repeat("ab", 512), strings.Repeat("xyzzy", 200), "e\u0301e\u0301\u0301", "👩‍👩‍👧‍👦🏳️‍🌈",
	} {
		f.Add(piece)
	}
	v, p, lib := testVocabulary(), pattern(), codec.NewO200kBase()
	var scratch []part
	f.Fuzz(func(t *testing.T, piece string) {
		if piece == "" || len(piece) > maxPiece || !utf8.ValidString(piece) || len(matches(p, piece)) != 1 || misread(piece) {
			t.Skip()
		}
		want, err := lib.Count(piece)
		if err != nil {
			t.Fatal(err)
		}
		var got int
		if got, scratch = v.count([]byte(piece), scratch); got != want {
			t.Errorf("%q is %d tokens, want %d", piece, got, want)
		}
	})
}

// misread reports whether the library departs from the pattern of the
// encoding in text: it leaves out U+007F, and it ends whitespace with line
// breaks at the first of them instead of the last.
func misread(text string) bool {
	return strings.Contains(text, "\x7f") || blankBreaks().MatchString(text)
}
