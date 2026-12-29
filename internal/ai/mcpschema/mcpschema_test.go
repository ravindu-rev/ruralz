// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mcpschema

import (
	"encoding/json"
	"reflect"
	"testing"
)

// decode returns the value of a JSON text.
func decode(t *testing.T, text string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return v
}

func TestIsObject(t *testing.T) {
	for _, tc := range []struct {
		name, schema string
		want         bool
	}{
		{"an object root", `{"type":"object","properties":{}}`, true},
		{"another type", `{"type":"array"}`, false},
		{"a list of types, which is not the one MCP asks for", `{"type":["object"]}`, false},
		{"no type", `{"properties":{}}`, false},
		{"a reference to an object", `{"$ref":"#/$defs/a","$defs":{"a":{"type":"object"}}}`, false},
		{"a boolean schema", `true`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsObject(decode(t, tc.schema)); got != tc.want {
				t.Errorf("IsObject(%s) = %v, want %v", tc.schema, got, tc.want)
			}
		})
	}
}

// TestInQuery checks which methods have the arguments of a tool in the query.
func TestInQuery(t *testing.T) {
	for method, want := range map[string]bool{
		"GET": true, "HEAD": true, "DELETE": true, "POST": false, "PUT": false, "PATCH": false, "OPTIONS": false, "get": false, "": false,
	} {
		if got := InQuery(method); got != want {
			t.Errorf("InQuery(%q) = %v, want %v", method, got, want)
		}
	}
}

// TestParams holds Params to the rules MCP sets for x-mcp-header: each
// case is one rule, met or broken.
func TestParams(t *testing.T) {
	for _, tc := range []struct {
		name, schema string
		params       []Param
		faults       []Fault
	}{
		{
			name: "every primitive type, at the top and nested",
			schema: `{"type":"object","properties":{
				"region":{"type":"string","x-mcp-header":"Region"},
				"page":{"type":"integer","x-mcp-header":"Page"},
				"filter":{"type":"object","properties":{"open":{"type":"boolean","x-mcp-header":"Filter-Open"}}}}}`,
			params: []Param{
				{Header: "Filter-Open", Type: "boolean", Path: []string{"filter", "open"}},
				{Header: "Page", Type: "integer", Path: []string{"page"}},
				{Header: "Region", Type: "string", Path: []string{"region"}},
			},
		},
		{name: "a schema without annotations", schema: `{"type":"object","properties":{"id":{"type":"string"}}}`},
		{name: "a boolean schema", schema: `true`},
		{
			name:   "an empty annotation",
			schema: `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":""}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "it is not a non-empty string"}},
		},
		{
			name:   "an annotation that is no string",
			schema: `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":true}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "it is not a non-empty string"}},
		},
		{
			name:   "an annotation with a space",
			schema: `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"My Region"}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "it holds a byte that no header field name has"}},
		},
		{
			name:   "an annotation with a line feed",
			schema: `{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"Region\nX"}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "it holds a byte that no header field name has"}},
		},
		{
			name: "two annotations that differ in letter case only",
			schema: `{"type":"object","properties":{
				"a":{"type":"string","x-mcp-header":"Region"},"b":{"type":"string","x-mcp-header":"region"}}}`,
			params: []Param{{Header: "Region", Type: "string", Path: []string{"a"}}},
			faults: []Fault{{"/properties/b/x-mcp-header", "it repeats the annotation at /properties/a/x-mcp-header, letter case aside"}},
		},
		{
			name:   "a number",
			schema: `{"type":"object","properties":{"a":{"type":"number","x-mcp-header":"A"}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "its parameter is not of type string, integer or boolean"}},
		},
		{
			name:   "an object",
			schema: `{"type":"object","properties":{"a":{"type":"object","x-mcp-header":"A"}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "its parameter is not of type string, integer or boolean"}},
		},
		{
			name:   "a list of types, which clients refuse too",
			schema: `{"type":"object","properties":{"a":{"type":["string","null"],"x-mcp-header":"A"}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "its parameter is not of type string, integer or boolean"}},
		},
		{
			name:   "no type",
			schema: `{"type":"object","properties":{"a":{"enum":["x"],"x-mcp-header":"A"}}}`,
			faults: []Fault{{"/properties/a/x-mcp-header", "its parameter is not of type string, integer or boolean"}},
		},
		{
			name:   "the root",
			schema: `{"type":"object","x-mcp-header":"A"}`,
			faults: []Fault{{"/x-mcp-header", "it is on the root of the schema, which is no parameter"}},
		},
		{
			name:   "the items of an array",
			schema: `{"type":"object","properties":{"a":{"type":"array","items":{"type":"string","x-mcp-header":"A"}}}}`,
			faults: []Fault{{"/properties/a/items/x-mcp-header", "it is on a schema that properties alone do not reach from the root"}},
		},
		{
			name:   "a property below the items of an array",
			schema: `{"type":"object","properties":{"a":{"type":"array","items":{"type":"object","properties":{"b":{"type":"string","x-mcp-header":"A"}}}}}}`,
			faults: []Fault{{"/properties/a/items/properties/b/x-mcp-header", "it is on a schema that properties alone do not reach from the root"}},
		},
		{
			name:   "a branch of oneOf",
			schema: `{"type":"object","oneOf":[{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}]}`,
			faults: []Fault{{"/oneOf/0/properties/a/x-mcp-header", "it is on a schema that properties alone do not reach from the root"}},
		},
		{
			name:   "a conditional",
			schema: `{"type":"object","if":{},"then":{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}}`,
			faults: []Fault{{"/then/properties/a/x-mcp-header", "it is on a schema that properties alone do not reach from the root"}},
		},
		{
			name:   "a definition that $ref reaches",
			schema: `{"type":"object","properties":{"a":{"$ref":"#/$defs/r"}},"$defs":{"r":{"type":"string","x-mcp-header":"A"}}}`,
			faults: []Fault{{"/$defs/r/x-mcp-header", "it is on a schema that properties alone do not reach from the root"}},
		},
		{
			name:   "additionalProperties",
			schema: `{"type":"object","additionalProperties":{"type":"string","x-mcp-header":"A"}}`,
			faults: []Fault{{"/additionalProperties/x-mcp-header", "it is on a schema that properties alone do not reach from the root"}},
		},
		{
			name: "the name in a value and as a property, which is no annotation",
			schema: `{"type":"object","default":{"x-mcp-header":""},"examples":[{"x-mcp-header":""}],
				"properties":{"x-mcp-header":{"type":"string","const":{"x-mcp-header":""}}}}`,
		},
		{
			name:   "names a JSON Pointer escapes",
			schema: `{"type":"object","properties":{"a/b~c":{"type":"null","x-mcp-header":"A"}}}`,
			faults: []Fault{{"/properties/a~1b~0c/x-mcp-header", "its parameter is not of type string, integer or boolean"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params, faults := Params(decode(t, tc.schema))
			if !reflect.DeepEqual(params, tc.params) {
				t.Errorf("params = %+v, want %+v", params, tc.params)
			}
			if !reflect.DeepEqual(faults, tc.faults) {
				t.Errorf("faults = %+v, want %+v", faults, tc.faults)
			}
		})
	}
}

// TestParamsOwnTheirPaths checks that the paths of sibling parameters share
// no memory.
func TestParamsOwnTheirPaths(t *testing.T) {
	schema := decode(t, `{"type":"object","properties":{"p":{"type":"object","properties":{"q":{"type":"object","properties":{
		"a":{"type":"string","x-mcp-header":"A"},"b":{"type":"string","x-mcp-header":"B"},"c":{"type":"string","x-mcp-header":"C"}}}}}}}`)
	params, faults := Params(schema)
	if len(faults) != 0 || len(params) != 3 {
		t.Fatalf("Params = %+v, %+v, want three parameters", params, faults)
	}
	for i, last := range []string{"a", "b", "c"} {
		if want := []string{"p", "q", last}; !reflect.DeepEqual(params[i].Path, want) {
			t.Errorf("parameter %d has path %v, want %v", i, params[i].Path, want)
		}
	}
}
