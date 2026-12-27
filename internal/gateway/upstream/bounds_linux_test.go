// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package upstream

import (
	"context"
	"errors"
	"log/slog"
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

// TestConnectionBuffers: over every protocol the kernel holds 128 KiB unsent for
// an Upstream that takes nothing. What nobody has read of a response has a bound
// over HTTP/1.1, and none over HTTP/2, where net/http reads the connection at
// once and one bound would hold for all of its responses together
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
	for _, tt := range []struct {
		name  string
		start func(*testing.T, http.HandlerFunc) *server
		tls   bool
		major int
	}{
		{"HTTP/1.1", func(t *testing.T, h http.HandlerFunc) *server { return newServer(t, h) }, false, 1},
		{"HTTP/1.1 over TLS", func(t *testing.T, h http.HandlerFunc) *server {
			s := &server{Server: httptest.NewUnstartedServer(h)}
			s.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
			s.StartTLS()
			t.Cleanup(s.Close)
			s.addr = s.Listener.Addr().String()
			return s
		}, true, 1},
		{"HTTP/2", newTLSServer, true, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			major := 0
			srv := tt.start(t, func(w http.ResponseWriter, r *http.Request) {
				major = r.ProtoMajor
				_, _ = w.Write([]byte("orders"))
			})
			f := newFixture(t)
			var conns []net.Conn
			f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := f.dial.dial(ctx, network, addr)
				conns = append(conns, c)
				return c, err
			}})
			u := newUpstream("orders", srv.addr)
			var secrets secretStore
			if tt.tls {
				u.Spec.TLS = secure()
				secrets = caStore(srv.Server)
			}
			r, err := f.upstream(f.compile(secrets, Config{Upstream: u}), "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
			if err != nil {
				t.Fatal(err)
			}
			if b := readAll(t, r); b != "orders" || major != tt.major || len(conns) != 1 {
				t.Fatalf("got %q over HTTP/%d on %d connections", b, major, len(conns))
			}
			if v, err := socketOption(conns[0], syscall.IPPROTO_TCP, notSentLowat); err != nil || v != 128<<10 {
				t.Errorf("the kernel holds %d bytes unsent, %v, want 128 KiB", v, err)
			}
			v, err := socketOption(conns[0], syscall.SOL_SOCKET, syscall.SO_RCVBUF)
			if err != nil {
				t.Fatal(err)
			}
			if tt.major == 1 && v != bound {
				t.Errorf("the kernel takes %d bytes for what nobody has read, want the %d of a bound of 256 KiB", v, bound)
			}
			lock, err := socketOption(conns[0], syscall.SOL_SOCKET, bufLock)
			if errors.Is(err, syscall.ENOPROTOOPT) {
				t.Skip("the kernel does not tell whether a buffer has a bound")
			}
			if err != nil || lock&readBufSet != 0 != (tt.major == 1) {
				t.Errorf("SO_BUF_LOCK = %d, %v, want a bound over HTTP/1.1 alone", lock, err)
			}
		})
	}
}
