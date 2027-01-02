// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// server accepts connections on a loopback port and hands each to serve.
func server(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return l.Addr().String()
}

func connection() *Connection {
	var d net.Dialer
	return &Connection{Dial: d.DialContext, ConnectTimeout: time.Second, HandshakeTimeout: time.Second, Clock: newClock()}
}

func TestConnect(t *testing.T) {
	t.Parallel()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	clientTLS, err := pki.ClientTLS(ca, nil)
	if err != nil {
		t.Fatal(err)
	}
	greet := func(c net.Conn) { _, _ = io.WriteString(c, "hello"); _ = c.Close() }
	plain := server(t, greet)
	secured := server(t, func(c net.Conn) { greet(tls.Server(c, serverTLS)) })
	named := func(name string) func(string) *tls.Config {
		return func(host string) *tls.Config {
			cfg := clientTLS.Clone()
			if cfg.ServerName = name; name == "" {
				cfg.ServerName = host
			}
			return cfg
		}
	}
	for _, tc := range []struct {
		name, address string
		tls           func(host string) *tls.Config
		want          resilience.Kind
	}{
		{"cleartext", plain, nil, resilience.KindNone},
		{"TLS with the name of the address", secured, named(""), resilience.KindNone},
		{"TLS with another name", secured, named("kafka.example"), resilience.KindTLS},
		{"TLS with a server without it", plain, named(""), resilience.KindTLS},
		{"nobody there", "127.0.0.1:1", nil, resilience.KindConnect},
		{"an address without a port", "127.0.0.1", nil, resilience.KindConnect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := connection()
			c.TLS = tc.tls
			conn, err := c.Connect(t.Context(), tc.address)
			if tc.want != resilience.KindNone {
				var e *Error
				if !errors.As(err, &e) || e.Kind != tc.want || conn != nil {
					t.Fatalf("Connect = %v, %v; want an error of kind %v", conn, err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Connect = %v", err)
			}
			defer func() { _ = conn.Close() }()
			if got, err := io.ReadAll(conn); err != nil || string(got) != "hello" {
				t.Errorf("read %q, %v", got, err)
			}
		})
	}
}

// watched is a connection that tells when it is closed.
type watched struct {
	net.Conn
	once   sync.Once
	closed chan<- struct{}
}

func (w *watched) Close() error {
	w.once.Do(func() { w.closed <- struct{}{} })
	return w.Conn.Close()
}

func TestConnectBoundsTheHandshake(t *testing.T) {
	t.Parallel()
	silent := make(chan net.Conn, 2)
	address := server(t, func(c net.Conn) { silent <- c })
	clk := newClock()
	closed := make(chan struct{}, 2)
	connect := func(ctx context.Context) <-chan error {
		c := connection()
		c.Clock = clk
		c.TLS = func(host string) *tls.Config { return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12} }
		c.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			var d net.Dialer
			conn, err := d.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &watched{Conn: conn, closed: closed}, nil
		}
		got := make(chan error, 1)
		go func() { _, err := c.Connect(ctx, address); got <- err }()
		return got
	}

	got := connect(t.Context())
	armed(t, clk)
	clk.Advance(time.Second)
	var e *Error
	if err := <-got; !errors.As(err, &e) || e.Kind != resilience.KindTLS || !errors.Is(err, errHandshakeTimeout) {
		t.Errorf("Connect = %v, want a handshake that ran out of time", err)
	}
	<-closed

	gone := errors.New("the client is closing")
	ctx, cancel := context.WithCancelCause(t.Context())
	got = connect(ctx)
	armed(t, clk)
	cancel(gone)
	if err := <-got; !errors.Is(err, gone) {
		t.Errorf("Connect = %v, want the cause of its context", err)
	}
	<-closed
}

// TestSecureFault checks that a panic while a connection is secured closes it, and goes
// on in whoever connects.
func TestSecureFault(t *testing.T) {
	t.Parallel()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	address := server(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, tls.Server(c, serverTLS)) })
	for name, settings := range map[string]func(host string) *tls.Config{
		"at its settings": func(string) *tls.Config {
			goroutinetest.Panic()
			return nil
		},
		"in the handshake": func(host string) *tls.Config {
			return &tls.Config{RootCAs: ca.Pool(), ServerName: host, MinVersion: tls.VersionTLS12, VerifyConnection: func(tls.ConnectionState) error {
				goroutinetest.Panic()
				return nil
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, closed := connection(), make(chan struct{}, 1)
			c.TLS = settings
			dial := c.Dial
			c.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				conn, err := dial(ctx, network, address)
				if err != nil {
					return nil, err
				}
				return &watched{Conn: conn, closed: closed}, nil
			}
			goroutinetest.Check(t, goroutinetest.Caught(func() { _, _ = c.Connect(t.Context(), address) }))
			if len(closed) != 1 {
				t.Error("the panic leaves the connection open")
			}
		})
	}
}

// A server of NATS speaks before TLS begins, so the client starts TLS on a
// connection that is open.
func TestSecure(t *testing.T) {
	t.Parallel()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("nats.example")
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	clientTLS, err := pki.ClientTLS(ca, nil)
	if err != nil {
		t.Fatal(err)
	}
	address := server(t, func(c net.Conn) {
		_, _ = io.WriteString(c, "first")
		over := tls.Server(c, serverTLS)
		_, _ = io.WriteString(over, "second")
		_ = over.Close()
	})
	for _, tc := range []struct {
		host string
		want resilience.Kind
	}{{"nats.example", resilience.KindNone}, {"other.example", resilience.KindTLS}} {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			c := connection()
			c.TLS = func(host string) *tls.Config {
				cfg := clientTLS.Clone()
				cfg.ServerName = host
				return cfg
			}
			raw, err := c.Dial(t.Context(), "tcp", address)
			if err != nil {
				t.Fatal(err)
			}
			closed := make(chan struct{}, 1)
			raw = &watched{Conn: raw, closed: closed}
			defer func() { _ = raw.Close() }()
			if got, err := io.ReadAll(io.LimitReader(raw, 5)); err != nil || string(got) != "first" {
				t.Fatalf("read %q, %v", got, err)
			}
			conn, err := c.Secure(t.Context(), raw, tc.host)
			if tc.want != resilience.KindNone {
				var e *Error
				if !errors.As(err, &e) || e.Kind != tc.want || conn != nil {
					t.Errorf("Secure = %v, %v; want an error of kind %v", conn, err, tc.want)
				}
				if len(closed) != 1 {
					t.Error("a handshake that failed leaves the connection open")
				}
				return
			}
			if err != nil {
				t.Fatalf("Secure = %v", err)
			}
			if got, err := io.ReadAll(conn); err != nil || string(got) != "second" {
				t.Errorf("read %q, %v", got, err)
			}
		})
	}
}
