// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package reuseport

import (
	"errors"
	"net"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

// routeUDP sends dials datagrams to addr, each from a socket of its own,
// and returns, per datagram, the index in cs of the socket that received
// it. Every socket reads in its own goroutine until all datagrams arrived;
// a past deadline then stops them and is cleared again. The wait is
// bounded only so that a misrouted datagram fails the test instead of
// hanging it.
func routeUDP(t *testing.T, addr string, cs ...*net.UDPConn) []int {
	t.Helper()
	type hit struct{ sock, port int }
	hits := make(chan hit, dials)
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Go(func() {
			for {
				_, from, err := c.ReadFrom(make([]byte, 16))
				if err != nil {
					return
				}
				hits <- hit{sock: i, port: from.(*net.UDPAddr).Port}
			}
		})
	}
	stop := func() {
		for _, c := range cs {
			_ = c.SetReadDeadline(time.Unix(1, 0))
		}
		wg.Wait()
		for _, c := range cs {
			_ = c.SetReadDeadline(time.Time{})
		}
	}
	var d net.Dialer
	ports := make([]int, dials)
	for i := range dials {
		c, err := d.DialContext(t.Context(), "udp", addr)
		if err != nil {
			stop()
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if _, err := c.Write([]byte{1}); err != nil {
			stop()
			t.Fatal(err)
		}
		ports[i] = c.LocalAddr().(*net.UDPAddr).Port
	}
	byPort := make(map[int]int, dials)
	bound := time.After(10 * time.Second)
	for range dials {
		select {
		case h := <-hits:
			byPort[h.port] = h.sock
		case <-bound:
			stop()
			t.Fatalf("only %d of %d datagrams reached the sockets", len(byPort), dials)
		}
	}
	stop()
	out := make([]int, dials)
	for i, p := range ports {
		out[i] = byPort[p]
	}
	return out
}

// TestUDPSocketJoinsGroupAtBind checks what HTTP/3 needs of the kernel: a
// second socket bound to a pinned port takes the last position of its
// group and receives nothing until the group is steered to it, which moves
// every datagram, those of open connections included.
func TestUDPSocketJoinsGroupAtBind(t *testing.T) {
	holder := listenUDPOn(t, "127.0.0.1:0")
	addr := udpPortAddr(holder)
	var g Group
	g.Add(holder)
	if err := g.Pin(holder); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	next := listenUDPOn(t, addr)
	if got := routeUDP(t, addr, holder, next); !slices.Equal(got, all(0)) {
		t.Fatalf("pinned to the holder: routed to %v", got)
	}
	if err := g.SteerTo(g.Len()); err != nil {
		t.Fatalf("SteerTo: %v", err)
	}
	if got := routeUDP(t, addr, holder, next); !slices.Equal(got, all(1)) {
		t.Fatalf("steered to the second socket: routed to %v", got)
	}
}

// TestUDPGroupMirrorsKernelOrder checks Group against the kernel for UDP:
// after the first of three sockets closes, the kernel moves the last one
// into its position, and Pin of each remaining socket still routes every
// datagram to that socket.
func TestUDPGroupMirrorsKernelOrder(t *testing.T) {
	c0 := listenUDPOn(t, "127.0.0.1:0")
	addr := udpPortAddr(c0)
	c1, c2 := listenUDPOn(t, addr), listenUDPOn(t, addr)
	var g Group
	for _, c := range []*net.UDPConn{c0, c1, c2} {
		g.Add(c)
	}
	if err := c0.Close(); err != nil {
		t.Fatal(err)
	}
	g.Remove(c0)
	for i, c := range []*net.UDPConn{c1, c2} {
		if err := g.Pin(c); err != nil {
			t.Fatalf("Pin: %v", err)
		}
		if got := routeUDP(t, addr, c1, c2); !slices.Equal(got, all(i)) {
			t.Fatalf("pinned to socket %d after the close: routed to %v", i+1, got)
		}
	}
}

// TestUDPAndTCPGroupsAreApart checks that steering a port's UDP group
// leaves its TCP group alone.
func TestUDPAndTCPGroupsAreApart(t *testing.T) {
	tcp := listenOn(t, "127.0.0.1:0")
	addr := portAddr(tcp)
	if err := Steer(tcp, 0); err != nil {
		t.Fatal(err)
	}
	u0, u1 := listenUDPOn(t, addr), listenUDPOn(t, addr)
	if err := Steer(u0, 1); err != nil {
		t.Fatal(err)
	}
	if got := routeUDP(t, addr, u0, u1); !slices.Equal(got, all(1)) {
		t.Errorf("UDP steered to position 1: routed to %v", got)
	}
	if got := route(t, addr, tcp); !slices.Equal(got, all(0)) {
		t.Errorf("TCP beside it: routed to %v", got)
	}
}

// TestProbeUDPAddressInUse checks that the probe reports a bound port as
// EADDRINUSE, and that a probe of every interface fails on a port a
// loopback socket is bound to.
func TestProbeUDPAddressInUse(t *testing.T) {
	c := listenUDPOn(t, "127.0.0.1:0")
	_, port, err := net.SplitHostPort(udpPortAddr(c))
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"127.0.0.1:" + port, ":" + port} {
		if err := ProbeUDP(t.Context(), addr); !errors.Is(err, syscall.EADDRINUSE) {
			t.Errorf("ProbeUDP(%s) = %v, want EADDRINUSE", addr, err)
		}
	}
}

// TestReceiveBuffer checks that the buffer is the kernel's: at least what
// a small request asked for, doubled.
func TestReceiveBuffer(t *testing.T) {
	c := listenUDPOn(t, "127.0.0.1:0")
	if err := c.SetReadBuffer(32 << 10); err != nil {
		t.Fatal(err)
	}
	if n, err := ReceiveBuffer(c); err != nil || n != 64<<10 {
		t.Errorf("ReceiveBuffer = %d, %v; want %d, the kernel's double of what was asked", n, err, 64<<10)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReceiveBuffer(c); err == nil {
		t.Error("ReceiveBuffer of a closed socket succeeded")
	}
}
