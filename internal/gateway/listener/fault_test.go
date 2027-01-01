// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// brokenListener is a listener whose Accept panics.
type brokenListener struct{ net.Listener }

func (brokenListener) Accept() (net.Conn, error) {
	goroutinetest.Panic()
	return nil, net.ErrClosed
}

func (brokenListener) Close() error { return nil }

// watch runs the Set as the supervisor of the Node does, and returns what its
// Run panics with: nil once it returned at the end of the test.
func (h *harness) watch(t *testing.T) <-chan *goroutine.Fault {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan *goroutine.Fault, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		over <- goroutinetest.Caught(func() { _ = h.set.Run(ctx) })
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return over
}

// TestPanicOfASocketGoesToTheNode: a panic in a goroutine of the Set that
// belongs to a socket goes on in Run, once and with its own stack, so the
// supervisor drains the Node; the Set then closes as ever.
func TestPanicOfASocketGoesToTheNode(t *testing.T) {
	for _, tc := range []struct {
		name string
		acc  net.Listener
		fail func(s *Set, ep *endpoint)
	}{
		{"accept loop", brokenListener{}, func(s *Set, ep *endpoint) { s.running.Go(ep.socks[0].acceptLoop) }},
		{"end of a linger", &errListener{closed: make(chan struct{})}, func(s *Set, ep *endpoint) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.lingerLocked(ep)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var clk *goroutinetest.Clock
			h := newHarness(t, func(o *Options) {
				clk = goroutinetest.NewClock(o.Clock)
				o.Clock = clk
			})
			ep := &endpoint{s: h.set, key: snapshot.ListenerKey{Name: "web"}, stopped: make(chan struct{}), unlinger: make(chan struct{})}
			ep.socks = []*socket{{ep: ep, host: "127.0.0.1", acc: tc.acc}}
			ep.metrics.Store(metricsOf(httpListener("web", 0)))
			over := h.watch(t)
			clk.BreakWait()
			tc.fail(h.set, ep)
			goroutinetest.Check(t, recv(t, "the fault of the Set", over))
			if f := goroutinetest.Caught(func() { _ = h.set.Close() }); f != nil {
				t.Errorf("Close raises the fault once more: %v", f)
			}
			if n := len(h.set.endpointsLocked()); n != 0 {
				t.Errorf("%d endpoints are left after Close", n)
			}
		})
	}
}

// brokenHistogram panics at its first record.
type brokenHistogram struct {
	emit.Histogram
	once atomic.Bool
}

func (h *brokenHistogram) Record(s emit.Stripe, v uint64) {
	if h.once.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
	h.Histogram.Record(s, v)
}

// brokenGauge panics at its first change.
type brokenGauge struct {
	emit.Gauge
	once atomic.Bool
}

func (g *brokenGauge) Add(s emit.Stripe, n int64) {
	if g.once.CompareAndSwap(false, true) {
		goroutinetest.Panic()
	}
	g.Gauge.Add(s, n)
}

// breakHandshakes has the record of the first TLS handshake panic.
func breakHandshakes(m *fakeMetrics) {
	m.m.TLSHandshake = &brokenHistogram{Histogram: m.handshake}
}

// TestPanicOfAConnectionEndsThatOne: a panic in the work on one connection, over
// TCP or QUIC, closes it, gives its slots back and is logged once with its own
// stack and without its value, which may hold a part of what the client sent; the
// listener serves the next connection, and the Node does not hear of it.
func TestPanicOfAConnectionEndsThatOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  string
		// fail breaks a metric that the work on the first connection records.
		fail func(m *fakeMetrics)
		// first opens the connection whose work panics and waits for its end;
		// next has the listener serve another one.
		first, next func(t *testing.T, h *harness, p *testPKI)
	}{
		{
			"setup of a TCP connection", "listener connection setup panicked",
			func(m *fakeMetrics) {
				m.m.OpenConns[emit.ProtoHTTP1] = &brokenGauge{Gauge: m.open[emit.ProtoHTTP1]}
			},
			func(t *testing.T, h *harness, _ *testPKI) {
				if !dialRaw(t, h.addr(t, "api"), nil).closedByPeer(t) {
					t.Error("the connection is still open")
				}
			},
			func(t *testing.T, h *harness, p *testPKI) {
				dialTLS(t, h.addr(t, "api"), p.tcpTLS()).mustRoundTrip(t)
			},
		},
		{
			"TLS handshake observer", "listener handshake observer panicked", breakHandshakes,
			func(t *testing.T, h *harness, p *testPKI) {
				if c := dialTLS(t, h.addr(t, "api"), p.tcpTLS()); !c.closedByPeer(t) {
					t.Error("the connection is still open")
				}
			},
			func(t *testing.T, h *harness, p *testPKI) {
				dialTLS(t, h.addr(t, "api"), p.tcpTLS()).mustRoundTrip(t)
			},
		},
		{
			"QUIC connection", "HTTP/3 connection panicked", breakHandshakes,
			func(t *testing.T, h *harness, p *testPKI) {
				c, err := tryDialQUIC(t, h.addr(t, "api"), p.quicTLS())
				if err != nil {
					t.Fatal(err)
				}
				if !c.closed(t) {
					t.Error("the client closed the connection, not the Node")
				}
			},
			func(t *testing.T, h *harness, p *testPKI) {
				if status, _ := dialQUIC(t, h.addr(t, "api"), p.quicTLS()).get(t); status != http.StatusOK {
					t.Errorf("the next connection got %d", status)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPKI(t)
			logger, log := goroutinetest.NewLog()
			h := newHarness(t, func(o *Options) { o.Logger = logger })
			m := newFakeMetrics()
			tc.fail(m)
			l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
			l.Metrics = m.m
			h.activate(t, snap(l), p.secrets)
			over := h.watch(t)

			tc.first(t, h, p)
			waitFor(t, "the slots of the connection", func() bool { return h.conns.Open() == 0 })
			waitFor(t, "its end in the metrics", func() bool {
				return m.openConns(emit.ProtoHTTP1)+m.openConns(emit.ProtoHTTP2)+m.openConns(emit.ProtoHTTP3) == 0
			})
			waitFor(t, "the log record", func() bool { return len(log.Records(tc.msg)) != 0 })
			tc.next(t, h, p)

			log.Fault(t, tc.msg, "listener=api")
			select {
			case f := <-over:
				t.Errorf("the Node hears of %v", f)
			default:
			}
		})
	}
}
