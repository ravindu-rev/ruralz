// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"cmp"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"
)

// TestCompareLikeOPA checks that values have the order that they have in OPA.
func TestCompareLikeOPA(t *testing.T) {
	s := newSampler("compare")
	equal := 0
	for i := range 20_000 {
		b, depth := newBudget(nil), 1+i%3
		x, y := s.value(depth), s.value(depth)
		if got, want := cmp.Compare(b.compare(x.Value, y.Value), 0), cmp.Compare(ast.Compare(x.Value, y.Value), 0); got != want {
			t.Fatalf("compare(%v, %v) = %d, want %d", x, y, got, want)
		}
		if got, want := b.equal(x, y), x.Equal(y); got != want {
			t.Fatalf("equal(%v, %v) = %t, want %t", x, y, got, want)
		}
		if c := b.compare(x.Value, x.Copy().Value); c != 0 || b.err() != nil {
			t.Fatalf("compare(%v) with a copy = %d, %v, want 0", x, c, b.err())
		}
		if x.Equal(y) {
			equal++
		}
	}
	if equal < 300 {
		t.Errorf("%d pairs were equal, want more", equal)
	}
}
