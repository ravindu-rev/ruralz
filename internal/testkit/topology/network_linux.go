// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package topology

import (
	"net/netip"

	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// addBridge adds a network's bridge.
func addBridge(name string, prefix netip.Prefix) error { return proc.AddBridge(name, prefix) }

// newNetNS adds a host to a bridge.
func newNetNS(bridge, name string, prefix netip.Prefix) (*proc.NetNS, error) {
	return proc.NewNetNS(bridge, name, prefix)
}

// addRoute gives the caller's network namespace a route.
func addRoute(to, via netip.Addr) error { return proc.AddRoute(to, via) }
