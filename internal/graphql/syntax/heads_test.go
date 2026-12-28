// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package syntax

import (
	"slices"
	"strings"
	"testing"
)

// headsOf returns the heads that src shows, up to what is wrong with it.
func headsOf(src string) ([]Head, error) {
	var hs []Head
	for h, err := range Heads(src) {
		if err != nil {
			return hs, err
		}
		hs = append(hs, h)
	}
	return hs, nil
}

// TestHeads: the operations a beginning of a document shows, and those whose
// name or type may still go on, which it does not.
func TestHeads(t *testing.T) {
	q, m, s := Query, Mutation, Subscription
	for _, c := range []struct {
		name string
		src  string
		want []Head
	}{
		{"nothing", "", nil},
		{"a type that may go on", "query", nil},
		{"a type before a space", "query ", nil},
		{"a name that may go on", "query Get", nil},
		{"a name before a space", "query Get ", []Head{{q, "Get"}}},
		{"a name before a brace", "mutation Get{", []Head{{m, "Get"}}},
		{"no name before variables", "subscription(", []Head{{s, ""}}},
		{"no name before a directive", "query@", []Head{{q, ""}}},
		{"shorthand", "{", []Head{{q, ""}}},
		{"a fragment first", "fragment query on query{query}query A{", []Head{{q, "A"}}},
		{"fields called like operations", "query A{query mutation{subscription}}mutation B{a", []Head{{q, "A"}, {m, "B"}}},
		{"braces in variables", `query A($a:I={k:"}"} $b:J={})@d(x:{y:{}}){a(o:{p:{}})}mutation B{`, []Head{{q, "A"}, {m, "B"}}},
		{"a description that may go on", `"about query A{`, nil},
		{"a description", `"about" query A{`, []Head{{q, "A"}}},
		{"a comment that may go on", "#query A{", nil},
		{"an empty string or a block string", `{a(s:""`, []Head{{q, ""}}},
		{"a block string", `{a(s:"""}query X{""")}query B{`, []Head{{q, ""}, {q, "B"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := headsOf(c.src)
			if err != nil || !slices.Equal(got, c.want) {
				t.Errorf("Heads(%q) = %v, %v, want %v", c.src, got, err, c.want)
			}
		})
	}
	if hs, err := headsOf("query A{;"); err == nil || !slices.Equal(hs, []Head{{q, "A"}}) {
		t.Errorf("Heads = %v, %v for a character that starts no token, want the error after the head before it", hs, err)
	}
	for h, err := range Heads("{a}query B{c};") {
		if err != nil || h != (Head{q, ""}) {
			t.Errorf("the first head is %v, %v", h, err)
		}
		// Nothing follows for a reader that wants no more.
		break
	}
}

// TestHeadsOfEveryBeginning: every beginning of a document shows the first of
// its operations, more of them the longer it is, and never an error.
func TestHeadsOfEveryBeginning(t *testing.T) {
	const doc = `"d" query A($a: [I!]! = [{k: "\u00e9\u{1F600}\uD83D\uDE00\n}{"}] @d(x: 1.5e-3)) @c { x: a(s: """}" \""" {""", n: -0) ... on T { b } ...F } # } query Z {
fragment F on T @i(o: {k: []}) { c }
mutation B { d }
subscription C { e }
`
	d, err := ParseExecutable(doc, 0)
	if err != nil {
		t.Fatal(err)
	}
	all := make([]Head, len(d.Operations))
	for i := range d.Operations {
		all[i] = Head{d.Operations[i].Type, d.Operations[i].Name}
	}
	seen := 0
	for i := range len(doc) + 1 {
		hs, err := headsOf(doc[:i])
		if err != nil {
			t.Fatalf("Heads of the first %d bytes: %v", i, err)
		}
		if len(hs) < seen || len(hs) > len(all) || !slices.Equal(hs, all[:len(hs)]) {
			t.Fatalf("Heads of the first %d bytes = %v after %d, of %v", i, hs, seen, all)
		}
		seen = len(hs)
	}
	if seen != len(all) {
		t.Errorf("the whole document shows %d operations, want %d", seen, len(all))
	}
}

// TestHeadsIsLinear: a beginning of any shape is read once, however deep.
func TestHeadsIsLinear(t *testing.T) {
	if hs, err := headsOf("query A" + strings.Repeat("{a", 1_000_000)); err != nil || len(hs) != 1 {
		t.Errorf("Heads of a million levels = %d heads, %v", len(hs), err)
	}
}
