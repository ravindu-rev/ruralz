// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reuseport

import (
	"fmt"
	"net"
	"slices"
	"sync"
	"syscall"
)

// Group mirrors one port's reuseport group as the kernel orders this
// process's sockets in it, the listening sockets of a TCP port or the
// bound ones of a UDP port, which are two groups: Add appends a socket
// that just joined, and Remove puts the last socket in the position of one
// that closed, as the kernel does. Positions count this process's sockets
// only, so they match the kernel's while no other process has a socket in
// the group, and a handover successor's socket, which joins after this
// process's sockets, sits at position Len. A Group is safe for concurrent
// use; the caller keeps Add and Remove in step with the sockets' joining,
// at listen for TCP and at bind for UDP, and their close.
type Group struct {
	mu      sync.Mutex
	members []syscall.Conn
}

// Add records s, a *net.TCPListener that has just started listening on the
// group's port or a *net.UDPConn just bound to it. Adding a recorded
// socket again does nothing.
func (g *Group) Add(s syscall.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !slices.Contains(g.members, s) {
		g.members = append(g.members, s)
	}
}

// Remove records that s has closed: the last socket takes its position.
// Removing a socket that is not recorded does nothing.
func (g *Group) Remove(s syscall.Conn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := slices.Index(g.members, s)
	if i < 0 {
		return
	}
	last := len(g.members) - 1
	g.members[i] = g.members[last]
	g.members[last] = nil
	g.members = g.members[:last]
}

// Len returns the number of recorded sockets.
func (g *Group) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.members)
}

// Index returns the position of s in the group, or -1.
func (g *Group) Index(s syscall.Conn) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Index(g.members, s)
}

// Pin steers every new connection of the port, or every datagram of a UDP
// port, to s, a recorded socket.
func (g *Group) Pin(s syscall.Conn) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := slices.Index(g.members, s)
	if i < 0 {
		return fmt.Errorf("reuseport: pin: socket %v is not in the group", addrOf(s))
	}
	return Steer(s, i)
}

// SteerTo steers every new connection of the port, or every datagram of a
// UDP port, to position index of the group, attaching the program through
// a recorded socket; index Len is the first socket another process added
// after this process's sockets. An empty group has no socket to attach
// through and steers nothing.
func (g *Group) SteerTo(index int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.members) == 0 {
		return nil
	}
	return Steer(g.members[0], index)
}

// addrOf returns the local address of a socket.
func addrOf(s syscall.Conn) net.Addr {
	switch v := s.(type) {
	case interface{ Addr() net.Addr }:
		return v.Addr()
	case interface{ LocalAddr() net.Addr }:
		return v.LocalAddr()
	default:
		return nil
	}
}
