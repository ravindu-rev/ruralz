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

// TestBoundsOfAcceptedConnections: a connection has the bounds of what the kernel
// holds unsent and unread from the socket that accepted it, whichever way that was
// opened (docs/architecture/03-data-plane.md "Bounded resources").
func TestBoundsOfAcceptedConnections(t *testing.T) {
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
			like, accepted := pair(t, ln)
			if v := option(t, accepted, unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT); v != 128<<10 {
				t.Errorf("the kernel holds %d bytes unsent for a connection, want 128 KiB", v)
			}
			// The same bound on another connection tells what the kernel makes of it.
			sockbuf.LimitUnread(like, 256<<10)
			if v, want := option(t, accepted, unix.SOL_SOCKET, unix.SO_RCVBUF), option(t, like, unix.SOL_SOCKET, unix.SO_RCVBUF); v != want {
				t.Errorf("the kernel takes %d bytes for what nobody has read, want the %d of a bound of 256 KiB", v, want)
			}
		})
	}
}

// TestUnreadWindow: a peer may send about as much in one round trip as the bound
// says: more than the 64 KiB that a connection begins with, and no more than the
// buffer holds. So it is on a connection that has the bound from the socket that
// accepted it, and on one that got it while it was open, which SO_RCVBUF alone
// leaves at those 64 KiB on some kernels.
func TestUnreadWindow(t *testing.T) {
	most, err := os.ReadFile("/proc/sys/net/core/rmem_max")
	if err != nil {
		t.Skipf("the kernel does not tell its bound: %v", err)
	}
	cut, err := strconv.Atoi(strings.TrimSpace(string(most)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name  string
		n     int
		sides func(*testing.T) (reader, writer net.Conn)
	}{
		{"accepted", sockbuf.Unread, func(t *testing.T) (reader, writer net.Conn) {
			dialed, accepted := pair(t, listenOn(t, "127.0.0.1:0"))
			return accepted, dialed
		}},
		{"open already", 192 << 10, func(t *testing.T) (reader, writer net.Conn) {
			dialed, accepted := pair(t, listenOn(t, "127.0.0.1:0"))
			sockbuf.LimitUnread(dialed, 192<<10)
			return dialed, accepted
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := min(tt.n, cut)
			if n < 128<<10 {
				t.Skipf("net.core.rmem_max is %d", cut)
			}
			reader, writer := tt.sides(t)
			var wg sync.WaitGroup
			wg.Go(func() { _, _ = io.Copy(io.Discard, reader) })
			defer wg.Wait()
			defer func() { _ = writer.Close() }()
			rc, err := writer.(*net.TCPConn).SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			widest, piece := 0, make([]byte, 16<<10)
			for range 2048 {
				if _, err := writer.Write(piece); err != nil {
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
		})
	}
}
