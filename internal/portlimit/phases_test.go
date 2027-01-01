// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/portlimit/portlimittest"
)

// The start of an HTTP/2 connection: the preface, and a SETTINGS frame that
// sets nothing.
const (
	preface  = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	settings = "\x00\x00\x00\x04\x00\x00\x00\x00\x00"
)

// TestEveryPhaseEnds: on a port with the settings of those for operators and
// Nodes, a client that is slow in any phase of its connection has the time of
// that phase alone, however steadily it goes on, and the connection then leaves
// its place to another one. The time in this test is virtual.
func TestEveryPhaseEnds(t *testing.T) {
	const get = "GET / HTTP/1.1\r\nHost: c\r\n\r\n"
	for _, tt := range []struct {
		name string
		// proto is the protocol inside TLS, empty for a client that never
		// ends its handshake.
		proto string
		// begin is what the client sends at once, and slowly what it sends
		// after that, a byte a second.
		begin, slowly string
		// takes is how often the client reads a byte, zero for one that reads
		// all there is at once.
		takes time.Duration
		// after is when the connection ends, and grace how much later at most.
		after, grace time.Duration
	}{
		{name: "sends nothing", after: 10 * time.Second},
		{name: "sends its handshake", begin: "\x16\x03\x01\x02\x00\x01", slowly: strings.Repeat("\x00", 511), after: 10 * time.Second},
		{name: "sends no request", proto: "http/1.1", after: 10 * time.Second},
		{name: "sends its header", proto: "http/1.1", begin: "GET ", slowly: strings.Repeat("/", 500), after: 10 * time.Second},
		// net/http leaves the client half a second to take the answer to a body
		// that was not read to its end.
		{
			name: "sends its body", proto: "http/1.1", begin: "POST /body HTTP/1.1\r\nHost: c\r\nContent-Length: 500\r\n\r\n",
			slowly: strings.Repeat("a", 500), after: 10 * time.Second, grace: time.Second,
		},
		{name: "takes its answer", proto: "http/1.1", begin: "GET /long HTTP/1.1\r\nHost: c\r\n\r\n", takes: time.Second, after: 30 * time.Second},
		{name: "sends no other request", proto: "http/1.1", begin: get, after: 120 * time.Second},
		{name: "sends the preface of HTTP/2", proto: "h2", begin: "P", slowly: preface[1:], after: 10 * time.Second},
		{name: "sends no settings of HTTP/2", proto: "h2", begin: preface, after: 2 * time.Second},
		{name: "sends nothing over HTTP/2", proto: "h2", begin: preface + settings, after: 25 * time.Second},
		{name: "sends a frame of HTTP/2", proto: "h2", begin: preface + settings + "\x00\x01\x00\x01", slowly: strings.Repeat("\x00", 256), after: 25 * time.Second},
		{name: "takes nothing over HTTP/2", proto: "h2", begin: preface + settings, takes: time.Hour, after: 25 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := servePort(t)
				raw := p.pipes.Dial(t)
				_ = raw.SetDeadline(time.Time{})
				c := raw
				if tt.proto != "" {
					c = p.secure(t, raw, tt.proto)
				}
				if _, err := io.WriteString(c, tt.begin); err != nil {
					t.Fatal(err)
				}
				var client sync.WaitGroup
				client.Go(func() {
					for i := range len(tt.slowly) {
						time.Sleep(time.Second)
						if _, err := io.WriteString(c, tt.slowly[i:i+1]); err != nil {
							return
						}
					}
				})
				client.Go(func() {
					b := make([]byte, 1)
					for {
						time.Sleep(tt.takes)
						if _, err := raw.Read(b); err != nil {
							return
						}
					}
				})
				leave := func() {
					_ = raw.Close()
					client.Wait()
				}
				t.Cleanup(leave)

				time.Sleep(tt.after - time.Nanosecond)
				synctest.Wait()
				if n := p.ln.Open(); n != 1 {
					t.Fatalf("the connection ended before %s", tt.after)
				}
				time.Sleep(time.Nanosecond + tt.grace)
				synctest.Wait()
				if n := p.ln.Open(); n != 0 {
					t.Fatalf("the connection keeps its place after %s", tt.after+tt.grace)
				}
				leave()

				next := portlimittest.NewClient(t, p.secure(t, p.pipes.Dial(t), "http/1.1"))
				next.Send(get)
				if resp := next.Answer(); resp.StatusCode != http.StatusOK || next.Text(resp) != "ok" {
					t.Errorf("the next client is answered %s", resp.Status)
				}
			})
		})
	}
}

// port is an HTTP server over TLS with the settings that the ports for
// operators and Nodes share, and room for one connection.
type port struct {
	pipes *portlimittest.Listener
	ln    *Listener
	tls   *tls.Config
}

func servePort(t *testing.T) *port {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", ok)
	mux.HandleFunc("/body", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/long", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 1<<20)) })
	p := &port{pipes: portlimittest.NewListener(t)}
	p.ln = Listen(p.pipes, Options{Max: 1})
	srv := httptest.NewUnstartedServer(Limit(clock.Real(), mux))
	_ = srv.Listener.Close()
	srv.Listener, srv.EnableHTTP2 = p.ln, true
	srv.Config.ReadHeaderTimeout, srv.Config.IdleTimeout, srv.Config.HTTP2 = 10*time.Second, 120*time.Second, HTTP2()
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	tr, isTransport := srv.Client().Transport.(*http.Transport)
	if !isTransport {
		t.Fatalf("the client's transport is a %T", srv.Client().Transport)
	}
	p.tls = tr.TLSClientConfig.Clone()
	p.tls.ServerName = "example.com"
	return p
}

// secure returns the client's side of TLS for a protocol, after the handshake.
func (p *port) secure(t *testing.T, c net.Conn, proto string) net.Conn {
	t.Helper()
	cfg := p.tls.Clone()
	cfg.NextProtos = []string{proto}
	tc := tls.Client(c, cfg)
	if err := tc.HandshakeContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	return tc
}
