// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discoverytest

import (
	"errors"
	"net"
	"testing"
)

// TestNoNames: neither a host nor a service exists, in the words of DNS.
func TestNoNames(t *testing.T) {
	_, host := NoNames{}.LookupIPAddr(t.Context(), "shop.example")
	_, _, service := NoNames{}.LookupSRV(t.Context(), "http", "tcp", "shop.example")
	for name, err := range map[string]error{"shop.example": host, "_http._tcp.shop.example": service} {
		var unknown *net.DNSError
		if !errors.As(err, &unknown) || !unknown.IsNotFound || unknown.Name != name {
			t.Errorf("the lookup of %s = %v, want that it does not exist", name, err)
		}
	}
}
