// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package reuseport

import (
	"context"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/ravindu-rev/ruralz/internal/sockbuf"
)

// option returns the value of an option of c's socket.
func option(t *testing.T, c net.Conn, level, name int) int {
	t.Helper()
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var serr error
	if err := rc.Control(func(fd uintptr) { v, serr = unix.GetsockoptInt(int(fd), level, name) }); err != nil || serr != nil {
		t.Fatal(err, serr)
	}
	return v
}

// pair returns both ends of a connection that ln accepted.
func pair(t *testing.T, ln *net.TCPListener) (dialed, accepted net.Conn) {
	t.Helper()
	var d net.Dialer
	dialed, err := d.DialContext(t.Context(), "tcp", portAddr(ln))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dialed.Close() })
	accepted, err = ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accepted.Close() })
	return dialed, accepted
}

// TestUnsentOfAcceptedConnections: a connection has the bound of what the
// kernel holds unsent from the socket that accepted it, whichever way that was
// opened (docs/architecture/03-data-plane.md "Bounded resources").
func TestUnsentOfAcceptedConnections(t *testing.T) {
	for _, tt := range []struct {
		name string
		open func(context.Context, string) (*net.TCPListener, error)
		addr string
	}{
		{"one address", Listen, "127.0.0.1:0"},
		{"every interface", Listen, ":0"},
		{"bound first", func(ctx context.Context, addr string) (*net.TCPListener, error) {
			s, err := Bind(ctx, addr)
			if err != nil {
				return nil, err
			}
			return s.Listen()
		}, "127.0.0.1:0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ln, err := tt.open(t.Context(), tt.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			_, accepted := pair(t, ln)
			if v := option(t, accepted, unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT); v != 128<<10 {
				t.Errorf("the kernel holds %d bytes unsent for a connection, want 128 KiB", v)
			}
		})
	}
}

// TestUnreadWindow: with sockbuf.LimitUnread on a connection that is open
// already, the peer may send about as much as the bound in one round trip: more
// than the 64 KiB that the connection began with, which SO_RCVBUF alone leaves it
// on some kernels, and no more than the buffer holds.
func TestUnreadWindow(t *testing.T) {
	const n = 192 << 10
	most, err := os.ReadFile("/proc/sys/net/core/rmem_max")
	if err != nil {
		t.Skipf("the kernel does not tell its bound: %v", err)
	}
	if m, err := strconv.Atoi(strings.TrimSpace(string(most))); err != nil || m < n {
		t.Skipf("net.core.rmem_max is %s", most)
	}
	dialed, accepted := pair(t, listenOn(t, "127.0.0.1:0"))
	sockbuf.LimitUnread(dialed, n)
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = io.Copy(io.Discard, dialed) })
	defer wg.Wait()
	defer func() { _ = accepted.Close() }()
	rc, err := accepted.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	widest, piece := 0, make([]byte, 16<<10)
	for range 2048 {
		if _, err := accepted.Write(piece); err != nil {
			t.Fatal(err)
		}
		var info *unix.TCPInfo
		var serr error
		if err := rc.Control(func(fd uintptr) { info, serr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO) }); err != nil || serr != nil {
			t.Fatal(err, serr)
		}
		widest = max(widest, int(info.Snd_wnd))
	}
	if widest == 0 {
		t.Skip("the kernel does not tell the window")
	}
	if widest < n/2 || widest > 2*n {
		t.Errorf("the peer may send %d bytes in one round trip, want about %d", widest, n)
	}
	t.Logf("the peer may send %d bytes in one round trip", widest)
}
