// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package sockbuf

import (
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
	_, accepted := pair(t, ln)
	if v := option(t, accepted, syscall.IPPROTO_TCP, notSentLowat); v != Unsent {
		t.Errorf("the kernel holds %d bytes unsent, want %d", v, Unsent)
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
