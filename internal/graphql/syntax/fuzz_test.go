// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"slices"
	"strings"
	"testing"

	"github.com/wundergraph/graphql-go-tools/v2/pkg/astparser"
)

// seeds are documents of every form, valid ones and near misses.
func seeds() []string {
	return []string{
		`{a}`,
		`query Q($a: Int! = 1 @d(x: 2), $b: [ID!]!) @c { x: a(i: -1.5e3, s: "t\n\u0041", o: {k: [RED, null, true]}) @i(if: $a) { ...F ... on T { b } ... @d { c } } } fragment F on T { d }`,
		`mutation M { a(s: """ b "c" \""" """) } subscription S { b }`,
		`"d" query A { a } # c`,
		"{a}\x00{b}",
		`{a(s: "\uD83D\uDE00\u{1F600}")}`,
		`query($a:[[I]!]={k:[]}){a}`,
		`{a(l:["" "" "x"])}`,
		`{a...F}fragment F on T{a}fragment on on T{b}`,
		`{a(x:1 x:2)}`,
		`{a(i:01)}`,
		`{a(i:1a)}`,
		`{a(s:"x`,
		`query Q(){a()}`,
		"\uFEFF{a,,b}",
		"{\uFEFFa}",
		`{a(l:[x-1 y])}`,
		`{a(s:""")}` + `query X{""")}`,
		strings.Repeat("{a", 210) + strings.Repeat("}", 210),
	}
}

// theirs reports whether the engine has a way of its own to read src, a
// document that keeps to the grammar: it keeps the indentation of a block
// string, takes the bytes of a byte order mark for names, and a dash for a
// part of the name before it.
func theirs(src string) bool {
	l := lexer{src: src}
	for {
		t, err := l.next()
		if err != nil || t.kind == kEOF {
			return strings.Contains(src, "\uFEFF")
		}
		if t.kind == kBlock || t.kind == kName && strings.HasPrefix(src[t.end:], "-") {
			return true
		}
	}
}

// FuzzParseExecutable: a document this package reads has a canonical text
// that reads as itself, as long as OperationLen says; the engine, which plans
// an operation from that text, reads the same operations and fragments in it,
// and in the document as sent if it takes that and has no way of its own to
// read it; and the beginnings of the document show the operations it has.
func FuzzParseExecutable(f *testing.F) {
	for _, s := range seeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		d, err := ParseExecutable(src, 15_000)
		if err != nil {
			return
		}
		text := printDocument(d)
		again, err := ParseExecutable(text, 0)
		if err != nil {
			t.Fatalf("the canonical text %q of %q does not parse: %v", text, src, err)
		}
		if got := printDocument(again); got != text {
			t.Fatalf("the canonical text %q reads as %q", text, got)
		}
		if got, err := engineReading(text); err != nil || got != text {
			t.Fatalf("the engine reads the canonical text %q of %q as %q, %v", text, src, got, err)
		}
		if got, err := engineReading(src); err == nil && got != text && !theirs(src) {
			t.Fatalf("the engine reads %q as %q, want %q", src, got, text)
		}
		all, fs := make([]Head, len(d.Operations)), make([]*Fragment, len(d.Fragments))
		for i := range d.Fragments {
			fs[i] = &d.Fragments[i]
		}
		for i := range d.Operations {
			op := &d.Operations[i]
			all[i] = Head{op.Type, op.Name}
			if got, want := OperationLen(op, fs), len(AppendOperation(nil, op, fs)); got != want {
				t.Fatalf("OperationLen of operation %d of %q = %d, want %d", i, src, got, want)
			}
		}
		for _, end := range []int{len(src) / 3, len(src) / 2, len(src) - 1, len(src)} {
			hs, err := headsOf(strings.ToValidUTF8(src[:end], ""))
			if err != nil || len(hs) > len(all) || !slices.Equal(hs, all[:len(hs)]) {
				t.Fatalf("Heads of %q = %v, %v, of %v", src[:end], hs, err, all)
			}
		}
	})
}

// bare reports whether d is a type with interfaces and nothing after them. The
// engine takes the definition that follows one for part of it. A type of a
// supergraph has fields.
func bare(d Definition) bool {
	return len(d.Interfaces) > 0 && len(d.Directives)+len(d.Fields) == 0
}

// FuzzParseSchema: a type system document this package reads is written so
// that it reads the same, and the engine's parser reads what is written.
func FuzzParseSchema(f *testing.F) {
	f.Add(`schema @link(url: "a") { query: Q } type Q implements A & B @k(f: "id") { "d" a(b: [Int!]! = [1]): S! }`)
	f.Add(`enum E { "d" A @x B } input I { a: E = A } union U = | A | B directive @d(a: Int) repeatable on FIELD | OBJECT`)
	f.Add(`extend type T { a: Int } extend schema @x scalar S @s`)
	f.Add(`"""d""" interface N { id: ID! }`)
	f.Add(`directive @a on QUERY | MUTATION | SUBSCRIPTION | FRAGMENT_DEFINITION | FRAGMENT_SPREAD | INLINE_FRAGMENT | VARIABLE_DEFINITION | SCHEMA | SCALAR | FIELD_DEFINITION | ARGUMENT_DEFINITION | INTERFACE | UNION | ENUM | ENUM_VALUE | INPUT_OBJECT | INPUT_FIELD_DEFINITION`)
	f.Add(`extend scalar S @s extend interface I implements J extend union U = A extend enum E { A } extend input N { a: Int } extend type T`)
	f.Fuzz(func(t *testing.T, src string) {
		s, err := ParseSchema(src)
		if err != nil {
			return
		}
		text := string(AppendSchema(nil, s.Definitions))
		again, err := ParseSchema(text)
		if err != nil {
			t.Fatalf("the written form %q of %q does not parse: %v", text, src, err)
		}
		if got := string(AppendSchema(nil, again.Definitions)); got != text {
			t.Fatalf("the written form %q reads as %q", text, got)
		}
		if _, report := astparser.ParseGraphqlDocumentString(text); report.HasErrors() && !slices.ContainsFunc(s.Definitions, bare) {
			t.Fatalf("the engine refuses the written form %q: %v", text, report)
		}
	})
}
