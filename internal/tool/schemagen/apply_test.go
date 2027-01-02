// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// eachValue calls f for n, a schema at at, and for every value it holds, with
// "[]" for an entry of a list and "{}" for a value of a map.
func eachValue(n map[string]any, at string, f func(n map[string]any, at string)) {
	f(n, at)
	props, _ := n["properties"].(map[string]any)
	for _, name := range sortedKeys(props) {
		eachValue(props[name].(map[string]any), at+"."+name, f)
	}
	if items, ok := n["items"].(map[string]any); ok {
		eachValue(items, at+"[]", f)
	}
	if values, ok := n["additionalProperties"].(map[string]any); ok {
		eachValue(values, at+"{}", f)
	}
}

// TestApplySpec checks which values of a spec a server-side apply replaces
// whole and which take null, and that no other value is marked: none that
// requires a field, and none inside one that is replaced whole.
func TestApplySpec(t *testing.T) {
	const defs = `{
	  "Plain": {"type": "object", "additionalProperties": false, "properties": {"a": {"type": "string"}}},
	  "Map": {"type": "object", "additionalProperties": {"type": "string"}},
	  "Entry": {"type": "object", "additionalProperties": false, "required": ["a"], "properties": {"a": {"type": "string"}, "free": {"$ref": "#/$defs/Plain"}}},
	  "Keyed": {"type": "array", "x-ruralz-list": {"type": "map", "key": "a"}, "items": {"$ref": "#/$defs/Entry"}},
	  "Free": {"type": "object", "additionalProperties": false, "properties": {
	    "keyed": {"$ref": "#/$defs/Keyed"}, "map": {"$ref": "#/$defs/Map"}, "object": {"$ref": "#/$defs/Plain"}}},
	  "Bound": {"type": "object", "additionalProperties": false, "required": ["a"], "properties": {"a": {"type": "string"}, "free": {"$ref": "#/$defs/Free"}}}
	}`
	const fields = `"properties": {
	  "bound": {"$ref": "#/$defs/Bound"},
	  "choice": {"$ref": "#/$defs/Free", "allOf": [{"oneOf": [{"required": ["keyed"]}, {"required": ["map"]}]}]},
	  "count": {"type": "integer"},
	  "demanded": {"$ref": "#/$defs/Free"},
	  "demandedKeyed": {"$ref": "#/$defs/Keyed", "minItems": 1},
	  "demandedMap": {"$ref": "#/$defs/Map", "minProperties": 1},
	  "filled": {"$ref": "#/$defs/Free", "minProperties": 1},
	  "free": {"$ref": "#/$defs/Free"},
	  "keyed": {"$ref": "#/$defs/Keyed", "minItems": 1},
	  "keyedInOrder": {"type": "array", "x-ruralz-list": {"type": "orderedMap", "key": "a"}, "items": {"$ref": "#/$defs/Entry"}},
	  "list": {"type": "array", "items": {"$ref": "#/$defs/Free"}},
	  "map": {"$ref": "#/$defs/Map"},
	  "maps": {"type": "object", "additionalProperties": {"$ref": "#/$defs/Map"}},
	  "objects": {"type": "object", "additionalProperties": {"$ref": "#/$defs/Free"}},
	  "open": {"type": "object"},
	  "set": {"type": "array", "x-ruralz-list": {"type": "set"}, "items": {"type": "string"}},
	  "size": {"anyOf": [{"type": "integer"}, {"type": "string"}]}
	}`
	marked := []string{
		".bound.free whole", ".choice whole", ".demanded whole", ".demandedKeyed[].free whole", ".filled whole", ".free whole",
		".keyed null", ".keyed[].free whole", ".keyedInOrder null", ".keyedInOrder[].free whole", ".map null", ".maps null", ".maps{} null",
		".objects null", ".objects{} whole", ".open whole",
	}
	free := slices.Concat([]string{".demanded whole", ".demandedKeyed null", ".demandedMap null"}, marked)
	const some = `[{"required": ["demanded"]}, {"required": ["demandedMap"]}]`
	for _, tc := range []struct {
		name, required string
		want           []string
	}{
		{"a spec that requires fields", `"required": ["demanded", "demandedKeyed", "demandedMap"], `, marked},
		{"a spec that requires none", ``, slices.Concat([]string{" null"}, free)},
		{"a spec that requires one or more of several", `"allOf": [{"anyOf": ` + some + `}], `, free},
		{"a spec that requires one of several", `"allOf": [{"oneOf": ` + some + `}], `, free},
		{"a spec that takes one of several, or none", `"allOf": [{"not": {"required": ["demanded", "demandedMap"]}}], `, slices.Concat([]string{" null"}, free)},
	} {
		out, _, err := lowerNode(t, defs, `{"type": "object", "additionalProperties": false, `+tc.required+fields+`}`)
		if err != nil {
			t.Fatal(err)
		}
		if err := applySpec(out, "F.spec"); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got []string
		eachValue(out, "", func(n map[string]any, at string) {
			if n["x-kubernetes-map-type"] != nil {
				got = append(got, at+" whole")
			}
			if n["nullable"] != nil {
				got = append(got, at+" null")
			}
		})
		slices.Sort(got)
		if want := slices.Compact(slices.Sorted(slices.Values(tc.want))); !slices.Equal(got, want) {
			t.Errorf("%s: marked are\n%s\nwant\n%s", tc.name, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// TestApplySpecRequiredField checks that generation fails for a required field
// that a server-side apply can take away: an object that holds nothing else of
// its author could not be emptied, and nothing would say why.
func TestApplySpecRequiredField(t *testing.T) {
	const entries = `"items": {"type": "object", "additionalProperties": false, "required": ["n"], "properties": {"n": {"type": "string"}}}`
	for _, tc := range []struct{ name, field, want string }{
		{"a list with a key", `{"type": "array", "x-ruralz-list": {"type": "map", "key": "n"}, ` + entries + `}`, "F.spec.a.b: the field is required and may be empty"},
		{"a map", `{"type": "object", "additionalProperties": {"type": "string"}}`, "F.spec.a.b: the field is required and may be empty"},
		{"a list that is never empty", `{"type": "array", "minItems": 1, "x-ruralz-list": {"type": "map", "key": "n"}, ` + entries + `}`, ""},
		{"a map that is never empty", `{"type": "object", "minProperties": 1, "additionalProperties": {"type": "string"}}`, ""},
		{"a list that is replaced whole", `{"type": "array", ` + entries + `}`, ""},
		{"a set", `{"type": "array", "x-ruralz-list": {"type": "set"}, "items": {"type": "string"}}`, ""},
		{"an object that is replaced whole", `{"type": "object", "additionalProperties": false, "properties": {}}`, ""},
	} {
		out, _, err := lowerNode(t, `{}`, `{"type": "object", "additionalProperties": false, "properties": {
		  "a": {"type": "object", "additionalProperties": false, "required": ["b"], "properties": {"b": `+tc.field+`}}}}`)
		if err != nil {
			t.Fatal(err)
		}
		switch err := applySpec(out, "F.spec"); {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v, want it taken", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestCRDsKeepWhatIsApplied checks on every definition that a server-side
// apply stores what its author wrote
// (docs/architecture/02-configuration-model.md, "Kubernetes mapping"). What
// merges can lose its last field or entry, so outside a value that is replaced
// whole
//
//   - an object has a required field that stays,
//   - a list with a key and a map may be null, and nothing else may, but for
//     the spec of a kind that requires no field and none of several.
func TestCRDsKeepWhatIsApplied(t *testing.T) {
	oneOfSeveral := regexp.MustCompile(`^has\(self\.\w+\)( \|\| has\(self\.\w+\))+$`)
	whole, null := map[string][]string{}, map[string][]string{}
	eachCRD(t, func(t *testing.T, kind string, versions []string, doc map[string]any) {
		for version, schema := range openAPISchemas(t, doc, versions) {
			version = t.Name() + " " + version
			// inside is set in a value that is replaced whole.
			var walk func(n map[string]any, at string, required, inside bool)
			walk = func(n map[string]any, at string, required, inside bool) {
				values, isMap := n["additionalProperties"].(map[string]any)
				list, object, spec := n["x-kubernetes-list-type"], n["type"] == "object" && !isMap, at == kind+".spec"
				demands := len(stringList(n["required"])) > 0
				for _, rule := range asList(n["x-kubernetes-validations"]) {
					text, _ := rule.(map[string]any)["rule"].(string)
					demands = demands || spec && oneOfSeveral.MatchString(text)
				}
				if n["x-kubernetes-map-type"] != nil {
					whole[version] = append(whole[version], at)
				}
				if n["nullable"] != nil {
					null[version] = append(null[version], at)
				}
				mayGo := !inside && !required && (isMap || list == "map") || spec && !demands
				if got := n["nullable"] == true; got != mayGo {
					t.Errorf("%s %s takes null: %v, and an apply can leave null there: %v", at, version, got, mayGo)
				}
				if !inside && required && (isMap && n["minProperties"] == nil || list == "map" && n["minItems"] == nil) {
					t.Errorf("%s %s is required, and an apply that empties it drops it", at, version)
				}
				replaced := object && !spec && !inside && !demands
				if got := n["x-kubernetes-map-type"] == "atomic"; got != replaced {
					t.Errorf("%s %s is replaced whole: %v, want %v", at, version, got, replaced)
				}
				inside = inside || replaced || list == "atomic"
				props, _ := n["properties"].(map[string]any)
				for _, name := range sortedKeys(props) {
					walk(props[name].(map[string]any), at+"."+name, slices.Contains(stringList(n["required"]), name), inside)
				}
				if items, ok := n["items"].(map[string]any); ok {
					walk(items, at+"[]", false, inside)
				}
				if isMap {
					walk(values, at+"{}", false, inside)
				}
			}
			walk(dig(t, schema, "properties", "spec").(map[string]any), kind+".spec", true, false)
		}
	})
	if want := servedCount(); len(whole) != want || len(null) != want {
		t.Errorf("found objects that are replaced whole in %d versions and fields that take null in %d, want %d", len(whole), len(null), want)
	}
	for version := range whole {
		// Objects at the top and in the entries of a list, one that must hold
		// something, one that requires one of several fields, and the two that
		// are stored without a schema.
		for _, at := range []string{
			"Upstream.spec.tls", "Gateway.spec.listeners[].tls", "Consumer.spec.credentials", "AIProvider.spec.credentials",
			"Policy.spec.config", "Plugin.spec.configSchema",
		} {
			if !slices.Contains(whole[version], at) {
				t.Errorf("%s: %s is not replaced whole, only %v are", version, at, whole[version])
			}
		}
		// Lists with a key, maps and the one spec that may be empty.
		for _, at := range []string{
			"Route.spec.upstreams", "AIProvider.spec.pricing.models", "Environment.spec.variables", "Route.spec.composition.steps[].rename",
			"Environment.spec", "Gateway.spec.listeners",
		} {
			if !slices.Contains(null[version], at) {
				t.Errorf("%s: %s takes no null, only %v do", version, at, null[version])
			}
		}
		// A Gateway has listeners, event sources or both.
		if slices.Contains(null[version], "Gateway.spec") {
			t.Errorf("%s: Gateway.spec takes null, and a Gateway without a listener and without an event source is none", version)
		}
	}
}
