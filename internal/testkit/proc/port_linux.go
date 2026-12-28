// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package proc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// givenPath names the range of the ports that the kernel gives to
// connections and to binds of port 0. Docker publishes containers on ports
// of the same range.
const givenPath = "/proc/sys/net/ipv4/ip_local_port_range"

// Bounds of the ports that Hold takes outside the range of givenPath.
const (
	// lowestHeld is above the ports that most services have by custom.
	lowestHeld  = 10_000
	highestHeld = 1<<16 - 1
	// enoughHeld is how many ports one side of the range must have.
	enoughHeld = 1000
)

// Hold binds a socket that never listens to a free port of 127.0.0.1, and
// returns the port and the socket, which holds the port until it is closed.
//
// A port that was found by closing a listener is free only for a moment:
// before the test, or a process it starts, binds the port, or binds it again
// after a restart, somebody else can take it. Nobody takes a held one:
//   - The kernel gives a bound port to no connection and to no bind of port 0.
//   - Another Hold fails to bind it, since it binds without SO_REUSEADDR.
//   - Docker counts through the kernel's range by itself and binds with
//     SO_REUSEADDR, so it would take a held port there. Held ports lie
//     outside that range.
//
// A listener that sets SO_REUSEADDR, as those of Go, redis-server and the
// Node do, binds the port and listens all the same.
func Hold(ctx context.Context) (int, io.Closer, error) {
	first, last, err := givenPorts()
	if err != nil {
		return 0, nil, fmt.Errorf("proc: hold a port: %w", err)
	}
	from, count := portsOutside(first, last)
	start := rand.IntN(count) //nolint:gosec // any port does, no secret depends on it.
	for i := range count {
		if err := ctx.Err(); err != nil {
			return 0, nil, fmt.Errorf("proc: hold a port: %w", err)
		}
		port, holder, err := claim(from + (start+i)%count)
		if err == nil {
			return port, holder, nil
		}
		if !errors.Is(err, unix.EADDRINUSE) {
			return 0, nil, fmt.Errorf("proc: hold a port: %w", err)
		}
	}
	return 0, nil, fmt.Errorf("proc: hold a port: none of the %d from %d on is free", count, from)
}

// givenPorts returns the first and the last port of givenPath's range.
func givenPorts() (first, last int, err error) {
	b, err := os.ReadFile(givenPath)
	if err != nil {
		return 0, 0, err
	}
	if _, err := fmt.Sscan(string(b), &first, &last); err != nil {
		return 0, 0, fmt.Errorf("%s: %w", givenPath, err)
	}
	return first, last, nil
}

// portsOutside returns the first of the ports to choose from and their
// number, when the kernel gives out the ports from first to last: those
// above them or, where that leaves too few, those below. When there are too
// few on both sides it is port 0 alone: the kernel chooses.
func portsOutside(first, last int) (from, count int) {
	switch {
	case highestHeld-last >= enoughHeld:
		return last + 1, highestHeld - last
	case first-lowestHeld >= enoughHeld:
		return lowestHeld, first - lowestHeld
	}
	return 0, 1
}

// claim binds a socket to port of 127.0.0.1, or to one that the kernel
// chooses for port 0. The bind fails with EADDRINUSE when any other socket
// has the port; only after it the socket shares the port with a listener.
func claim(port int) (int, io.Closer, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	if err != nil {
		return 0, nil, os.NewSyscallError("socket", err)
	}
	holder := os.NewFile(uintptr(fd), "127.0.0.1:"+strconv.Itoa(port))
	sa := &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}
	if err = os.NewSyscallError("bind", unix.Bind(fd, sa)); err == nil {
		err = os.NewSyscallError("setsockopt", unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1))
	}
	if err == nil && port == 0 {
		port, err = boundPort(fd)
	}
	if err != nil {
		_ = holder.Close()
		return 0, nil, err
	}
	return port, holder, nil
}

// boundPort returns the port that fd is bound to.
func boundPort(fd int) (int, error) {
	sa, err := unix.Getsockname(fd)
	if err != nil {
		return 0, os.NewSyscallError("getsockname", err)
	}
	return sa.(*unix.SockaddrInet4).Port, nil
}
