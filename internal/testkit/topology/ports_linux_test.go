// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package topology

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/reuseport"
)

// The topology holds every port it hands out with sockets bound to it
// that never listen, until its teardown. The kernel never gives a port in
// its bind table to a bind of port 0 or to a connection's ephemeral port,
// so no other socket takes the port before the Node binds it; a bind
// without SO_REUSEADDR shows the hold, failing with EADDRINUSE. A Node's
// listener, which sets SO_REUSEADDR, binds the port and listens all the
// same, and the teardown closes the holding sockets.
func TestFreePortHeldUntilTeardown(t *testing.T) {
	topo := standinTopology(t)
	port, err := topo.freePort(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if err := bindWithoutReuse(t.Context(), addr); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("a bind without SO_REUSEADDR to the held port = %v, want EADDRINUSE", err)
	}
	listeners := []struct {
		name   string
		listen func(ctx context.Context) (net.Listener, error)
	}{
		{"reuseport.Listen, as ruralzd and the stand-in bind", func(ctx context.Context) (net.Listener, error) {
			return reuseport.Listen(ctx, addr)
		}},
		{"net.ListenConfig.Listen", func(ctx context.Context) (net.Listener, error) {
			return (&net.ListenConfig{}).Listen(ctx, "tcp4", addr)
		}},
	}
	for _, l := range listeners {
		ln, err := l.listen(t.Context())
		if err != nil {
			t.Fatalf("%s on the held port = %v", l.name, err)
		}
		_ = ln.Close()
	}
	topo.teardown()
	holders := 0
	for _, s := range holdersOf(topo) {
		s, ok := s.(*reuseport.Socket)
		if !ok {
			continue
		}
		holders++
		ln, err := s.Listen()
		if ln != nil {
			_ = ln.Close()
		}
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("a holding socket after the teardown: Listen = %v, want it closed", err)
		}
	}
	if holders == 0 {
		t.Fatal("the topology held no socket for the port it handed out")
	}
}

// The ports a topology hands out lie outside the range that the kernel gives
// to connections: Docker publishes containers on ports of that range, held
// ones included.
func TestFreePortOutsideTheGivenRange(t *testing.T) {
	const path = "/proc/sys/net/ipv4/ip_local_port_range"
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var first, last int
	if _, err := fmt.Sscan(string(b), &first, &last); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if first < 11000 && last > 64535 {
		t.Skipf("the kernel gives out the ports %d to %d, which leaves too few others", first, last)
	}
	topo := standinTopology(t)
	for range 20 {
		port, err := topo.freePort(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if port >= first && port <= last {
			t.Errorf("freePort = %d, inside the range %d to %d that the kernel gives out", port, first, last)
		}
	}
}

// A port the topology hands out is held for UDP as well, for the Node's
// listener with http3: a socket bound to it on every address, as the kernel
// binds the one of a client that sends before it binds, finds it in use,
// while the Node binds it on the loopback addresses. The teardown closes the
// holding sockets.
func TestFreePortHeldForUDP(t *testing.T) {
	topo := standinTopology(t)
	port, err := topo.freePort(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range []string{"udp4", "udp"} {
		pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), network, net.JoinHostPort("", strconv.Itoa(port)))
		if pc != nil {
			_ = pc.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			t.Errorf("a %s bind of every address on the held port = %v, want EADDRINUSE", network, err)
		}
	}
	hosts := []string{"127.0.0.1"}
	if ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp6", "[::1]:0"); err == nil {
		_ = ln.Close()
		hosts = append(hosts, "::1")
	}
	for _, host := range hosts {
		c, err := reuseport.ListenUDP(t.Context(), net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			t.Fatalf("reuseport.ListenUDP on %s at the held port, as ruralzd binds = %v", host, err)
		}
		defer func() { _ = c.Close() }()
	}
	topo.teardown()
	holders := 0
	for _, s := range holdersOf(topo) {
		c, ok := s.(net.PacketConn)
		if !ok {
			continue
		}
		holders++
		if err := c.SetDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
			t.Errorf("a holding UDP socket after the teardown: SetDeadline = %v, want it closed", err)
		}
	}
	if holders == 0 {
		t.Fatal("the topology held no UDP socket for the port it handed out")
	}
}

// holdersOf returns the sockets that hold the ports topo handed out.
func holdersOf(topo *Topology) []io.Closer {
	topo.mu.Lock()
	defer topo.mu.Unlock()
	return slices.Clone(topo.held)
}

// A port whose UDP side another socket has, on either loopback address or on
// every address, is not one the topology hands out.
func TestReservePortNeedsUDP(t *testing.T) {
	hosts := []string{"127.0.0.1", ""}
	if ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp6", "[::1]:0"); err == nil {
		_ = ln.Close()
		hosts = append(hosts, "::1")
	}
	for _, host := range hosts {
		t.Run("bound on "+host, func(t *testing.T) {
			pc, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp", net.JoinHostPort(host, "0"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pc.Close() }()
			port := pc.LocalAddr().(*net.UDPAddr).Port
			holder, err := holdUDP(t.Context(), port)
			if holder != nil {
				_ = holder.Close()
			}
			if !errors.Is(err, syscall.EADDRINUSE) {
				t.Errorf("holdUDP of a port in use = %v, want EADDRINUSE", err)
			}
		})
	}
}

// bindWithoutReuse binds a listener to addr with SO_REUSEADDR cleared and
// closes it.
func bindWithoutReuse(ctx context.Context, addr string) error {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 0)
		}); err != nil {
			return err
		}
		return serr
	}}
	ln, err := lc.Listen(ctx, "tcp4", addr)
	if err != nil {
		return err
	}
	return ln.Close()
}
