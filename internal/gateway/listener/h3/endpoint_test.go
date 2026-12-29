// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"
	"github.com/quic-go/quic-go/testutils/simnet"
)

// The Endpoint: what it needs, the bounds of a connection, admission before
// the handshake, address validation, and the life of its socket.

func TestListenNeedsItsSettings(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		for name, edit := range map[string]func(*Config){
			"TLS":              func(c *Config) { c.TLS = nil },
			"Admit":            func(c *Config) { c.Admit = nil },
			"HandshakeTimeout": func(c *Config) { c.HandshakeTimeout = 0 },
			"IdleTimeout":      func(c *Config) { c.IdleTimeout = 0 },
		} {
			cfg := w.cfg
			edit(&cfg)
			if _, err := Listen(w.udp, cfg); !errors.Is(err, errConfig) {
				t.Errorf("Listen without %s = %v", name, err)
			}
		}
		if _, err := Listen(nil, w.cfg); !errors.Is(err, errConfig) {
			t.Errorf("Listen without a socket = %v", err)
		}
	})
}

// ended returns how a connection ended and how long after its Admit.
func ended(ctx context.Context) (error, time.Duration) { //nolint:revive,staticcheck // the error is the result.
	start := time.Now()
	<-ctx.Done()
	return context.Cause(ctx), time.Since(start)
}

// TestHandshakeTimeout has clients that never finish the handshake: one
// silent after its first flight, whose connection ends after half the
// timeout, and one that keeps asking but takes no answer, whose connection
// ends at the timeout.
func TestHandshakeTimeout(t *testing.T) {
	tests := []struct {
		name string
		drop func(w *world) func(simnet.Packet) bool
		want time.Duration
	}{
		{"silent", func(w *world) func(simnet.Packet) bool {
			var flight time.Time
			return func(p simnet.Packet) bool {
				if p.To.String() != w.addr.String() {
					return true
				}
				if flight.IsZero() {
					flight = time.Now()
				}
				return time.Since(flight) > 0
			}
		}, headerTimeout / 2},
		{"deaf", func(w *world) func(simnet.Packet) bool {
			return func(p simnet.Packet) bool { return p.To.String() != w.addr.String() }
		}, headerTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(ok)
				drop := tt.drop(w)
				w.router.drop.Store(&drop)
				ctx, cancel := context.WithCancel(t.Context())
				tr := w.transport(t)
				w.wg.Go(func() { _, _ = tr.Dial(ctx, w.addr, w.clientTLS(), &quic.Config{HandshakeIdleTimeout: time.Minute}) })
				defer cancel()
				err, took := ended(<-w.admitted)
				var idle *quic.IdleTimeoutError
				var late *quic.HandshakeTimeoutError
				if !errors.As(err, &idle) && !errors.As(err, &late) {
					t.Errorf("the connection ended with %v, want a timeout", err)
				}
				within(t, "the connection ended", took, tt.want)
			})
		})
	}
}

// TestIdleConnection closes a connection that carries no request after the
// idle timeout, whether its client keeps it alive or is gone, and leaves one
// that carries a request open.
func TestIdleConnection(t *testing.T) {
	keptAlive := &quic.Config{KeepAlivePeriod: 15 * time.Second, MaxIdleTimeout: time.Hour}
	// closes has the server close the connection wait after start.
	closes := func(t *testing.T, qc *quic.Conn, start time.Time, wait time.Duration) {
		t.Helper()
		if code := closeCode(t, qc); code != http3.ErrCodeNoError {
			t.Errorf("closed with %v, want H3_NO_ERROR", code)
		}
		within(t, "the connection closed", time.Since(start), wait)
	}
	t.Run("kept alive", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			w.start(ok)
			c := w.dialWith(t, keptAlive)
			time.Sleep(time.Minute)
			c.get("/")
			closes(t, c.qc, time.Now(), idleTimeout)
		})
	})
	t.Run("without any request", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			w.start(ok)
			closes(t, w.rawWith(t, keptAlive), time.Now(), idleTimeout)
		})
	})
	t.Run("after a long request", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			w.start(func(rw http.ResponseWriter, r *http.Request) { time.Sleep(3 * idleTimeout); ok(rw, r) })
			c := w.dialWith(t, keptAlive)
			if body := c.get("/"); body != "ok" {
				t.Errorf("the long request got %q", body)
			}
			closes(t, c.qc, time.Now(), idleTimeout)
		})
	})
	t.Run("as a request comes in", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			w.start(ok)
			qc := w.rawWith(t, keptAlive)
			time.Sleep(idleTimeout - time.Second)
			head := headers(http.MethodGet, "/")
			str := openRaw(t, qc, head[:10])
			time.Sleep(5 * time.Second)
			if _, err := str.Write(head[10:]); err != nil {
				t.Fatalf("write the rest of the header section: %v", err)
			}
			_ = str.Close()
			if b, err := io.ReadAll(str); err != nil || !bytes.Contains(b, []byte("ok")) {
				t.Errorf("the response is %q, %v", b, err)
			}
			closes(t, qc, time.Now(), idleTimeout)
		})
	})
	t.Run("as a request does not come", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			w.start(ok)
			qc := w.rawWith(t, keptAlive)
			start := time.Now()
			time.Sleep(idleTimeout - time.Second)
			openRaw(t, qc, headers(http.MethodGet, "/")[:10])
			closes(t, qc, start, idleTimeout+headerTimeout)
		})
	})
	t.Run("gone", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			w.opts.IdleTimeout = time.Hour // leaves QUIC's own idle time
			w.start(ok)
			w.dial(t)
			ctx := <-w.admitted
			synctest.Wait()
			drop := func(simnet.Packet) bool { return true }
			w.router.drop.Store(&drop)
			err, took := ended(ctx)
			var idle *quic.IdleTimeoutError
			if !errors.As(err, &idle) {
				t.Errorf("the connection ended with %v, want its idle time", err)
			}
			within(t, "the connection ended", took, idleTimeout)
		})
	})
}

// TestStreamLimits lets a client open 32 request streams and 3
// unidirectional ones at once, and another request once one ended.
func TestStreamLimits(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		qc := w.raw(t)
		var streams []*quic.Stream
		for range MaxStreams {
			streams = append(streams, openRaw(t, qc, headers(http.MethodPost, "/")[:1]))
		}
		var limit *quic.StreamLimitReachedError
		if _, err := qc.OpenStream(); !errors.As(err, &limit) {
			t.Errorf("stream %d = %v, want the stream limit", MaxStreams+1, err)
		}
		for i := range MaxUniStreams {
			if _, err := qc.OpenUniStream(); err != nil {
				t.Fatalf("unidirectional stream %d: %v", i+1, err)
			}
		}
		if _, err := qc.OpenUniStream(); !errors.As(err, &limit) {
			t.Errorf("unidirectional stream %d = %v, want the stream limit", MaxUniStreams+1, err)
		}
		if _, err := streams[0].Write(headers(http.MethodPost, "/")[1:]); err != nil {
			t.Fatal(err)
		}
		_ = streams[0].Close()
		if _, err := io.Copy(io.Discard, streams[0]); err != nil {
			t.Fatalf("read the response: %v", err)
		}
		time.Sleep(time.Second)
		if _, err := qc.OpenStream(); err != nil {
			t.Errorf("a stream after another one ended: %v", err)
		}
	})
}

// TestReceiveWindows has a client send request content that no handler
// reads: a stream takes 256 KiB of it and a connection 1 MiB.
func TestReceiveWindows(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(func(http.ResponseWriter, *http.Request) { <-w.held })
		qc := w.raw(t)
		head := quicvarint.Append(append(headers(http.MethodPost, "/"), 0), 2<<20) // DATA, 2 MiB
		pour := func() int {
			str := openRaw(t, qc, nil)
			_ = str.SetWriteDeadline(time.Now().Add(time.Second))
			n, err := str.Write(append(head[:len(head):len(head)], make([]byte, 2<<20)...))
			if err == nil {
				t.Fatal("the server took 2 MiB of content nobody read")
			}
			return n
		}
		// A write reports up to a packet that was not sent.
		const packet = 1452
		total := pour()
		if total > MaxStreamWindow+packet || total < MaxStreamWindow-packet {
			t.Errorf("one stream took %d bytes, want %d", total, MaxStreamWindow)
		}
		for range 7 {
			total += pour()
		}
		if total > MaxConnWindow+8*packet || total < MaxConnWindow-packet {
			t.Errorf("8 streams took %d bytes, want %d", total, MaxConnWindow)
		}
	})
}

// TestAdmitRefusal refuses a connection before its handshake: the client
// learns at once that it is refused, so it goes to TCP.
func TestAdmitRefusal(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		full := errors.New("no connection slot")
		var remote string
		w.cfg.Admit = func(_ context.Context, a net.Addr) (context.Context, error) {
			remote = a.String()
			return nil, full
		}
		w.start(ok)
		start := time.Now()
		_, err := w.tryDial(t, &quic.Config{})
		var te *quic.TransportError
		if !errors.As(err, &te) || !te.Remote || te.ErrorCode != quic.ConnectionRefused {
			t.Errorf("dial = %v, want CONNECTION_REFUSED", err)
		}
		within(t, "the refusal came", time.Since(start), 2*latency)
		if remote != "10.0.1.1:40001" {
			t.Errorf("Admit saw %s, want the client's address", remote)
		}
	})
}

// admitKey keys a value Admit puts in the context.
type admitKey struct{}

// TestAdmitContext hands the context Admit returned to every request.
func TestAdmitContext(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.cfg.Admit = func(ctx context.Context, _ net.Addr) (context.Context, error) {
			return context.WithValue(ctx, admitKey{}, "record"), nil
		}
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			v, _ := r.Context().Value(admitKey{}).(string)
			_, _ = io.WriteString(rw, v)
		})
		if body := w.dial(t).get("/"); body != "record" {
			t.Errorf("the request's context holds %q, want Admit's value", body)
		}
	})
}

// TestRetry makes a client prove its address first, which costs one round
// trip, exactly while Retry asks for it; Admit sees the connection after
// that.
func TestRetry(t *testing.T) {
	for _, tt := range []struct {
		name  string
		retry func() bool
		want  time.Duration
	}{
		{"never", nil, 2 * latency},
		{"not asked", func() bool { return false }, 2 * latency},
		{"asked", func() bool { return true }, 4 * latency},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.cfg.Retry = tt.retry
				w.start(ok)
				start := time.Now()
				c := w.dial(t)
				if took := time.Since(start); took != tt.want {
					t.Errorf("the handshake took %v, want %v", took, tt.want)
				}
				if body := c.get("/"); body != "ok" {
					t.Errorf("the response is %q", body)
				}
				if n := len(w.admitted); n != 1 {
					t.Errorf("Admit saw %d connections, want 1", n)
				}
			})
		})
	}
}

// TestMigration follows a client to another address once it proved that it
// receives packets there: its requests go on, and the connection reports
// the new address.
func TestMigration(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		conns := make(chan *Conn, 1)
		w.opts.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(rw, r.RemoteAddr) }) //nolint:gosec // G705: the answer of a test's server.
		w.srv = NewServer(w.opts)
		w.listen()
		w.wg.Go(func() {
			c, err := w.ep.Accept()
			if err != nil {
				return
			}
			conns <- c
			w.srv.Serve(c)
		})
		c := w.dial(t)
		conn := <-conns
		if admitted := <-w.admitted; conn.Context().Err() != nil || admitted.Err() != nil {
			t.Error("the connection's context ended before the connection")
		}
		if from := c.get("/"); from != "10.0.1.1:40001" || conn.RemoteAddr().String() != from {
			t.Fatalf("the request came from %s on a connection from %s", from, conn.RemoteAddr())
		}
		path, err := c.qc.AddPath(w.transport(t))
		if err != nil {
			t.Fatal(err)
		}
		if err := path.Probe(t.Context()); err != nil {
			t.Fatalf("probe the new path: %v", err)
		}
		if a := conn.RemoteAddr().String(); a != "10.0.1.1:40001" {
			t.Errorf("the connection moved to %s before the client did", a)
		}
		if err := path.Switch(); err != nil {
			t.Fatal(err)
		}
		c.get("/")
		time.Sleep(time.Second)
		if from := c.get("/"); from != "10.0.1.2:40002" || conn.RemoteAddr().String() != from {
			t.Errorf("after the move the request came from %s on a connection from %s", from, conn.RemoteAddr())
		}
		if got, want := conn.LocalAddr().String(), w.addr.String(); got != want {
			t.Errorf("LocalAddr = %s, want %s", got, want)
		}
	})
}

// TestSuspend stops an Endpoint from taking connections: a handshake under way
// is refused, a new client gets no answer at all, and an open connection goes
// on; Resume takes connections again, the one of a client still asking
// included.
func TestSuspend(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		open := w.dial(t)
		open.get("/")
		<-w.admitted

		// The handshake under way: the client's second flight never arrives.
		var flights int
		drop := func(p simnet.Packet) bool {
			if p.To.String() != w.addr.String() || p.From.String() != "10.0.1.2:40002" {
				return false
			}
			flights++
			return flights > 1
		}
		w.router.drop.Store(&drop)
		half := make(chan error, 1)
		tr := w.transport(t)
		w.wg.Go(func() {
			_, err := tr.Dial(t.Context(), w.addr, w.clientTLS(), &quic.Config{HandshakeIdleTimeout: time.Minute})
			half <- err
		})
		ctx := <-w.admitted
		w.ep.Suspend()
		w.ep.Suspend()
		if cause := context.Cause(ctx); cause == nil || HandshakeFailed(cause) {
			t.Errorf("Suspend returned with the handshake under way ended by %v, want this process's refusal", cause)
		}
		if te := new(quic.TransportError); !errors.As(<-half, &te) || te.ErrorCode != quic.ConnectionRefused {
			t.Errorf("the handshake under way ended with %v, want CONNECTION_REFUSED", te)
		}

		// A new client, which keeps asking.
		start := time.Now()
		fresh := make(chan error, 1)
		tr = w.transport(t)
		w.wg.Go(func() {
			qc, err := tr.Dial(t.Context(), w.addr, w.clientTLS(), &quic.Config{HandshakeIdleTimeout: time.Minute})
			if err == nil {
				_ = qc.CloseWithError(0, "")
			}
			fresh <- err
		})
		time.Sleep(2 * time.Second)
		select {
		case err := <-fresh:
			t.Fatalf("a new client got an answer from a suspended Endpoint: %v", err)
		default:
		}
		if body := open.get("/"); body != "ok" {
			t.Errorf("the open connection answers %q during the suspension", body)
		}
		if n := len(w.admitted); n != 0 {
			t.Errorf("Admit saw %d connections during the suspension", n)
		}
		w.ep.Resume()
		w.ep.Resume()
		if err := <-fresh; err != nil {
			t.Errorf("the client that kept asking: %v after %v", err, time.Since(start))
		}
		if body := w.dial(t).get("/"); body != "ok" {
			t.Errorf("after Resume the response is %q", body)
		}
	})
}

// TestSuspendedEndpointCloses ends the Accept of a suspended Endpoint, and
// suspending or resuming it afterwards does nothing.
func TestSuspendedEndpointCloses(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.listen()
		w.ep.Suspend()
		got := make(chan error, 1)
		w.wg.Go(func() {
			_, err := w.ep.Accept()
			got <- err
		})
		synctest.Wait()
		select {
		case err := <-got:
			t.Fatalf("Accept returned %v during the suspension", err)
		default:
		}
		if err := w.ep.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if err := <-got; !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after Close = %v, want net.ErrClosed", err)
		}
		w.ep.Suspend()
		w.ep.Resume()
		if _, err := w.ep.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after Resume of a closed Endpoint = %v, want net.ErrClosed", err)
		}
	})
}

// TestResumeAfterFailure reports a socket that failed during the suspension
// once it ends.
func TestResumeAfterFailure(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.listen()
		w.ep.Suspend()
		_ = w.udp.SetReadDeadline(time.Now())
		synctest.Wait()
		w.ep.Resume()
		if _, err := w.ep.Accept(); !errors.Is(err, ErrSocket) {
			t.Errorf("Accept = %v, want ErrSocket", err)
		}
	})
}

// TestHandshakeFailed tells a failed handshake from this process's refusal
// and from the close of an open connection.
func TestHandshakeFailed(t *testing.T) {
	for _, tt := range []struct {
		name  string
		cause error
		want  bool
	}{
		{"a TLS alert", &quic.TransportError{ErrorCode: 0x100 + 42}, true},
		{"the client's TLS alert", &quic.TransportError{Remote: true, ErrorCode: 0x100 + 42}, true},
		{"given up by the client", &quic.TransportError{Remote: true, ErrorCode: quic.ApplicationErrorErrorCode}, true},
		{"refused by the client", &quic.TransportError{Remote: true, ErrorCode: quic.ConnectionRefused}, true},
		{"silence", &quic.IdleTimeoutError{}, true},
		{"too slow", &quic.HandshakeTimeoutError{}, true},
		{"refused here", &quic.TransportError{ErrorCode: quic.ConnectionRefused}, false},
		{"the socket is gone", quic.ErrTransportClosed, false},
		{"closed by the client", &quic.ApplicationError{Remote: true}, false},
		{"closed here", &quic.ApplicationError{}, false},
	} {
		if got := HandshakeFailed(tt.cause); got != tt.want {
			t.Errorf("%s: HandshakeFailed(%v) = %t, want %t", tt.name, tt.cause, got, tt.want)
		}
	}
}

// TestEndpointClose ends Accept with net.ErrClosed and leaves the socket to
// the caller: another Endpoint takes connections from it.
func TestEndpointClose(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		first := w.ep
		if err := first.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := first.Accept(); !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after Close = %v, want net.ErrClosed", err)
		}
		w.wg.Wait()
		w.start(ok)
		if body := w.dial(t).get("/"); body != "ok" {
			t.Errorf("the response is %q", body)
		}
	})
}

// TestEndpointFailure ends Accept with another error when the socket fails,
// and a new Endpoint takes over the same socket.
func TestEndpointFailure(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.listen()
		dead := w.ep
		_ = w.udp.SetReadDeadline(time.Now())
		if _, err := dead.Accept(); !errors.Is(err, ErrSocket) || errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept on a failed socket = %v, want ErrSocket", err)
		}
		if err := dead.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		_ = w.udp.SetReadDeadline(time.Time{})
		w.start(ok)
		if body := w.dial(t).get("/"); body != "ok" {
			t.Errorf("the response is %q", body)
		}
	})
}
