// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import "testing"

// TestSameAuthority checks that two authorities are compared in lower case and without
// the default port of their scheme, and that nothing else makes them equal.
func TestSameAuthority(t *testing.T) {
	for _, tt := range []struct {
		a, b, scheme string
		want         bool
	}{
		{"API.example:443", "api.example", "https", true},
		{"api.example", "API.example:443", "https", true},
		{"api.example:443", "api.example:443", "https", true},
		{"api.example:80", "api.example", "https", false},
		{"api.example:80", "api.example", "http", true},
		{"api.example:443", "api.example", "http", false},
		{"api.example:8443", "api.example", "https", false},
		{"api.example:8443", "api.example:8443", "https", true},
		{"api.example:8443", "api.example:9443", "https", false},
		{"other.example", "api.example", "http", false},
		{"api.example.", "api.example", "http", false},
		{"[2001:DB8::80]:80", "[2001:db8::80]", "http", true},
		{"[2001:db8::80]", "[2001:db8::]", "http", false},
	} {
		if got := SameAuthority(tt.a, tt.b, tt.scheme); got != tt.want {
			t.Errorf("SameAuthority(%q, %q, %s) = %t, want %t", tt.a, tt.b, tt.scheme, got, tt.want)
		}
	}
}
