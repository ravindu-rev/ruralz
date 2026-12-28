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
	// connect returns both ends of a connection to a listener of lc.
	connect := func(t *testing.T, lc net.ListenConfig) (dialed, accepted net.Conn) {
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		if dialed, err = new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = dialed.Close() })
		if accepted, err = ln.Accept(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = accepted.Close() })
		return dialed, accepted
	}
	for _, tt := range []struct {
		port    int
		bounded bool
	}{{PortAPI, true}, {PortStream, true}, {PortWebhook, true}, {PortAdmin, true}, {PortPeer, false}} {
		t.Run(strconv.Itoa(tt.port), func(t *testing.T) {
			like, accepted := connect(t, listenConfig(tt.port))
			unsent := 128 << 10
			if tt.bounded {
				// The same bound on another connection tells what the kernel makes of it.
				sockbuf.LimitUnread(like, 256<<10)
			} else {
				// A plain listener's connection tells the kernel's own bounds, which
				// differ between TCP and multipath TCP.
				_, like = connect(t, net.ListenConfig{})
				unsent = option(like, syscall.IPPROTO_TCP, notSentLowat)
			}
			unread := option(like, syscall.SOL_SOCKET, syscall.SO_RCVBUF)
			if v := option(accepted, syscall.IPPROTO_TCP, notSentLowat); v != unsent {
				t.Errorf("the kernel holds %d bytes unsent, want %d", v, unsent)
			}
			if v := option(accepted, syscall.SOL_SOCKET, syscall.SO_RCVBUF); v != unread {
				t.Errorf("the kernel takes %d bytes for what nobody has read, want %d", v, unread)
			}
		})
	}
}
