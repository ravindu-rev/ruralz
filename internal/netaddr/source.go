// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package netaddr

import "net/netip"

// sourceBits is the prefix of an IPv6 address that counts as one client: a
// network gives its clients a /64 each, or more, and every one picks its
// addresses in it.
const sourceBits = 64

// Source is a client as the limits per source address count it. Its text is
// for people too, such as 192.0.2.7 and 2001:db8:1:2::/64.
type Source string

// unknownSource is every client whose address cannot be read.
const unknownSource Source = "unknown"

// SourceOf returns whom a limit counts for a client's address, with or without
// a port: an IPv4 address, in IPv6 notation too, and the /64 of an IPv6
// address. All hosts of one link have link-local addresses (fe80::/10) of one
// /64, so each of these addresses counts by itself. The zone of an address is
// the server's own name for a link and no part of the client.
func SourceOf(address string) Source {
	client, err := netip.ParseAddrPort(address)
	ip := client.Addr()
	if err != nil {
		if ip, err = netip.ParseAddr(address); err != nil {
			return unknownSource
		}
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is4() || ip.IsLinkLocalUnicast() {
		return Source(ip.String())
	}
	return Source(netip.PrefixFrom(ip, sourceBits).Masked().String())
}
