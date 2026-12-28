// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package proc

import (
	"errors"
	"net"
	"strconv"
	"syscall"
	"testing"
)

// On Linux FreePort holds its port: a socket without SO_REUSEADDR, as a
// connection's or another test's, cannot bind it, while a listener that
// sets SO_REUSEADDR binds and listens.
func TestFreePortHoldsThePort(t *testing.T) {
	port := FreePort(t)
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("a bind without SO_REUSEADDR to the held port %d = %v, want EADDRINUSE", port, err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatalf("a listener on the held port: %v", err)
	}
	_ = ln.Close()
}

// A held port lies outside the range that the kernel gives out: Docker
// publishes containers on ports of that range, and takes a held one, since
// it binds with SO_REUSEADDR.
func TestFreePortOutsideTheGivenRange(t *testing.T) {
	first, last, err := givenPorts()
	if err != nil {
		t.Fatal(err)
	}
	if from, _ := portsOutside(first, last); from == 0 {
		t.Skipf("the kernel gives out the ports %d to %d, which leaves too few others", first, last)
	}
	for range 20 {
		if port := FreePort(t); port >= first && port <= last {
			t.Errorf("FreePort = %d, inside the range %d to %d that the kernel gives out", port, first, last)
		}
	}
}

// Two holders never have the same port, in one process or in two, and a
// closed one frees its port.
func TestHoldIsExclusive(t *testing.T) {
	port, first, err := Hold(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, second, err := claim(port); !errors.Is(err, syscall.EADDRINUSE) {
		if second != nil {
			_ = second.Close()
		}
		t.Errorf("a second holder of port %d: %v, want EADDRINUSE", port, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	_, again, err := claim(port)
	if err != nil {
		t.Fatalf("a holder of port %d after the first one closed: %v", port, err)
	}
	_ = again.Close()
}

// A listener and what is left of its connections keep a port from being
// held, so a test never gets one that an earlier test still uses.
func TestHoldPassesOverAUsedPort(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	port := ln.Addr().(*net.TCPAddr).Port
	want := func(when string) {
		t.Helper()
		if _, holder, err := claim(port); !errors.Is(err, syscall.EADDRINUSE) {
			if holder != nil {
				_ = holder.Close()
			}
			t.Errorf("a holder of a port %s: %v, want EADDRINUSE", when, err)
		}
	}
	want("with a listener")
	client, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	_ = ln.Close()
	want("with a connection")
}

// The ports to hold are those above the range that the kernel gives out, or
// those below it, and one of the kernel's choice where it leaves too few.
func TestPortsOutside(t *testing.T) {
	for _, c := range []struct {
		name                     string
		first, last, from, count int
	}{
		{"the kernel's default", 32768, 60999, 61000, 4536},
		{"just enough above", 32768, 64535, 64536, 1000},
		{"too few above", 32768, 64536, 10000, 22768},
		{"up to the last port", 49152, 65535, 10000, 39152},
		{"just enough below", 11000, 65535, 10000, 1000},
		{"too few on both sides", 10999, 64536, 0, 1},
		{"every port", 1024, 65535, 0, 1},
	} {
		if from, count := portsOutside(c.first, c.last); from != c.from || count != c.count {
			t.Errorf("%s: portsOutside(%d, %d) = %d, %d, want %d, %d", c.name, c.first, c.last, from, count, c.from, c.count)
		}
	}
}

// Where the kernel gives out every port, the holder has one that it chose.
func TestClaimAPortOfTheKernel(t *testing.T) {
	port, holder, err := claim(0)
	if err != nil || port == 0 {
		t.Fatalf("claim(0) = %d, %v", port, err)
	}
	defer func() { _ = holder.Close() }()
	if _, second, err := claim(port); !errors.Is(err, syscall.EADDRINUSE) {
		if second != nil {
			_ = second.Close()
		}
		t.Errorf("a second holder of port %d: %v, want EADDRINUSE", port, err)
	}
}
