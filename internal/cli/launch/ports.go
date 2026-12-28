// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
)

// portAttempts bounds the search for a free loopback port. Windows reserves
// whole blocks of ports, others for UDP than for TCP.
const portAttempts = 1024

// freeLoopbackPort returns a port free on 127.0.0.1 and, where the host has
// an IPv6 loopback, on ::1, the addresses ruralzd binds under
// RURALZ_BIND_LOOPBACK, and that taken does not report. It is free for TCP
// and for UDP, which a listener with http3 also binds, now or after the
// Bundle changed.
func freeLoopbackPort(ctx context.Context, taken func(int) bool) (int, error) {
	var lc net.ListenConfig
	for range portAttempts {
		ln, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, noResult("find a free loopback port", err)
		}
		addr, ok := ln.Addr().(*net.TCPAddr)
		if !ok {
			_ = ln.Close()
			return 0, command.NoResultf("find a free loopback port: unexpected address %v", ln.Addr())
		}
		port := addr.Port
		free := !taken(port) && !ipv6Busy(ctx, port) && udpFree(ctx, port) == nil
		_ = ln.Close()
		if free {
			return port, nil
		}
	}
	return 0, command.NoResultf("find a free loopback port: none free in %d attempts", portAttempts)
}

// ipv6Busy reports whether port is taken on ::1. Any failure other than a
// taken address means the host has no IPv6 loopback, so ruralzd binds
// 127.0.0.1 alone.
func ipv6Busy(ctx context.Context, port int) bool {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
	if err == nil {
		_ = ln.Close()
		return false
	}
	return errors.Is(err, syscall.EADDRINUSE)
}

// CheckPortsFree test-binds every port of r on 127.0.0.1 and ::1, as
// ruralzd will bind them under RURALZ_BIND_LOOPBACK, UDP included for a
// listener with http3, and exits 2 naming the first port that is busy
// (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched by the
// CLI", Ports): without the rewrite the CLI checks before the launch.
func CheckPortsFree(ctx context.Context, r *Render) error {
	check := func(what string, port int, free func(context.Context, int) error) error {
		if err := free(ctx, port); err != nil {
			return command.NoResultf("%s: port %d is busy: %v; free it or use --ephemeral-ports", what, port, err)
		}
		return nil
	}
	for _, l := range r.Listeners {
		if err := check("listener "+l.Name, l.TestPort, portFree); err != nil {
			return err
		}
		if !l.HTTP3 {
			continue
		}
		if err := check("listener "+l.Name, l.TestPort, udpFree); err != nil {
			return err
		}
	}
	return check("the admin port", r.Admin.TestPort, portFree)
}

// portFree test-binds the TCP port on 127.0.0.1, then on ::1 where the host
// has one.
func portFree(ctx context.Context, port int) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	if ipv6Busy(ctx, port) {
		return fmt.Errorf("listen tcp6 [::1]:%d: %w", port, syscall.EADDRINUSE)
	}
	return nil
}

// udpFree test-binds the UDP port on 127.0.0.1, then on ::1 where the host
// has one.
func udpFree(ctx context.Context, port int) error {
	var lc net.ListenConfig
	v4, err := lc.ListenPacket(ctx, "udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer func() { _ = v4.Close() }()
	v6, err := lc.ListenPacket(ctx, "udp6", net.JoinHostPort("::1", strconv.Itoa(port)))
	switch {
	case err == nil:
		_ = v6.Close()
	case errors.Is(err, syscall.EADDRINUSE):
		return err
	}
	return nil
}
