// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"net/http"
	"slices"
	"testing"
)

// TestWeakenETag: every strong entity-tag turns weak, any other line stays, and the lines
// that the header section had are left as they were.
func TestWeakenETag(t *testing.T) {
	for _, tt := range []struct {
		name        string
		lines, want []string
	}{
		{"no ETag", nil, nil},
		{"a strong one", []string{`"a"`}, []string{`W/"a"`}},
		{"a weak one", []string{`W/"a"`}, []string{`W/"a"`}},
		{"no entity-tag", []string{"a"}, []string{"a"}},
		{"several", []string{`W/"a"`, `"b"`, "c", `"d"`}, []string{`W/"a"`, `W/"b"`, "c", `W/"d"`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{"X-Other": {`"a"`}}
			if tt.lines != nil {
				h["Etag"] = tt.lines
			}
			before := slices.Clone(tt.lines)
			WeakenETag(h)
			if got := h["Etag"]; !slices.Equal(got, tt.want) || h.Get("X-Other") != `"a"` {
				t.Errorf("WeakenETag left %q, want the ETag %q", h, tt.want)
			}
			if !slices.Equal(tt.lines, before) {
				t.Errorf("WeakenETag wrote %q into the lines %q", tt.lines, before)
			}
		})
	}
	WeakenETag(nil)
}
