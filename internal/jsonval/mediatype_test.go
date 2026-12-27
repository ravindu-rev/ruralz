// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import "testing"

func TestIsJSONMediaType(t *testing.T) {
	// JSON iff the media type is application/json or ends in +json,
	// case-insensitive, with parameters ignored.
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
	} {
		if got := IsJSONMediaType(ct); got != want {
			t.Fatalf("IsJSONMediaType(%q) = %v, want %v", ct, got, want)
		}
	}
}

// TestIsJSONBody: a body is JSON to the Node when its one Content-Type line says
// so and no content coding stands between the content and the bytes.
func TestIsJSONBody(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		h    map[string][]string
		want bool
	}{
		{"JSON", map[string][]string{"Content-Type": {"application/json"}}, true},
		{"identity", map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": {"Identity"}}, true},
		{"gzip", map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": {"gzip"}}, false},
		{"a coding on another line", map[string][]string{"Content-Type": {"application/problem+json"}, "Content-Encoding": {"identity", "br"}}, false},
		{"an unknown coding", map[string][]string{"Content-Type": {"application/json"}, "Content-Encoding": {"x-acme"}}, false},
		{"two media types", map[string][]string{"Content-Type": {"application/json", "application/json"}}, false},
		{"text", map[string][]string{"Content-Type": {"text/plain"}}, false},
		{"coded text", map[string][]string{"Content-Type": {"text/plain"}, "Content-Encoding": {"gzip"}}, false},
		{"no field", nil, false},
	} {
		if got := IsJSONBody(tc.h); got != tc.want {
			t.Errorf("%s: IsJSONBody = %t, want %t", tc.name, got, tc.want)
		}
	}
}
