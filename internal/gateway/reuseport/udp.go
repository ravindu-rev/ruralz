// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reuseport

import (
	"context"
	"fmt"
	"net"
)

// ListenUDP opens a UDP socket bound to addr with SO_REUSEPORT where the
// platform shares ports (SharedPorts). A UDP socket has no listen step: it
// joins its port's reuseport group, at the end, as it binds, and receives
// what the group's program sends to its position from then on. It never
// sets SO_REUSEADDR, with which two UDP sockets share a port without
// SO_REUSEPORT, so ProbeUDP sees every socket bound to the port. An empty
// host binds every interface: an IPv6 socket that also takes IPv4, or an
// IPv4 socket when the kernel has no IPv6, as Bind does.
func ListenUDP(ctx context.Context, addr string) (*net.UDPConn, error) {
	return listenUDP(ctx, udpConfig(), addr)
}

// ProbeUDP binds a UDP socket to addr without SO_REUSEPORT and closes it
// at once: it fails, with an error matching syscall.EADDRINUSE on Linux,
// when another socket is bound to the port, with SO_REUSEPORT or not. A
// lock holder probes the UDP port of an HTTP/3 listener it does not serve
// yet, as Probe does for TCP ("Pinning" in ADR-0015).
func ProbeUDP(ctx context.Context, addr string) error {
	c, err := listenUDP(ctx, net.ListenConfig{}, addr)
	if err != nil {
		return err
	}
	return c.Close()
}

// listenUDP binds addr through lc.
func listenUDP(ctx context.Context, lc net.ListenConfig, addr string) (*net.UDPConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := parseAddr(addr); err != nil {
		return nil, err
	}
	pc, err := lc.ListenPacket(ctx, "udp", addr)
	if err != nil {
		return nil, err
	}
	c, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("reuseport: %T is not a UDP socket", pc)
	}
	return c, nil
}
