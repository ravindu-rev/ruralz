// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"fmt"
	"strings"
	"testing"
)

// TestMerge holds the cases of "Field Selection Merging" of the GraphQL
// specification: what one name selects twice in one object is one thing, and
// what it selects in two objects at one place looks alike.
func TestMerge(t *testing.T) {
	s := rules(t)
	const node = `{ node(id: 1) { %s } }`
	for _, tc := range []struct {
		name, document, at string
	}{
		{"one field twice", `{ product(id: 1) { id id a: title a: title } }`, ""},
		{"two fields under one name", `{ product(id: 1) { a: title a: name } }`, "a: name"},
		{"a field under the name of another", `{ product(id: 1) { title title: name } }`, "title: name"},
		{"the same arguments", `{ product(id: 1) { price(currency: EUR) price(currency: EUR) } }`, ""},
		{"arguments in another order", `{ product(id: 1, region: US) { id } product(region: US, id: 1) { title } }`, ""},
		{"input fields in another order", `{ products(filter: {must: true, min: 1}) { id } products(filter: {min: 1, must: true}) { id } }`, ""},
		{"other arguments", `{ product(id: 1) { price(currency: EUR) price(currency: USD) } }`, "price(currency: USD)"},
		{"arguments and none", `{ product(id: 1) { price(currency: EUR) price } }`, "price }"},
		{"another variable", `query ($a: ID!, $b: ID!) { product(id: $a) { id } product(id: $b) { id } }`, "product(id: $b)"},
		{"below a field selected twice", `{ product(id: 1) { a: title } product(id: 1) { a: name } }`, "a: name"},
		{"below two fields of one name", `{ x: product(id: 1) { id } x: products { id } }`, "x: products"},
		{"by a fragment", `{ product(id: 1) { a: title ...F } } fragment F on Product { a: name }`, "a: name"},
		{"by two spreads of fragments", `{ product(id: 1) { ...F ...G } } fragment F on Product { a: title } fragment G on Product { a: name }`, "a: name"},
		{"by an interface and its object", fmt.Sprintf(node, `a: id ... on Product { a: title }`), "a: title"},
		{"by an interface within the object", `{ product(id: 1) { a: title ... on Node { a: id } } }`, "a: id"},

		{"in two objects", fmt.Sprintf(node, `... on Product { price(currency: EUR) } ... on Order { price: id }`), "price: id"},
		{"in two objects of one shape", fmt.Sprintf(node, `... on Product { a: name } ... on Order { a: title }`), ""},
		{"in two objects, one without null", fmt.Sprintf(node, `... on Product { a: title } ... on Order { a: title }`), "a: title }"},
		{"in two objects of two scalars", fmt.Sprintf(node, `... on Product { weight } ... on Order { weight }`), "weight }"},
		{"a list and one value", fmt.Sprintf(node, `... on Product { a: tags } ... on Order { a: name }`), "a: name"},
		{"objects and a scalar", fmt.Sprintf(node, `... on Product { a: related { id } } ... on Order { a: name }`), "a: name"},
		{"objects of two types", fmt.Sprintf(node, `... on Product { a: related { id } } ... on Order { a: lines { title } }`), ""},
		{"below objects of two types", `{ pet { ... on Cat { owner { a: name } } ... on Dog { owner { a: title } } } }`, "a: title"},
		{"below objects of two types, of one shape", `{ pet { ... on Cat { owner { a: name } } ... on Dog { owner { a: name } } } }`, ""},
		{"apart above and one below", `{ pet { ... on Cat { owner { a: name } } ... on Dog { owner { a: name(upper: true) } } } }`, ""},
		{"one above and two below", `{ node(id: 1) { ... on Order { product { a: name } } ... on Order { product { a: name(upper: true) } } } }`, "a: name(upper"},
		{"an interface above two objects", `{ node(id: 1) { ... on Node { ... on Product { a: name } } ... on Order { a: title } } }`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.PrepareAny(mustOperation(t, tc.document), limits(), budget())
			if tc.at == "" {
				if err != nil {
					t.Fatalf("PrepareAny(%s) = %v, want none", tc.document, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("PrepareAny(%s) = nil, want %q", tc.document, messageMerge)
			}
			if message, at := place(t, tc.document, err); message != messageMerge || !strings.HasPrefix(at, tc.at) {
				t.Errorf("PrepareAny(%s) = %q at %q, want %q at %q", tc.document, message, at, messageMerge, tc.at)
			}
		})
	}
}

// TestMergeWork checks that the comparisons of a document made to need many
// stay near the number of its fields. At each level of it one field goes on by
// each of three objects and all others by their interface, so a checker that
// follows the objects of every level compares sets of fields three to the
// power of the levels times. Two fields differ nevertheless, and only the
// level at the root, which is compared last, keeps them apart.
func TestMergeWork(t *testing.T) {
	const levels = 11
	s := mustRead(t, compose("", `
type Query @join__type(graph: A) { n: N }
interface N @join__type(graph: A) { n(a: Int): N }
type X implements N @join__type(graph: A) @join__implements(graph: A, interface: "N") { n(a: Int): N }
type Y implements N @join__type(graph: A) @join__implements(graph: A, interface: "N") { n(a: Int): N }
type Z implements N @join__type(graph: A) @join__implements(graph: A, interface: "N") { n(a: Int): N }
`, "a"))
	group := func(value int) string {
		var b strings.Builder
		for level := range levels {
			for _, on := range []string{"X", "Y", "Z"} {
				b.WriteString(strings.Repeat("n { ", level) + "... on " + on + " { n { " + strings.Repeat("n { ", levels-level-1))
				fmt.Fprintf(&b, "n(a: %d) { __typename }", value)
				b.WriteString(strings.Repeat(" }", levels+1) + " ")
			}
		}
		return b.String()
	}
	compare := func(document string) (*merger, error) {
		o := mustOperation(t, document)
		c := newChecker(s.schema, o, budget())
		if err := c.document(); err != nil {
			t.Fatal(err)
		}
		m := newMerger(c)
		err := m.check()
		t.Logf("%d fields, %d compared", o.Size.Fields, m.compared)
		if most := 100 * o.Size.Fields; m.compared > most {
			t.Errorf("compared %d uses of %d fields, want at most %d", m.compared, o.Size.Fields, most)
		}
		return m, err
	}
	two := func(on string) string {
		return "{ n { ... on X { n { " + group(1) + "} } ... on " + on + " { n { " + group(2) + "} } } }"
	}
	if m, err := compare(two("Y")); err != nil || m.compared == 0 {
		t.Errorf("check = %v after %d comparisons, want none after some", err, m.compared)
	}
	if _, err := compare(two("N")); err == nil {
		t.Error("check = nil for fields that meet, want an error")
	}
}
