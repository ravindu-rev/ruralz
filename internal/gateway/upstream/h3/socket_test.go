// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// kernel is a pool and a server on two sockets of the loopback interface.
type kernel struct {
	udp  net.PacketConn // the server's
	pool *Pool
	stop func()
}

// newKernel serves h on a socket of the loopback interface.
func newKernel(t *testing.T, h http.HandlerFunc) *kernel {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	udp, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http3.Server{Handler: h, TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate(t, ca, testHost)}, MinVersion: tls.VersionTLS13}}
	var wg sync.WaitGroup
	wg.Go(func() { _ = srv.Serve(udp) })
	k := &kernel{udp: udp, stop: sync.OnceFunc(func() {
		_ = udp.Close()
		_ = srv.Close()
		wg.Wait()
	})}
	k.pool = NewPool(Options{
		Clock: clock.Real(), IdleTimeout: idleTimeout,
		Track: func(c net.Conn) net.Conn { return c },
		Dial: func(ctx context.Context) (*Conn, error) {
			return dialKernel(ctx, udp.LocalAddr().String(), &tls.Config{RootCAs: ca.Pool(), ServerName: testHost, MinVersion: tls.VersionTLS13})
		},
	})
	t.Cleanup(func() {
		k.pool.CloseIdleConnections()
		k.stop()
	})
	return k
}

// dialKernel opens a connection to addr whose bounds never end it within a
// test.
func dialKernel(ctx context.Context, addr string, cfg *tls.Config) (*Conn, error) {
	sock, err := (&net.Dialer{}).DialContext(ctx, "udp", addr)
	if err != nil {
		return nil, err
	}
	return Dial(ctx, sock, Config{
		Clock: clock.Real(), TLS: cfg, HandshakeTimeout: idleTimeout,
		PingAfter: pingAfter, PingTimeout: idleTimeout, MaxResponseHeaderBytes: 16 << 10, MaxAhead: 256 << 10,
	})
}

// send sends content to the server and returns its answer.
func (k *kernel) send(t *testing.T, content string) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+testHost+"/", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	res, err := k.pool.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	return string(b), err
}

// TestSocketOfTheKernel: a connection runs over a connected UDP socket of the
// operating system, in both directions and with more than one datagram.
func TestSocketOfTheKernel(t *testing.T) {
	k := newKernel(t, func(rw http.ResponseWriter, r *http.Request) { _, _ = io.Copy(rw, r.Body) })
	content := strings.Repeat("0123456789", 50_000)
	for range 2 {
		if got, err := k.send(t, content); err != nil || got != content {
			t.Fatalf("got %d bytes back, %v, want %d", len(got), err, len(content))
		}
	}
}
