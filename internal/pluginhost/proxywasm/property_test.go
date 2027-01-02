// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"bytes"
	"slices"
	"testing"
	"time"
)

// TestSplitPath splits a path at its NUL bytes. The C++ SDK writes one behind the
// last segment too.
func TestSplitPath(t *testing.T) {
	for path, want := range map[string][]string{
		"":                           nil,
		"\x00":                       nil,
		"plugin_name":                {"plugin_name"},
		"request\x00path":            {"request", "path"},
		"request\x00path\x00":        {"request", "path"},
		"request\x00\x00path":        {"request", "", "path"},
		"request\x00path\x00\x00":    {"request", "path", ""},
		"request.path":               {"request.path"},
		"request\x00headers\x00x-id": {"request", "headers", "x-id"},
	} {
		if got := SplitPath(path); !slices.Equal(got, want) {
			t.Errorf("SplitPath(%q) = %q, want %q", path, got, want)
		}
	}
}

// TestPropertyValues pins the bytes of every type of value.
func TestPropertyValues(t *testing.T) {
	for name, tt := range map[string]struct{ got, want []byte }{
		"number":          {Integer(258), []byte{2, 1, 0, 0, 0, 0, 0, 0}},
		"negative number": {Integer(-1), []byte{255, 255, 255, 255, 255, 255, 255, 255}},
		"time":            {Timestamp(time.Unix(1, 2)), []byte{2, 202, 154, 59, 0, 0, 0, 0}},
		"duration":        {Duration(3 * time.Microsecond), []byte{184, 11, 0, 0, 0, 0, 0, 0}},
		"header map":      {Fields([]Field{{Name: "a", Value: "b"}}), []byte{1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 'a', 0, 'b', 0}},
	} {
		if !bytes.Equal(tt.got, tt.want) {
			t.Errorf("the bytes of a %s = %v, want %v", name, tt.got, tt.want)
		}
	}
}
