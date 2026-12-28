// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reuseport

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
)

// listenUDPOn binds a UDP socket to addr with ListenUDP.
func listenUDPOn(t *testing.T, addr string) *net.UDPConn {
	t.Helper()
	c, err := ListenUDP(t.Context(), addr)
	if err != nil {
		t.Fatalf("ListenUDP(%s): %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// udpPortAddr returns "127.0.0.1:<port of c>".
func udpPortAddr(c *net.UDPConn) string {
	return "127.0.0.1:" + strconv.Itoa(c.LocalAddr().(*net.UDPAddr).Port)
}

// TestListenUDPReceivesDatagrams checks that ListenUDP returns a socket
// bound to the address, with the port the kernel chose for port 0, that
// receives at once.
func TestListenUDPReceivesDatagrams(t *testing.T) {
	c := listenUDPOn(t, "127.0.0.1:0")
	if a := c.LocalAddr().(*net.UDPAddr); a.Port == 0 || !a.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("LocalAddr() = %v, want 127.0.0.1 and a chosen port", a)
	}
	var d net.Dialer
	client, err := d.DialContext(t.Context(), "udp", c.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 16)
	n, _, err := c.ReadFrom(b)
	if err != nil || string(b[:n]) != "ping" {
		t.Fatalf("ReadFrom = %q, %v; want ping", b[:n], err)
	}
}

// TestSecondUDPSocketOnPort checks the platform's port sharing for UDP:
// where SharedPorts holds, a second socket binds the port of the first,
// the Hot Reload replacement; elsewhere it fails to bind.
func TestSecondUDPSocketOnPort(t *testing.T) {
	first := listenUDPOn(t, "127.0.0.1:0")
	second, err := ListenUDP(t.Context(), udpPortAddr(first))
	if err == nil {
		_ = second.Close()
	}
	if SharedPorts() != (err == nil) {
		t.Fatalf("second ListenUDP error = %v on a platform with SharedPorts() = %t", err, SharedPorts())
	}
}

// TestProbeUDP checks the probe of an HTTP/3 port: it fails while a socket
// is bound to the port, with SO_REUSEPORT or without, and leaves a free
// port free.
func TestProbeUDP(t *testing.T) {
	shared := listenUDPOn(t, "127.0.0.1:0")
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	plain := pc.(*net.UDPConn)
	defer func() { _ = plain.Close() }()
	for name, c := range map[string]*net.UDPConn{"SO_REUSEPORT socket": shared, "plain socket": plain} {
		if err := ProbeUDP(t.Context(), udpPortAddr(c)); err == nil {
			t.Errorf("%s: ProbeUDP of its port succeeded", name)
		}
	}
	addr := udpPortAddr(shared)
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ProbeUDP(t.Context(), addr); err != nil {
		t.Fatalf("ProbeUDP of a free port = %v", err)
	}
	if c, err := lc.ListenPacket(t.Context(), "udp", addr); err != nil {
		t.Fatalf("bind after the probe = %v, want the port free", err)
	} else {
		_ = c.Close()
	}
}

// TestUDPInputs checks that a done context and a malformed address fail
// ListenUDP and ProbeUDP before any socket is created.
func TestUDPInputs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, f := range map[string]func(context.Context, string) error{
		"ProbeUDP": ProbeUDP,
		"ListenUDP": func(ctx context.Context, addr string) error {
			c, err := ListenUDP(ctx, addr)
			if c != nil {
				_ = c.Close()
			}
			return err
		},
	} {
		if err := f(ctx, "127.0.0.1:0"); !errors.Is(err, context.Canceled) {
			t.Errorf("%s with a done context = %v, want context.Canceled", name, err)
		}
		if err := f(t.Context(), "localhost:0"); !errors.Is(err, ErrAddress) {
			t.Errorf("%s(localhost:0) = %v, want ErrAddress", name, err)
		}
	}
}

// TestGroupHoldsUDPSockets checks that a Group orders UDP sockets as it
// orders TCP ones, and names a socket it does not hold by its address.
func TestGroupHoldsUDPSockets(t *testing.T) {
	a, b := listenUDPOn(t, "127.0.0.1:0"), listenUDPOn(t, "127.0.0.1:0")
	var g Group
	g.Add(a)
	g.Add(b)
	g.Remove(a)
	if g.Len() != 1 || g.Index(b) != 0 || g.Index(a) != -1 {
		t.Fatalf("after removing the first: Len %d, positions %d and %d, want 1, -1 and 0", g.Len(), g.Index(a), g.Index(b))
	}
	want := "reuseport: pin: socket " + a.LocalAddr().String() + " is not in the group"
	if err := g.Pin(a); err == nil || err.Error() != want {
		t.Errorf("Pin of a removed socket = %v, want %q", err, want)
	}
}

// TestReceiveBufferOffLinux checks that only Linux reports the receive
// buffer.
func TestReceiveBufferOffLinux(t *testing.T) {
	if Steering() {
		t.Skip("Linux reports it")
	}
	if _, err := ReceiveBuffer(listenUDPOn(t, "127.0.0.1:0")); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("ReceiveBuffer error = %v, want errors.ErrUnsupported", err)
	}
}
