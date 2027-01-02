// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/netaddr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// SharesBroker reports whether the broker Upstreams a and b lead to one broker, as far as the
// configuration tells: they have a protocol and an Endpoint in common.
func SharesBroker(a, b *v1alpha1.UpstreamSpec) bool {
	if a.Protocol != b.Protocol {
		return false
	}
	at := make(map[string]bool, len(a.Endpoints))
	for _, e := range a.Endpoints {
		at[CanonicalAddress(e.Address)] = true
	}
	return slices.ContainsFunc(b.Endpoints, func(e v1alpha1.Endpoint) bool { return at[CanonicalAddress(e.Address)] })
}

// CanonicalAddress returns address in the one form in which Endpoints compare: an IP address in its
// canonical text, and a name in lower case without the dot at its end.
func CanonicalAddress(address string) string {
	to, err := netaddr.ParseHostPort(address)
	if err != nil {
		return address
	}
	host := strings.TrimSuffix(strings.ToLower(to.Host), ".")
	if to.Addr.IsValid() {
		host = to.Addr.String()
	}
	return net.JoinHostPort(host, strconv.Itoa(int(to.Port)))
}
