// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package diag

import (
	"strings"
	"testing"
)

// TestQuote: a message quotes at most MaxQuoted code points of a value,
// marking the cut, and text that is no UTF-8 made printable.
func TestQuote(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"empty", "", `""`},
		{"short", "gpt-4o", `"gpt-4o"`},
		{"a quote and a newline", "a\"b\n", `"a\"b\n"`},
		{"at the bound", strings.Repeat("é", MaxQuoted), `"` + strings.Repeat("é", MaxQuoted) + `"`},
		{"past the bound", strings.Repeat("é", MaxQuoted+1), `"` + strings.Repeat("é", MaxQuoted) + `..."`},
		{"not UTF-8", "a\xffb", `"a�b"`},
	}
	for _, tt := range tests {
		if got := Quote(tt.in); got != tt.want {
			t.Errorf("%s: Quote = %s, want %s", tt.name, got, tt.want)
		}
	}
}
