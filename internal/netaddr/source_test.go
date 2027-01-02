// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package netaddr

import "testing"

// TestSourceOf: a limit counts an IPv4 client by its address, however that is
// written, an IPv6 client by its /64, a link-local address by itself, and all
// whose address cannot be read as one. The port and the zone do not matter.
func TestSourceOf(t *testing.T) {
	for address, want := range map[string]Source{
		"192.0.2.7:52110":                        "192.0.2.7",
		"192.0.2.7:1":                            "192.0.2.7",
		"192.0.2.7":                              "192.0.2.7",
		"192.0.2.8:52110":                        "192.0.2.8",
		"[::ffff:192.0.2.7]:52110":               "192.0.2.7",
		"::ffff:192.0.2.7":                       "192.0.2.7",
		"169.254.7.1:52110":                      "169.254.7.1",
		"[2001:db8:1:2::1]:52110":                "2001:db8:1:2::/64",
		"[2001:db8:1:2:ffff:ffff:ffff:ffff]:443": "2001:db8:1:2::/64",
		"[2001:DB8:1:2::1%eth0]:443":             "2001:db8:1:2::/64",
		"2001:db8:1:2::1":                        "2001:db8:1:2::/64",
		"[2001:db8:1:3::1]:52110":                "2001:db8:1:3::/64",
		"[::1]:52110":                            "::/64",
		"[fe80::1]:52110":                        "fe80::1",
		"[fe80::1%eth0]:52110":                   "fe80::1",
		"[fe80::1%eth1]:443":                     "fe80::1",
		"[fe80::2%eth0]:52110":                   "fe80::2",
		"[febf::1]:52110":                        "febf::1",
		"[fec0::1]:52110":                        "fec0::/64",
		"":                                       "unknown",
		"@":                                      "unknown",
		"client.example:52110":                   "unknown",
		"192.0.2.7:http":                         "unknown",
		"[2001:db8:1:2::1]":                      "unknown",
	} {
		if got := SourceOf(address); got != want {
			t.Errorf("SourceOf(%q) = %q, want %q", address, got, want)
		}
	}
}
