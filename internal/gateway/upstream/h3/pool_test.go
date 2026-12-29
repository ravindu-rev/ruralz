// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

// holding answers "/hold" once the gate opens and everything else at once.
func holding(g gate) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/hold") {
			<-g.ch
		}
		ok(rw, r)
	}
}

// hold sends n requests that the server holds.
func (w *world) hold(n int) []<-chan reply {
	w.t.Helper()
	var held []<-chan reply
	for range n {
		held = append(held, w.background(w.request(w.t.Context(), http.MethodGet, "/hold", nil)))
	}
	return held
}

// finish fails unless every request of held was answered.
func finish(t *testing.T, held []<-chan reply) {
	t.Helper()
	for _, ch := range held {
		if r := <-ch; r.err != nil || r.body != "ok" {
			t.Errorf("a held request ended with %q, %v", r.body, r.err)
		}
	}
}

// TestPoolSharesConnection: requests one after another and at once share one
// connection, and the hooks of a request learn which.
func TestPoolSharesConnection(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		g := newGate(t)
		w.start(holding(g))
		var infos []httptrace.GotConnInfo
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
			GotConn: func(i httptrace.GotConnInfo) { infos = append(infos, i) },
		})
		get := func() {
			if r := w.send(w.request(ctx, http.MethodGet, "/", nil)); r.err != nil || r.body != "ok" {
				t.Fatalf("got %q, %v", r.body, r.err)
			}
		}
		get()
		get()
		held := w.hold(20)
		synctest.Wait()
		get()
		g.open()
		finish(t, held)
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
		want := []httptrace.GotConnInfo{{}, {Reused: true, WasIdle: true}, {Reused: true}}
		if len(infos) != len(want) {
			t.Fatalf("GotConn ran %d times, want %d", len(infos), len(want))
		}
		for i, info := range infos {
			if info.Conn != w.tracked[0] {
				t.Errorf("request %d got the connection %v, not what Track returned", i, info.Conn)
			}
			if info.Conn = nil; info != want[i] {
				t.Errorf("request %d got %+v, want %+v", i, info, want[i])
			}
		}
	})
}

// TestPoolDialsForWaiters: requests that come while no connection is open wait
// for as few dials as can carry them.
func TestPoolDialsForWaiters(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		g := newGate(t)
		w.start(holding(g))
		held := w.hold(assumedStreams + 20)
		time.Sleep(time.Second)
		if n := w.dials(); n != 2 {
			t.Errorf("%d dials for %d requests, want 2", n, len(held))
		}
		if n := len(w.requests()); n != len(held) {
			t.Errorf("the server got %d requests, want %d", n, len(held))
		}
		g.open()
		finish(t, held)
	})
}

// TestPoolStreamLimit: a request the server gives no stream takes a new
// connection after a short wait. The pool then knows the limit, so the next
// request opens a connection without the wait.
func TestPoolStreamLimit(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.MaxIncomingStreams = 2
		g := newGate(t)
		w.start(holding(g))
		held := w.hold(2)
		time.Sleep(time.Second)
		if n := w.dials(); n != 1 {
			t.Fatalf("%d dials for 2 requests, want 1", n)
		}

		// A handshake and a request take two round trips.
		start := time.Now()
		w.mustGet("/")
		if got, want := time.Since(start), streamWait+4*latency; got < want || got > want+streamWait {
			t.Errorf("the request over the limit took %v, want %v", got, want)
		}
		if n := w.dials(); n != 2 {
			t.Fatalf("%d dials, want 2", n)
		}

		// The server's word that the stream is free again takes a while.
		time.Sleep(time.Second)
		held = append(held, w.hold(2)...)
		time.Sleep(time.Second)
		if n := w.dials(); n != 2 {
			t.Fatalf("%d dials for 4 requests, want 2", n)
		}
		start = time.Now()
		w.mustGet("/")
		if got, want := time.Since(start), 4*latency; got < want || got >= want+streamWait {
			t.Errorf("the request over the known limit took %v, want %v", got, want)
		}
		if n := w.dials(); n != 3 {
			t.Errorf("%d dials, want 3", n)
		}
		g.open()
		finish(t, held)
	})
}

// TestPoolStreamLimitForgotten: the limit a server showed is assumed for a
// minute only, so one that allows more later is found out.
func TestPoolStreamLimitForgotten(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		w.mustGet("/")
		w.pool.mu.Lock()
		m := w.pool.members[0]
		w.pool.mu.Unlock()
		w.pool.refused(&exchange{p: w.pool, m: m})
		limit := func() int {
			w.pool.mu.Lock()
			defer w.pool.mu.Unlock()
			return w.pool.limitLocked()
		}
		if n := limit(); n != 1 {
			t.Errorf("the limit is %d after one stream, want 1", n)
		}
		time.Sleep(limitMemory - time.Nanosecond)
		if n := limit(); n != 1 {
			t.Errorf("the limit is %d just before %v, want 1", n, limitMemory)
		}
		time.Sleep(time.Nanosecond)
		if n := limit(); n != assumedStreams {
			t.Errorf("the limit is %d after %v, want %d", n, limitMemory, assumedStreams)
		}
	})
}

// TestPoolAloneWaits: a request alone on its connection waits for the server
// to take note of the end of the one before, however long that takes.
func TestPoolAloneWaits(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.MaxIncomingStreams = 1
		w.start(ok)
		for range 10 {
			w.mustGet("/")
		}
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials for requests one after another, want 1", n)
		}
	})
}

// TestPoolFullConnection: a connection that had no stream for a request gets
// no other one until one of its own ends.
func TestPoolFullConnection(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.MaxIncomingStreams = 1
		first, second := newGate(t), newGate(t)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/first":
				<-first.ch
			case "/second":
				<-second.ch
			}
			ok(rw, r)
		})
		a := w.background(w.request(t.Context(), http.MethodGet, "/first", nil))
		time.Sleep(time.Second)
		b := w.background(w.request(t.Context(), http.MethodGet, "/second", nil))
		time.Sleep(time.Second)
		// The limit is forgotten; the connection is known as full all the same.
		time.Sleep(limitMemory)
		w.pool.mu.Lock()
		full := []bool{w.pool.members[0].full, w.pool.members[1].full}
		w.pool.mu.Unlock()
		if !full[0] || full[1] {
			t.Errorf("full: %v, want the first alone", full)
		}
		first.open()
		finish(t, []<-chan reply{a})
		time.Sleep(time.Second)
		w.mustGet("/")
		if n := w.dials(); n != 2 {
			t.Errorf("%d dials, want 2: the first connection has room again", n)
		}
		if got := len(w.requests()); got != 3 {
			t.Errorf("the server got %d requests, want 3", got)
		}
		second.open()
		finish(t, []<-chan reply{b})
	})
}

// TestPoolMovedRequestIsNotSent: a request that gave up waiting in the moment
// it got a stream is not sent on it, or the server would get it twice.
func TestPoolMovedRequestIsNotSent(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		w.mustGet("/")
		b := newBody(strings.NewReader("content"))
		g, err := w.pool.place(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		x := newExchange(w.pool, g, w.request(t.Context(), http.MethodPost, "/moved", b), b)
		// move ran up to the point where it ends the context.
		x.state.Store(moved)
		start := time.Now()
		if resp, err := x.roundTrip(); resp != nil || !errors.Is(err, errMoved) || time.Since(start) != 0 { //nolint:bodyclose // there is no response.
			t.Errorf("roundTrip() = %v, %v after %v, want errMoved at once", resp, err, time.Since(start))
		}
		if x.wrote || b.closed.Load() != 0 {
			t.Errorf("header written: %v, body closed: %d; both belong to the next try", x.wrote, b.closed.Load())
		}
		w.mustGet("/after")
		if got := strings.Join(w.requests(), ", "); got != "GET /, GET /after" {
			t.Errorf("the server got %s", got)
		}
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
	})
}

// TestPoolGoAway: a server that drains finishes the requests it has, and new
// ones take another connection.
func TestPoolGoAway(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		g := newGate(t)
		w.start(holding(g))
		held := w.hold(1)
		time.Sleep(time.Second)
		w.drain(func(rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, "new") })
		time.Sleep(time.Second)
		if r := w.mustGet("/"); r.body != "new" {
			t.Errorf("got %q, want the new server's answer", r.body)
		}
		g.open()
		finish(t, held)
		time.Sleep(time.Second)
		if n, open := w.dials(), w.open(); n != 2 || open != 1 {
			t.Errorf("%d dials and %d connections open, want 2 and 1", n, open)
		}
	})
}

// TestPoolConnectionEnded: a connection the server closed while it was idle
// costs the next request nothing but a new one. A request on its way when the
// connection closes fails: the server may have processed it.
func TestPoolConnectionEnded(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		w.mustGet("/")
		shut := func() {
			conns := w.serverConns()
			_ = conns[len(conns)-1].CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
		}
		for range 3 {
			shut()
			time.Sleep(2 * latency)
			w.mustGet("/")
		}
		if n, open := w.dials(), w.open(); n != 4 || open != 1 {
			t.Errorf("%d dials and %d connections open, want 4 and 1", n, open)
		}
		shut()
		r := w.get("/")
		var he *http3.Error
		if !errors.As(r.err, &he) || he.ErrorCode != http3.ErrCodeNoError {
			t.Errorf("a request on its way ended with %q, %v, want the server's close", r.body, r.err)
		}
		w.mustGet("/")
		if n := w.dials(); n != 5 {
			t.Errorf("%d dials, want 5", n)
		}
	})
}

// TestPoolConnectionsEndAtOnce: a server that ends every connection before it
// takes a request gets a bounded number of them.
func TestPoolConnectionsEndAtOnce(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.MaxIncomingStreams = 1
		w.listen()
		t.Cleanup(func() { _ = w.ln.Close() })
		w.wg.Go(func() {
			for {
				c, err := w.ln.Accept(context.Background())
				if err != nil {
					return
				}
				<-c.HandshakeComplete()
				_ = c.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeExcessiveLoad), "")
			}
		})
		// The one stream is taken, so the request waits when the close comes.
		w.onDial(func(ctx context.Context) (*Conn, error) {
			c, err := w.dial(ctx)
			if err == nil {
				_, err = c.qc.OpenStream()
			}
			return c, err
		})
		b := newBody(strings.NewReader("content"))
		r := w.send(w.request(t.Context(), http.MethodPost, "/", b))
		var he *http3.Error
		if !errors.As(r.err, &he) || he.ErrorCode != http3.ErrCodeExcessiveLoad {
			t.Errorf("error %v, want the server's H3_EXCESSIVE_LOAD", r.err)
		}
		if n := w.dials(); n != maxTries {
			t.Errorf("%d dials, want %d", n, maxTries)
		}
		if n := b.closed.Load(); n != 1 {
			t.Errorf("the body was closed %d times, want once", n)
		}
	})
}

// TestPoolRejectedRequest: a request the server rejects unprocessed is sent
// again on another connection when that is possible, a bounded number of
// times; no other reset is the pool's to repeat.
func TestPoolRejectedRequest(t *testing.T) {
	const content = "content"
	tests := []struct {
		name    string
		body    func() io.Reader
		code    http3.ErrCode
		rejects int
		sent    int
		fails   bool
	}{
		{name: "without a body", code: http3.ErrCodeRequestRejected, rejects: 2, sent: 3},
		{name: "every time", code: http3.ErrCodeRequestRejected, rejects: 9, sent: maxTries, fails: true},
		{name: "with a body to read again", body: func() io.Reader { return strings.NewReader(content) }, code: http3.ErrCodeRequestRejected, rejects: 1, sent: 2},
		{name: "with a body to read once", body: func() io.Reader { return io.NopCloser(strings.NewReader(content)) }, code: http3.ErrCodeRequestRejected, rejects: 1, sent: 1, fails: true},
		{name: "another code", code: http3.ErrCodeInternalError, rejects: 1, sent: 1, fails: true},
		{name: "canceled", code: http3.ErrCodeRequestCanceled, rejects: 1, sent: 1, fails: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				var got string
				rejects := tt.rejects
				w.start(func(rw http.ResponseWriter, r *http.Request) {
					if rejects > 0 {
						rejects--
						str := rw.(http3.HTTPStreamer).HTTPStream()
						str.CancelRead(quic.StreamErrorCode(tt.code))
						str.CancelWrite(quic.StreamErrorCode(tt.code))
						return
					}
					b, _ := io.ReadAll(r.Body)
					got = string(b)
					ok(rw, r)
				})
				var in io.Reader
				want := ""
				if tt.body != nil {
					in, want = tt.body(), content
				}
				r := w.send(w.request(t.Context(), http.MethodPut, "/", in))
				if (r.err != nil) != tt.fails {
					t.Fatalf("error %v, want one: %v", r.err, tt.fails)
				}
				if !tt.fails && (r.body != "ok" || got != want) {
					t.Errorf("answer %q to content %q, want %q", r.body, got, want)
				}
				var he *http3.Error
				if tt.fails && (!errors.As(r.err, &he) || !he.Remote || he.ErrorCode != tt.code) {
					t.Errorf("error %v, want the server's %v", r.err, tt.code)
				}
				if n := len(w.requests()); n != tt.sent {
					t.Errorf("sent %d times, want %d", n, tt.sent)
				}
				if n := w.dials(); n != tt.sent {
					t.Errorf("%d dials, want %d", n, tt.sent)
				}
			})
		})
	}
}

// TestPoolBesideARejectedRequest: a connection whose server rejected a request
// goes on with others, one that waits behind the rejected request included.
func TestPoolBesideARejectedRequest(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.MaxIncomingStreams = 1
		g, dial := newGate(t), newGate(t)
		var mu sync.Mutex
		from := map[string][]string{}
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			mu.Lock()
			from[r.URL.Path] = append(from[r.URL.Path], r.RemoteAddr)
			first := len(from[r.URL.Path]) == 1
			mu.Unlock()
			if first && r.URL.Path == "/rejected" {
				str := rw.(http3.HTTPStreamer).HTTPStream()
				str.CancelRead(quic.StreamErrorCode(http3.ErrCodeRequestRejected))
				str.CancelWrite(quic.StreamErrorCode(http3.ErrCodeRequestRejected))
				return
			}
			holding(g)(rw, r)
		})
		w.onDial(func(ctx context.Context) (*Conn, error) {
			if w.dials() > 0 {
				<-dial.ch
			}
			return w.dial(ctx)
		})
		rejected := w.background(w.request(t.Context(), http.MethodGet, "/rejected", nil))
		time.Sleep(time.Second)
		held := w.hold(1)
		time.Sleep(time.Second)
		behind := w.background(w.request(t.Context(), http.MethodGet, "/behind", nil))
		time.Sleep(time.Second)
		g.open()
		finish(t, append(held, behind))
		dial.open()
		finish(t, []<-chan reply{rejected})
		mu.Lock()
		defer mu.Unlock()
		sent, one := from["/rejected"], from["/hold"]
		if len(sent) != 2 || sent[0] != one[0] || sent[1] == one[0] {
			t.Errorf("the rejected request came from %v, want the connection %v and another", sent, one)
		}
		if got := from["/behind"]; !slices.Equal(got, one) {
			t.Errorf("the request behind it came from %v, want %v", got, one)
		}
	})
}

// TestPoolIdleTimeout: a connection closes once it had no request for the idle
// time, and never while one runs.
func TestPoolIdleTimeout(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		g := newGate(t)
		w.start(holding(g))
		w.mustGet("/")
		time.Sleep(idleTimeout - time.Second)
		held := w.hold(1)
		time.Sleep(3 * idleTimeout)
		if n := w.open(); n != 1 {
			t.Fatalf("%d connections open while a request runs, want 1", n)
		}
		g.open()
		finish(t, held)
		time.Sleep(idleTimeout - time.Second)
		if n := w.open(); n != 1 {
			t.Errorf("%d connections open before the idle time is over, want 1", n)
		}
		time.Sleep(time.Second)
		if n := w.open(); n != 0 {
			t.Errorf("%d connections open after the idle time, want 0", n)
		}
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
		w.mustGet("/")
	})
}

// TestPoolCloseIdleConnections: it closes what no request uses, and gives up a
// dial nobody waits for, also one that succeeds all the same.
func TestPoolCloseIdleConnections(t *testing.T) {
	t.Run("connections", func(t *testing.T) {
		bubble(t, func(t *testing.T, w *world) {
			w.quic.MaxIncomingStreams = 1
			g := newGate(t)
			w.start(holding(g))
			held := w.hold(1)
			time.Sleep(time.Second)
			w.mustGet("/")
			if n := w.open(); n != 2 {
				t.Fatalf("%d connections open, want 2", n)
			}
			w.pool.CloseIdleConnections()
			if n := w.open(); n != 1 {
				t.Errorf("%d connections open, want the one in use", n)
			}
			g.open()
			finish(t, held)
			if n := w.open(); n != 1 {
				t.Errorf("%d connections open after the request, want 1", n)
			}
			w.pool.CloseIdleConnections()
			if n := w.open(); n != 0 {
				t.Errorf("%d connections open, want 0", n)
			}
		})
	})
	for _, succeeds := range []bool{false, true} {
		t.Run("dial that succeeds: "+strconv.FormatBool(succeeds), func(t *testing.T) {
			bubble(t, func(t *testing.T, w *world) {
				w.start(ok)
				ended := make(chan struct{}, 1)
				w.onDial(func(ctx context.Context) (*Conn, error) {
					<-ctx.Done()
					ended <- struct{}{}
					if !succeeds {
						return nil, ctx.Err()
					}
					return w.dial(context.WithoutCancel(ctx))
				})
				ctx, cancel := context.WithCancel(t.Context())
				got := w.background(w.request(ctx, http.MethodGet, "/", nil))
				time.Sleep(time.Second)
				w.pool.CloseIdleConnections()
				time.Sleep(time.Second)
				if len(ended) != 0 {
					t.Fatal("a dial a request waits for was given up")
				}
				cancel()
				if r := <-got; !errors.Is(r.err, context.Canceled) {
					t.Errorf("error %v, want the end of the context", r.err)
				}
				w.pool.CloseIdleConnections()
				<-ended
				time.Sleep(time.Second)
				for _, c := range w.serverConns() {
					if !isDone(c.Context().Done()) {
						t.Error("the server's end of the connection is open")
					}
				}
				if w.open(); len(w.tracked) != 0 {
					t.Errorf("%d connections joined the pool, want none", len(w.tracked))
				}
			})
		})
	}
}

// TestPoolDialFails: a dial that fails fails the requests that wait for it,
// and no other.
func TestPoolDialFails(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		g := newGate(t)
		w.start(holding(g))
		failed := errors.New("unreachable")
		var dials atomic.Int32
		w.onDial(func(ctx context.Context) (*Conn, error) {
			if dials.Add(1) > 1 {
				time.Sleep(2 * time.Second)
				return w.dial(ctx)
			}
			time.Sleep(time.Second)
			return nil, failed
		})
		held := w.hold(assumedStreams)
		synctest.Wait()
		b := newBody(strings.NewReader("content"))
		other := w.background(w.request(t.Context(), http.MethodPost, "/", b))
		for i, ch := range held {
			if r := <-ch; !errors.Is(r.err, failed) {
				t.Fatalf("request %d ended with %v, want the dial's error", i, r.err)
			}
		}
		finish(t, []<-chan reply{other})
		if n := dials.Load(); n != 2 || b.closed.Load() != 1 {
			t.Errorf("%d dials, want 2; the body was closed %d times, want once", n, b.closed.Load())
		}
	})
}

// TestPoolWaiterLeaves: a request whose context ends while it waits for a
// connection ends at once, unsent, and leaves the connection to the next.
func TestPoolWaiterLeaves(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		type key struct{}
		w.onDial(func(ctx context.Context) (*Conn, error) {
			if ctx.Value(key{}) != "value" {
				t.Error("the dial does not see the values of the request's context")
			}
			time.Sleep(time.Second)
			return w.dial(ctx)
		})
		left := errors.New("left")
		ctx, cancel := context.WithCancelCause(context.WithValue(t.Context(), key{}, "value"))
		b := newBody(strings.NewReader("content"))
		got := w.background(w.request(ctx, http.MethodPost, "/", b))
		synctest.Wait()
		start := time.Now()
		cancel(left)
		if r := <-got; !errors.Is(r.err, left) || time.Since(start) != 0 {
			t.Errorf("ended with %v after %v, want the cause at once", r.err, time.Since(start))
		}
		if n := b.closed.Load(); n != 1 {
			t.Errorf("the body was closed %d times, want once", n)
		}
		if r := w.send(w.request(ctx, http.MethodGet, "/", nil)); !errors.Is(r.err, left) {
			t.Errorf("a request whose context has ended ends with %v, want the cause", r.err)
		}
		w.mustGet("/")
		if n := w.dials(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
		if got := strings.Join(w.requests(), ", "); got != "GET /" {
			t.Errorf("the server got %s", got)
		}
	})
}

// TestPoolGrantComesWithTheEnd: a request whose context ends in the moment it
// gets a connection gives its place back.
func TestPoolGrantComesWithTheEnd(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.start(ok)
		w.mustGet("/")
		p := w.pool
		p.mu.Lock()
		m := p.members[0]
		w1 := &waiter{got: make(chan grant, 1), dial: &dialing{planned: 1}}
		w1.got <- p.takeLocked(m)
		p.mu.Unlock()
		p.unplace(w1)
		p.mu.Lock()
		defer p.mu.Unlock()
		if m.placed != 0 || m.running != 0 || m.leaving {
			t.Errorf("the connection has %d places taken, %d requests running, leaving: %v", m.placed, m.running, m.leaving)
		}
	})
}

// TestPoolPlaceFreed: a request that waits for a new connection takes a place
// that becomes free on an old one first, in the order the requests came.
func TestPoolPlaceFreed(t *testing.T) {
	bubble(t, func(t *testing.T, w *world) {
		w.quic.MaxIncomingStreams = 1
		first, second := newGate(t), newGate(t)
		w.start(func(rw http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/first":
				<-first.ch
			case "/second":
				<-second.ch
			}
			ok(rw, r)
		})
		a := w.background(w.request(t.Context(), http.MethodGet, "/first", nil))
		time.Sleep(time.Second)
		w.onDial(func(ctx context.Context) (*Conn, error) {
			time.Sleep(time.Minute)
			return w.dial(ctx)
		})
		b := w.background(w.request(t.Context(), http.MethodGet, "/second", nil))
		time.Sleep(time.Second)
		c := w.background(w.request(t.Context(), http.MethodGet, "/third", nil))
		time.Sleep(time.Second)
		first.open()
		finish(t, []<-chan reply{a})
		time.Sleep(time.Second)
		if got := strings.Join(w.requests(), ", "); got != "GET /first, GET /second" {
			t.Errorf("the server got %s", got)
		}
		second.open()
		finish(t, []<-chan reply{b, c})
		if n := w.dials(); n != 1 {
			t.Errorf("the requests used %d connections, want 1", n)
		}
		time.Sleep(time.Minute)
	})
}
