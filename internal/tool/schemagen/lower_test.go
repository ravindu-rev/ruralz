// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// jsonValue decodes JSON as the generator reads the rendered view, with
// numbers as written.
func jsonValue(t *testing.T, src string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(src))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return out
}

// lowerNode lowers the node src of the field F.spec against defs.
func lowerNode(t *testing.T, defs, src string) (map[string]any, *checks, error) {
	t.Helper()
	found := &checks{}
	l := &lowering{defs: jsonValue(t, defs), checks: found, levels: "ruralz/v1test"}
	out, err := l.value(jsonValue(t, src), "F.spec", 1)
	if len(l.inside) != 0 || l.level != 0 {
		t.Errorf("%v is still being inlined at level %d after the field", l.inside, l.level)
	}
	return out, found, err
}

// TestLowering checks every rule that turns the rendered view into a
// Kubernetes structural schema (docs/adr/0016-kubernetes-helm-and-crds.md).
func TestLowering(t *testing.T) {
	const defs = `{
	  "Name": {"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "A name."},
	  "Port": {"anyOf": [{"type": "integer", "minimum": 1}, {"type": "string", "pattern": "^[a-z]+$"}], "description": "A port."},
	  "Pair": {"type": "object", "additionalProperties": false, "required": ["name"],
	    "properties": {"name": {"$ref": "#/$defs/Name"}, "weight": {"type": "integer", "minimum": 0}}},
	  "Flat": {"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}}},
	  "Outer": {"type": "object", "additionalProperties": false, "properties": {"pair": {"$ref": "#/$defs/Pair"}, "again": {"$ref": "#/$defs/Pair"}}}
	}`
	cases := []struct{ name, in, want string }{
		{
			"a scalar keeps its constraints",
			`{"type": "string", "description": "D.", "enum": ["a", "b"], "pattern": "^.$", "minLength": 1, "maxLength": 2}`,
			`{"type": "string", "description": "D.", "enum": ["a", "b"], "pattern": "^.$", "minLength": 1, "maxLength": 2}`,
		},
		{
			"a number keeps its range",
			`{"type": "number", "minimum": 0, "maximum": 1.5}`,
			`{"type": "number", "minimum": 0, "maximum": 1.5}`,
		},
		{
			"a $ref is inlined and closed objects lose additionalProperties",
			`{"$ref": "#/$defs/Pair"}`,
			`{"type": "object", "required": ["name"], "properties": {
			  "name": {"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "A name."},
			  "weight": {"type": "integer", "minimum": 0}}}`,
		},
		{
			"one definition may stand in two places",
			`{"$ref": "#/$defs/Outer"}`,
			`{"type": "object", "properties": {
			  "pair": {"type": "object", "required": ["name"], "properties": {
			    "name": {"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "A name."}, "weight": {"type": "integer", "minimum": 0}}},
			  "again": {"type": "object", "required": ["name"], "properties": {
			    "name": {"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "A name."}, "weight": {"type": "integer", "minimum": 0}}}}}`,
		},
		{
			"the text beside a $ref wins over the definition's",
			`{"$ref": "#/$defs/Name", "description": "The name of this field."}`,
			`{"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "The name of this field."}`,
		},
		{
			"the narrower limit of a definition and its $ref holds",
			`{"$ref": "#/$defs/Name", "maxLength": 10, "minLength": 2}`,
			`{"type": "string", "pattern": "^[a-z]+$", "maxLength": 10, "minLength": 2, "description": "A name."}`,
		},
		{
			"a wider limit beside a $ref changes nothing",
			`{"$ref": "#/$defs/Name", "maxLength": 100}`,
			`{"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "A name."}`,
		},
		{
			"two patterns both hold",
			`{"$ref": "#/$defs/Name", "pattern": "^a"}`,
			`{"type": "string", "pattern": "^[a-z]+$", "allOf": [{"pattern": "^a"}], "maxLength": 63, "description": "A name."}`,
		},
		{
			"an integer or a string becomes int-or-string",
			`{"$ref": "#/$defs/Port", "maximum": 65535}`,
			`{"x-kubernetes-int-or-string": true, "anyOf": [{"type": "integer"}, {"type": "string"}],
			  "minimum": 1, "maximum": 65535, "pattern": "^[a-z]+$", "description": "A port."}`,
		},
		{
			"a default is text only",
			`{"type": "integer", "default": 100, "description": "The weight."}`,
			`{"type": "integer", "description": "The weight. Default: 100."}`,
		},
		{
			"a default of a field without text",
			`{"type": "string", "default": "50ms"}`,
			`{"type": "string", "description": "Default: \"50ms\"."}`,
		},
		{
			"an open object is stored whole",
			`{"type": "object", "properties": {"a": {"type": "string"}}}`,
			`{"type": "object", "x-kubernetes-preserve-unknown-fields": true, "properties": {"a": {"type": "string"}}}`,
		},
		{
			"a map keeps the schema of its values",
			`{"type": "object", "minProperties": 1, "additionalProperties": {"$ref": "#/$defs/Name"}}`,
			`{"type": "object", "minProperties": 1, "additionalProperties": {"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "A name."}}`,
		},
		{
			"a map list merges by its key",
			`{"type": "array", "minItems": 1, "items": {"$ref": "#/$defs/Pair"}, "x-ruralz-list": {"type": "map", "key": "name"}}`,
			`{"type": "array", "minItems": 1, "x-kubernetes-list-type": "map", "x-kubernetes-list-map-keys": ["name"],
			  "items": {"type": "object", "required": ["name"], "properties": {
			    "name": {"type": "string", "pattern": "^[a-z]+$", "maxLength": 63, "description": "A name."}, "weight": {"type": "integer", "minimum": 0}}}}`,
		},
		{
			"an orderedMap list merges by its key too",
			`{"type": "array", "items": {"type": "object", "additionalProperties": false, "required": ["n"], "properties": {"n": {"type": "integer"}}}, "x-ruralz-list": {"type": "orderedMap", "key": "n"}}`,
			`{"type": "array", "x-kubernetes-list-type": "map", "x-kubernetes-list-map-keys": ["n"],
			  "items": {"type": "object", "required": ["n"], "properties": {"n": {"type": "integer"}}}}`,
		},
		{
			"a set is replaced whole",
			`{"type": "array", "items": {"type": "string"}, "x-ruralz-list": {"type": "set"}}`,
			`{"type": "array", "items": {"type": "string"}, "x-kubernetes-list-type": "atomic"}`,
		},
		{
			"an atomic list is replaced whole",
			`{"type": "array", "items": {"type": "string"}, "x-ruralz-list": {"type": "atomic"}}`,
			`{"type": "array", "items": {"type": "string"}, "x-kubernetes-list-type": "atomic"}`,
		},
		{
			"a list without the keyword is atomic",
			`{"type": "array", "items": {"type": "array", "items": {"type": "integer"}}}`,
			`{"type": "array", "x-kubernetes-list-type": "atomic", "items": {"type": "array", "items": {"type": "integer"}, "x-kubernetes-list-type": "atomic"}}`,
		},
		{
			"exactly one of two fields",
			`{"$ref": "#/$defs/Flat", "allOf": [{"oneOf": [{"required": ["a"]}, {"required": ["b"]}]}]}`,
			`{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "has(self.a) != has(self.b)", "message": "exactly one of a, b is required"}]}`,
		},
		{
			"exactly one of three fields",
			`{"$ref": "#/$defs/Flat", "allOf": [{"oneOf": [{"required": ["a"]}, {"required": ["b"]}, {"required": ["c"]}]}]}`,
			`{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "(has(self.a) ? 1 : 0) + (has(self.b) ? 1 : 0) + (has(self.c) ? 1 : 0) == 1", "message": "exactly one of a, b, c is required"}]}`,
		},
		{
			"at least one of two fields",
			`{"$ref": "#/$defs/Flat", "allOf": [{"anyOf": [{"required": ["a"]}, {"required": ["b"]}]}]}`,
			`{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "has(self.a) || has(self.b)", "message": "at least one of a, b is required"}]}`,
		},
		{
			"at most one of two fields",
			`{"$ref": "#/$defs/Flat", "allOf": [{"not": {"required": ["a", "b"]}}]}`,
			`{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "!(has(self.a) && has(self.b))", "message": "at most one of a, b is allowed"}]}`,
		},
		{
			"at most one of three fields",
			`{"$ref": "#/$defs/Flat", "allOf": [{"not": {"anyOf": [{"required": ["a", "b"]}, {"required": ["a", "c"]}, {"required": ["b", "c"]}]}}]}`,
			`{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "(has(self.a) ? 1 : 0) + (has(self.b) ? 1 : 0) + (has(self.c) ? 1 : 0) <= 1", "message": "at most one of a, b, c is allowed"}]}`,
		},
		{
			"a field required when an enum has a value",
			`{"$ref": "#/$defs/Flat", "allOf": [{"if": {"properties": {"a": {"const": "x"}}, "required": ["a"]}, "then": {"required": ["b"]}}]}`,
			`{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "!(has(self.a) && self.a == 'x') || has(self.b)", "message": "b is required when a is x"}]}`,
		},
		{
			"a field required when a bool is true",
			`{"type": "object", "additionalProperties": false, "properties": {"on": {"type": "boolean"}, "b": {"type": "string"}},
			  "allOf": [{"if": {"properties": {"on": {"const": true}}, "required": ["on"]}, "then": {"required": ["b"]}}]}`,
			`{"type": "object", "properties": {"on": {"type": "boolean"}, "b": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "!(has(self.on) && self.on) || has(self.b)", "message": "b is required when on is true"}]}`,
		},
		{
			"a field required when a bool is false",
			`{"type": "object", "additionalProperties": false, "properties": {"on": {"type": "boolean"}, "b": {"type": "string"}},
			  "allOf": [{"if": {"properties": {"on": {"const": false}}, "required": ["on"]}, "then": {"required": ["b"]}}]}`,
			`{"type": "object", "properties": {"on": {"type": "boolean"}, "b": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "!(has(self.on) && !self.on) || has(self.b)", "message": "b is required when on is false"}]}`,
		},
		{
			"a rule names a field as Kubernetes escapes it",
			`{"type": "object", "additionalProperties": false, "properties": {"namespace": {"type": "string"}, "x-y": {"type": "string"}},
			  "allOf": [{"oneOf": [{"required": ["namespace"]}, {"required": ["x-y"]}]}]}`,
			`{"type": "object", "properties": {"namespace": {"type": "string"}, "x-y": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "has(self.__namespace__) != has(self.x__dash__y)", "message": "exactly one of namespace, x-y is required"}]}`,
		},
		{
			"x-ruralz-validations become x-kubernetes-validations",
			`{"$ref": "#/$defs/Flat", "x-ruralz-validations": [{"rule": "self.a != self.b", "message": "a and b differ"}, {"rule": "has(self.c)"}]}`,
			`{"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}, "c": {"type": "string"}},
			  "x-kubernetes-validations": [{"rule": "self.a != self.b", "message": "a and b differ"}, {"rule": "has(self.c)"}]}`,
		},
		{
			"keywords for diffs and rendering are dropped",
			`{"type": "string", "x-ruralz-impact": ["routing"], "x-ruralz-secret": true}`,
			`{"type": "string"}`,
		},
		{
			"a field another field gives its schema is stored whole",
			`{"type": "object", "additionalProperties": false, "properties": {"type": {"type": "string"}, "config": {"type": "object"}},
			  "allOf": [{"if": {"properties": {"type": {"const": "x"}}, "required": ["type"]}, "then": {"properties": {"config": {"$ref": "#/$defs/Flat"}}}}]}`,
			`{"type": "object", "properties": {"type": {"type": "string"}, "config": {"type": "object", "x-kubernetes-preserve-unknown-fields": true}}}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _, err := lowerNode(t, defs, c.in)
			if err != nil {
				t.Fatal(err)
			}
			if want := jsonValue(t, c.want); !reflect.DeepEqual(got, want) {
				g, _ := json.MarshalIndent(got, "", "  ")
				w, _ := json.MarshalIndent(want, "", "  ")
				t.Errorf("lowered to\n%s\nwant\n%s", g, w)
			}
		})
	}
}

// TestLoweringLeavesItsInput checks that lowering one kind does not change
// a definition the next one reads.
func TestLoweringLeavesItsInput(t *testing.T) {
	const defs = `{"P": {"type": "string", "pattern": "a", "allOf": [{"pattern": "b"}]}}`
	before := jsonValue(t, defs)
	l := &lowering{defs: jsonValue(t, defs), checks: &checks{}}
	node := jsonValue(t, `{"$ref": "#/$defs/P", "pattern": "c", "default": "abc"}`)
	for range 2 {
		out, err := l.value(node, "F", 1)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(asList(out["allOf"])); got != 2 {
			t.Errorf("%d further patterns, want 2", got)
		}
	}
	if !reflect.DeepEqual(l.defs, before) {
		t.Errorf("the definitions became %v", l.defs)
	}
}

// TestLoweringErrors checks that a shape without a form in a
// CustomResourceDefinition fails generation instead of losing a check.
func TestLoweringErrors(t *testing.T) {
	const defs = `{
	  "Self": {"type": "object", "additionalProperties": false, "properties": {"child": {"$ref": "#/$defs/Self"}}},
	  "A": {"type": "object", "additionalProperties": false, "properties": {"b": {"type": "array", "items": {"$ref": "#/$defs/B"}}}},
	  "B": {"type": "object", "additionalProperties": {"$ref": "#/$defs/A"}},
	  "Text": {"type": "string", "enum": ["a"]}
	}`
	cases := []struct{ name, in, want string }{
		{"a definition that holds itself", `{"$ref": "#/$defs/Self"}`, "F.spec.child: the definition Self holds itself (Self > Self)"},
		{"definitions that hold each other", `{"$ref": "#/$defs/A"}`, "F.spec.b[]{}: the definition A holds itself (A > B > A)"},
		{"a missing definition", `{"$ref": "#/$defs/Gone"}`, "no definition Gone"},
		{"an unknown keyword", `{"type": "string", "contentEncoding": "base64"}`, "the keyword contentEncoding has no form"},
		{"an unknown extension", `{"type": "string", "x-ruralz-new": true}`, "the keyword x-ruralz-new has no form"},
		{"no type", `{"description": "Anything."}`, "a value without a type"},
		{"several types", `{"type": ["string", "null"]}`, "has no form"},
		{"a type and alternatives", `{"type": "string", "anyOf": [{"type": "integer"}, {"type": "string"}]}`, "takes no alternatives"},
		{"alternatives in the wrong order", `{"anyOf": [{"type": "string"}, {"type": "integer"}]}`, "the alternatives of string and integer"},
		{"alternatives of objects", `{"anyOf": [{"type": "object"}, {"type": "string"}]}`, "the alternatives of object and string"},
		{"a constraint that would reach the other alternative", `{"anyOf": [{"type": "integer", "enum": [1]}, {"type": "string"}]}`, "the keyword enum of an alternative"},
		{"a second enum beside a $ref", `{"$ref": "#/$defs/Text", "enum": ["b"]}`, "enum is set on a definition and beside its $ref"},
		{"a limit that is no number", `{"$ref": "#/$defs/Text", "maxLength": 1, "allOf": [{"maxLength": 2}]}`, "has no form"},
		{"named fields and a schema for the others", `{"type": "object", "properties": {"a": {"type": "string"}}, "additionalProperties": {"type": "string"}}`, "named fields and a schema for the others"},
		{"a list without items", `{"type": "array"}`, "a list without items"},
		{"a list key that is optional", `{"type": "array", "x-ruralz-list": {"type": "map", "key": "n"}, "items": {"type": "object", "additionalProperties": false, "properties": {"n": {"type": "string"}}}}`, "the list key n is no required scalar"},
		{"a list key that is an object", `{"type": "array", "x-ruralz-list": {"type": "map", "key": "n"}, "items": {"type": "object", "additionalProperties": false, "required": ["n"], "properties": {"n": {"type": "object", "additionalProperties": false}}}}`, "the list key n is no required scalar"},
		{"a oneOf that is no choice of fields", `{"type": "object", "additionalProperties": false, "allOf": [{"oneOf": [{"minProperties": 1}, {"required": ["a"]}]}]}`, "a oneOf that is no choice of fields"},
		{"an anyOf that is no choice of fields", `{"type": "object", "additionalProperties": false, "allOf": [{"anyOf": [{"required": ["a", "b"]}, {"required": ["c"]}]}]}`, "an anyOf that is no choice of fields"},
		{"a not that is no pair of fields", `{"type": "object", "additionalProperties": false, "allOf": [{"not": {"required": ["a"]}}]}`, "a not that is no pair of fields"},
		{"an if that requires no field", `{"type": "object", "additionalProperties": false, "allOf": [{"if": {"properties": {"a": {"const": 1}}}, "then": {"minProperties": 1}}]}`, "an if that requires no field"},
		{"an allOf of another shape", `{"type": "object", "additionalProperties": false, "allOf": [{"maxProperties": 1}]}`, "the allOf entry [maxProperties] has no form"},
		{"a rule that is no CEL", `{"type": "object", "additionalProperties": false, "properties": {}, "x-ruralz-validations": [{"rule": "self.a ="}]}`, `rule "self.a ="`},
		{"a rule on a field the object lacks", `{"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string"}}, "x-ruralz-validations": [{"rule": "self.b == 'x'"}]}`, "reads the field b"},
		{"a schema chosen for a field that is not stored whole", `{"type": "object", "additionalProperties": false, "properties": {"t": {"type": "string"}, "c": {"type": "string"}},
		  "allOf": [{"if": {"properties": {"t": {"const": "x"}}}, "then": {"properties": {"c": {"type": "string"}}}}]}`, "the schema of c depends on another field"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := lowerNode(t, defs, c.in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// TestControlOnlyChecks checks what the lowering leaves to Ruralz Control,
// each with its field and reason, and nothing else.
func TestControlOnlyChecks(t *testing.T) {
	cases := []struct {
		name, in, what, why string
		fields              []string
	}{
		{
			"a reference", `{"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string", "x-ruralz-ref": "Policy"}, "b": {"type": "string", "x-ruralz-ref": "Policy"}}}`,
			"The `Policy` the field names exists", "Admission sees one object, and related objects arrive in any order",
			[]string{"F.spec.a", "F.spec.b"},
		},
		{
			"an expression", `{"type": "string", "x-ruralz-cel": {"variables": ["request"], "result": "bool"}}`,
			"The CEL expression compiles to its result type", "It reads variables only Ruralz has, such as `request` and `consumer`",
			[]string{"F.spec"},
		},
		{
			"a schema level, once for a field and what is in it",
			`{"type": "object", "additionalProperties": false, "x-ruralz-since": 2, "properties": {"a": {"type": "string", "x-ruralz-since": 2}}}`,
			"Every Node of a target Cluster serves schema level 2 of `ruralz/v1test`, which added the field", "The API server does not know the schema level of the Nodes",
			[]string{"F.spec"},
		},
		{
			"a schema level, not that of an older field in it",
			`{"type": "object", "additionalProperties": false, "x-ruralz-since": 2, "properties": {"a": {"type": "string", "x-ruralz-since": 1}}}`,
			"Every Node of a target Cluster serves schema level 2 of `ruralz/v1test`, which added the field", "The API server does not know the schema level of the Nodes",
			[]string{"F.spec"},
		},
		{
			"the schema level of an enum value",
			`{"type": "object", "additionalProperties": false, "x-ruralz-since": 1, "properties": {
			  "a": {"type": "string", "enum": ["old", "new"], "x-ruralz-since": 1, "x-ruralz-since-values": {"new": 2}},
			  "b": {"type": "string", "enum": ["old", "new"], "x-ruralz-since": 3, "x-ruralz-since-values": {"new": 2}}}}`,
			"Every Node of a target Cluster serves schema level 2 of `ruralz/v1test`, which added the value `new`", "The API server does not know the schema level of the Nodes",
			[]string{"F.spec.a"},
		},
		{
			"the schema level of a variable",
			`{"type": "object", "additionalProperties": false, "properties": {
			  "a": {"type": "object", "x-ruralz-since": 1, "additionalProperties": {"type": "string", "x-ruralz-cel": {"variables": ["request", "region"], "result": "bool"}, "x-ruralz-since-variables": {"region": 2}}},
			  "b": {"type": "string", "x-ruralz-cel": {"variables": ["request", "region"], "result": "bool"}, "x-ruralz-since": 3, "x-ruralz-since-variables": {"region": 2}}}}`,
			"Every Node of a target Cluster serves schema level 2 of `ruralz/v1test`, which added the variable `region`", "The API server does not know the schema level of the Nodes",
			[]string{"F.spec.a{}"},
		},
		{
			"a set, whose values the API server does not compare", `{"type": "array", "items": {"type": "string"}, "x-ruralz-list": {"type": "set"}}`,
			"No value stands in the list twice", "The API server looks for a repeated value only in a list it merges by value, and this one is replaced whole",
			[]string{"F.spec"},
		},
		{
			"content without a schema", `{"type": "object"}`,
			"The content of the field is valid", "The CRD stores the field without a schema",
			[]string{"F.spec"},
		},
		{
			"a rule on another variable", `{"type": "object", "additionalProperties": false, "x-ruralz-validations": [{"rule": "request.path == '/'"}]}`,
			"The rule `request.path == '/'` holds", "The rule reads the variable request, which only Ruralz has",
			[]string{"F.spec"},
		},
		{
			"a rule on content without a schema",
			`{"type": "object", "additionalProperties": false, "properties": {"c": {"type": "object"}}, "x-ruralz-validations": [{"rule": "self.c.x == 1"}]}`,
			"The rule `self.c.x == 1` holds", "The rule reads x inside a value the CRD stores without a schema",
			[]string{"F.spec"},
		},
		{
			"a rule over the budget for one rule",
			`{"type": "object", "additionalProperties": false, "properties": {"l": {"type": "array", "items": {"type": "string"}}}, "x-ruralz-validations": [{"rule": "self.l.all(x, self.l.exists_one(y, y == x))"}]}`,
			"The rule `self.l.all(x, self.l.exists_one(y, y == x))` holds", "over the API server's limit of 10000000 for one rule",
			[]string{"F.spec"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, found, err := lowerNode(t, `{}`, c.in)
			if err != nil {
				t.Fatal(err)
			}
			if out["x-kubernetes-validations"] != nil {
				t.Errorf("the rule stays in the CRD: %v", out["x-kubernetes-validations"])
			}
			i := slices.IndexFunc(found.rows, func(r *check) bool { return r.what == c.what })
			if i < 0 {
				t.Fatalf("no row %q in %+v", c.what, found.rows)
			}
			if r := found.rows[i]; !strings.Contains(r.why, c.why) || !slices.Equal(r.fields, c.fields) {
				t.Errorf("row %+v, want the fields %v because %q", *r, c.fields, c.why)
			}
		})
	}
}

// TestRuleBudgets checks that a rule counts once per value its lists can
// hold, and that the rules of one CRD stay under their common budget.
func TestRuleBudgets(t *testing.T) {
	const rule = `"x-ruralz-validations": [{"rule": "self.a.contains(self.a)"}]`
	object := `{"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string", "maxLength": 250}}, ` + rule + `}`
	cases := []struct {
		name, in string
		lowered  bool
	}{
		{"once per object", object, true},
		{"a list with a small maximum", `{"type": "array", "maxItems": 10, "items": ` + object + `}`, true},
		{"nested lists multiply their maximums", `{"type": "array", "maxItems": 50, "items": {"type": "array", "maxItems": 50, "items": ` + object + `}}`, false},
		{"a list without a maximum", `{"type": "array", "items": ` + object + `}`, false},
		{"a bounded list inside one without a maximum", `{"type": "array", "items": {"type": "array", "maxItems": 2, "items": ` + object + `}}`, false},
		{"a map", `{"type": "object", "additionalProperties": ` + object + `}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, found, err := lowerNode(t, `{}`, c.in)
			if err != nil {
				t.Fatal(err)
			}
			text, _ := json.Marshal(out)
			if got := strings.Contains(string(text), "x-kubernetes-validations"); got != c.lowered {
				t.Errorf("the rule is in the CRD: %v, want %v (%s)", got, c.lowered, text)
			}
			if got := len(found.rows) == 0; got != c.lowered {
				t.Errorf("control-only rows %+v, want one only when the CRD lacks the rule", found.rows)
			}
		})
	}
	// Eleven rules just under the limit of one rule are over the limit of
	// one CRD together: the last ones run only in Ruralz Control.
	found := &checks{}
	l := &lowering{checks: found}
	node := jsonValue(t, `{"type": "array", "maxItems": 850, "items": `+object+`}`)
	kept := 0
	for range 12 {
		out, err := l.value(node, "F", 1)
		if err != nil {
			t.Fatal(err)
		}
		if items, _ := out["items"].(map[string]any); items["x-kubernetes-validations"] != nil {
			kept++
		}
	}
	if kept == 0 || kept == 12 || l.spent > celCRDBudget {
		t.Errorf("%d of 12 rules kept at the cost %d, want some, within %d", kept, l.spent, celCRDBudget)
	}
	if len(found.rows) == 0 || !strings.Contains(found.rows[0].why, "The rules of the CRD would cost") {
		t.Errorf("rows %+v, want the budget of the CRD as the reason", found.rows)
	}
}
