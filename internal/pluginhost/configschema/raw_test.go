// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package configschema

import (
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// rawSchema returns a configSchema whose only property, name, is field.
func rawSchema(name string, field map[string]any) map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{name: field}}
}

// TestReadRaw: x-ruralz-raw names the field whose text is the whole configuration,
// beside x-ruralz-secret too, and whatever the field is called.
func TestReadRaw(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema map[string]any
		want   string
		secret bool
	}{
		{"a raw field", rawSchema("configuration", map[string]any{"type": "string", KeywordRaw: true}), "configuration", false},
		{"a raw field that is secret", rawSchema("configuration", map[string]any{"type": "string", KeywordRaw: true, KeywordSecret: true}), "configuration", true},
		{"a name with a slash", rawSchema("a/b", map[string]any{"type": "string", KeywordRaw: true}), "a/b", false},
		{"no raw field", rawSchema("configuration", map[string]any{"type": "string"}), "", false},
		{"no configSchema", nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := Read(tc.schema)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if l.Raw != tc.want || (len(l.Fields) == 1) != tc.secret {
				t.Errorf("Read = raw %q, fields %v, want %q, secret %t", l.Raw, l.Fields, tc.want, tc.secret)
			}
		})
	}
}

// TestReadRefusesRaw: the marked field is the whole config, so it has a place on the
// one property of the configSchema's root alone, of type string, and nothing else may
// stand beside it; a marker that is not true would leave the filter with JSON.
func TestReadRefusesRaw(t *testing.T) {
	raw := func(extra map[string]any) map[string]any {
		out := map[string]any{"type": "string", KeywordRaw: true}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	open := rawSchema("c", raw(nil))
	delete(open, "additionalProperties")
	more := rawSchema("c", raw(nil))
	more["additionalProperties"] = true
	typed := rawSchema("c", raw(nil))
	typed["additionalProperties"] = map[string]any{"type": "string"}
	two := rawSchema("c", raw(nil))
	two["properties"].(map[string]any)["d"] = map[string]any{"type": "string"}
	root := rawSchema("c", map[string]any{"type": "string"})
	root[KeywordRaw] = true
	for _, tc := range []struct {
		name   string
		schema map[string]any
		want   error
		at     string
	}{
		{"the value is false", rawSchema("c", raw(map[string]any{KeywordRaw: false})), ErrMarker, "config.c"},
		{"the value is a string", rawSchema("c", raw(map[string]any{KeywordRaw: "true"})), ErrMarker, "config.c"},
		{"a key field", rawSchema("c", raw(map[string]any{KeywordKey: map[string]any{"algorithm": "HS256", "operations": []any{"hmac"}}})), ErrMarker, "config.c"},
		{"no type", rawSchema("c", map[string]any{KeywordRaw: true}), ErrMarker, "config.c"},
		{"another type", rawSchema("c", raw(map[string]any{"type": "object"})), ErrMarker, "config.c"},
		{"several types", rawSchema("c", raw(map[string]any{"type": []any{"string", "null"}})), ErrMarker, "config.c"},
		{"a second property", two, ErrPlacement, "config.c"},
		{"additionalProperties left out", open, ErrPlacement, "config.c"},
		{"additionalProperties true", more, ErrPlacement, "config.c"},
		{"additionalProperties a schema", typed, ErrPlacement, "config.c"},
		{"on the root", root, ErrPlacement, "the configSchema root"},
		{"on a nested property", rawSchema("c", map[string]any{"properties": map[string]any{"d": raw(nil)}}), ErrPlacement, "configSchema/properties/c/properties/d"},
		{"on the items", rawSchema("c", map[string]any{"items": raw(nil)}), ErrPlacement, "configSchema/properties/c/items"},
		{"under allOf", map[string]any{"allOf": []any{rawSchema("c", raw(nil))}}, ErrPlacement, "configSchema/allOf/0/properties/c"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Read(tc.schema)
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.at) || !strings.Contains(err.Error(), KeywordRaw) {
				t.Errorf("Read = %v, want %v at %s", err, tc.want, tc.at)
			}
		})
	}
}

// TestText: the text of the raw field is the configuration, and an empty one when the
// config leaves it out; without a raw field there is no text.
func TestText(t *testing.T) {
	l := &Layout{Raw: "configuration"}
	for _, tc := range []struct {
		name string
		l    *Layout
		doc  any
		want string
		ok   bool
	}{
		{"a text", l, map[string]any{"configuration": "a: 1\n"}, "a: 1\n", true},
		{"left out", l, map[string]any{}, "", true},
		{"no config", l, nil, "", true},
		{"no raw field", &Layout{}, map[string]any{"configuration": "a: 1\n"}, "", false},
	} {
		if got, ok := tc.l.Text(tc.doc); got != tc.want || ok != tc.ok {
			t.Errorf("%s: Text = %q, %t, want %q, %t", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// TestFits: a guest of Plugin ABI v1 takes its config as JSON, and the proxy-wasm ABI
// has no function that uses a key, so neither has the other's keyword.
func TestFits(t *testing.T) {
	raw := &Layout{Raw: "c"}
	key := &Layout{Fields: []Field{{Path: []string{"a"}}, {Path: []string{"k"}, Key: true}}}
	secret := &Layout{Fields: []Field{{Path: []string{"a"}}}}
	for _, tc := range []struct {
		name string
		l    *Layout
		abi  v1alpha1.PluginABI
		want string // of the error, "" for none
	}{
		{"a raw field of a guest", raw, v1alpha1.PluginABIV1, "x-ruralz-raw at config.c"},
		{"a raw field of a filter", raw, v1alpha1.PluginABIProxyWasm, ""},
		{"a key field of a guest", key, v1alpha1.PluginABIV1, ""},
		{"a key field of a filter", key, v1alpha1.PluginABIProxyWasm, "x-ruralz-key at config.k"},
		{"a secret field of a guest", secret, v1alpha1.PluginABIV1, ""},
		{"a secret field of a filter", secret, v1alpha1.PluginABIProxyWasm, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.l.Fits(tc.abi)
			if tc.want == "" {
				if err != nil {
					t.Errorf("Fits = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrPlacement) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Fits = %v, want ErrPlacement with %q", err, tc.want)
			}
		})
	}
}
