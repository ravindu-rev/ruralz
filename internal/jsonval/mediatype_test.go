// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import "testing"

// TestIsJSONMediaType: JSON iff the value is one well-formed media type that is
// application/json or ends in +json, case-insensitive, whatever its parameters.
func TestIsJSONMediaType(t *testing.T) {
	for ct, want := range map[string]bool{
		"application/json":                    true,
		"application/JSON":                    true,
		"Application/Json; charset=utf-8":     true,
		"application/json; charset=UTF-16":    true, // parameters are the caller's
		"  application/json\t":                true,
		"application/json;":                   true,
		"application/problem+json":            true,
		"application/vnd.api+json":            true,
		"application/vnd.api+JSON; version=2": true,
		"text/x+json":                         true,
		"text/json":                           false,
		"text/plain":                          false,
		"application/jsonx":                   false,
		"application/json-seq":                false,
		"application/+json":                   false,
		"application/x-json":                  false,
		"application/json+xml":                false,
		"json":                                false,
		"":                                    false,
		"/json":                               false,
		"application/":                        false,
		"application/js on":                   false,
		"appli cation/json":                   false,
		"application/json/x":                  false,
		"application\x00/json":                false,
		"application/é+json":                  false,
		`application/json; a="x, y"`:          true,
		`application/json; a="x, y`:           false,
		"application/json; a":                 false,
		"application/json x":                  false,
		"application/json, text/plain":        false,
		"application/json; a=b, text/plain":   false,
	} {
		if got := IsJSONMediaType(ct); got != want {
			t.Errorf("IsJSONMediaType(%q) = %v, want %v", ct, got, want)
		}
	}
}

// TestContentTypeOfABody: a body is JSON when its Content-Type is one
// well-formed media type that names JSON, and claims to be when any part of
// another field does. A field reads the same as repeated lines and as the one
// line a proxy joins them into.
func TestContentTypeOfABody(t *testing.T) {
	const jsonType = "application/json"
	for _, tc := range []struct {
		name       string
		lines      []string
		is, claims bool
	}{
		{"JSON", []string{jsonType}, true, true},
		{"JSON with a parameter", []string{"application/json; charset=utf-8"}, true, true},
		{"+json", []string{"application/problem+json"}, true, true},
		{"a quoted comma in a parameter", []string{`application/json; a="x, y"`}, true, true},
		{"a quoted JSON type in a parameter", []string{`text/plain; a="x, application/json"`}, false, false},
		{"JSON first, on one line", []string{"application/json, text/plain"}, false, true},
		{"JSON first, as lines", []string{jsonType, "text/plain"}, false, true},
		{"JSON last, on one line", []string{"text/plain, application/json"}, false, true},
		{"JSON last, as lines", []string{"text/plain", jsonType}, false, true},
		{"JSON twice, on one line", []string{"application/json, application/json"}, false, true},
		{"JSON twice, as lines", []string{jsonType, jsonType}, false, true},
		{"+json in a list, on one line", []string{"text/plain, application/vnd.acme+json;v=1, text/html"}, false, true},
		{"+json in a list, as lines", []string{"text/plain", "application/vnd.acme+json;v=1", "text/html"}, false, true},
		{"JSON after a parameter, on one line", []string{"text/plain; x=1, application/json"}, false, true},
		{"JSON after a parameter, as lines", []string{"text/plain; x=1", jsonType}, false, true},
		{"a parameter before the comma behind JSON", []string{"application/json; x=1, text/plain"}, false, true},
		{"an empty member, on one line", []string{"application/json,"}, false, true},
		{"an empty member, as lines", []string{jsonType, ""}, false, true},
		{"an empty member first", []string{", application/json"}, false, true},
		{"an unterminated quote before JSON, on one line", []string{`text/plain; a="x, application/json`}, false, true},
		{"an unterminated quote before JSON, as lines", []string{`text/plain; a="x`, jsonType}, false, true},
		{"an unterminated quote behind JSON", []string{`application/json; a="x`}, false, true},
		{"junk behind JSON", []string{"application/json x"}, false, true},
		{"a parameter without a value behind JSON", []string{"application/json; utf-8"}, false, true},
		{"two other types, on one line", []string{"text/plain, text/html"}, false, false},
		{"two other types, as lines", []string{"text/plain", "text/html"}, false, false},
		{"another type", []string{"text/plain"}, false, false},
		{"an empty value", []string{""}, false, false},
		{"no field", nil, false, false},
	} {
		if is, claims := IsJSONContent(tc.lines), ClaimsJSON(tc.lines); is != tc.is || claims != tc.claims {
			t.Errorf("%s: %q is JSON %t, claims to be %t; want %t, %t", tc.name, tc.lines, is, claims, tc.is, tc.claims)
		}
	}
}

// TestIsJSONBody: a body is JSON to the Node when its Content-Type says so and
// no content coding stands between the content and the bytes; one in a coding
// still claims to be JSON.
func TestIsJSONBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		h      map[string][]string
		is     bool
		claims bool
	}{
		{"JSON", map[string][]string{"Content-Type": {"application/json"}}, true, true},
		{"identity", map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": {"Identity"}}, true, true},
		{"gzip", map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, false, true},
		{"a coding on another line", map[string][]string{"Content-Type": {"application/problem+json"}, "Content-Encoding": {"identity", "br"}}, false, true},
		{"an unknown coding", map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": {"x-acme"}}, false, true},
		{"text", map[string][]string{"Content-Type": {"text/plain"}}, false, false},
		{"coded text", map[string][]string{"Content-Type": {"text/plain"}, "Content-Encoding": {"gzip"}}, false, false},
		{"no field", nil, false, false},
	} {
		if is, claims := IsJSONBody(tc.h), ClaimsJSON(tc.h["Content-Type"]); is != tc.is || claims != tc.claims {
			t.Errorf("%s: IsJSONBody = %t, ClaimsJSON = %t; want %t and %t", tc.name, is, claims, tc.is, tc.claims)
		}
	}
}
