// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package upstream

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockgrpc"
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

// socketOption returns an option of a connection's socket.
func socketOption(c net.Conn, level, name int) (int, error) {
	rc, err := c.(*net.TCPConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var v int
	var serr error
	if err := rc.Control(func(fd uintptr) { v, serr = syscall.GetsockoptInt(int(fd), level, name) }); err != nil {
		return 0, err
	}
	return v, serr
}

// TestConnectionBuffers: on every TCP connection the kernel holds 128 KiB unsent for
// an Upstream that takes nothing. What nobody has read of a response or of a
// WebSocket session has a bound over HTTP/1.1, and none on a connection for many of
// them, which the Node reads at once and where one bound would hold for all together
// (docs/architecture/03-data-plane.md "Bounded resources").
func TestConnectionBuffers(t *testing.T) {
	const (
		// The names that package syscall does not know: TCP_NOTSENT_LOWAT, and
		// SO_BUF_LOCK, whose second bit says that SO_RCVBUF was set.
		notSentLowat = 0x19
		bufLock      = 0x48
		readBufSet   = 2
	)
	// A socket with the same SO_RCVBUF tells what the kernel makes of it.
	ln := httptest.NewServer(status(http.StatusOK, ""))
	defer ln.Close()
	like, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ln.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = like.Close() }()
	if err := like.(*net.TCPConn).SetReadBuffer(256 << 10); err != nil {
		t.Fatal(err)
	}
	bound, err := socketOption(like, syscall.SOL_SOCKET, syscall.SO_RCVBUF)
	if err != nil {
		t.Fatal(err)
	}

	// Each opens one connection and uses it.
	response := func(t *testing.T, f *fixture, v version) {
		e := newEndpoint(t, v, status(http.StatusOK, "orders"), endpointOptions{})
		r, err := f.upstream(f.compile(e.secrets(), Config{Upstream: e.upstream()}), "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
		if err != nil {
			t.Fatal(err)
		}
		if b, proto := readAll(t, r), e.last().Proto; b != "orders" || proto != v.proto {
			t.Fatalf("got %q over %s, want it over %s", b, proto, v.proto)
		}
	}
	chat := func(e *endpoint, u *v1alpha1.Upstream) *v1alpha1.Upstream {
		u.Spec.TLS = e.upstream().Spec.TLS
		return u
	}
	session := func(t *testing.T, f *fixture, v version) {
		e := newEndpoint(t, v, switching(nil, echo), endpointOptions{})
		up := f.upstream(f.compile(e.secrets(), Config{Upstream: chat(e, chatUpstream(e.addr))}), "chat")
		r, err := up.Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
		roundTrip(t, switchedOf(t, r, err))
	}
	shared := func(t *testing.T, f *fixture, v version) {
		e := newEndpoint(t, v, muxing(echo), endpointOptions{})
		up := f.upstream(f.compile(e.secrets(), Config{Upstream: chat(e, sharedUpstream(e.addr))}), "chat")
		c := newCommons()
		r, err := up.Leg(t.Context(), c.outbound(upgrading("/chat")), Target{})
		seatedOn(t, r, err, e.addr, 1)
		roundTrip(t, c.conn(t))
	}
	subscriptions := func(t *testing.T, f *fixture, v version) {
		e := newEndpoint(t, v, switching(func(h http.Header) { h[handshake.FieldProtocol] = []string{handshake.GraphQL} }, echo), endpointOptions{})
		up := f.upstream(f.compile(e.secrets(), Config{Upstream: chat(e, graphQLUpstream("", e.addr))}), "reviews")
		r, err := up.Leg(t.Context(), subscribing(t, nil), subscription())
		roundTrip(t, switchedOf(t, r, err))
	}
	call := func(t *testing.T, f *fixture, v version) {
		e, cfg := &endpoint{server: &server{}, v: v, ca: newCA(t)}, mockgrpc.Config{}
		if v.tls {
			leaf, err := e.ca.Server("127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.TLS, err = leaf.ServerTLS(nil); err != nil {
				t.Fatal(err)
			}
		}
		e.addr = grpcServer(t, cfg, answer("order 42")).Addr()
		u := grpcUpstream(e.addr)
		u.Spec.TLS = e.upstream().Spec.TLS
		r, err := f.upstream(f.compile(e.secrets(), Config{Upstream: u}), "orders").Leg(t.Context(), unaryCall(t, "id=42", nil), Target{})
		if err != nil {
			t.Fatal(err)
		}
		if b := readAll(t, r); b != "order 42" {
			t.Fatalf("got %q", b)
		}
	}
	h1 := version{value: v1alpha1.UpstreamHTTPVersionAuto, proto: "HTTP/1.1"}
	h1s := version{value: v1alpha1.UpstreamHTTPVersionAuto, tls: true, proto: "HTTP/1.1"}
	h2 := version{value: v1alpha1.UpstreamHTTPVersionAuto, tls: true, proto: "HTTP/2.0"}
	h2c := version{value: v1alpha1.UpstreamHTTPVersionH2C, proto: "HTTP/2.0"}
	for _, tt := range []struct {
		name    string
		open    func(*testing.T, *fixture, version)
		v       version
		bounded bool
	}{
		{"HTTP/1.1", response, h1, true},
		{"HTTP/1.1 over TLS", response, h1s, true},
		{"HTTP/2", response, h2, false},
		{"HTTP/2 in cleartext", response, h2c, false},
		{"a gRPC call", call, h2c, false},
		{"a gRPC call over TLS", call, h2, false},
		{"a WebSocket session", session, h1, true},
		{"a WebSocket session over TLS", session, h1s, true},
		{"a GraphQL session", subscriptions, h1, true},
		{"a GraphQL session over TLS", subscriptions, h1s, true},
		{"shared WebSocket connection", shared, h1, false},
		{"shared WebSocket connection over TLS", shared, h1s, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			var conns []net.Conn
			f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := f.dial.dial(ctx, network, addr)
				conns = append(conns, c)
				return c, err
			}})
			tt.open(t, f, tt.v)
			if len(conns) != 1 {
				t.Fatalf("%d connections, want one", len(conns))
			}
			if v, err := socketOption(conns[0], syscall.IPPROTO_TCP, notSentLowat); err != nil || v != 128<<10 {
				t.Errorf("the kernel holds %d bytes unsent, %v, want 128 KiB", v, err)
			}
			v, err := socketOption(conns[0], syscall.SOL_SOCKET, syscall.SO_RCVBUF)
			if err != nil {
				t.Fatal(err)
			}
			if tt.bounded && v != bound {
				t.Errorf("the kernel takes %d bytes for what nobody has read, want the %d of a bound of 256 KiB", v, bound)
			}
			lock, err := socketOption(conns[0], syscall.SOL_SOCKET, bufLock)
			if errors.Is(err, syscall.ENOPROTOOPT) {
				t.Skip("the kernel does not tell whether a buffer has a bound")
			}
			if err != nil || lock&readBufSet != 0 != tt.bounded {
				t.Errorf("SO_BUF_LOCK = %d, %v, want a bound: %t", lock, err, tt.bounded)
			}
		})
	}
}
