// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package sockbuf bounds what the kernel holds for the TCP connections of a
// process: what was written to one and has not been sent, and what the peer sent
// and nobody has read. The kernel's own bounds, net.ipv4.tcp_wmem and
// net.ipv4.tcp_rmem, let that be megabytes for each connection. It counts toward
// the memory of the process's container and toward no limit of the process, so
// whoever serves peers that it does not know sets bounds of its own
// (docs/architecture/03-data-plane.md "Bounded resources").
//
// A listening socket passes its bounds on to the connections that it accepts
// (Listening), so they hold from the first byte on. LimitUnsent and LimitUnread
// set them on a connection that is open.
//
// The bounds are Linux only; elsewhere the functions do nothing. None reports an
// error, since none is worth a connection: a kernel without an option holds what
// it always did.
package sockbuf

import (
	"net"
	"syscall"
)

// Unsent is how much of what a process writes to a connection the kernel holds
// before it sends it; a write waits while more than that is there. What has been
// sent and awaits its acknowledgment comes on top, as much as the way to the peer
// takes, so a peer far away gets a large message as fast as without the bound.
const Unsent = 128 << 10

// Unread is how much of what a client sent the kernel holds before the process that
// serves it reads it (LimitUnread). The process may take its time: it reads nothing
// behind a request that it answers, nor a body that nobody takes off its hands. The
// kernel's own bound does not even hold for data alone. It counts the memory of the
// packets, and widens a buffer for packets with little data until they fit: a client
// that sends 26 KB byte by byte makes it hold 24 MB.
const Unread = 256 << 10

// Listening gives the listening socket fd, and so each connection that it accepts,
// the bounds of Unsent and Unread.
func Listening(fd int) {
	limitUnsent(fd)
	limitUnread(fd, Unread)
}

// Control is the Control of a net.ListenConfig whose listeners have the bounds of
// Listening.
func Control(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) { Listening(int(fd)) })
}

// LimitUnsent bounds what the kernel holds unsent for c by Unsent. It leaves alone
// what is no connection of the kernel's.
func LimitUnsent(c net.Conn) { control(c, limitUnsent) }

// LimitUnread lets the kernel hold about n bytes that the peer of c sent and
// nobody has read. The kernel uses up to twice n for them, or twice
// net.core.rmem_max where that is less, since it counts the memory of the packets.
// As much comes from the peer in one round trip, so n also bounds how fast one far
// away sends. As LimitUnsent, it leaves alone what is no connection of the
// kernel's.
func LimitUnread(c net.Conn, n int) { control(c, func(fd int) { limitUnread(fd, n) }) }

// control runs set with the descriptor of c.
func control(c net.Conn, set func(fd int)) {
	sc, ok := c.(syscall.Conn)
	if !ok {
		return
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) { set(int(fd)) })
}
