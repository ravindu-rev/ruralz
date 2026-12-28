// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonschema

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
)

var _ hub.ConfigSchema = (*Schema)(nil)

// TestObstacle checks what keeps a body schema from taking the members id and
// region beside its own: each case is one keyword that would judge them, or one
// that does not.
func TestObstacle(t *testing.T) {
	for _, tc := range []struct{ name, schema, want string }{
		{"no keyword of an object", `{"type":"object"}`, ""},
		{"other members, all closed and counted at the root", `{"type":"object","properties":{"sku":{"type":"string"}},"required":["sku"],
			"additionalProperties":false,"unevaluatedProperties":false,"minProperties":1,"maxProperties":4}`, ""},
		{"a schema for further members at the root", `{"type":"object","additionalProperties":{"type":"string"}}`, ""},
		{"a member of the name below", `{"type":"object","properties":{"line":{"type":"object","properties":{"id":{}},"required":["id"],"additionalProperties":false}}}`, ""},
		{"schemas for the same object that leave further members alone", `{"type":"object","$ref":"#/$defs/base","allOf":[{"required":["sku"]}],
			"if":{"required":["gift"]},"then":{"required":["note"]},"dependentSchemas":{"gift":{"additionalProperties":true,"unevaluatedProperties":true,"propertyNames":true}},
			"$defs":{"base":{"properties":{"sku":{"type":"string"}}}}}`, ""},
		{"a schema that nothing applies to the object", `{"type":"object","properties":{"line":{"$ref":"#/$defs/line"}},"$defs":{"line":{"additionalProperties":false},"unused":{"const":1}}}`, ""},

		{"a property of the name", `{"type":"object","properties":{"id":{"type":"string"}}}`, "/properties/id"},
		{"required alone names it", `{"type":"object","required":["sku","region"]}`, "/required"},
		{"a pattern matches the name", `{"type":"object","patternProperties":{"^x-":{},"^i.$":{}}}`, "/patternProperties/^i.$"},
		{"dependentRequired from the name", `{"type":"object","dependentRequired":{"id":["sku"]}}`, "/dependentRequired/id"},
		{"dependentRequired to the name", `{"type":"object","dependentRequired":{"sku":["id"]}}`, "/dependentRequired/sku"},
		{"dependentSchemas of the name", `{"type":"object","dependentSchemas":{"id":{}}}`, "/dependentSchemas/id"},
		{"dependencies from the name", `{"type":"object","dependencies":{"id":["sku"]}}`, "/dependencies/id"},
		{"dependencies to the name", `{"type":"object","dependencies":{"sku":["region"]}}`, "/dependencies/sku"},
		{"propertyNames", `{"type":"object","propertyNames":{"pattern":"^[a-z]+$"}}`, "/propertyNames"},
		{"const", `{"type":"object","const":{"sku":"a"}}`, "/const"},
		{"enum", `{"type":"object","enum":[{"sku":"a"},{"sku":"b"}]}`, "/enum"},

		{"a reference to a closed object", `{"type":"object","$ref":"#/$defs/order","$defs":{"order":{"properties":{"sku":{}},"additionalProperties":false}}}`, "/$defs/order/additionalProperties"},
		{"an anchor of a closed object", `{"type":"object","$ref":"#order","$defs":{"o":{"$anchor":"order","additionalProperties":false}}}`, "/$defs/o/additionalProperties"},
		{"an embedded document that is closed", `{"type":"object","$ref":"https://example.com/order","$defs":{"o":{"$id":"https://example.com/order","additionalProperties":false}}}`, "/$defs/o/additionalProperties"},
		{"a reference below a reference", `{"type":"object","$ref":"#/$defs/a","$defs":{"a":{"$ref":"#/$defs/b"},"b":{"required":["id"]}}}`, "/$defs/b/required"},
		{"allOf that closes", `{"type":"object","allOf":[{},{"unevaluatedProperties":false}]}`, "/allOf/1/unevaluatedProperties"},
		{"anyOf that counts", `{"type":"object","anyOf":[{"maxProperties":2},{"required":["sku"]}]}`, "/anyOf/0/maxProperties"},
		{"oneOf that counts", `{"type":"object","oneOf":[{"minProperties":2},{"required":["sku"]}]}`, "/oneOf/0/minProperties"},
		{"not that names", `{"type":"object","not":{"required":["id"]}}`, "/not/required"},
		{"if that names", `{"type":"object","if":{"required":["id"]},"then":{"required":["sku"]}}`, "/if/required"},
		{"then that closes with a schema", `{"type":"object","if":{"required":["sku"]},"then":{"additionalProperties":{"type":"string"}}}`, "/then/additionalProperties"},
		{"else that closes", `{"type":"object","if":{"required":["sku"]},"else":{"additionalProperties":false}}`, "/else/additionalProperties"},
		{"a dependent schema that closes", `{"type":"object","dependentSchemas":{"sku":{"additionalProperties":false}}}`, "/dependentSchemas/sku/additionalProperties"},
		{"dependencies with a schema that closes", `{"type":"object","dependencies":{"sku":{"additionalProperties":false}}}`, "/dependencies/sku/additionalProperties"},
		{"a dynamic reference on the object", `{"type":"object","$dynamicRef":"#more","$defs":{"m":{"$dynamicAnchor":"more"}}}`, "/$dynamicRef"},
		{"a dynamic reference that is none", `{"type":"object","$dynamicRef":"#/$defs/m","$defs":{"m":{"required":["id"]}}}`, "/$defs/m/required"},

		{"the root again below", `{"type":"object","properties":{"parts":{"type":"array","items":{"$ref":"#"}}}}`, "/properties/parts/items/$ref"},
		{"the root again below by a dynamic anchor", `{"type":"object","$dynamicAnchor":"node","properties":{"parts":{"items":{"$dynamicRef":"#node"}}}}`, "/properties/parts/items/$dynamicRef"},
		{"the root again in allOf of a member", `{"type":"object","properties":{"part":{"allOf":[{"$ref":"#"}]}}}`, "/properties/part/allOf/0/$ref"},
		{"the first of several in pointer order", `{"type":"object","required":["id"],"propertyNames":{"maxLength":9},"allOf":[{"required":["region"]}]}`, "/allOf/0/required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at, found := mustCompile(t, tc.schema).Obstacle([]string{"id", "region"})
			if found != (tc.want != "") || at != tc.want {
				t.Errorf("Obstacle = %q, %v, want %q", at, found, tc.want)
			}
		})
	}
	if at, found := mustCompile(t, `{"type":"object","enum":[{}],"properties":{"id":{}}}`).Obstacle(nil); !found || at != "/enum" {
		t.Errorf("Obstacle without names = %q, %v, want /enum, which is about the whole object", at, found)
	}
}

// TestObstacleIsExact checks the promise of a schema without an obstacle: with
// the members as required properties of the root, whose counts are raised by
// their number, an object with them passes exactly when the one without them
// passes the schema.
func TestObstacleIsExact(t *testing.T) {
	const without = `{"type":"object","properties":{"sku":{"type":"string"},"note":{}},"additionalProperties":false,
		"minProperties":1,"maxProperties":2,"required":["sku"],"if":{"required":["note"]},"then":{"properties":{"sku":{"minLength":2}}}}`
	const with = `{"type":"object","properties":{"sku":{"type":"string"},"note":{},"id":{"type":"string"},"region":{"type":"string"}},"additionalProperties":false,
		"minProperties":3,"maxProperties":4,"required":["id","region","sku"],"if":{"required":["note"]},"then":{"properties":{"sku":{"minLength":2}}}}`
	plain, merged := mustCompile(t, without), mustCompile(t, with)
	if at, found := plain.Obstacle([]string{"id", "region"}); found {
		t.Fatalf("Obstacle = %q, want none", at)
	}
	for _, text := range []string{
		`{"sku":"ab"}`, `{"sku":"a"}`, `{"sku":"a","note":1}`, `{"sku":"ab","note":1}`, `{}`, `{"note":1}`, `{"sku":1}`, `{"sku":"ab","other":1}`, `{"sku":"ab","note":1,"other":1}`,
	} {
		var v map[string]any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Fatal(err)
		}
		_, want := plain.Validate(v)
		all := maps.Clone(v)
		all["id"], all["region"] = "7", "eu"
		if _, got := merged.Validate(all); got != want {
			t.Errorf("%s with the members: %v, want %v as without them", text, got, want)
		}
		if _, got := merged.Validate(v); got {
			t.Errorf("%s passes without the members, which are required", text)
		}
	}
}
