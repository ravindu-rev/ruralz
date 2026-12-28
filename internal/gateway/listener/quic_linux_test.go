// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package listener

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"syscall"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/reuseport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
)

// The UDP sockets that share a port: the kernel gives every datagram to one
// socket of the port's reuseport group, those of open connections included.

// quicTags opens four QUIC connections to addr, sends a request on each and
// returns the listener and the handler tag that answered, which must be the
// same for all.
func quicTags(t *testing.T, p *testPKI, addr string) (name, tag string) {
	t.Helper()
	for i := range 4 {
		c := dialQUIC(t, addr, p.quicTLS())
		_, body := c.get(t)
		if i > 0 && (field(body, 1) != name || field(body, 6) != tag) {
			t.Errorf("connection %d reached %s of %s, the one before %s of %s", i, field(body, 1), field(body, 6), name, tag)
		}
		name, tag = field(body, 1), field(body, 6)
	}
	return name, tag
}

// TestHTTP3ReplacedOnItsPort replaces an https listener on its port: right
// after Commit every new connection reaches the new UDP socket. The old
// socket's connections, which no datagram reaches any more, end with
// H3_NO_ERROR at the Linger's end, a request in flight included, and
// WaitLingers waits for that. The port is then steered to the new socket
// alone.
func TestHTTP3ReplacedOnItsPort(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t, func(o *Options) { o.Steer = true })
	cert := p.cert(t, "api", "127.0.0.1")
	h.activate(t, snap(h3Listener("old", 0, cert)), p.secrets)
	addr := h.addr(t, "old")
	busy := dialQUIC(t, addr, p.quicTLS())
	reply := busy.start(t)
	recv(t, "the request", h.handler.entered)

	h.activate(t, snap(h3Listener("new", portOf(t, addr), cert)), p.secrets)
	if name, _ := quicTags(t, p, addr); name != "new" {
		t.Errorf("a connection right after Commit reached %q", name)
	}
	if !busy.open() {
		t.Error("the old connection ended before the Linger did")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.set.WaitLingers(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("WaitLingers during the Linger = %v, want context.Canceled", err)
	}
	h.clk.Advance(Linger)
	busy.closedByServer(t)
	if r := recv(t, "the request in flight", reply); r.err == nil {
		t.Error("a request got its response through a socket without datagrams")
	}
	if err := h.set.WaitLingers(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := h.quics(); n != 1 {
		t.Errorf("%d HTTP/3 sides are open, want the new one", n)
	}
	if name, _ := quicTags(t, p, addr); name != "new" {
		t.Errorf("a connection after the Linger reached %q", name)
	}
}

// TestHTTP3ReplacedWhileFinishing gives the port of a listener that turned
// http3 off, and whose last request still runs, to a new listener: the old
// UDP socket then lingers as a replaced one.
func TestHTTP3ReplacedWhileFinishing(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t, func(o *Options) { o.Steer = true })
	l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
	h.activate(t, snap(l), p.secrets)
	addr := h.addr(t, "api")
	busy := dialQUIC(t, addr, p.quicTLS())
	busy.start(t)
	recv(t, "the request", h.handler.entered)
	h.activate(t, snap(withoutHTTP3(l)), p.secrets)
	h.activate(t, snap(l), p.secrets)
	if n := h.quics(); n != 2 {
		t.Fatalf("%d HTTP/3 sides are open, want the finishing one and the new one", n)
	}
	quicTags(t, p, addr)
	h.clk.Advance(Linger)
	busy.closedByServer(t)
	if err := h.set.WaitLingers(t.Context()); err != nil {
		t.Fatal(err)
	}
	quicTags(t, p, addr)
}

// TestHTTP3AbortKeepsPin aborts a Plan that bound a UDP socket on a served
// port after another socket of the group closed, so the kernel moved the
// serving one: its connections go on and new ones reach it.
func TestHTTP3AbortKeepsPin(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t, func(o *Options) { o.Steer = true })
	cert := p.cert(t, "api", "127.0.0.1")
	h.activate(t, snap(h3Listener("first", 0, cert)), p.secrets)
	addr := h.addr(t, "first")
	busy := dialQUIC(t, addr, p.quicTLS())
	busy.start(t)
	recv(t, "the request", h.handler.entered)
	h.activate(t, snap(h3Listener("second", portOf(t, addr), cert)), p.secrets)
	open := dialQUIC(t, addr, p.quicTLS())
	plan, err := h.set.Prepare(t.Context(), snap(h3Listener("third", portOf(t, addr), cert)), p.secrets)
	if err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(Linger) // the first socket closes: third, second
	if err := h.set.WaitLingers(t.Context()); err != nil {
		t.Fatal(err)
	}
	open.get(t)
	plan.Abort() // second alone
	open.get(t)
	if name, _ := quicTags(t, p, addr); name != "second" {
		t.Errorf("a connection after the Abort reached %q", name)
	}
}

// TestHTTP3Handover hands the UDP port over (ADR-0015): the successor's
// Prepare leaves no socket in the holder's group, so the holder may replace
// its own meanwhile; its bound socket gets nothing until SteerToSuccessor,
// which sends new connections to it, and gives those of the holder GOAWAY.
// The holder's StopAccepting closes them and its sockets at once.
func TestHTTP3Handover(t *testing.T) {
	p := newTestPKI(t)
	holder := newHarness(t, func(o *Options) { o.Steer = true; o.Handler = newTestHandler("holder") })
	cert := p.cert(t, "api", "127.0.0.1")
	holder.activate(t, snap(h3Listener("web", 0, cert)), p.secrets)
	addr := holder.addr(t, "web")
	old := dialQUIC(t, addr, p.quicTLS())
	old.start(t)
	recv(t, "the request", holder.handler.entered)

	successor := newHarness(t, func(o *Options) { o.Handler = newTestHandler("successor") })
	plan, err := successor.set.Prepare(t.Context(), snap(h3Listener("api", portOf(t, addr), cert)), p.secrets)
	if err != nil {
		t.Fatalf("successor Prepare: %v", err)
	}
	holder.activate(t, snap(h3Listener("api", portOf(t, addr), cert)), p.secrets)
	if name, tag := quicTags(t, p, addr); name != "api" || tag != "holder" {
		t.Errorf("with the successor prepared, a connection reached %s of %s, want the holder's new listener", name, tag)
	}
	holder.clk.Advance(Linger)
	if err := holder.set.WaitLingers(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := plan.Commit(); err != nil {
		t.Fatalf("successor Commit: %v", err)
	}
	if _, tag := quicTags(t, p, addr); tag != "holder" {
		t.Errorf("before the steering a connection reached %s", tag)
	}
	idle, busy := dialQUIC(t, addr, p.quicTLS()), dialQUIC(t, addr, p.quicTLS())
	busy.start(t)
	recv(t, "the request", holder.handler.entered)
	if err := holder.set.SteerToSuccessor(); err != nil {
		t.Fatalf("SteerToSuccessor: %v", err)
	}
	if _, tag := quicTags(t, p, addr); tag != "successor" {
		t.Errorf("after the steering a connection reached %s", tag)
	}
	recv(t, "GOAWAY to end the holder's idle connection", idle.qc.Context().Done())
	if !busy.open() {
		t.Error("the holder's busy connection ended before the linger did")
	}
	holder.set.StopAccepting()
	busy.closedByServer(t)
	if n := holder.quics(); n != 0 {
		t.Errorf("the holder keeps %d HTTP/3 sides open after StopAccepting", n)
	}
	if err := successor.set.Pin(); err != nil {
		t.Fatalf("successor Pin: %v", err)
	}
	if _, tag := quicTags(t, p, addr); tag != "successor" {
		t.Errorf("after the successor's Pin a connection reached %s", tag)
	}
}

// TestHTTP3LostSuccessor takes the UDP port back from a successor that is
// lost during the linger: new QUIC connections reach the holder again, while
// the lost successor's socket is still open and after it closed.
func TestHTTP3LostSuccessor(t *testing.T) {
	p := newTestPKI(t)
	holder := newHarness(t, func(o *Options) { o.Steer = true; o.Handler = newTestHandler("holder") })
	l := h3Listener("web", 0, p.cert(t, "web", "127.0.0.1"))
	holder.activate(t, snap(l), p.secrets)
	addr := holder.addr(t, "web")
	successor := newHarness(t, func(o *Options) { o.Handler = newTestHandler("successor") })
	same := *l
	same.Port = portOf(t, addr)
	successor.activate(t, snap(&same), p.secrets)
	if err := holder.set.SteerToSuccessor(); err != nil {
		t.Fatalf("SteerToSuccessor: %v", err)
	}
	if _, tag := quicTags(t, p, addr); tag != "successor" {
		t.Fatalf("steered: a connection reached %s", tag)
	}
	if err := holder.set.Pin(); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	if _, tag := quicTags(t, p, addr); tag != "holder" {
		t.Errorf("re-pinned: a connection reached %s", tag)
	}
	_ = successor.set.Close()
	if _, tag := quicTags(t, p, addr); tag != "holder" {
		t.Errorf("successor closed: a connection reached %s", tag)
	}
}

// TestHTTP3ProbeRefusesAForeignSocket refuses a UDP port that another process
// shares with SO_REUSEPORT, which a bind alone would join, in the lock holder;
// a handover successor binds beside it.
func TestHTTP3ProbeRefusesAForeignSocket(t *testing.T) {
	p := newTestPKI(t)
	cert := p.cert(t, "api", "127.0.0.1")
	foreign, err := reuseport.ListenUDP(t.Context(), freePort(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = foreign.Close() }()
	port := foreign.LocalAddr().(*net.UDPAddr).Port
	holder := newHarness(t, func(o *Options) { o.Steer = true })
	_, err = holder.set.Prepare(t.Context(), snap(h3Listener("api", port, cert)), p.secrets)
	if code, _ := errcode.CodeOf(err); code != codeBind || !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("holder Prepare = %v, want %s for EADDRINUSE", err, codeBind)
	}
	plan, err := newHarness(t).set.Prepare(t.Context(), snap(h3Listener("api", port, cert)), p.secrets)
	if err != nil {
		t.Fatalf("successor Prepare: %v", err)
	}
	plan.Abort()
}

// TestHTTP3LateBindFailure has a handover successor find the UDP port taken
// when it binds for good: Commit returns RZ-CFG-039, and the listener serves
// over TCP alone.
func TestHTTP3LateBindFailure(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	l := h3Listener("api", portOf(t, freePort(t)), p.cert(t, "api", "127.0.0.1"))
	plan, err := h.set.Prepare(t.Context(), snap(l), p.secrets)
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	taken, err := lc.ListenPacket(t.Context(), "udp", plan.added[0].addr().String())
	if err != nil {
		t.Fatalf("Prepare left the successor's UDP socket bound: %v", err)
	}
	defer func() { _ = taken.Close() }()
	err = plan.Commit()
	if code, _ := errcode.CodeOf(err); code != codeBind {
		t.Errorf("Commit = %v, want %s", err, codeBind)
	}
	if h.quicOf(t) != nil || h.quics() != 0 {
		t.Error("an HTTP/3 side without a socket is left")
	}
	if r := dialTLS(t, h.addr(t, "api"), p.tcpTLS()).mustRoundTrip(t); r.status != 200 {
		t.Errorf("over TCP: %d", r.status)
	}
}

// TestCommitListenFailure reports a listener whose bound socket cannot
// listen after the swap with RZ-CFG-039.
func TestCommitListenFailure(t *testing.T) {
	h := newHarness(t)
	plan, err := h.set.Prepare(t.Context(), snap(httpListener("web", 0)), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = plan.added[0].socks[0].sock.Close()
	err = plan.Commit()
	if code, _ := errcode.CodeOf(err); code != codeBind {
		t.Errorf("Commit = %v, want %s", err, codeBind)
	}
	if h.set.Addr("web") != nil {
		t.Error("the listener serves")
	}
}

// TestHTTP3SmallReceiveBuffer warns once per listener when the kernel grants
// its UDP sockets less receive buffer than quic-go asks for.
func TestHTTP3SmallReceiveBuffer(t *testing.T) {
	const msg = "the UDP receive buffer is smaller than HTTP/3 asks for, so bursts lose packets; raise net.core.rmem_max"
	p := newTestPKI(t)
	log := &captureHandler{}
	h := newHarness(t, func(o *Options) { o.Logger = slog.New(log); o.Hosts = LoopbackHosts(t.Context()) })
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1")), &snapshot.Listener{Name: "web", Protocol: "http"}), p.secrets)
	n, err := reuseport.ReceiveBuffer(h.quicOf(t).socks[0].conn)
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	if n < quicReceiveBuffer {
		want = 1
	}
	if got := log.count(msg); got != want {
		t.Errorf("%d warnings for a receive buffer of %d bytes, want %d", got, n, want)
	}
}
