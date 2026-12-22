// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package topology

import (
	"errors"
	"net/netip"

	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// addBridge fails: only Linux has network namespaces.
func addBridge(string, netip.Prefix) error { return errors.ErrUnsupported }

// newNetNS fails: only Linux has network namespaces.
func newNetNS(string, string, netip.Prefix) (*proc.NetNS, error) { return nil, errors.ErrUnsupported }

// addRoute fails: only Linux has network namespaces.
func addRoute(netip.Addr, netip.Addr) error { return errors.ErrUnsupported }
