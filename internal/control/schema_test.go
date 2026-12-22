// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/api/openapi"
	yamlprofile "github.com/ravindu-rev/ruralz/internal/config/profile"
)

// schemaCheck holds JSON to the component schemas of the API's OpenAPI
// document, in the keywords that document uses.
type schemaCheck struct {
	schemas  map[string]any
	problems []string
}

// checkSchema fails the test for each way an API object differs from the
// component schema that documents it; a member the schema does not name is
// one, since clients are built from the document.
func checkSchema(t *testing.T, name string, body []byte) {
	t.Helper()
	docs, ds, err := yamlprofile.Parse(t.Context(), openapi.Document(), 0, "ruralz-control-v1.yaml", yamlprofile.FormatYAML, yamlprofile.Options{})
	if err != nil || len(ds) > 0 || len(docs) != 1 {
		t.Fatalf("parse the OpenAPI document: %v %v", err, ds)
	}
	var js bytes.Buffer
	if err := yamlprofile.EncodeJSON(&js, docs[0].Root, yamlprofile.EncodeOptions{Verbatim: true}); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(js.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	c := &schemaCheck{schemas: doc.Components.Schemas}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%s: %v in %s", name, err, body)
	}
	c.check(name, map[string]any{"$ref": "#/components/schemas/" + name}, v)
	for _, p := range c.problems {
		t.Errorf("the OpenAPI document and the API differ: %s", p)
	}
}

func (c *schemaCheck) fail(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

// flatten merges a schema with those its $ref and allOf name.
func (c *schemaCheck) flatten(s map[string]any) map[string]any {
	out := map[string]any{}
	add := func(part map[string]any) {
		for k, v := range part {
			switch k {
			case "$ref", "allOf", "description":
			case "properties":
				props, _ := out[k].(map[string]any)
				if props == nil {
					props = map[string]any{}
				}
				more, _ := v.(map[string]any)
				for name, p := range more {
					props[name] = p
				}
				out[k] = props
			case "required":
				have, _ := out[k].([]any)
				more, _ := v.([]any)
				out[k] = append(slices.Clone(have), more...)
			default:
				out[k] = v
			}
		}
	}
	if ref, ok := s["$ref"].(string); ok {
		target, ok := c.schemas[strings.TrimPrefix(ref, "#/components/schemas/")].(map[string]any)
		if !ok {
			c.fail("the document has no schema %s", ref)
		}
		add(c.flatten(target))
	}
	all, _ := s["allOf"].([]any)
	for _, part := range all {
		p, _ := part.(map[string]any)
		add(c.flatten(p))
	}
	add(s)
	return out
}

// check compares one value with its schema.
func (c *schemaCheck) check(at string, schema map[string]any, v any) {
	s := c.flatten(schema)
	switch s["type"] {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			c.fail("%s is %T, not an object", at, v)
			return
		}
		required, _ := s["required"].([]any)
		for _, r := range required {
			if name, _ := r.(string); m[name] == nil {
				c.fail("%s lacks its required %s", at, name)
			}
		}
		props, _ := s["properties"].(map[string]any)
		if props == nil {
			return
		}
		for name, mv := range m {
			p, ok := props[name].(map[string]any)
			if !ok {
				c.fail("%s.%s is not documented", at, name)
				continue
			}
			c.check(at+"."+name, p, mv)
		}
	case "array":
		items, ok := v.([]any)
		if !ok {
			c.fail("%s is %T, not an array", at, v)
			return
		}
		item, _ := s["items"].(map[string]any)
		for i, iv := range items {
			c.check(fmt.Sprintf("%s[%d]", at, i), item, iv)
		}
	case "string":
		c.checkString(at, s, v)
	case "integer":
		if f, ok := v.(float64); !ok || f != float64(int64(f)) {
			c.fail("%s is %v, not an integer", at, v)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			c.fail("%s is %T, not a boolean", at, v)
		}
	default:
		c.fail("%s has the unchecked type %v", at, s["type"])
	}
}

// checkString compares a string with its enum, pattern, format and
// encoding.
func (c *schemaCheck) checkString(at string, s map[string]any, v any) {
	text, ok := v.(string)
	if !ok {
		c.fail("%s is %T, not a string", at, v)
		return
	}
	if enum, ok := s["enum"].([]any); ok && !slices.Contains(enum, v) {
		c.fail("%s is %q, not one of %v", at, text, enum)
	}
	if pattern, ok := s["pattern"].(string); ok && !regexp.MustCompile(pattern).MatchString(text) {
		c.fail("%s is %q, which does not match %s", at, text, pattern)
	}
	if s["format"] == "date-time" {
		if _, err := time.Parse(time.RFC3339Nano, text); err != nil {
			c.fail("%s is %q, not a date-time", at, text)
		}
	}
	if s["contentEncoding"] == "base64" {
		if _, err := base64.StdEncoding.DecodeString(text); err != nil {
			c.fail("%s is not base64", at)
		}
	}
}

// TestSchemaCheck: the checker finds a missing, an undocumented and a
// malformed member, and passes an object as documented.
func TestSchemaCheck(t *testing.T) {
	schemas := map[string]any{
		"Key": map[string]any{
			"type": "object", "required": []any{"keyId"},
			"properties": map[string]any{"keyId": map[string]any{"type": "string", "pattern": "^sha256:[0-9a-f]{4}$"}},
		},
		"Held": map[string]any{"allOf": []any{
			map[string]any{"$ref": "#/components/schemas/Key"},
			map[string]any{"type": "object", "required": []any{"state", "at"}, "properties": map[string]any{
				"state": map[string]any{"type": "string", "enum": []any{"new"}},
				"at":    map[string]any{"type": "string", "format": "date-time"},
				"raw":   map[string]any{"type": "string", "contentEncoding": "base64"},
				"n":     map[string]any{"type": "integer"},
				"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "boolean"}},
			}},
		}},
	}
	good := `{"keyId":"sha256:00ff","state":"new","at":"2027-01-01T00:00:00Z","raw":"AAA=","n":2,"tags":[true]}`
	for name, tc := range map[string]struct{ in, want string }{
		"as documented":          {in: good},
		"a missing member":       {in: strings.Replace(good, `"state":"new",`, "", 1), want: "Held lacks its required state"},
		"a null required member": {in: strings.Replace(good, `"new"`, "null", 1), want: "Held lacks its required state"},
		"an undocumented member": {in: strings.Replace(good, `"n":2`, `"m":2`, 1), want: "Held.m is not documented"},
		"a bad pattern":          {in: strings.Replace(good, "00ff", "00FF", 1), want: "which does not match"},
		"a bad enum":             {in: strings.Replace(good, `"new"`, `"old"`, 1), want: "not one of"},
		"a bad time":             {in: strings.Replace(good, "2027-01-01T00:00:00Z", "yesterday", 1), want: "not a date-time"},
		"bad base64":             {in: strings.Replace(good, "AAA=", "AAA", 1), want: "Held.raw is not base64"},
		"a fraction":             {in: strings.Replace(good, `"n":2`, `"n":2.5`, 1), want: "not an integer"},
		"a bad item":             {in: strings.Replace(good, "[true]", "[1]", 1), want: "Held.tags[0] is float64, not a boolean"},
	} {
		var v any
		if err := json.Unmarshal([]byte(tc.in), &v); err != nil {
			t.Fatal(err)
		}
		c := &schemaCheck{schemas: schemas}
		c.check("Held", map[string]any{"$ref": "#/components/schemas/Held"}, v)
		if got := strings.Join(c.problems, "; "); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
