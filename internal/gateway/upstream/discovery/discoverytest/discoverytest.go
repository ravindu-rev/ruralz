// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package discoverytest has the DNS client of tests whose Upstreams have names for
// hosts. Production code never imports it.
package discoverytest

import (
	"context"
	"net"

	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
)

// NoNames is a DNS client that knows no name and asks no server, so a test depends on
// no network. A static Endpoint keeps its name then, and a dialer of the test, or its
// transport, gets it.
type NoNames struct{}

var _ discovery.Resolver = NoNames{}

// LookupIPAddr answers that host does not exist.
func (NoNames) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	return nil, unknown(host)
}

// LookupSRV answers that the service does not exist.
func (NoNames) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	return "", nil, unknown("_" + service + "._" + proto + "." + name)
}

// unknown is the answer of DNS for a name that does not exist.
func unknown(name string) error {
	return &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
}
