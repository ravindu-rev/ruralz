// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// Tests for a panic on a goroutine of a Pool or a Conn: it ends the connection that the
// goroutine was for, or the one request, and nothing else
// (docs/architecture/03-data-plane.md "Goroutines").

// faulty gives w a pool whose clock and whose connections a test breaks, and returns
// the clock and the faults that the pool reports.
func (w *world) faulty() (*goroutinetest.Clock, <-chan goroutine.Fault) {
	clk, heard := goroutinetest.NewClock(clock.Real()), make(chan goroutine.Fault, 8)
	w.pool = NewPool(Options{Clock: clk, Dial: w.dialForPool, Track: w.track, IdleTimeout: idleTimeout, Fault: func(f goroutine.Fault) { heard <- f }})
	return clk, heard
}

// wantHeard checks the one fault that the pool has reported.
func wantHeard(t *testing.T, heard <-chan goroutine.Fault) {
	t.Helper()
	if len(heard) != 1 {
		t.Fatalf("%d faults were reported, want 1", len(heard))
	}
	f := <-heard
	goroutinetest.Check(t, &f)
}

// TestPanicWhileAConnectionOpens: a panic is reported once, every request that waits for
// the connection fails as when nobody takes it, and the next one gets another connection.
func TestPanicWhileAConnectionOpens(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		_, heard := w.faulty()
		w.onDial(func(context.Context) (*Conn, error) {
			time.Sleep(time.Second)
			goroutinetest.Panic()
			return nil, nil
		})
		for _, r := range w.hold(2) {
			err := (<-r).err
			if op, ok := errors.AsType[*net.OpError](err); !ok || op.Op != "dial" || !errors.Is(err, errFault) {
				t.Errorf("a request ended with %v, want a dial that failed", err)
			}
			if _, ok := errors.AsType[goroutine.Fault](err); ok {
				t.Error("the error of the request holds the panic")
			}
		}
		wantHeard(t, heard)
		w.onDial(nil)
		w.mustGet("/")
		if len(heard) != 0 {
			t.Errorf("another fault was reported: %v", <-heard)
		}
	})
}

// TestPanicNobodyWaitsFor: a panic on a goroutine of a connection that no request waits
// for is reported, once, and ends the connection, which takes no request any more.
func TestPanicNobodyWaitsFor(t *testing.T) {
	// leave has the only request leave while its connection opens with dial, a second later.
	leave := func(t *testing.T, w *world, dial func(ctx context.Context) (*Conn, error)) {
		w.onDial(func(ctx context.Context) (*Conn, error) {
			time.Sleep(time.Second)
			return dial(ctx)
		})
		ctx, cancel := context.WithCancel(t.Context())
		got := w.background(w.request(ctx, http.MethodGet, "/", nil))
		synctest.Wait()
		cancel()
		if r := <-got; !errors.Is(r.err, context.Canceled) {
			t.Fatalf("the request ended with %v", r.err)
		}
		time.Sleep(2 * time.Second)
		w.onDial(nil)
	}
	for _, tc := range []struct {
		name  string
		cause func(t *testing.T, w *world, clk *goroutinetest.Clock)
	}{
		{name: "as it opens", cause: func(t *testing.T, w *world, _ *goroutinetest.Clock) {
			leave(t, w, func(context.Context) (*Conn, error) {
				goroutinetest.Panic()
				return nil, nil
			})
		}},
		{name: "as it joins the pool", cause: func(t *testing.T, w *world, clk *goroutinetest.Clock) {
			leave(t, w, func(ctx context.Context) (*Conn, error) {
				c, err := w.dial(ctx)
				clk.Break()
				return c, err
			})
		}},
		{name: "at the end of its idle time", cause: func(_ *testing.T, w *world, clk *goroutinetest.Clock) {
			w.mustGet("/")
			synctest.Wait()
			clk.Break()
			time.Sleep(idleTimeout)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(ok)
				clk, heard := w.faulty()
				tc.cause(t, w, clk)
				synctest.Wait()
				wantHeard(t, heard)
				time.Sleep(time.Second)
				w.pool.mu.Lock()
				left := len(w.pool.members) + len(w.pool.dials) + len(w.pool.waiters)
				w.pool.mu.Unlock()
				if n := w.open(); left != 0 || n != 0 {
					t.Errorf("the pool has %d connections, dials and requests, and %d connections are open; want none", left, n)
				}
				for _, c := range w.serverConns() {
					if !isDone(c.Context().Done()) {
						t.Error("the server's end of the connection is open")
					}
				}
				w.mustGet("/")
				if len(heard) != 0 {
					t.Errorf("another fault was reported: %v", <-heard)
				}
			})
		})
	}
}

// TestPanicAtTheEndOfAStuckUpload: a panic where the pool gives up a connection on which
// a request is stuck is reported and closes the connection.
func TestPanicAtTheEndOfAStuckUpload(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.InitialStreamReceiveWindow = 1 << 10
		w.quic.MaxStreamReceiveWindow = 1 << 10
		end := newGate(t)
		w.raw(func(str *quic.Stream) {
			_, _ = str.Read(make([]byte, 1))
			_, _ = str.Write(rawOK())
			_ = str.Close()
			<-end.ch
		})
		clk, heard := w.faulty()
		if r := w.send(w.request(t.Context(), http.MethodPost, "/", newBody(bytes.NewReader(make([]byte, 1<<20))))); r.err != nil {
			t.Fatal(r.err)
		}
		// Another request leaves the connection an idle time, which the end stops.
		w.pool.mu.Lock()
		m := w.pool.members[0]
		w.pool.mu.Unlock()
		if m.rest == nil {
			t.Fatal("the connection has no idle time that could be stopped")
		}
		clk.Break()
		time.Sleep(2 * uploadGrace)
		wantHeard(t, heard)
		if n := w.open(); n != 0 {
			t.Errorf("%d connections open, want 0", n)
		}
	})
}

// TestPanicWhileARequestWaitsForAStream: a panic in the function of the timer that ends
// the wait goes on in the round trip of the request, whose body is closed, and the
// connection goes on.
func TestPanicWhileARequestWaitsForAStream(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.MaxIncomingStreams = 1
		clk, heard := w.faulty()
		g := newGate(t)
		w.start(holding(g))
		held := w.hold(1)
		time.Sleep(time.Second)
		b := newBody(bytes.NewReader([]byte("body")))
		r := w.request(t.Context(), http.MethodPut, "/", b)
		got := make(chan *goroutine.Fault, 1)
		go func() { got <- goroutinetest.Caught(func() { w.send(r) }) }()
		synctest.Wait()
		clk.Break()
		goroutinetest.Check(t, <-got)
		if n := b.closed.Load(); n != 1 {
			t.Errorf("the body of the request was closed %d times, want once", n)
		}
		g.open()
		finish(t, held)
		time.Sleep(time.Second)
		w.mustGet("/")
		if n := w.dials(); n != 1 || len(heard) != 0 {
			t.Errorf("%d dials, want 1; the pool reported %d faults, want none besides that of the request", n, len(heard))
		}
		if n := w.taken(); n != 0 {
			t.Errorf("%d places taken, want none", n)
		}
	})
}

// brokenSocket is a client's socket that panics when it is asked for the address of its
// peer for the first time, which the goroutine of the handshake does.
type brokenSocket struct {
	net.Conn
	asked, closed atomic.Bool
}

func (s *brokenSocket) RemoteAddr() net.Addr {
	if s.asked.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
	return s.Conn.RemoteAddr()
}

func (s *brokenSocket) Close() error {
	s.closed.Store(true)
	return s.Conn.Close()
}

// TestDialPanic: a panic on the goroutine of a handshake goes on in the dial, as one
// beside it does. Either closes the socket.
func TestDialPanic(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		sock := &brokenSocket{Conn: w.socket()}
		goroutinetest.Check(t, goroutinetest.Caught(func() { _, _ = Dial(t.Context(), sock, w.cfg) }))
		if !sock.closed.Load() {
			t.Error("the socket stays open")
		}
		clk := goroutinetest.NewClock(clock.Real())
		clk.Break()
		cfg := w.cfg
		cfg.Clock = clk
		raw := w.socket()
		goroutinetest.Check(t, goroutinetest.Caught(func() { _, _ = Dial(t.Context(), raw, cfg) }))
		if _, err := raw.Write([]byte("x")); err == nil {
			t.Error("the socket stays open after a panic beside the handshake")
		}
	})
}
