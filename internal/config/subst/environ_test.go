// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package subst

import "testing"

// TestLiteral covers the texts that read the same in every Environment, and
// that Literal undoes Escape.
func TestLiteral(t *testing.T) {
	for _, tt := range []struct {
		in, want string
		ok       bool
	}{
		{in: "", ok: true},
		{in: "pb/api.pb", want: "pb/api.pb", ok: true},
		{in: "$x $ {y} $$ a$", want: "$x $ {y} $$ a$", ok: true},
		{in: "a-$${A}-b", want: "a-${A}-b", ok: true},
		{in: "a-${A}"},
		{in: "${A:-pb/api.pb}"},
		{in: "$${A}/${B}"},
		{in: "$${A}/${B-c}"},
		{in: "${"},
	} {
		if got, ok := Literal(tt.in); got != tt.want || ok != tt.ok {
			t.Errorf("Literal(%q) = %q, %v, want %q, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
	for _, s := range []string{"${A}", "$${A}", "${", "a$${b${c}", "$"} {
		if got, ok := Literal(Escape(s)); got != s || !ok {
			t.Errorf("Literal(Escape(%q)) = %q, %v", s, got, ok)
		}
	}
}
