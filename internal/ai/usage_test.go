// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"reflect"
	"testing"
)

// TestUsage: every input token counts toward a long prompt, cached ones
// included, a Token Budget is charged those and the output, and reasoning,
// a part of the output, counts once.
func TestUsage(t *testing.T) {
	u := Usage{Input: 1, CacheRead: 20, CacheWrite: 300, ExtendedCacheWrite: 4000, Output: 50000, Reasoning: 40000, WebSearches: 7, WebFetches: 8}
	if got := u.AllInput(); got != 4321 {
		t.Errorf("AllInput() = %d, want 4321", got)
	}
	if got := u.Tokens(); got != 54321 {
		t.Errorf("Tokens() = %d, want 54321", got)
	}
	if got := (Usage{}).Tokens(); got != 0 {
		t.Errorf("Tokens() of nothing = %d", got)
	}
}

// TestUsageAdd: the usage of two attempts adds up count by count, whatever
// counts Usage holds.
func TestUsageAdd(t *testing.T) {
	var u, v Usage
	a, b := reflect.ValueOf(&u).Elem(), reflect.ValueOf(&v).Elem()
	for i := range a.NumField() {
		a.Field(i).SetInt(int64(i + 1))
		b.Field(i).SetInt(int64(100 * (i + 1)))
	}
	sum := reflect.ValueOf(u.Add(v))
	for i := range sum.NumField() {
		if got, want := sum.Field(i).Int(), int64(101*(i+1)); got != want {
			t.Errorf("Add(): %s = %d, want %d", sum.Type().Field(i).Name, got, want)
		}
	}
}
