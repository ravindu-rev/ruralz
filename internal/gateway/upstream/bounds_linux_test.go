// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package upstream

import (
	"errors"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// blackHole returns the address of a loopback listener whose accept queue
// is full and is never emptied: the kernel drops every further connection
// request, so a dial to it stays pending.
func blackHole(t *testing.T) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	in4, ok := sa.(*syscall.SockaddrInet4)
	if !ok {
		t.Fatalf("socket name %T", sa)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(in4.Port))
	// The first dials fill the queue; one that stays pending shows it full.
	d := &net.Dialer{Timeout: 100 * time.Millisecond}
	for range 8 {
		c, err := d.DialContext(t.Context(), "tcp", addr)
		if err != nil {
			return addr
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	t.Fatal("the listener's accept queue does not fill")
	return ""
}

// TestLegConnectTimeoutOnClock checks that the Manager's clock alone bounds
// a dial through the egress guard, as it bounds the TLS handshake: while
// the clock stands still, a pending dial outlasts its connectTimeout in
// real time, and it fails as error kind connect, its budget spent, once
// the clock has moved that far.
func TestLegConnectTimeoutOnClock(t *testing.T) {
	g, err := egress.ParseAllow("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Guard: g})
	met := newMetrics()
	u := newUpstream("orders", blackHole(t))
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
	u.Spec.ConnectTimeout = dur(time.Millisecond)
	s := f.compile(nil, Config{Upstream: u, Metrics: met.m})
	ch := goLeg(t.Context(), f.upstream(s, "orders"), outbound(exchange(http.MethodGet, "/"), nil))
	notReturned(t, ch, "the clock moved")

	// The dial's budget starts when the transport dials, so the clock walks
	// until it is spent.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for guard := time.After(10 * time.Second); ; {
		select {
		case res := <-ch:
			var le *LegError
			if !errors.As(res.err, &le) || codeOf(res.err) != "RZ-UP-001" || le.Kind != resilience.KindConnect || !errors.Is(res.err, discovery.ErrDialBudget) {
				t.Errorf("Leg = %v, want RZ-UP-001 of kind connect with the dial budget spent", res.err)
			}
			return
		case <-tick.C:
			f.clk.Advance(time.Millisecond)
		case <-guard:
			t.Fatal("the clock moved past connectTimeout, but the dial is still pending")
		}
	}
}
