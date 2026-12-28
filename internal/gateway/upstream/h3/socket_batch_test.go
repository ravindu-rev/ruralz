// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build darwin || freebsd || linux

package h3

import (
	"crypto/tls"
	"errors"
	"net"
	"syscall"
	"testing"
)

// closedPort returns an address of the loopback interface on which nobody
// takes a datagram. A socket connected to another peer holds the port, so no
// other process can get it.
func closedPort(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	peer, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	c, err := (&net.Dialer{}).DialContext(t.Context(), "udp", peer.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c.LocalAddr().String()
}

// TestDialClosedPort: a port nobody listens on fails the dial when the kernel
// says so, long before its bound, and not as a handshake.
func TestDialClosedPort(t *testing.T) {
	c, err := dialKernel(t.Context(), closedPort(t), &tls.Config{ServerName: testHost, MinVersion: tls.VersionTLS13})
	if c != nil || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("Dial() = %v, %v, want ECONNREFUSED", c, err)
	}
	wantHandshake(t, err, false)
}

// TestServerPortCloses: a server whose port closed without a word loses the
// connection, and the request on it, when the kernel says so, long before a
// ping goes unanswered.
func TestServerPortCloses(t *testing.T) {
	k := newKernel(t, ok)
	if got, err := k.send(t, "content"); err != nil || got != "ok" {
		t.Fatalf("got %q, %v", got, err)
	}
	k.pool.mu.Lock()
	first := k.pool.members[0].conn
	k.pool.mu.Unlock()
	k.stop()
	if got, err := k.send(t, "content"); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("got %q, %v, want ECONNREFUSED", got, err)
	}
	<-first.ended()
}

// TestLook: the report that a datagram was too large for the path, which path
// MTU discovery provokes, is no failure of the socket.
func TestLook(t *testing.T) {
	for _, last := range []error{nil, syscall.EAGAIN, syscall.ECONNREFUSED} {
		answers := []error{syscall.EMSGSIZE, syscall.EINTR, syscall.EMSGSIZE, last, syscall.EBADF}
		calls := 0
		err := look(func() error {
			calls++
			return answers[calls-1]
		})
		if !errors.Is(err, last) || calls != 4 {
			t.Errorf("look() = %v after %d calls, want %v after 4", err, calls, last)
		}
	}
}
