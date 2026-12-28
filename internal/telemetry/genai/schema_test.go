// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// schema is one of the JSON schemas that the conventions give for the text of a
// message, as far as those use the language.
type schema struct {
	root map[string]any
}

// messageSchemas returns the schemas of the content attributes by their names.
func messageSchemas(tb testing.TB) map[string]schema {
	tb.Helper()
	out := map[string]schema{}
	for key, file := range map[string]string{
		catalog.AttrGenAISystemInstructions: "gen-ai-system-instructions.json",
		catalog.AttrGenAIInputMessages:      "gen-ai-input-messages.json",
		catalog.AttrGenAIOutputMessages:     "gen-ai-output-messages.json",
	} {
		var root map[string]any
		if err := json.Unmarshal(conventions(tb, file), &root); err != nil {
			tb.Fatal(err)
		}
		out[key] = schema{root}
	}
	return out
}

// check returns what in the JSON text data is not as the schema says, or "".
func (s schema) check(data []byte) string {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err.Error()
	}
	return s.value(s.root, v, "$")
}

// value returns the first thing in v, which is at a path, that the schema x does
// not allow. A word that the function does not know is one too, so an update of the
// conventions that brings another one is noticed.
func (s schema) value(x map[string]any, v any, at string) string {
	for _, word := range slices.Sorted(keys(x)) {
		arg := x[word]
		wrong := ""
		switch word {
		case "title", "description", "default", "$defs", "deprecated", "format", "additionalProperties":
			// Words that say nothing of what is valid; additionalProperties is true
			// wherever it stands.
		case "$ref":
			def, ok := s.root["$defs"].(map[string]any)[strings.TrimPrefix(arg.(string), "#/$defs/")].(map[string]any)
			if !ok {
				return at + ": no definition " + arg.(string)
			}
			wrong = s.value(def, v, at)
		case "anyOf":
			var all []string
			for _, one := range arg.([]any) {
				w := s.value(one.(map[string]any), v, at)
				if w == "" {
					all = nil
					break
				}
				all = append(all, w)
			}
			wrong = strings.Join(all, "; ")
		case "not":
			if s.value(arg.(map[string]any), v, at) == "" {
				wrong = fmt.Sprintf("%s: %v is what it must not be", at, v)
			}
		case "enum":
			if !slices.Contains(arg.([]any), v) {
				wrong = fmt.Sprintf("%s: %v is none of %v", at, v, arg)
			}
		case "const":
			if v != arg {
				wrong = fmt.Sprintf("%s: %v is not %v", at, v, arg)
			}
		case "type":
			if got := typeName(v); got != arg {
				wrong = fmt.Sprintf("%s: %s and no %v", at, got, arg)
			}
		case "required":
			o, _ := v.(map[string]any)
			for _, name := range arg.([]any) {
				if _, ok := o[name.(string)]; !ok {
					wrong = fmt.Sprintf("%s: no %v", at, name)
				}
			}
		case "properties":
			o, _ := v.(map[string]any)
			for name, member := range arg.(map[string]any) {
				if m, ok := o[name]; ok && wrong == "" {
					wrong = s.value(member.(map[string]any), m, at+"."+name)
				}
			}
		case "items":
			list, _ := v.([]any)
			for i, e := range list {
				if wrong == "" {
					wrong = s.value(arg.(map[string]any), e, fmt.Sprintf("%s[%d]", at, i))
				}
			}
		default:
			return at + ": the schema has the word " + word + ", which this check does not know"
		}
		if wrong != "" {
			return wrong
		}
	}
	return ""
}

// keys yields the keys of m.
func keys(m map[string]any) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// typeName returns the type of v in the word of JSON Schema.
func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	default:
		return "object"
	}
}

// TestSchemaCheck: the check itself tells a message that is as the conventions
// say from one that is not.
func TestSchemaCheck(t *testing.T) {
	schemas := messageSchemas(t)
	for _, c := range []struct{ name, key, text, want string }{
		{"a message", catalog.AttrGenAIInputMessages, `[{"role":"user","parts":[{"type":"text","content":"hi"}]}]`, ""},
		{"a role of its own", catalog.AttrGenAIInputMessages, `[{"role":"unknown","parts":[]}]`, ""},
		{"no role", catalog.AttrGenAIInputMessages, `[{"parts":[]}]`, "no role"},
		{"no parts", catalog.AttrGenAIOutputMessages, `[{"role":"assistant"}]`, "no parts"},
		{"a text without content", catalog.AttrGenAIInputMessages, `[{"role":"user","parts":[{"type":"text"}]}]`, "no content"},
		{"a call without a name", catalog.AttrGenAIOutputMessages, `[{"role":"assistant","parts":[{"type":"tool_call","id":"a"}]}]`, "no name"},
		{"an answer without a response", catalog.AttrGenAIInputMessages, `[{"role":"tool","parts":[{"type":"tool_call_response"}]}]`, "no response"},
		{"a tool of the provider without its type", catalog.AttrGenAIOutputMessages, `[{"role":"assistant","parts":[{"type":"server_tool_call","name":"a","server_tool_call":{}}]}]`, "no type"},
		{"media without a modality", catalog.AttrGenAIInputMessages, `[{"role":"user","parts":[{"type":"blob"}]}]`, "no modality"},
		{"a file without its ID", catalog.AttrGenAIInputMessages, `[{"role":"user","parts":[{"type":"file","modality":"image"}]}]`, "no file_id"},
		{"a type of a provider", catalog.AttrGenAIInputMessages, `[{"role":"user","parts":[{"type":"openai.input_file"}]}]`, ""},
		{"a content that is a number", catalog.AttrGenAIInputMessages, `[{"role":"user","parts":[{"type":"text","content":1}]}]`, "number and no string"},
		{"an instruction", catalog.AttrGenAISystemInstructions, `[{"type":"text","content":"hi"}]`, ""},
		{"an instruction without content", catalog.AttrGenAISystemInstructions, `[{"type":"text"}]`, "no content"},
		{"an object", catalog.AttrGenAIInputMessages, `{}`, "object and no array"},
		{"no JSON", catalog.AttrGenAIInputMessages, `[`, "unexpected end"},
	} {
		got := schemas[c.key].check([]byte(c.text))
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
