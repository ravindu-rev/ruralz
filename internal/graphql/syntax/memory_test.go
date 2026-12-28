// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"errors"
	"math/rand/v2"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// errNoRoom is what a budget of these tests refuses with.
var errNoRoom = errors.New("no room")

// tokensOf is how many tokens the documents of these tests have at most, as many as
// a request may have.
const tokensOf = 15_000

// numbered returns n of what one returns for the numbers from 0 on, one behind the
// other.
func numbered(n int, one func(i string) string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(one(strconv.Itoa(i)))
	}
	return b.String()
}

// shape is a document of these tests.
type shape struct{ name, src string }

// shapes returns documents that take the most memory for what they are, each of one
// thing that a document may have many of, and one as clients send them.
func shapes() []shape {
	const n = tokensOf
	return []shape{
		{"a common one", `query Products($first: Int! = 10, $after: String) @cached(ttl: 60) {
  products(first: $first, after: $after, filter: {brand: ["a", "b"], price: {max: 1.5e3}}) {
    edges { cursor node { ...Card related(first: 3) { nodes { ...Card } } } }
    pageInfo { hasNextPage endCursor }
  }
}
fragment Card on Product { id name description(text: "a\nb") price { amount currency } images(first: 1) { url } }`},
		{"fields beside each other", "{" + strings.Repeat("a ", n-2) + "}"},
		{"fields in each other", numbered(n/600, func(i string) string { return "query q" + i + strings.Repeat("{a", 198) + strings.Repeat("}", 198) })},
		{"selections of one field", "{" + strings.Repeat("a{b}", n/4-1) + "}"},
		{"spreads", "{" + strings.Repeat("...F ", n/2-5) + "}fragment F on T{a}"},
		{"inline fragments", "{" + strings.Repeat("...{a}", n/4-1) + "}"},
		{"arguments", "{a(" + numbered(n/3-2, func(i string) string { return "a" + i + ":1 " }) + ")}"},
		{"one argument each", "{" + strings.Repeat("a(b:1)", n/6-1) + "}"},
		{"directives", "{a" + strings.Repeat("@b", n/2-2) + "}"},
		{"one directive each", "{" + strings.Repeat("a@b ", n/3-1) + "}"},
		{"values", "{a(b:[" + strings.Repeat("1 ", n-9) + "])}"},
		{"lists with one value more than an array", "{a(" + numbered(n/261-1, func(i string) string { return "a" + i + ":[" + strings.Repeat("1 ", 257) + "]" }) + ")}"},
		{"lists of one value", "{a(b:[" + strings.Repeat("[1]", n/3-4) + "])}"},
		{"lists of one list", "{a(b:[" + strings.Repeat(strings.Repeat("[", 190)+strings.Repeat("]", 190), n/380-1) + "])}"},
		{"objects of one field", "{a(b:[" + strings.Repeat("{c:1}", n/5-3) + "])}"},
		{"fields of an object", "{a(b:{" + numbered(n/3-4, func(i string) string { return "a" + i + ":1 " }) + "})}"},
		{"variables", "query(" + numbered(n/4-2, func(i string) string { return "$a" + i + ":T " }) + "){a}"},
		{"variables of nested lists", "query(" + numbered(n/350-1, func(i string) string {
			return "$a" + i + ":" + strings.Repeat("[", 170) + "T" + strings.Repeat("]", 170)
		}) + "){a}"},
		{"variables with a default", "query(" + numbered(n/6-2, func(i string) string { return "$a" + i + ":T=1 " }) + "){a}"},
		{"fragments", "{a}" + numbered(n/7-1, func(i string) string { return "fragment F" + i + " on T{a}" })},
		{"operations", numbered(n/5-1, func(i string) string { return "query q" + i + "{a}" })},
		{"short strings with escapes", "{a(b:[" + strings.Repeat(`"\t"`, n-9) + "])}"},
		{"a long string", `{a(b:"` + strings.Repeat("abcdefgh", 1<<17) + `")}`},
		{"a long string with escapes", `{a(b:"` + strings.Repeat(`\n`, 1<<19) + `")}`},
		{"a string of escaped letters", `{a(b:"` + strings.Repeat(`\u0061`, 1<<18) + `")}`},
		{"a block string of lines", `{a(b:"""` + strings.Repeat("a\n", 1<<19) + `""")}`},
		{"a block string of nothing", `{a(b:"""` + strings.Repeat("\n", 1<<20) + `""")}`},
		{"a block string of one line", `{a(b:"""` + strings.Repeat("a ", 1<<19) + `""")}`},
	}
}

// heldToken and readToken are the most bytes that a token takes of a Document, and
// while the Document is read (docs/architecture/07-multi-protocol.md "What a request
// becomes").
const heldToken, readToken = 160, 280

// countTokens returns how many tokens src has.
func countTokens(t *testing.T, src string) int64 {
	t.Helper()
	l := lexer{src: src}
	for {
		if tok, err := l.next(); err != nil {
			t.Fatal(err)
		} else if tok.kind == kEOF {
			return int64(l.seen)
		}
	}
}

// TestParseWithinReservesFirst: whatever a document becomes is reserved before it is
// there, and what stays reserved is what the Document takes, which is no more than its
// tokens and its text say.
func TestParseWithinReservesFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, tt := range shapes() {
		t.Run(tt.name, func(t *testing.T) {
			src := tt.src
			// The first reading leaves what the runtime makes once.
			if _, err := ParseExecutable(src, tokensOf); err != nil {
				t.Fatal(err)
			}
			l := &allocs.Ledger{Refusal: errNoRoom}
			l.Heap = allocs.Watch()
			var held int64
			live := allocs.Held(func() any {
				d, n, err := ParseWithin(src, tokensOf, l)
				if err != nil {
					t.Fatal(err)
				}
				held = n
				return d
			})
			if l.Reserved != held {
				t.Errorf("%d bytes are reserved, and the Document is said to hold %d", l.Reserved, held)
			}
			if over := l.Heap.Over; over > 2<<10 {
				t.Errorf("the heap was %d bytes above what was reserved", over)
			}
			if live > held+512 || held > live+live/8+1<<10 {
				t.Errorf("the Document takes %d bytes, and %d are reserved for it", live, held)
			}
			n, text := countTokens(t, src), int64(len(src))
			if held > heldToken*n+text || l.Peak > readToken*n+3*text {
				t.Errorf("%d tokens in %d bytes hold %d bytes and take %d at most", n, text, held, l.Peak)
			}
			t.Logf("%d bytes of text with %d tokens: %d held, %d at most, %d and %d a token", text, n, held, l.Peak, held/n, l.Peak/n)
		})
	}
}

// TestParseWithinRefused: wherever a budget ends, the reading ends with the error of
// the budget, and nothing stays reserved; and a document that is refused leaves
// nothing reserved either.
func TestParseWithinRefused(t *testing.T) {
	for _, tt := range shapes() {
		t.Run(tt.name, func(t *testing.T) {
			src := tt.src
			all := &allocs.Ledger{Refusal: errNoRoom}
			if _, _, err := ParseWithin(src, tokensOf, all); err != nil {
				t.Fatal(err)
			}
			for after := 1; after < all.Calls; after += 1 + all.Calls/50 {
				l := &allocs.Ledger{After: after, Refusal: errNoRoom}
				d, held, err := ParseWithin(src, tokensOf, l)
				if d != nil || held != 0 || err != errNoRoom || l.Reserved != 0 { //nolint:errorlint // the error of the budget itself, not one that wraps it
					t.Fatalf("with room for %d of %d steps: %v, %d held, %v, and %d reserved", after, all.Calls, d, held, err, l.Reserved)
				}
			}
			l := &allocs.Ledger{Refusal: errNoRoom}
			var e *Error
			if _, held, err := ParseWithin(src+"}", tokensOf+1, l); !errors.As(err, &e) || held != 0 || l.Reserved != 0 {
				t.Errorf("a document with a brace too many: %v, %d held and %d reserved", err, held, l.Reserved)
			}
		})
	}
}

// splitBlock is the value of a block string as the specification of GraphQL writes it
// down, with a list of its lines.
func splitBlock(raw string) string {
	raw = strings.ReplaceAll(raw, `\"""`, `"""`)
	raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(raw, "\n")
	blank := func(l string) bool { return strings.Trim(l, " \t") == "" }
	common := -1
	for _, l := range lines[1:] {
		if indent := len(l) - len(strings.TrimLeft(l, " \t")); !blank(l) && (common < 0 || indent < common) {
			common = indent
		}
	}
	for i := 1; common > 0 && i < len(lines); i++ {
		lines[i] = lines[i][min(common, len(lines[i])):]
	}
	for len(lines) > 0 && blank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// TestBlockStringsAsSpecified: the value of a block string is what the algorithm of
// the specification gives, for texts of the characters that it treats in their own
// way.
func TestBlockStringsAsSpecified(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a fixed seed makes the texts, not a secret
	pieces := []string{" ", "  ", "\t", "\n", "\n", "\r", "\r\n", "a", "é", `\"""`, `\`, "    "}
	for range 20_000 {
		var b strings.Builder
		for range r.IntN(12) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		src := `"""` + b.String() + `"""`
		tok, err := (&lexer{src: src}).next()
		if err != nil || tok.end != len(src) {
			// A backslash at the end escapes the quotes.
			continue
		}
		if got, want := textOf(src, tok), splitBlock(b.String()); got != want {
			t.Fatalf("the value of %q is %q, want %q", src, got, want)
		}
	}
}
