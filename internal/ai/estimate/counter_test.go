// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package estimate

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer/codec"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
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

// TestCountTakesLittle: whatever the text is, and however it is sliced, the count takes
// no more for a slice than Room says before it, holds what Kept says after it, less
// than MaxBytes, and nothing after Drop, which changes neither the count nor that of the
// texts behind it.
func TestCountTakesLittle(t *testing.T) {
	const slack = 512
	e := newEstimator(clocktest.New(epoch()))
	for name, text := range map[string]string{
		"words":                      the(2_000),
		"a long word":                strings.Repeat("qzxj", maxPiece/4) + " end",
		"a word that is longer":      strings.Repeat("qzxj", maxPiece),
		"long words":                 strings.Repeat(strings.Repeat("Qzxj", maxPiece/4-1)+" ", 10),
		"words that grow":            growing("qzxj", 400),
		"capital letters":            strings.Repeat("QZXJ", maxPiece/4) + "日",
		"spaces":                     strings.Repeat(strings.Repeat(" \t", maxPiece/2-1)+"a", 10),
		"symbols":                    strings.Repeat(strings.Repeat("~^", maxPiece/2-1)+" ", 10),
		"characters of four bytes":   strings.Repeat(strings.Repeat("😀", maxPiece/4), 4),
		"an apostrophe and no end":   strings.Repeat("a", maxPiece) + "'l",
		"spaces behind capital ones": strings.Repeat("A", keep) + strings.Repeat("\n ", keep),
	} {
		for _, size := range []int{1, 7, 200, 3_000, len(text)} {
			var g *Guard
			held := allocs.Held(func() any {
				g = e.Guard(One, 1<<40)
				for slice := range slices.Chunk([]byte(text), size) {
					kept, room := g.Kept(), g.Room(len(slice))
					if took := allocs.Bytes(func() { _ = g.Text(slice) }); took > uint64(room)+slack { //nolint:gosec // G115: room is not negative.
						t.Fatalf("%s by %d: a slice takes %d bytes, and Room says %d", name, size, took, room)
					}
					if g.Kept() > kept+room || g.Kept() > MaxBytes {
						t.Fatalf("%s by %d: Kept says %d, %d before a slice with room for %d", name, size, g.Kept(), kept, room)
					}
				}
				return g
			})
			if said := g.Kept(); held > said+slack {
				t.Errorf("%s by %d: a Guard holds %d bytes, and says %d", name, size, held, said)
			}
			_ = g.Break()
			n := g.units
			if g.Drop(); g.Kept() != 0 || g.units != n {
				t.Errorf("%s by %d: behind Drop a Guard keeps %d bytes, and counts %d of %d", name, size, g.Kept(), g.units, n)
			}
			if _ = g.Text([]byte(text)); g.Break() != nil || g.units != 2*n {
				t.Errorf("%s by %d: the text counts %d, and with it once more %d", name, size, n, g.units)
			}
		}
	}
}

// growing returns n words, each longer than the one before.
func growing(of string, n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(strings.Repeat(of, i)[:i] + strconv.Itoa(i%10) + " ")
	}
	return b.String()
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
