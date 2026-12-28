// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"strings"
	"testing"
)

// TestVariables holds the values of a request's variables: what each type
// takes, how it goes on to a subgraph, and what is refused. at is the text of
// the operation that a refusal points to.
func TestVariables(t *testing.T) {
	s := rules(t)
	echo := func(name, typ string) string { return "query ($a: " + typ + ") { echo(" + name + ": $a) }" }
	const filter = `query ($a: Filter) { products(filter: $a) { id } }`
	const by = `query ($a: By!) { find(by: $a) { id } }`
	for _, tc := range []struct {
		name, document, variables, want, message, at string
	}{
		{name: "none given", document: echo("int", "Int"), variables: ``, want: `{}`},
		{name: "null for none", document: echo("int", "Int"), variables: `null`, message: messageVariables, at: "query"},
		{name: "a list for the object", document: echo("int", "Int"), variables: `[1]`, message: messageVariables, at: "query"},
		{name: "no JSON", document: echo("int", "Int"), variables: `{"a":`, message: messageVariables, at: "query"},
		{name: "a member twice", document: echo("int", "Int"), variables: `{"a": 1, "a": 2}`, message: messageVariables, at: "query"},
		{name: "a member of no variable", document: echo("int", "Int"), variables: `{"b": {"c": [1]}, "a": 1}`, want: `{"a":1}`},

		{name: "Int", document: echo("int", "Int"), variables: `{"a": 2147483647}`, want: `{"a":2147483647}`},
		{name: "smallest Int", document: echo("int", "Int"), variables: `{"a": -2147483648}`, want: `{"a":-2147483648}`},
		{name: "Int past 32 bits", document: echo("int", "Int"), variables: `{"a": 2147483648}`, message: messageVariable, at: "$a: Int"},
		{name: "Int below 32 bits", document: echo("int", "Int"), variables: `{"a": -2147483649}`, message: messageVariable, at: "$a: Int"},
		{name: "Int with a point", document: echo("int", "Int"), variables: `{"a": 1.0}`, want: `{"a":1}`},
		{name: "Int with an exponent", document: echo("int", "Int"), variables: `{"a": 12e2}`, want: `{"a":1200}`},
		{name: "Int with a fraction", document: echo("int", "Int"), variables: `{"a": 1.5}`, message: messageVariable, at: "$a: Int"},
		{name: "Int as a string", document: echo("int", "Int"), variables: `{"a": "1"}`, message: messageVariable, at: "$a: Int"},
		{name: "Int as a Boolean", document: echo("int", "Int"), variables: `{"a": true}`, message: messageVariable, at: "$a: Int"},
		{name: "null for an Int", document: echo("int", "Int"), variables: `{"a": null}`, want: `{"a":null}`},

		{name: "Float", document: echo("float", "Float"), variables: `{"a": 1.50}`, want: `{"a":1.50}`},
		{name: "whole number for a Float", document: echo("float", "Float"), variables: `{"a": 3}`, want: `{"a":3}`},
		{name: "Float past 64 bits", document: echo("float", "Float"), variables: `{"a": 1e999}`, message: messageVariable, at: "$a: Float"},
		{name: "Float as a string", document: echo("float", "Float"), variables: `{"a": "1.5"}`, message: messageVariable, at: "$a: Float"},

		{name: "String", document: echo("string", "String"), variables: `{"a": "\u00e9\n\"x"}`, want: `{"a":"é\n\"x"}`},
		{name: "String as a number", document: echo("string", "String"), variables: `{"a": 1}`, message: messageVariable, at: "$a: String"},
		{name: "Boolean", document: echo("boolean", "Boolean"), variables: `{"a": false}`, want: `{"a":false}`},
		{name: "Boolean as a number", document: echo("boolean", "Boolean"), variables: `{"a": 0}`, message: messageVariable, at: "$a: Boolean"},
		{name: "Boolean as a string", document: echo("boolean", "Boolean"), variables: `{"a": "true"}`, message: messageVariable, at: "$a: Boolean"},

		{name: "ID", document: echo("id", "ID"), variables: `{"a": "x1"}`, want: `{"a":"x1"}`},
		{name: "number for an ID", document: echo("id", "ID"), variables: `{"a": 9007199254740993}`, want: `{"a":"9007199254740993"}`},
		{name: "number with a point for an ID", document: echo("id", "ID"), variables: `{"a": 12.0}`, want: `{"a":"12"}`},
		{name: "fraction for an ID", document: echo("id", "ID"), variables: `{"a": 1.5}`, message: messageVariable, at: "$a: ID"},
		{name: "number that is not exact for an ID", document: echo("id", "ID"), variables: `{"a": 1e30}`, message: messageVariable, at: "$a: ID"},
		{name: "Boolean for an ID", document: echo("id", "ID"), variables: `{"a": true}`, message: messageVariable, at: "$a: ID"},

		{name: "scalar of the graph", document: echo("json", "JSON"), variables: `{"a": {"b" : [1.0, "c", null, {}], "d": -0}}`, want: `{"a":{"b":[1.0,"c",null,{}],"d":-0}}`},

		{name: "enum", document: `query ($a: Region) { product(id: 1, region: $a) { id } }`, variables: `{"a": "US"}`, want: `{"v1":"1","a":"US"}`},
		{name: "no such enum value", document: `query ($a: Region) { product(id: 1, region: $a) { id } }`, variables: `{"a": "ASIA"}`, message: messageVariable, at: "$a: Region"},
		{name: "hidden enum value", document: `query ($a: Region) { product(id: 1, region: $a) { id } }`, variables: `{"a": "MOON"}`, message: messageVariable, at: "$a: Region"},
		{name: "number for an enum", document: `query ($a: Region) { product(id: 1, region: $a) { id } }`, variables: `{"a": 1}`, message: messageVariable, at: "$a: Region"},

		{name: "null for a type without null", document: echo("int", "Int!"), variables: `{"a": null}`, message: messageVariableNull, at: "$a: Int!"},
		{name: "no value for a type without null", document: echo("int", "Int!"), variables: `{}`, message: messageVariableGiven, at: "$a: Int!"},
		{name: "default", document: echo("int", "Int! = 7"), variables: `{}`, want: `{"a":7}`},
		{name: "value for the default", document: echo("int", "Int! = 7"), variables: `{"a": 8}`, want: `{"a":8}`},
		{name: "null for the default", document: echo("int", "Int = 7"), variables: `{"a": null}`, want: `{"a":null}`},
		{name: "null for the default in a place without null", document: `query ($a: ID = "x") { product(id: $a) { id } }`, variables: `{"a": null}`, message: messageVariableNull, at: "$a) {"},
		{name: "null in a place with a default", document: echo("need", "Int"), variables: `{"a": null}`, message: messageVariableNull, at: "$a) }"},
		{name: "no value in a place with a default", document: echo("need", "Int"), variables: `{}`, want: `{}`},
		{name: "default that is a list of one", document: echo("list", "[[Int]] = 3"), variables: `{}`, want: `{"a":[[3]]}`},
		{name: "default that is an ID", document: echo("id", "ID = 3"), variables: `{}`, want: `{"a":"3"}`},
		{name: "default that is an object", document: `query ($a: Filter = {must: true, regions: EU, name: "é"}) { products(filter: $a) { id } }`, variables: `{}`, want: `{"a":{"must":true,"regions":["EU"],"name":"é"}}`},

		{name: "list", document: echo("list", "[[Int]]"), variables: `{"a": [[1, null], null, []]}`, want: `{"a":[[1,null],null,[]]}`},
		{name: "one value for a list", document: echo("list", "[[Int]]"), variables: `{"a": 1}`, want: `{"a":[[1]]}`},
		{name: "one value for an inner list", document: echo("list", "[[Int]]"), variables: `{"a": [1, [2]]}`, want: `{"a":[[1],[2]]}`},
		{name: "null for a list", document: echo("list", "[[Int]]"), variables: `{"a": null}`, want: `{"a":null}`},
		{name: "wrong element", document: echo("list", "[[Int]]"), variables: `{"a": [[1, "2"]]}`, message: messageVariable, at: "$a: [[Int]]"},
		{name: "null element", document: `query ($a: [Int!]!) { strict(ints: $a) }`, variables: `{"a": [1, null]}`, message: messageVariable, at: "$a: [Int!]!"},

		{name: "input object", document: filter, variables: `{"a": {"must": true, "not": {"must": false, "min": 1}, "regions": "US"}}`, want: `{"a":{"must":true,"not":{"must":false,"min":1},"regions":["US"]}}`},
		{name: "input object as a string", document: filter, variables: `{"a": "b"}`, message: messageVariable, at: "$a: Filter"},
		{name: "input object as a list", document: filter, variables: `{"a": [{"must": true}]}`, message: messageVariable, at: "$a: Filter"},
		{name: "no such input field", document: filter, variables: `{"a": {"must": true, "size": 1}}`, message: messageVariable, at: "$a: Filter"},
		{name: "input field left out", document: filter, variables: `{"a": {"name": "b"}}`, message: messageVariable, at: "$a: Filter"},
		{name: "null for an input field without null", document: filter, variables: `{"a": {"must": null}}`, message: messageVariable, at: "$a: Filter"},
		{name: "null for an input field with a default", document: filter, variables: `{"a": {"must": true, "min": null}}`, message: messageVariable, at: "$a: Filter"},
		{name: "fault in an inner input object", document: filter, variables: `{"a": {"must": true, "not": {}}}`, message: messageVariable, at: "$a: Filter"},

		{name: "one of", document: by, variables: `{"a": {"name": "b"}}`, want: `{"a":{"name":"b"}}`},
		{name: "none of", document: by, variables: `{"a": {}}`, message: messageVariable, at: "$a: By!"},
		{name: "two of", document: by, variables: `{"a": {"name": "b", "id": 1}}`, message: messageVariable, at: "$a: By!"},
		{name: "null of", document: by, variables: `{"a": {"name": null}}`, message: messageVariable, at: "$a: By!"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var given []byte
			if tc.variables != "" {
				given = []byte(tc.variables)
			}
			p, err := s.Prepare(mustOperation(t, tc.document), given, limits(), budget())
			if tc.message == "" {
				if err != nil {
					t.Fatalf("Prepare(%s, %s) = %v, want none", tc.document, tc.variables, err)
				}
				if got := object(t, p); got != tc.want {
					t.Errorf("Prepare(%s, %s) has the variables %s, want %s", tc.document, tc.variables, got, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("Prepare(%s, %s) = nil, want %q", tc.document, tc.variables, tc.message)
			}
			if message, at := place(t, tc.document, err); message != tc.message || !strings.HasPrefix(at, tc.at) {
				t.Errorf("Prepare(%s, %s) = %q at %q, want %q at %q", tc.document, tc.variables, message, at, tc.message, tc.at)
			}
		})
	}
}
