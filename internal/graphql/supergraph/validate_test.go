// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"strings"
	"testing"
)

// TestRules holds a refused operation for each rule of the GraphQL
// specification that needs the schema, and next to it one that keeps the rule.
// at is the text the refusal points to.
func TestRules(t *testing.T) {
	s := rules(t)
	for _, tc := range []struct {
		name, document, message, at string
	}{
		{"field", `{ product(id: 1) { title } }`, "", ""},
		{"no such field", `{ product(id: 1) { title size } }`, messageNoField, "size"},
		{"field of another type of the interface", `{ node(id: 1) { title } }`, messageNoField, "title"},
		{"hidden field", `{ secret }`, messageNoField, "secret"},
		{"typename everywhere", `{ __typename pet { __typename } node(id: 1) { __typename } }`, "", ""},
		{"introspection under the query type alone", `mutation { rename(id: 1, name: "a") { __schema { queryType { name } } } }`, messageNoField, "__schema"},
		{"objects without fields", `{ product(id: 1) }`, messageNoSelection, "product"},
		{"fields of a scalar", `{ product(id: 1) { title { a } } }`, messageLeaf, "title"},
		{"fields of a typename", `{ __typename { a } }`, messageLeaf, "__typename"},
		{"no mutation type", `mutation { rename(id: 1, name: "a") { id } }`, "", ""},

		{"fragment", `{ node(id: 1) { ...F } } fragment F on Product { title }`, "", ""},
		{"fragment on no type", `{ node(id: 1) { ...F } } fragment F on Nothing { title }`, messageFragmentType, "fragment F"},
		{"fragment on a scalar", `{ node(id: 1) { ... on JSON { title } } }`, messageFragmentType, "... on JSON"},
		{"fragment on a hidden type", `{ node(id: 1) { ... on Ghost { id } } }`, messageFragmentType, "... on Ghost"},
		{"inline fragment without a type", `{ node(id: 1) { ... { id } } }`, "", ""},
		{"fragment on a type apart", `{ product(id: 1) { ... on Order { id } } }`, messageFragmentApart, "... on Order"},
		{"spread on a type apart", `{ pet { ...F } } fragment F on Node { id }`, messageFragmentApart, "...F"},
		{"interface in an object type", `{ product(id: 1) { ... on Node { id } } }`, "", ""},
		{"fault in a fragment", `{ node(id: 1) { ...F } } fragment F on Product { size }`, messageNoField, "size"},

		{"no such argument", `{ product(id: 1, size: 2) { id } }`, messageArgument, "size"},
		{"hidden argument", `{ echo(hidden: 1) }`, messageArgument, "hidden"},
		{"argument left out", `{ product { id } }`, messageNoArgument, "product"},
		{"argument with a default left out", `{ echo }`, "", ""},

		{"directive", `{ echo @upper(by: 2) @twice @twice(n: 1) }`, "", ""},
		{"no such directive", `{ echo @lower }`, messageDirective, "@lower"},
		{"directive on what no plan sends", `query @upper { echo }`, messageDirectivePlace, "@upper"},
		{"directive that no field takes", `query @live { echo }`, messageDirective, "@live"},
		{"directive of a definition", `{ echo @deprecated }`, messageDirectivePlace, "@deprecated"},
		{"directive on a variable", `query ($a: Int @upper) { echo(int: $a) }`, messageDirectivePlace, "@upper"},
		{"directive on a fragment", `{ ...F } fragment F on Query @upper { echo }`, messageDirectivePlace, "@upper"},
		{"directive on a spread", `{ ...F @upper } fragment F on Query { echo }`, messageDirectivePlace, "@upper"},
		{"directive on an inline fragment", `{ ... @upper { echo } }`, messageDirectivePlace, "@upper"},
		{"directive twice", `{ echo @upper @upper }`, messageDirectiveTwice, "@upper }"},
		{"no such argument of a directive", `{ echo @upper(on: 2) }`, messageArgument, "on"},
		{"hidden argument of a directive", `{ echo @upper(hidden: 2) }`, messageArgument, "hidden"},
		{"skip without its argument", `{ echo @skip }`, messageNoArgument, "@skip"},
		{"skip with no Boolean", `{ echo @skip(if: 1) }`, messageBoolean, "1"},
		{"defer", `{ product(id: 1) { ... @defer { id } } }`, messageDirective, "@defer"},
		{"stream", `{ products { tags @stream } }`, messageDirective, "@stream"},
		{"directive of the engine", `{ echo @__defer_internal }`, messageDirective, "@__defer_internal"},

		{"Int", `{ echo(int: -2147483648) }`, "", ""},
		{"Int past 32 bits", `{ echo(int: 2147483648) }`, messageInt, "2147483648"},
		{"Int with a point", `{ echo(int: 1.0) }`, messageInt, "1.0"},
		{"Int as a string", `{ echo(int: "1") }`, messageInt, `"1"`},
		{"Float", `{ echo(float: 1) a: echo(float: 1.5e3) }`, "", ""},
		{"Float past 64 bits", `{ echo(float: 1e400) }`, messageFloat, "1e400"},
		{"Float as a string", `{ echo(float: "1") }`, messageFloat, `"1"`},
		{"String", `{ echo(string: "a") a: echo(string: """b""") }`, "", ""},
		{"String as a number", `{ echo(string: 1) }`, messageString, "1"},
		{"String as an enum", `{ echo(string: a) }`, messageString, "a)"},
		{"Boolean as a string", `{ echo(boolean: "true") }`, messageBoolean, `"true"`},
		{"ID", `{ echo(id: "a") a: echo(id: 12345678901234567890) }`, "", ""},
		{"ID with a point", `{ echo(id: 1.5) }`, messageID, "1.5"},
		{"scalar of the graph", `{ echo(json: {a: [1, 2.5, "c", D, null, true]}) }`, "", ""},
		{"enum", `{ product(id: 1, region: US) { id } }`, "", ""},
		{"no such enum value", `{ product(id: 1, region: ASIA) { id } }`, messageEnum, "ASIA"},
		{"hidden enum value", `{ product(id: 1, region: MOON) { id } }`, messageEnum, "MOON"},
		{"enum as a string", `{ product(id: 1, region: "US") { id } }`, messageEnum, `"US"`},
		{"null", `{ echo(int: null) }`, "", ""},
		{"null without null", `{ product(id: null) { id } }`, messageNull, "null"},
		{"null in a place with a default", `{ echo(need: null) }`, messageNull, "null"},

		{"list", `{ strict(ints: [1, 2]) }`, "", ""},
		{"one value for a list", `{ strict(ints: 1) a: echo(list: 1) b: echo(list: [1, [2]]) }`, "", ""},
		{"wrong element", `{ strict(ints: [1, "2"]) }`, messageInt, `"2"`},
		{"null element", `{ strict(ints: [null]) }`, messageNull, "null"},

		{"input object", `{ products(filter: {must: true, not: {must: false, min: 2}}) { id } }`, "", ""},
		{"input object as a string", `{ products(filter: "a") { id } }`, messageObject, `"a"`},
		{"no such input field", `{ products(filter: {must: true, size: 1}) { id } }`, messageInputField, "size"},
		{"input field left out", `{ products(filter: {name: "a"}) { id } }`, messageNoInputField, "{name"},
		{"wrong input field", `{ products(filter: {must: 1}) { id } }`, messageBoolean, "1"},
		{"one of", `{ find(by: {id: 1}) { id } }`, "", ""},
		{"none of", `{ find(by: {}) { id } }`, messageOneOf, "{}"},
		{"two of", `{ find(by: {id: 1, name: "a"}) { id } }`, messageOneOf, "{id"},
		{"null of", `{ find(by: {id: null}) { id } }`, messageOneOf, "{id"},
		{"one of, by a variable", `query ($a: ID!) { find(by: {id: $a}) { id } }`, "", ""},
		{"one of, by a variable that may be null", `query ($a: ID) { find(by: {id: $a}) { id } }`, messagePosition, "$a}"},

		{"variable", `query ($a: Int, $b: [ID!]!) { echo(int: $a) products(ids: $b) { id } }`, "", ""},
		{"variable of no type", `query ($a: Nothing) { echo(int: $a) }`, messageVariableType, "$a: N"},
		{"variable of an output type", `query ($a: Product) { echo(int: $a) }`, messageVariableType, "$a: P"},
		{"undeclared variable", `{ echo(int: $a) }`, messageUndeclared, "$a"},
		{"undeclared variable in a fragment", `query ($a: Int) { echo(int: $a) ...F } fragment F on Query { b: echo(int: $b) }`, messageUndeclared, "$b"},
		{"undeclared variable in a scalar of the graph", `{ echo(json: {a: [$a]}) }`, messageUndeclared, "$a"},
		{"unused variable", `query ($a: Int, $b: Int) { echo(int: $a) }`, messageUnused, "$b"},
		{"variable used in a directive alone", `query ($a: Boolean!) { echo @skip(if: $a) }`, "", ""},
		{"variable used in a scalar of the graph alone", `query ($a: Int) { echo(json: {a: [$a]}) }`, "", ""},
		{"variable of another type", `query ($a: Float) { echo(int: $a) }`, messagePosition, "$a) }"},
		{"list for one value", `query ($a: [Int]) { echo(int: $a) }`, messagePosition, "$a) }"},
		{"one value for a list by a variable", `query ($a: Int!) { strict(ints: $a) }`, messagePosition, "$a) }"},
		{"variable in a list", `query ($a: Int!) { strict(ints: [$a]) }`, "", ""},
		{"list that may hold null", `query ($a: [Int]!) { strict(ints: $a) }`, messagePosition, "$a) }"},
		{"variable that may be null", `query ($a: ID) { product(id: $a) { id } }`, messagePosition, "$a) {"},
		{"variable with a default", `query ($a: ID = 1) { product(id: $a) { id } }`, "", ""},
		{"variable with the default null", `query ($a: ID = null) { product(id: $a) { id } }`, messagePosition, "$a) {"},
		{"variable in a place with a default", `query ($a: Int) { echo(need: $a) }`, "", ""},
		{"variable in a list without null", `query ($a: Int) { strict(ints: [$a]) }`, messagePosition, "$a]"},
		{"variable in an input field with a default", `query ($a: Float) { products(filter: {must: true, min: $a}) { id } }`, "", ""},
		{"wrong default", `query ($a: Int = "1") { echo(int: $a) }`, messageInt, `"1"`},
		{"null as the default", `query ($a: Int! = null) { echo(int: $a) }`, messageNull, "null"},

		{"subscription", `subscription { renamed { id } }`, "", ""},
		{"subscription to one field twice", `subscription { renamed { id } ...F } fragment F on Subscription { renamed { title } }`, "", ""},
		{"subscription to two fields", `subscription { renamed { id } priced { id } }`, messageOneRoot, "priced"},
		{"subscription to two fields by a fragment", `subscription { renamed { id } ...F } fragment F on Subscription { priced { id } }`, messageOneRoot, "priced"},
		{"subscription to a typename", `subscription { __typename }`, messageOneRoot, "__typename"},
		{"subscription with a condition", `subscription ($a: Boolean!) { renamed @skip(if: $a) { id } }`, messageConditionalRoot, "renamed"},
		{"subscription with a condition in a fragment", `subscription { ... on Subscription { ... @include(if: true) { renamed { id } } } }`, messageConditionalRoot, "... @include"},
		{"subscription with a condition below", `subscription ($a: Boolean!) { renamed { id @skip(if: $a) } }`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := mustOperation(t, tc.document)
			_, err := s.PrepareAny(o, limits(), budget())
			if tc.message == "" {
				if err != nil {
					t.Fatalf("PrepareAny(%s) = %v, want none", tc.document, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("PrepareAny(%s) = nil, want %q", tc.document, tc.message)
			}
			if message, at := place(t, tc.document, err); message != tc.message || !strings.HasPrefix(at, tc.at) {
				t.Errorf("PrepareAny(%s) = %q at %q, want %q at %q", tc.document, message, at, tc.message, tc.at)
			}
			if _, again := s.Prepare(o, nil, limits(), budget()); again == nil || again.Error() != err.Error() {
				t.Errorf("Prepare = %v, want %v as PrepareAny", again, err)
			}
		})
	}
	bare := mustRead(t, compose("", "type Query @join__type(graph: A) { a: Int }", "a"))
	for _, document := range []string{`mutation { a }`, `subscription { a }`} {
		_, err := bare.PrepareAny(mustOperation(t, document), limits(), budget())
		if err == nil {
			t.Fatalf("PrepareAny(%s) = nil, want %q", document, messageNoRoot)
		}
		if message, at := place(t, document, err); message != messageNoRoot || at != document {
			t.Errorf("PrepareAny(%s) = %q at %q, want %q at the operation", document, message, at, messageNoRoot)
		}
	}
}
