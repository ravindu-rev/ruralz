// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package configschema

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
)

// rules returns an x-ruralz-validations value of one entry per rule.
func rules(rs ...string) []any {
	out := make([]any, len(rs))
	for i, r := range rs {
		out[i] = map[string]any{"rule": r}
	}
	return out
}

// TestReadRules reads the rules on the root and under properties, items
// and additionalProperties, a marked field's own rule included, in schema
// order with their pointers, member names escaped.
func TestReadRules(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		KeywordValidations:     []any{map[string]any{"rule": "has(self.a)", "message": "a is required"}},
		"additionalProperties": false,
		"properties": map[string]any{
			"a": map[string]any{"type": "string", KeywordValidations: rules("self.size() < 10")},
			"b/c": map[string]any{
				"type": "array", KeywordValidations: rules("self.size() <= 4"),
				"items": map[string]any{KeywordValidations: rules("self != ''")},
			},
			"key": map[string]any{KeywordSecret: true, KeywordValidations: rules("self.size() >= 32")},
			"m": map[string]any{
				"additionalProperties": map[string]any{KeywordValidations: rules("self > 0")},
			},
		},
	}
	l, err := Read(schema)
	if err != nil {
		t.Fatal(err)
	}
	want := []Rule{
		{Path: nil, Pointer: "/x-ruralz-validations/0", Rule: "has(self.a)", Message: "a is required"},
		{Path: []string{"a"}, Pointer: "/properties/a/x-ruralz-validations/0", Rule: "self.size() < 10"},
		{Path: []string{"b/c"}, Pointer: "/properties/b~1c/x-ruralz-validations/0", Rule: "self.size() <= 4"},
		{Path: []string{"b/c", "[]"}, Pointer: "/properties/b~1c/items/x-ruralz-validations/0", Rule: "self != ''"},
		{Path: []string{"key"}, Pointer: "/properties/key/x-ruralz-validations/0", Rule: "self.size() >= 32"},
		{Path: []string{"m", "{}"}, Pointer: "/properties/m/additionalProperties/x-ruralz-validations/0", Rule: "self > 0"},
	}
	if !reflect.DeepEqual(l.Rules, want) {
		t.Errorf("Rules = %+v\nwant %+v", l.Rules, want)
	}
	if !reflect.DeepEqual(l.Fields, []Field{{Path: []string{"key"}}}) {
		t.Errorf("Fields = %+v", l.Fields)
	}
}

// TestReadRefusesMisplacedKeywords: a keyword the host would not honor
// fails with ErrPlacement, naming where it is: under an applicator, in a
// $defs entry, in a tuple items list, inside a marked field, on the root
// as a marker, outside the vocabulary; a field marked twice is ErrMarker.
// Data that only looks like a keyword, in const, enum, default and
// examples, is no keyword.
func TestReadRefusesMisplacedKeywords(t *testing.T) {
	secret := map[string]any{KeywordSecret: true}
	tests := []struct {
		name   string
		schema map[string]any
		want   error
		at     string
	}{
		{"a marker in allOf", map[string]any{"allOf": []any{map[string]any{"properties": map[string]any{"k": secret}}}}, ErrPlacement, "configSchema/allOf/0/properties/k"},
		{"a marker in $defs", map[string]any{"$defs": map[string]any{"s": secret}}, ErrPlacement, "configSchema/$defs/s"},
		{"a rule in anyOf", map[string]any{"anyOf": []any{map[string]any{KeywordValidations: rules("true")}}}, ErrPlacement, "configSchema/anyOf/0"},
		{"a rule in patternProperties", map[string]any{"patternProperties": map[string]any{"^a": map[string]any{KeywordValidations: rules("true")}}}, ErrPlacement, "configSchema/patternProperties/^a"},
		{"a marker in a tuple", map[string]any{"properties": map[string]any{"t": map[string]any{"items": []any{secret}}}}, ErrPlacement, "configSchema/properties/t/items/0"},
		{"a marker under not", map[string]any{"not": map[string]any{"properties": map[string]any{"k": secret}}}, ErrPlacement, "configSchema/not/properties/k"},
		{"a marker under then", map[string]any{"if": true, "then": map[string]any{"properties": map[string]any{"k": secret}}}, ErrPlacement, "configSchema/then/properties/k"},
		{
			"a keyword inside a secret field",
			map[string]any{"properties": map[string]any{"s": map[string]any{KeywordSecret: true, "properties": map[string]any{"x": map[string]any{KeywordValidations: rules("true")}}}}},
			ErrPlacement, "configSchema/properties/s/properties/x",
		},
		{"a marker on the root", map[string]any{KeywordSecret: true}, ErrPlacement, "root"},
		{"a keyword outside the vocabulary", map[string]any{"properties": map[string]any{"a": map[string]any{"x-ruralz-ref": "Upstream"}}}, ErrPlacement, "configSchema/properties/a"},
		{"a field marked twice", map[string]any{"properties": map[string]any{"a": map[string]any{
			KeywordSecret: true, KeywordKey: map[string]any{"algorithm": "HS256", "operations": []any{"hmac"}},
		}}}, ErrMarker, "config.a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Read(tt.schema)
			if !errors.Is(err, tt.want) || !strings.Contains(err.Error(), tt.at) {
				t.Errorf("Read = %v, want %v at %s", err, tt.want, tt.at)
			}
		})
	}
	data := map[string]any{
		"properties": map[string]any{"a": map[string]any{
			"const":    map[string]any{KeywordSecret: true},
			"enum":     []any{map[string]any{KeywordValidations: "x"}},
			"default":  map[string]any{"x-ruralz-ref": 1},
			"examples": []any{map[string]any{KeywordKey: 1}},
		}},
	}
	if l, err := Read(data); err != nil || len(l.Fields) != 0 || len(l.Rules) != 0 {
		t.Errorf("Read(data that looks like keywords) = %+v, %v", l, err)
	}
}

// TestReadRefusesMalformedRules: an x-ruralz-validations that is no array
// of {rule, message} entries fails with ErrRule.
func TestReadRefusesMalformedRules(t *testing.T) {
	for name, v := range map[string]any{
		"not an array":           "self > 0",
		"an entry not an object": []any{"self > 0"},
		"an empty rule":          []any{map[string]any{"rule": ""}},
		"a rule not a string":    []any{map[string]any{"rule": 1}},
		"no rule":                []any{map[string]any{"message": "m"}},
		"a message not a string": []any{map[string]any{"rule": "true", "message": 1}},
		"another member":         []any{map[string]any{"rule": "true", "reason": "x"}},
	} {
		if _, err := Read(map[string]any{KeywordValidations: v}); !errors.Is(err, ErrRule) {
			t.Errorf("%s: Read = %v, want ErrRule", name, err)
		}
	}
}

// TestWaive replaces the schema of each marked field with true in a copy,
// under properties, items and additionalProperties, leaving the schema it
// copied unchanged.
func TestWaive(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"token": map[string]any{KeywordSecret: true, "minLength": json.Number("32")},
			"list": map[string]any{"items": map[string]any{
				"properties": map[string]any{"p": map[string]any{KeywordSecret: true}},
			}},
			"macs":  map[string]any{"additionalProperties": map[string]any{KeywordKey: map[string]any{"algorithm": "HS256", "operations": []any{"hmac"}}}},
			"plain": map[string]any{"type": "string"},
		},
	}
	fields, err := Fields(schema)
	if err != nil {
		t.Fatal(err)
	}
	got := Waive(schema, fields)
	props := got["properties"].(map[string]any)
	if props["token"] != true || props["plain"] == true {
		t.Errorf("properties = %v", props)
	}
	if p := props["list"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["p"]; p != true {
		t.Errorf("items p = %v", p)
	}
	if a := props["macs"].(map[string]any)["additionalProperties"]; a != true {
		t.Errorf("additionalProperties = %v", a)
	}
	if _, ok := schema["properties"].(map[string]any)["token"].(map[string]any); !ok {
		t.Error("Waive changed the schema it copied")
	}
}

// TestMask replaces each marked field's value with expr.Unknown in a copy,
// for every array element and additionalProperties member, leaving the
// config it copied unchanged.
func TestMask(t *testing.T) {
	fields := []Field{{Path: []string{"token"}}, {Path: []string{"list", "[]", "p"}}, {Path: []string{"macs", "{}"}, Key: true}}
	ref := map[string]any{"secretRef": map[string]any{"provider": "env", "name": "X"}}
	cfg := map[string]any{
		"token": ref,
		"list":  []any{map[string]any{"p": ref, "q": "kept"}, map[string]any{"q": "no p"}},
		"macs":  map[string]any{"a": ref, "b": ref},
		"plain": "kept",
	}
	got := Mask(cfg, fields)
	want := map[string]any{
		"token": expr.Unknown{},
		"list":  []any{map[string]any{"p": expr.Unknown{}, "q": "kept"}, map[string]any{"q": "no p"}},
		"macs":  map[string]any{"a": expr.Unknown{}, "b": expr.Unknown{}},
		"plain": "kept",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Mask = %v\nwant %v", got, want)
	}
	if !reflect.DeepEqual(cfg["token"], ref) {
		t.Error("Mask changed the config it copied")
	}
}

// fakeRule decides by a function.
type fakeRule func(v any) (expr.RuleOutcome, error)

func (fakeRule) Source() string                           { return "fake" }
func (f fakeRule) Decide(v any) (expr.RuleOutcome, error) { return f(v) }

// TestDecide runs each rule on every value at its path and returns the
// failures in rule and instance order, waits and holds left out.
func TestDecide(t *testing.T) {
	l := &Layout{Rules: []Rule{{Path: []string{"n", "[]"}, Rule: "positive"}, {Path: nil, Rule: "root"}}}
	positive := fakeRule(func(v any) (expr.RuleOutcome, error) {
		switch v {
		case expr.Unknown{}:
			return expr.RuleWaits, nil
		case json.Number("-1"):
			return expr.RuleFails, nil
		case "bad":
			return expr.RuleFails, errors.New("boom")
		}
		return expr.RuleHolds, nil
	})
	root := fakeRule(func(any) (expr.RuleOutcome, error) { return expr.RuleFails, nil })
	cfg := map[string]any{"n": []any{json.Number("1"), json.Number("-1"), expr.Unknown{}, "bad"}}
	got := l.Decide([]expr.Rule{positive, root}, cfg)
	if len(got) != 3 {
		t.Fatalf("Decide = %+v, want 3 failures", got)
	}
	if !reflect.DeepEqual(got[0].At, []string{"n", "1"}) || got[0].Err != nil ||
		!reflect.DeepEqual(got[1].At, []string{"n", "3"}) || got[1].Err == nil ||
		got[2].Rule.Rule != "root" || len(got[2].At) != 0 {
		t.Errorf("Decide = %+v", got)
	}
}
