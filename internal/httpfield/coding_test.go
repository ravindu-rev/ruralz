// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import "testing"

// TestNamesCoding checks what counts as a content coding: every name but
// identity, in any letter case, on any line and at any place of a list.
func TestNamesCoding(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		lines []string
		want  bool
	}{
		{nil, false},
		{[]string{""}, false},
		{[]string{"identity"}, false},
		{[]string{"Identity , \t", ",identity"}, false},
		{[]string{"gzip"}, true},
		{[]string{"identity, br"}, true},
		{[]string{"identity", "deflate"}, true},
		{[]string{"identity;q=1"}, true},
		{[]string{"x-unknown"}, true},
	} {
		if got := NamesCoding(tt.lines); got != tt.want {
			t.Errorf("NamesCoding(%q) = %t, want %t", tt.lines, got, tt.want)
		}
	}
}
