// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sockbuf

import (
	"net"
	"testing"
)

// notSocket is a connection that is none of the kernel's.
type notSocket struct{ net.Conn }

// TestOtherConnections: a connection that is none of the kernel's, or that is
// closed, stays as it is, on every platform.
func TestOtherConnections(t *testing.T) {
	near, far := net.Pipe()
	defer func() { _, _ = near.Close(), far.Close() }()
	closed, _ := pair(t, listen(t))
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []net.Conn{near, notSocket{near}, closed} {
		LimitUnsent(c)
		LimitUnread(c, 64<<10)
	}
	go func() { _, _ = far.Write([]byte("orders")) }()
	b := make([]byte, 6)
	if n, err := near.Read(b); err != nil || string(b[:n]) != "orders" {
		t.Errorf("the connection reads %q, %v", b[:n], err)
	}
}

// listen returns a listener on loopback that ends with the test.
func listen(t *testing.T) *net.TCPListener {
	t.Helper()
	return listenWith(t, net.ListenConfig{})
}

// listenWith is listen with a configuration.
func listenWith(t *testing.T, lc net.ListenConfig) *net.TCPListener {
	t.Helper()
	lc.SetMultipathTCP(false)
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.(*net.TCPListener)
}

// pair returns both ends of a connection that ln accepted.
func pair(t *testing.T, ln *net.TCPListener) (dialed, accepted *net.TCPConn) {
	t.Helper()
	c, err := new(net.Dialer).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dialed = c.(*net.TCPConn)
	t.Cleanup(func() { _ = dialed.Close() })
	accepted, err = ln.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accepted.Close() })
	return dialed, accepted
}
