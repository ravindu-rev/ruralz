// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package control

import (
	"net"
	"strconv"
	"syscall"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/sockbuf"
)

// TestConnectionBuffers: on each port that anybody may connect to, the kernel holds
// at most 128 KiB of a connection that a replica wrote and it has not sent, and
// about 256 KiB that came and nobody has read. The peer port keeps the kernel's own
// bounds (docs/architecture/04-control-plane-and-gitops.md "API summary").
func TestConnectionBuffers(t *testing.T) {
	// notSentLowat is TCP_NOTSENT_LOWAT, which package syscall does not name.
	const notSentLowat = 0x19
	option := func(c net.Conn, level, name int) int {
		rc, err := c.(*net.TCPConn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var v int
		var serr error
		if err := rc.Control(func(fd uintptr) { v, serr = syscall.GetsockoptInt(int(fd), level, name) }); err != nil || serr != nil {
			t.Fatal(err, serr)
		}
		return v
	}
	for _, tt := range []struct {
		port    int
		bounded bool
	}{{PortAPI, true}, {PortStream, true}, {PortAdmin, true}, {PortPeer, false}} {
		t.Run(strconv.Itoa(tt.port), func(t *testing.T) {
			lc := listenConfig(tt.port)
			ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			dialed, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = dialed.Close() }()
			accepted, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = accepted.Close() }()
			unsent, unread := 0, option(dialed, syscall.SOL_SOCKET, syscall.SO_RCVBUF)
			if tt.bounded {
				// The same bound on another connection tells what the kernel makes of it.
				sockbuf.LimitUnread(dialed, 256<<10)
				unsent, unread = 128<<10, option(dialed, syscall.SOL_SOCKET, syscall.SO_RCVBUF)
			}
			if v := option(accepted, syscall.IPPROTO_TCP, notSentLowat); v != unsent {
				t.Errorf("the kernel holds %d bytes unsent, want %d", v, unsent)
			}
			if v := option(accepted, syscall.SOL_SOCKET, syscall.SO_RCVBUF); v != unread {
				t.Errorf("the kernel takes %d bytes for what nobody has read, want %d", v, unread)
			}
		})
	}
}
