// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package sockbuf

import (
	"errors"
	"io"
	"net"
	"syscall"
	"testing"
)

// option returns the value of an option of c's socket.
func option(t *testing.T, c syscall.Conn, level, name int) int {
	t.Helper()
	rc, err := c.SyscallConn()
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

// TestLimits checks the options that the two bounds set on a connection that is
// open already, and that the same connection behind a type of its own stays as it
// is.
func TestLimits(t *testing.T) {
	c, _ := pair(t, listen(t))
	if v := option(t, c, syscall.IPPROTO_TCP, notSentLowat); v != 0 {
		t.Errorf("a connection that nobody bounds has the bound %d", v)
	}
	LimitUnsent(c)
	if v := option(t, c, syscall.IPPROTO_TCP, notSentLowat); v != Unsent {
		t.Errorf("the kernel holds %d bytes unsent, want %d", v, Unsent)
	}
	const n = 48 << 10
	LimitUnread(c, n)
	if v := option(t, c, syscall.SOL_SOCKET, syscall.SO_RCVBUF); v != 2*n {
		t.Errorf("the kernel takes %d bytes for what nobody has read, want %d", v, 2*n)
	}
	if v := option(t, c, syscall.IPPROTO_TCP, syscall.TCP_WINDOW_CLAMP); v != n {
		t.Errorf("the window may be as large as %d bytes, want %d", v, n)
	}
	LimitUnread(notSocket{c}, 2*n)
	if v := option(t, c, syscall.SOL_SOCKET, syscall.SO_RCVBUF); v != 2*n {
		t.Errorf("a connection of another type changed the bound to %d", v)
	}
}

// TestListening: a connection has the bounds of the socket that accepted it.
func TestListening(t *testing.T) {
	ln := listen(t)
	bound(t, ln)
	like, accepted := pair(t, ln)
	if v := option(t, accepted, syscall.IPPROTO_TCP, notSentLowat); v != Unsent {
		t.Errorf("the kernel holds %d bytes unsent, want %d", v, Unsent)
	}
	// The kernel may cut the bound, to twice net.core.rmem_max.
	LimitUnread(like, Unread)
	if v, want := option(t, accepted, syscall.SOL_SOCKET, syscall.SO_RCVBUF), option(t, like, syscall.SOL_SOCKET, syscall.SO_RCVBUF); v != want {
		t.Errorf("the kernel takes %d bytes for what nobody has read, want %d", v, want)
	}
}

// TestSmallPackets: the kernel takes no more memory for packets with little data
// than for others, however many of them wait for somebody to read them. Without the
// bound it widens the buffer until they fit, 700 bytes and more for each.
func TestSmallPackets(t *testing.T) {
	// More than what the peer's kernel holds back, so that most have come before
	// anybody reads.
	const packets = 16 << 10
	ln := listen(t)
	bound(t, ln)
	dialed, accepted := pair(t, ln)
	before := option(t, accepted, syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	rc, err := dialed.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	for i := range packets {
		var serr error
		if err := rc.Write(func(fd uintptr) bool {
			// MSG_EOR keeps the kernel from joining a packet with the next.
			_, serr = syscall.SendmsgN(int(fd), []byte{'x'}, nil, nil, syscall.MSG_EOR|syscall.MSG_DONTWAIT)
			return !errors.Is(serr, syscall.EAGAIN)
		}); err != nil || serr != nil {
			t.Fatalf("packet %d: %v, %v", i, err, serr)
		}
	}
	if _, err := io.ReadFull(accepted, make([]byte, packets)); err != nil {
		t.Fatal(err)
	}
	if after := option(t, accepted, syscall.SOL_SOCKET, syscall.SO_RCVBUF); after != before {
		t.Errorf("the kernel takes %d bytes behind %d packets of one byte, want the %d of the bound", after, packets, before)
	}
}

// bound gives a listener its bounds.
func bound(t *testing.T, ln *net.TCPListener) {
	t.Helper()
	rc, err := ln.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Control(func(fd uintptr) { Listening(int(fd)) }); err != nil {
		t.Fatal(err)
	}
}
