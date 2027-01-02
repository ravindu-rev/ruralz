// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package brokermsg

import (
	"errors"
	"strings"
	"testing"
)

// TestCheckExtension covers the names and the values of SASL extensions, with every byte
// in both places.
func TestCheckExtension(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, ext, value string
		want             error
	}{
		{"the cluster of Confluent Cloud", "logicalCluster", "lkc-1a2b3c", nil},
		{"two identity pools", "identityPoolId", "pool-a1,pool-b2", nil},
		{"one letter and one byte", "a", "b", nil},
		{"a value with the sign between name and value", "traceId", "a=b=", nil},
		{"the longest value", "x", strings.Repeat("v", MaxExtensionValue), nil},
		{"a longer value", "x", strings.Repeat("v", MaxExtensionValue+1), errExtensionLong},
		{"an empty value", "x", "", errExtensionEmpty},
		{"an empty name", "", "v", errExtensionName},
		{"the name of the access token", "auth", "v", errExtensionAuth},
		{"a name that begins with that one", "authority", "v", nil},
		{"that name in another case, which is another one to a broker", "Auth", "v", nil},
		{"a letter of another alphabet", "é", "v", errExtensionName},
		{"text beyond ASCII", "x", "é", errExtensionChar},
	} {
		if err := CheckExtension(tc.ext, tc.value); !errors.Is(err, tc.want) {
			t.Errorf("%s: CheckExtension(%q, %q) = %v, want %v", tc.name, tc.ext, tc.value, err, tc.want)
		}
	}
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	for i := range 256 {
		c := string([]byte{byte(i)})
		if got, want := CheckExtension("x"+c, "v") == nil, strings.Contains(letters, c); got != want {
			t.Errorf("a name with the byte %#02x is taken: %t, want %t", i, got, want)
		}
		if got, want := CheckExtension("x", "v"+c) == nil, i >= 0x20 && i <= 0x7e || i == '\t' || i == '\r' || i == '\n'; got != want {
			t.Errorf("a value with the byte %#02x is taken: %t, want %t", i, got, want)
		}
	}
}
