// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/testutils/simnet"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// TestDialSilentServer: a server that never answers fails the dial when the
// connect bound ends, not as a handshake.
func TestDialSilentServer(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		w.router.dropping(all)
		start := time.Now()
		c, err := w.dial(t.Context())
		if c != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Dial() = %v, %v, want the end of the context", c, err)
		}
		wantHandshake(t, err, false)
		if got := time.Since(start); got != connectTimeout {
			t.Errorf("failed after %v, want %v", got, connectTimeout)
		}
	})
}

// TestDialHandshakeTimeout: once the server answered, the handshake has its
// own bound, counted from that answer, and the connect bound that ends in the
// meantime does not cut it.
func TestDialHandshakeTimeout(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		// The server's first answer is a Retry packet, and the only one that
		// arrives.
		w.tr.VerifySourceAddress = func(net.Addr) bool { return true }
		w.start(ok)
		answers := 0
		w.router.dropping(func(p simnet.Packet) bool {
			if p.From.String() != w.addr.String() {
				return false
			}
			answers++
			return answers > 1
		})
		start := time.Now()
		c, err := w.dial(t.Context())
		if c != nil || !errors.Is(err, ErrHandshakeTimeout) {
			t.Fatalf("Dial() = %v, %v, want ErrHandshakeTimeout", c, err)
		}
		wantHandshake(t, err, true)
		if got, want := time.Since(start), 2*latency+handshakeTimeout; got != want {
			t.Errorf("failed after %v, want %v", got, want)
		}
	})
}

// TestDialSlowHandshake: a handshake that outlives the connect bound but not
// its own completes.
func TestDialSlowHandshake(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		const slow = connectTimeout + 500*time.Millisecond
		w.tr.VerifySourceAddress = func(net.Addr) bool { return true }
		w.tls.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
			time.Sleep(slow)
			return nil, nil
		}
		w.start(ok)
		start := time.Now()
		r := w.mustGet("/")
		within(t, "answered "+r.body, time.Since(start), slow)
		if w.dials() != 1 {
			t.Errorf("%d dials, want 1", w.dials())
		}
	})
}

// TestDialRefusals: what a server answers decides between a failed dial and a
// failed handshake.
func TestDialRefusals(t *testing.T) {
	tests := []struct {
		name      string
		set       func(t *testing.T, w *world)
		handshake bool
		text      string
	}{
		{
			name: "no QUIC version in common",
			set: func(t *testing.T, w *world) {
				w.wg.Go(func() { otherVersions(w.tr.Conn) })
				// Closing the transport reads the same socket, and a deadline
				// wakes only one of its readers: this one ends before.
				t.Cleanup(func() {
					_ = w.tr.Conn.Close()
					w.wg.Wait()
				})
			},
			text: "no compatible QUIC version",
		},
		{
			name: "connection refused",
			set: func(_ *testing.T, w *world) {
				w.tr.ConnContext = func(context.Context, *quic.ClientInfo) (context.Context, error) {
					return nil, errors.New("full")
				}
				w.start(ok)
			},
			text: "CONNECTION_REFUSED",
		},
		{
			name: "certificate of another authority",
			set: func(t *testing.T, w *world) {
				other, err := pki.NewCA(pki.CAOptions{})
				if err != nil {
					t.Fatal(err)
				}
				w.tls.Certificates = []tls.Certificate{certificate(t, other, testHost)}
				w.start(ok)
			},
			handshake: true,
			text:      "certificate",
		},
		{
			name: "certificate for another name",
			set: func(t *testing.T, w *world) {
				w.tls.Certificates = []tls.Certificate{certificate(t, w.ca, "other.example.com")}
				w.start(ok)
			},
			handshake: true,
			text:      testHost,
		},
		{
			name: "another application protocol",
			set: func(t *testing.T, w *world) {
				w.tls.NextProtos = []string{"other"}
				ln, err := w.tr.Listen(w.tls, w.quic)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ln.Close() })
			},
			handshake: true,
			text:      "protocol",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				tt.set(t, w)
				start := time.Now()
				r := w.get("/")
				if r.err == nil {
					t.Fatal("the request succeeded")
				}
				wantHandshake(t, r.err, tt.handshake)
				if !strings.Contains(r.err.Error(), tt.text) {
					t.Errorf("error %q does not name %q", r.err, tt.text)
				}
				within(t, "failed", time.Since(start), 0)
				if w.dials() != 1 {
					t.Errorf("%d dials, want 1", w.dials())
				}
			})
		})
	}
}

// otherVersions answers every packet with a version negotiation packet
// (RFC 8999 section 6) that offers no version anybody speaks.
func otherVersions(c net.PacketConn) {
	b := make([]byte, 1500)
	for {
		n, from, err := c.ReadFrom(b)
		if err != nil {
			return
		}
		p := b[5:n]
		dcid := p[1 : 1+p[0]]
		p = p[1+p[0]:]
		scid := p[1 : 1+p[0]]
		answer := []byte{0x80, 0, 0, 0, 0, byte(len(scid))} //nolint:gosec // G115: a connection ID has at most 20 bytes.
		answer = append(answer, scid...)
		answer = append(answer, byte(len(dcid))) //nolint:gosec // G115: a connection ID has at most 20 bytes.
		answer = append(answer, dcid...)
		answer = append(answer, 0x0a, 0x1a, 0x2a, 0x3a)
		if _, err := c.WriteTo(answer, from); err != nil {
			return
		}
	}
}

// TestClientCertificateRefused: a server refuses a client certificate once the
// client completed the handshake, so the refusal meets the first request. It is
// a failed handshake all the same, and no second connection could fare better.
func TestClientCertificateRefused(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.tls.ClientAuth = tls.RequireAndVerifyClientCert
		w.tls.ClientCAs = w.ca.Pool()
		w.start(ok)
		r := w.get("/")
		wantHandshake(t, r.err, true)
		if w.dials() != 1 {
			t.Errorf("%d dials, want 1", w.dials())
		}

		w.identify()
		if r := w.mustGet("/"); r.body != "ok" {
			t.Errorf("got %q with a client certificate, want ok", r.body)
		}
	})
}

// TestClientCertificateRefusedToOthers: the refusal of a client certificate
// fails the requests that have a stream on the connection. One that has none
// yet when it comes, as one that arrives before the pool has let go of the
// connection, goes on another one, whose client certificate can be a new one.
func TestClientCertificateRefusedToOthers(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.tls.ClientAuth = tls.RequireAndVerifyClientCert
		w.tls.ClientCAs = w.ca.Pool()
		w.start(ok)
		sent := make(chan struct{})
		first := w.background(w.request(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			WroteHeaders: func() { close(sent) },
		}), http.MethodGet, "/first", nil))
		<-sent
		var reused []bool
		r := w.send(w.request(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				reused = append(reused, info.Reused)
				if len(reused) == 1 {
					wantHandshake(t, (<-first).err, true)
					synctest.Wait()
					w.identify()
				}
			},
		}), http.MethodGet, "/second", nil))
		if r.err != nil || r.body != "ok" {
			t.Errorf("a request without a stream on the refused connection ended with %q, %v, want ok", r.body, r.err)
		}
		if want := []bool{true, false}; !slices.Equal(reused, want) || w.dials() != 2 {
			t.Errorf("connections used before: %v, and %d dials, want %v and 2", reused, w.dials(), want)
		}
		if got, want := w.requests(), []string{"GET /second"}; !slices.Equal(got, want) {
			t.Errorf("the server got %q, want %q", got, want)
		}
	})
}

// TestConnPings: a server that answers pings keeps an idle connection beyond
// the ping bound, and one that fell silent loses it once the ping that follows
// a second of silence went unanswered for that bound.
func TestConnPings(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		held := newGate(t)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/hold" {
				<-held.ch
			}
			ok(rw, r)
		})
		w.mustGet("/")
		time.Sleep(10 * pingTimeout)
		if n := w.open(); n != 1 {
			t.Fatalf("%d connections open after %v without a request, want 1", n, 10*pingTimeout)
		}

		got := w.background(w.request(t.Context(), http.MethodGet, "/hold", nil))
		time.Sleep(pingAfter / 2)
		w.router.dropping(all)
		start := time.Now()
		r := <-got
		if !errors.Is(r.err, ErrSilent) {
			t.Fatalf("error %v, want ErrSilent", r.err)
		}
		wantHandshake(t, r.err, false)
		if took := time.Since(start); took < pingTimeout || took > pingAfter+pingTimeout {
			t.Errorf("failed %v after the last packet, want at most %v", took, pingAfter+pingTimeout)
		}
		if n := w.open(); n != 0 {
			t.Errorf("%d connections open, want 0", n)
		}
	})
}

// TestConnIsNoByteStream: a Conn stands in for a TCP connection where one is
// counted and named, and moves no bytes.
func TestConnIsNoByteStream(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		c, err := w.dial(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := c.RemoteAddr().String(); got != w.addr.String() {
			t.Errorf("RemoteAddr() = %s, want %s", got, w.addr)
		}
		if got := c.LocalAddr().String(); got != "10.0.1.1:40001" {
			t.Errorf("LocalAddr() = %s", got)
		}
		_, rerr := c.Read(make([]byte, 1))
		_, werr := c.Write([]byte("x"))
		for i, err := range []error{rerr, werr, c.SetDeadline(time.Time{}), c.SetReadDeadline(time.Time{}), c.SetWriteDeadline(time.Time{})} {
			if !errors.Is(err, errNoStream) {
				t.Errorf("call %d returned %v, want errNoStream", i, err)
			}
		}
		if err := c.Close(); err != nil {
			t.Errorf("Close() = %v", err)
		}
		if !isDone(c.ended()) {
			t.Error("the connection is open after Close")
		}
		c.release()
	})
}

// TestBufferWarningOff: quic-go must not write its warning about a small
// receive buffer to the standard logger, and a value the operator set stays.
func TestBufferWarningOff(t *testing.T) {
	t.Setenv(receiveBufferWarning, "")
	if err := os.Unsetenv(receiveBufferWarning); err != nil {
		t.Fatal(err)
	}
	if err := silenceBufferWarning(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(receiveBufferWarning); got != "true" {
		t.Errorf("%s = %q, want true", receiveBufferWarning, got)
	}
	t.Setenv(receiveBufferWarning, "false")
	if err := silenceBufferWarning(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv(receiveBufferWarning); got != "false" {
		t.Errorf("%s = %q after the operator set false", receiveBufferWarning, got)
	}
}
