// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"strings"
	"testing"
)

// shapes is a supergraph whose interfaces share some of their objects.
func shapes(t *testing.T) *Supergraph {
	t.Helper()
	return mustRead(t, compose("", `
type Query @join__type(graph: G) { i: I u: U a: A k: K v: V }
interface I @join__type(graph: G) { x: Int }
interface J @join__type(graph: G) { y: Int v: V }
interface K implements I @join__type(graph: G) @join__implements(graph: G, interface: "I") { x: Int z: Int }
interface L @join__type(graph: G) { w: Int }
type A implements I & J & L @join__type(graph: G) @join__implements(graph: G, interface: "I") @join__implements(graph: G, interface: "J") @join__implements(graph: G, interface: "L") { x: Int y: Int w: Int a: Int v: V }
type B implements I & K @join__type(graph: G) @join__implements(graph: G, interface: "I") @join__implements(graph: G, interface: "K") { x: Int z: Int b: Int }
type C implements J & L @join__type(graph: G) @join__implements(graph: G, interface: "J") @join__implements(graph: G, interface: "L") { y: Int w: Int v: V }
type D @join__type(graph: G) { d: Int }
union U @join__type(graph: G) @join__unionMember(graph: G, member: "A") @join__unionMember(graph: G, member: "B") @join__unionMember(graph: G, member: "C") = A | B | C
union V @join__type(graph: G) @join__unionMember(graph: G, member: "A") @join__unionMember(graph: G, member: "B") @join__unionMember(graph: G, member: "C") @join__unionMember(graph: G, member: "D") = A | B | C | D
union W @join__type(graph: G) @join__unionMember(graph: G, member: "C") @join__unionMember(graph: G, member: "D") = C | D
`, "g"))
}

// TestScopes holds the fragments that are left of an operation: none for what
// each object has, and each condition once.
func TestScopes(t *testing.T) {
	s := shapes(t)
	for _, tc := range []struct{ name, document, text string }{
		{"an interface of an object", `{ a { ... on I { x ... on J { y ... on U { ... on A { a } } } } } }`, `{ a { x y a } }`},
		{"an interface of an interface", `{ k { ... on I { x } z } }`, `{ k { x z } }`},
		{"an interface that is implied", `{ u { ... on K { ... on I { x } } } }`, `{ u { ... on K { x } } }`},
		{"an interface that is implied later", `{ u { ... on I { ... on K { z ... on I { x } } } } }`, `{ u { ... on K { z x } } }`},
		{"an interface that the type of the field implies", `{ k { ... on U { ... on I { x } } } }`, `{ k { x } }`},
		{"two interfaces", `{ i { ... on J { ... on I { x } } } }`, `{ i { ... on J { ... on I { x } } } }`},
		{"back to the type of the field and on", `{ i { ... on J { ... on I { ... on J { y } } } } }`, `{ i { ... on J { y } } }`},
		{"two interfaces in each order", `{ u { ... on I { ... on J { y } } ... on J { ... on I { ... on J { y } } } } }`, `{ u { ... on I { ... on J { y } } } }`},
		{"three interfaces in each order", `{ u { ... on L { ... on J { ... on I { x } } } ... on J { ... on L { ... on I { x } } } } }`, `{ u { ... on J { ... on L { ... on I { x } } } } }`},
		{"an object within interfaces", `{ u { ... on I { ... on J { ... on A { a } } } ... on A { x } } }`, `{ u { ... on A { a x } } }`},
		{"interfaces that repeat each other", `{ u { ` + strings.Repeat("... on I { ... on J { ", 90) + `y` + strings.Repeat(" } }", 90) + ` } }`, `{ u { ... on I { ... on J { y } } } }`},
		{"a union of all objects", `{ i { ... on U { __typename ... on J { y } } } }`, `{ i { __typename ... on J { y } } }`},
		{"a union of all objects that are left", `{ v { ... on I { ... on U { ... on I { x } } } } }`, `{ v { ... on I { x } } }`},
		{"a union of some objects", `{ v { ... on U { __typename ... on I { x } } } }`, `{ v { ... on U { __typename ... on I { x } } } }`},
		{"a union of some objects, with a field of each", `{ v { ... on U { ... on J { y v { ... on U { ... on L { w } } } } } } }`, `{ v { ... on U { ... on J { y v { ... on U { ... on L { w } } } } } } }`},
		{"a union within a union", `{ v { ... on U { ... on W { ... on U { ... on J { y } } } } } }`, `{ v { ... on U { ... on W { ... on J { y } } } } }`},
		{"a union of an object", `{ a { ... on U { ... on V { ... on A { a } } } } }`, `{ a { a } }`},
		{"a union without an object", `{ a { ... on V { ... on W { ... on J { y } } } __typename } }`, `{ a { __typename } }`},
		{"conditions that no object meets", `{ u { ... on K { ... on I { ... on J { y } } } __typename } }`, `{ u { __typename } }`},
		{"an object that a condition leaves out", `{ u { ... on I { ... on J { ... on C { w } } } } }`, `{ u { __internal_typename: __typename } }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := s.Prepare(mustOperation(t, tc.document), nil, limits(), budget())
			if err != nil {
				t.Fatalf("Prepare(%s) = %v, want none", tc.document, err)
			}
			if want := canonical(t, tc.text); p.Text != want {
				t.Errorf("Prepare(%s).Text = %s, want %s", tc.document, p.Text, want)
			}
		})
	}
}
