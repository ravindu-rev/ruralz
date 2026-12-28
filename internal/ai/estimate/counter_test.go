// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"regexp"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer/codec"
)

// blankBreaks matches a line break, other whitespace and a line break.
var blankBreaks = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`[\r\n][\t\v\f\x{85}\p{Z}][\t\n\v\f\r\x{85}\p{Z}]*[\r\n]`)
})

// tokens counts text through a counter and returns its units.
func tokens(slices ...string) int64 {
	c := newCounter(testVocabulary(), testClasses())
	for _, text := range slices {
		c.write([]byte(text))
	}
	c.flush()
	return c.units
}

// FuzzCounter: any text counts as many tokens as the library finds in it,
// however it is sliced.
func FuzzCounter(f *testing.F) {
	for _, text := range []string{
		"Hello, world! It's 2026, and we've counted 1234567 tokens.\n",
		"func main() {\n\tfmt.Println(\"日本語\")\n}\n",
		"{\"model\": \"support-chat\", \"max_tokens\": 4096}",
	} {
		f.Add(text, uint64(5))
	}
	lib := codec.NewO200kBase()
	f.Fuzz(func(t *testing.T, text string, seed uint64) {
		if len(text) > maxPiece || !utf8.ValidString(text) || misread(text) {
			t.Skip()
		}
		want, err := lib.Count(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := tokens(sliced(text, seed)...); got != int64(want)*bytesPerToken {
			t.Errorf("%q is %d thirds of a token, want %d tokens", text, got, want)
		}
	})
}
