// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener/h3"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// The HTTP/3 side of a listener: what it serves, its share of the connection
// slots and metrics, and its life across Hot Reloads and the Drain. The
// bounds quic-go enforces are tested in the h3 package.

// TestHTTP3Serves serves HTTP/3 on the UDP port of an https listener, through
// the handler and with the connection record of the TCP connections, and
// counts the connection under http3 with its 40 slots until it ends.
func TestHTTP3Serves(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t, func(o *Options) { o.ConnStripe = func() emit.Stripe { return 5 } })
	m := newFakeMetrics()
	l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
	l.Metrics = m.m
	h.activate(t, snap(l), p.secrets)
	addr := h.addr(t, "api")

	c := dialQUIC(t, addr, p.quicTLS())
	if _, body := c.get(t); body != fmt.Sprintf("HTTP/3.0 api false 0 %s 5 set", c.local) {
		t.Errorf("the handler saw %q", body)
	}
	if n := h.conns.Open(); n != admission.QUICSlots {
		t.Errorf("the connection holds %d slots, want %d", n, admission.QUICSlots)
	}
	if n := m.openConns(emit.ProtoHTTP3); n != 1 {
		t.Errorf("open http3 connections = %d, want 1", n)
	}
	_ = c.qc.CloseWithError(0, "")
	waitFor(t, "the connection to leave its slots and the open connections", func() bool {
		return h.conns.Open() == 0 && m.openConns(emit.ProtoHTTP3) == 0
	})
	if n := m.count(emit.ProtoHTTP3, emit.ConnAccepted); n != 1 {
		t.Errorf("accepted http3 connections = %d, want 1", n)
	}
	if n := m.handshake.n.Load(); n != 1 {
		t.Errorf("%d handshakes measured, want 1", n)
	}

	tcp, _ := client(t, p.tcpTLS(), false, true, false)
	if _, body := get(t, tcp, "https://"+addr+"/"); field(body, 0) != "HTTP/2.0" {
		t.Errorf("over TCP the handler saw %q, want HTTP/2.0", body)
	}
}

// TestHTTP3OnEveryHost binds a UDP socket beside each TCP socket.
func TestHTTP3OnEveryHost(t *testing.T) {
	hosts := LoopbackHosts(t.Context())
	p := newTestPKI(t)
	h := newHarness(t, func(o *Options) { o.Hosts = hosts })
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1", "::1"))), p.secrets)
	addrs := h.set.Addrs("api")
	if len(addrs) != len(hosts) {
		t.Fatalf("addresses = %v, want one per host of %v", addrs, hosts)
	}
	for _, a := range addrs {
		if _, body := dialQUIC(t, a.String(), p.quicTLS()).get(t); field(body, 0) != "HTTP/3.0" {
			t.Errorf("%s: %q", a, body)
		}
	}
}

// TestHTTP3Handshake reads the listener's TLS state as a TCP handshake does:
// the certificate by SNI, and the request for a client certificate.
func TestHTTP3Handshake(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	l := h3Listener("api", 0, p.cert(t, "a-cert", "a.example"), p.cert(t, "b-cert", "b.example"))
	l.TLS.RequestClientCert = true
	h.activate(t, snap(l), p.secrets)
	for _, tt := range []struct{ sni, want string }{{"a.example", "a-cert"}, {"b.example", "b-cert"}} {
		cfg := p.quicTLS(p.client(t))
		cfg.ServerName = tt.sni
		c := dialQUIC(t, h.addr(t, "api"), cfg)
		if cn := c.qc.ConnectionState().TLS.PeerCertificates[0].Subject.CommonName; cn != tt.want {
			t.Errorf("SNI %s: served %s, want %s", tt.sni, cn, tt.want)
		}
		if _, body := c.get(t); field(body, 2) != "true" || field(body, 3) != "1" {
			t.Errorf("%q, want a requested client certificate", body)
		}
	}
}

// TestHTTP3Slots takes 40 of the Node's connection slots per QUIC connection:
// one that finds fewer free is refused at once, which counts under http3, and
// TCP connections share the same slots.
func TestHTTP3Slots(t *testing.T) {
	p := newTestPKI(t)
	conns := admission.NewConnLimiter(2*admission.QUICSlots + 1)
	h := newHarness(t, func(o *Options) { o.Conns = conns })
	m := newFakeMetrics()
	l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
	l.Metrics = m.m
	h.activate(t, snap(l), p.secrets)
	addr := h.addr(t, "api")

	first := dialQUIC(t, addr, p.quicTLS())
	tcp := dialTLS(t, addr, p.tcpTLS())
	tcp.mustRoundTrip(t)
	second := dialQUIC(t, addr, p.quicTLS())
	if n := conns.Open(); n != 2*admission.QUICSlots+1 {
		t.Fatalf("2 QUIC connections and 1 TCP connection hold %d slots", n)
	}
	for i := range int64(2) {
		if _, err := tryDialQUIC(t, addr, p.quicTLS()); !refusedQUIC(err) {
			t.Errorf("a QUIC connection past the ceiling: %v, want CONNECTION_REFUSED", err)
		}
		if n := m.count(emit.ProtoHTTP3, emit.ConnRefused); n != i+1 {
			t.Errorf("refused http3 connections = %d, want %d", n, i+1)
		}
	}
	for i, c := range []*quicClient{first, second} {
		if status, _ := c.get(t); status != http.StatusOK {
			t.Errorf("open connection %d got %d", i+1, status)
		}
	}

	_ = first.qc.CloseWithError(0, "")
	waitFor(t, "the closed connection's slots", func() bool { return conns.Open() == admission.QUICSlots+1 })
	// On a busy machine the second packet of a refused client can come this late. It then
	// has the slots until its handshake times out, and the next client is refused.
	refused := int64(2)
	waitFor(t, "a connection in the slots of the closed one", func() bool {
		c, err := tryDialQUIC(t, addr, p.quicTLS())
		if refusedQUIC(err) {
			refused++
			time.Sleep(100 * time.Millisecond)
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		status, _ := c.get(t)
		return status == http.StatusOK
	})
	_ = second.qc.CloseWithError(0, "")
	waitFor(t, "the closed connection's slots", func() bool { return conns.Open() == admission.QUICSlots+1 })
	if n := m.count(emit.ProtoHTTP3, emit.ConnRefused); n != refused {
		t.Errorf("refused http3 connections = %d, want %d", n, refused)
	}
}

// TestHTTP3UnreadLimit closes a connection whose unread request data takes
// too much memory with H3_EXCESSIVE_LOAD: its slots come back, the error log
// says so, and the connection beside it goes on.
func TestHTTP3UnreadLimit(t *testing.T) {
	p := newTestPKI(t)
	logs := &captureHandler{}
	h := newHarness(t, func(o *Options) { o.ErrorLog = logs })
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
	addr := h.addr(t, "api")
	other := dialQUIC(t, addr, p.quicTLS())

	sent := newSentTrace()
	tr, to := quicTransport(t, addr, nil)
	qc, err := tr.Dial(t.Context(), to, p.quicTLS(), &quic.Config{Tracer: sent.trace})
	if err != nil {
		t.Fatal(err)
	}
	c := (&http3.Transport{}).NewClientConn(qc)
	streams := make([]*http3.RequestStream, 4)
	for i := range streams {
		req, err := http.NewRequestWithContext(t.Context(), "REPORT", "https://"+addr+"/block", nil)
		if err != nil {
			t.Fatal(err)
		}
		if streams[i], err = c.OpenRequestStream(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := streams[i].SendRequestHeader(req); err != nil {
			t.Fatal(err)
		}
		recv(t, "the request", h.handler.entered)
	}
	if n := h.conns.Open(); n != 2*admission.QUICSlots {
		t.Fatalf("2 QUIC connections hold %d slots", n)
	}
	// Half a window of small packets takes more than the limit.
	const size = 200
	for n := range h3.MaxConnWindow / 2 / size {
		if sent.write(t.Context(), streams[n%len(streams)], make([]byte, size)) != nil {
			break
		}
	}
	recv(t, "the connection to close", qc.Context().Done())
	var ae *quic.ApplicationError
	if err := context.Cause(qc.Context()); !errors.As(err, &ae) || !ae.Remote || ae.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeExcessiveLoad) {
		t.Errorf("the connection ended with %v, want H3_EXCESSIVE_LOAD", err)
	}
	waitFor(t, "the closed connection's slots", func() bool { return h.conns.Open() == admission.QUICSlots })
	if status, _ := other.get(t); status != http.StatusOK {
		t.Errorf("the other connection got %d", status)
	}
	if !logs.has(slog.LevelWarn, "too much unread request data") {
		t.Error("the error log does not say why the connection closed")
	}
}

// TestHTTP3KeptRequest checks that nothing holds a QUIC connection that ended
// while something still has a request of it, as a dial to an Upstream has it
// that goes on without the request. The record in the request's context still
// tells the client's address.
func TestHTTP3KeptRequest(t *testing.T) {
	p := newTestPKI(t)
	kept := make(chan *http.Request, 1)
	conns := make(chan weak.Pointer[h3.Conn], 1)
	h := newHarness(t, func(o *Options) {
		o.Handler = http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			kept <- r
			conns <- weak.Make(ConnFrom(r.Context()).Conn.(*quicConn).conn.Load())
		})
	})
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
	c := dialQUIC(t, h.addr(t, "api"), p.quicTLS())
	r, conn := <-kept, <-conns
	runtime.GC()
	if conn.Value() == nil {
		t.Fatal("nothing holds the open connection")
	}
	_ = c.qc.CloseWithError(0, "")
	waitFor(t, "the ended connection to leave the memory", func() bool {
		runtime.GC()
		return conn.Value() == nil
	})
	if got := ConnFrom(r.Context()).RemoteAddr().String(); got != c.local.String() {
		t.Errorf("the client of the connection is %s, want %s", got, c.local)
	}
}

// TestHTTP3HandshakeFailure counts a handshake the client breaks off as a
// tls_failure under http3 and returns its slots.
func TestHTTP3HandshakeFailure(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	m := newFakeMetrics()
	l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
	l.Metrics = m.m
	h.activate(t, snap(l), p.secrets)

	distrusting := newTestPKI(t)
	if _, err := tryDialQUIC(t, h.addr(t, "api"), distrusting.quicTLS()); err == nil {
		t.Fatal("a client that does not trust the certificate connected")
	}
	waitFor(t, "the failed handshake to count", func() bool {
		return m.count(emit.ProtoHTTP3, emit.ConnTLSFailure) == 1 && h.conns.Open() == 0 && m.openConns(emit.ProtoHTTP3) == 0
	})
	if n := m.count(emit.ProtoHTTP3, emit.ConnAccepted) + m.handshake.n.Load(); n != 0 {
		t.Error("the failed handshake counts as accepted or measured")
	}
	if n := h.set.handshakes.Load(); n != 0 {
		t.Errorf("%d handshakes under way after the only one failed", n)
	}
}

// TestHTTP3AddressProof has 64 clients begin a handshake and never finish it:
// from then on a new client first proves its address, with a Retry packet,
// and still connects. Close ends the unfinished handshakes at once, which
// counts nothing.
func TestHTTP3AddressProof(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	m := newFakeMetrics()
	l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
	l.Metrics = m.m
	h.activate(t, snap(l), p.secrets)
	addr := h.addr(t, "api")

	// retried connects and reports whether the first answer was a Retry.
	retried := func() bool {
		answer := make(chan byte, 1)
		c, err := dialThrough(t, addr, p.quicTLS(), func(pc net.PacketConn) net.PacketConn {
			return &firstAnswer{PacketConn: pc, b: answer}
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if status, _ := c.get(t); status != http.StatusOK {
			t.Errorf("status %d", status)
		}
		_ = c.qc.CloseWithError(0, "")
		return recv(t, "the first answer", answer)&0xf0 == 0xf0 // RFC 9000 section 17.2.5
	}
	if retried() {
		t.Error("the only client had to prove its address")
	}
	for i := range int64(retryHandshakes) {
		if i == retryHandshakes-1 && retried() {
			t.Errorf("a client had to prove its address with %d handshakes under way", i)
		}
		tr, to := quicTransport(t, addr, func(pc net.PacketConn) net.PacketConn { return &quietConn{PacketConn: pc} })
		go func() { _, _ = tr.Dial(t.Context(), to, p.quicTLS(), &quic.Config{}) }()
		waitFor(t, "the handshake to begin", func() bool { return h.set.handshakes.Load() == i+1 })
	}
	if n := h.conns.Open(); n < retryHandshakes*admission.QUICSlots {
		t.Errorf("%d unfinished handshakes hold %d slots", retryHandshakes, n)
	}
	if !retried() {
		t.Errorf("a client did not have to prove its address with %d handshakes under way", retryHandshakes)
	}

	if err := h.set.Close(); err != nil {
		t.Fatal(err)
	}
	if n := h.conns.Open(); n != 0 {
		t.Errorf("%d slots held after Close", n)
	}
	if n := m.count(emit.ProtoHTTP3, emit.ConnTLSFailure); n != 0 {
		t.Errorf("Close counted %d tls failures", n)
	}
}

// TestHTTP3PeerFollowsMigration gives the handler the address a client moved
// to, once the client proved that it receives packets there.
func TestHTTP3PeerFollowsMigration(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
	addr := h.addr(t, "api")
	c := dialQUIC(t, addr, p.quicTLS())
	tr, _ := quicTransport(t, addr, nil)
	path, err := c.qc.AddPath(tr)
	if err != nil {
		t.Fatal(err)
	}
	if err := path.Probe(t.Context()); err != nil {
		t.Fatalf("probe the new path: %v", err)
	}
	if err := path.Switch(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "requests to come from the new address", func() bool {
		_, body := c.get(t)
		return field(body, 4) == tr.Conn.LocalAddr().String()
	})
}

// TestHTTP3KeptAcrossReload keeps the UDP sockets and connections of a
// listener that still sets http3, whatever else a Hot Reload changes on it,
// its Alt-Svc value included; new connections count on the new handles.
func TestHTTP3KeptAcrossReload(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
	l.AltSvc = []string{`h3=":8443"; ma=3600`}
	h.activate(t, snap(l), p.secrets)
	addr, q := h.addr(t, "api"), h.quicOf(t)
	c := dialQUIC(t, addr, p.quicTLS())

	next := *l
	next.AltSvc = []string{`h3=":443"; ma=3600`}
	next.Hostnames = []string{"api.shop.example"}
	next.TLS = &snapshot.ListenerTLS{MinVersion: tls.VersionTLS13, Certificates: []snapshot.Certificate{p.cert(t, "renewed", "127.0.0.1")}}
	m := newFakeMetrics()
	next.Metrics = m.m
	h.activate(t, snap(&next), p.secrets)
	if h.quicOf(t) != q || h.quics() != 1 {
		t.Fatal("the reload replaced the UDP sockets")
	}
	if status, _ := c.get(t); status != http.StatusOK || !c.open() {
		t.Errorf("the open connection: status %d, open %t", status, c.open())
	}
	after := dialQUIC(t, addr, p.quicTLS())
	if cn := after.qc.ConnectionState().TLS.PeerCertificates[0].Subject.CommonName; cn != "renewed" {
		t.Errorf("a new connection got certificate %q, want the new one", cn)
	}
	if n := m.count(emit.ProtoHTTP3, emit.ConnAccepted); n != 1 {
		t.Errorf("accepted http3 connections on the new handles = %d, want 1", n)
	}
}

// TestHTTP3TurnedOn adds HTTP/3 to a listener that keeps its TCP socket and
// connections.
func TestHTTP3TurnedOn(t *testing.T) {
	for _, steer := range []bool{true, false} {
		t.Run(fmt.Sprintf("steer=%t", steer), func(t *testing.T) {
			p := newTestPKI(t)
			h := newHarness(t, func(o *Options) { o.Steer = steer })
			l := h3Listener("api", portOf(t, freePort(t)), p.cert(t, "api", "127.0.0.1"))
			h.activate(t, snap(withoutHTTP3(l)), p.secrets)
			addr, ep := h.addr(t, "api"), h.endpoint(t, "api")
			tcp := dialTLS(t, addr, p.tcpTLS())
			tcp.mustRoundTrip(t)

			h.activate(t, snap(l), p.secrets)
			if _, body := dialQUIC(t, addr, p.quicTLS()).get(t); field(body, 0) != "HTTP/3.0" {
				t.Errorf("over UDP: %q", body)
			}
			if h.endpoint(t, "api") != ep {
				t.Error("the reload replaced the TCP socket")
			}
			if r := tcp.mustRoundTrip(t); r.close {
				t.Error("the reload closes the open TCP connection")
			}
		})
	}
}

// TestHTTP3TurnedOff ends HTTP/3 on a listener that turns http3 off, or goes
// away: new connections are refused at once, so clients go to TCP, a request
// in flight finishes, each connection then closes with H3_NO_ERROR, and the
// UDP socket closes after the last. Turning http3 off leaves TCP alone.
func TestHTTP3TurnedOff(t *testing.T) {
	for _, tt := range []struct {
		name string
		next func(l *snapshot.Listener) *snapshot.Snapshot
		kept bool
	}{
		{"http3 false", func(l *snapshot.Listener) *snapshot.Snapshot { return snap(withoutHTTP3(l)) }, true},
		{"no listener", func(*snapshot.Listener) *snapshot.Snapshot { return snap(httpListener("web", 0)) }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newTestPKI(t)
			h := newHarness(t, func(o *Options) { o.Steer = true })
			l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
			h.activate(t, snap(l), p.secrets)
			addr := h.addr(t, "api")
			tcp := dialTLS(t, addr, p.tcpTLS())
			tcp.mustRoundTrip(t)
			busy := dialQUIC(t, addr, p.quicTLS())
			reply := busy.start(t)
			recv(t, "the request", h.handler.entered)

			h.activate(t, tt.next(l), p.secrets)
			if _, err := tryDialQUIC(t, addr, p.quicTLS()); !refusedQUIC(err) {
				t.Errorf("a new connection: %v, want CONNECTION_REFUSED", err)
			}
			if err := h.set.WaitLingers(t.Context()); err != nil {
				t.Errorf("WaitLingers = %v: no other socket took the port", err)
			}
			h.clk.Advance(Linger)
			if !busy.open() || h.quics() != 1 {
				t.Fatal("the connection ended before its request")
			}
			h.handler.unblock()
			if r := recv(t, "the response", reply); r.err != nil || r.status != http.StatusOK {
				t.Errorf("the request in flight: %d, %v", r.status, r.err)
			}
			h.settle(t, "the connection and then the UDP socket to close", func() bool { return h.quics() == 0 })
			if busy.open() {
				recv(t, "the connection to close", busy.qc.Context().Done())
			}
			if !udpFree(t, addr) {
				t.Error("the UDP port is still bound")
			}
			if !tt.kept {
				return
			}
			if r := tcp.mustRoundTrip(t); r.close {
				t.Error("turning http3 off closes the open TCP connection")
			}
			h.activate(t, snap(l), p.secrets)
			dialQUIC(t, addr, p.quicTLS())
		})
	}
}

// TestHTTP3BindFailure rejects a Revision whose UDP port another socket holds
// with RZ-CFG-039, for a new listener and for one that turns http3 on, and
// changes nothing.
func TestHTTP3BindFailure(t *testing.T) {
	for _, steer := range []bool{true, false} {
		t.Run(fmt.Sprintf("steer=%t", steer), func(t *testing.T) {
			p := newTestPKI(t)
			h := newHarness(t, func(o *Options) { o.Steer = steer })
			l := h3Listener("api", portOf(t, freePort(t)), p.cert(t, "api", "127.0.0.1"))
			h.activate(t, snap(withoutHTTP3(l)), p.secrets)
			addr := h.addr(t, "api")
			watches := p.secrets.watches.Load()

			var lc net.ListenConfig
			taken, err := lc.ListenPacket(t.Context(), "udp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = taken.Close() }()
			turnedOn := *l
			turnedOn.TLS = &snapshot.ListenerTLS{MinVersion: tls.VersionTLS12, Certificates: l.TLS.Certificates}

			other := freeForTCPOnly(t)
			added := h3Listener("new", portOf(t, other), p.cert(t, "new", "127.0.0.1"))

			for name, next := range map[string]*snapshot.Snapshot{
				"turned on": snap(&turnedOn),
				"added":     snap(withoutHTTP3(l), added),
			} {
				_, err := h.set.Prepare(t.Context(), next, p.secrets)
				if code, _ := errcode.CodeOf(err); code != codeBind || !strings.Contains(fmt.Sprint(err), "HTTP/3") {
					t.Errorf("%s: Prepare = %v, want %s naming HTTP/3", name, err, codeBind)
				}
				if n := p.secrets.watches.Load(); n != watches {
					t.Errorf("%s: %d secret watches, want %d: a TLS state is left", name, n, watches)
				}
			}
			if !tcpFree(t, other) {
				t.Error("the refused listener's TCP port is still bound")
			}
			tcp := dialTLS(t, addr, p.tcpTLS())
			if r := tcp.mustRoundTrip(t); r.status != http.StatusOK {
				t.Errorf("the running listener answers %d", r.status)
			}
		})
	}
}

// freeForTCPOnly returns an address whose UDP port another socket holds.
func freeForTCPOnly(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	for range freePortAttempts {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(proc.FreePort(t)))
		pc, err := lc.ListenPacket(t.Context(), "udp", addr)
		if err == nil {
			t.Cleanup(func() { _ = pc.Close() })
			return addr
		}
	}
	t.Fatal("no port is free for both TCP and UDP")
	return ""
}

// tcpFree reports whether a TCP socket binds addr.
func tcpFree(t *testing.T, addr string) bool {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", addr)
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// TestHTTP3Abort releases the UDP sockets a Plan bound, and one a stopping
// Set finds pending.
func TestHTTP3Abort(t *testing.T) {
	for name, end := range map[string]func(*harness, *Plan){
		"Abort":         func(_ *harness, p *Plan) { p.Abort() },
		"StopAccepting": func(h *harness, _ *Plan) { h.set.StopAccepting() },
	} {
		t.Run(name, func(t *testing.T) {
			p := newTestPKI(t)
			h := newHarness(t, func(o *Options) { o.Steer = true })
			l := h3Listener("api", portOf(t, freePort(t)), p.cert(t, "api", "127.0.0.1"))
			h.activate(t, snap(withoutHTTP3(l)), p.secrets)
			plan, err := h.set.Prepare(t.Context(), snap(l, h3Listener("new", 0, p.cert(t, "new", "127.0.0.1"))), p.secrets)
			if err != nil {
				t.Fatal(err)
			}
			addrs := []string{h.addr(t, "api"), plan.added[0].addr().String()}
			for _, addr := range addrs {
				if udpFree(t, addr) {
					t.Errorf("Prepare left UDP %s unbound", addr)
				}
			}
			end(h, plan)
			for _, addr := range addrs {
				if !udpFree(t, addr) {
					t.Errorf("UDP %s is still bound", addr)
				}
			}
			h.set.mu.Lock()
			defer h.set.mu.Unlock()
			if n := len(h.set.udpGroups); n != 0 {
				t.Errorf("%d UDP groups are left", n)
			}
		})
	}
}

// TestHTTP3ClientCertModeChange starts new HTTP/3 shards on the same UDP
// socket when the client-certificate request changes: a connection made
// before ends, and new ones are asked for their certificate.
func TestHTTP3ClientCertModeChange(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	l := h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))
	h.activate(t, snap(l), p.secrets)
	addr, q := h.addr(t, "api"), h.quicOf(t)
	cfg := p.quicTLS(p.client(t))
	before := dialQUIC(t, addr, cfg)
	if _, body := before.get(t); field(body, 2) != "false" {
		t.Fatalf("before the change: %q", body)
	}

	// A client between its two handshake flights, which nobody asked for a
	// certificate.
	var half *heldConn
	late, err := dialThrough(t, addr, cfg, func(pc net.PacketConn) net.PacketConn {
		half = &heldConn{PacketConn: pc}
		return half
	})
	if err != nil {
		t.Fatalf("the client's side of the handshake: %v", err)
	}

	next := *l
	next.TLS = &snapshot.ListenerTLS{MinVersion: tls.VersionTLS13, Certificates: l.TLS.Certificates, RequestClientCert: true}
	h.activate(t, snap(&next), p.secrets)
	if h.quicOf(t) != q {
		t.Error("the change replaced the UDP socket")
	}
	recv(t, "GOAWAY to end the connection made before", before.qc.Context().Done())
	half.release()
	// Its shard is gone and closes it, or is still leaving and sends GOAWAY.
	late.closed(t)
	if _, body := dialQUIC(t, addr, cfg).get(t); field(body, 2) != "true" || field(body, 3) != "1" {
		t.Errorf("after the change: %q, want a requested client certificate", body)
	}
}

// TestHTTP3Drain walks an HTTP/3 listener through a Drain: after StopAccepting
// a new connection is refused and the open ones go on; the shutdown of shard i
// sends GOAWAY to connection i alone, in the turn order of the Set; the UDP
// socket closes after the last shard.
func TestHTTP3Drain(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
	addr := h.addr(t, "api")
	conns := make([]*quicClient, Shards)
	for i := range conns {
		conns[i] = dialQUIC(t, addr, p.quicTLS())
	}
	h.set.StopAccepting()
	if h.set.Bound() {
		t.Error("the Set reports a bound listener after StopAccepting")
	}
	if _, err := tryDialQUIC(t, addr, p.quicTLS()); !refusedQUIC(err) {
		t.Errorf("a new connection: %v, want CONNECTION_REFUSED", err)
	}
	for i := range conns {
		for j, c := range conns[i:] {
			if status, _ := c.get(t); status != http.StatusOK || !c.open() {
				t.Fatalf("after %d shards: connection %d got %d", i, i+j, status)
			}
		}
		h.set.ShutdownShard(i)
		// The Set's clock stands still, so the server closes nothing: the
		// client leaves because of the GOAWAY.
		recv(t, fmt.Sprintf("GOAWAY to end connection %d", i), conns[i].qc.Context().Done())
	}
	waitFor(t, "the UDP socket to close", func() bool { return h.quics() == 0 })
	if !udpFree(t, addr) {
		t.Error("the UDP port is still bound")
	}
}

// TestHTTP3Shutdown lets a request in flight finish, and closes what is left
// at its deadline, then the UDP socket.
func TestHTTP3Shutdown(t *testing.T) {
	t.Run("in time", func(t *testing.T) {
		p := newTestPKI(t)
		h := newHarness(t)
		h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
		c := dialQUIC(t, h.addr(t, "api"), p.quicTLS())
		reply := c.start(t)
		recv(t, "the request", h.handler.entered)
		shut := make(chan error, 1)
		go func() { shut <- h.set.Shutdown(context.WithoutCancel(t.Context())) }()
		waitFor(t, "the Set to stop", func() bool { return h.set.Addr("api") != nil && !h.set.Bound() })
		h.handler.unblock()
		if r := recv(t, "the response", reply); r.err != nil || r.status != http.StatusOK {
			t.Errorf("the request in flight: %d, %v", r.status, r.err)
		}
		h.settle(t, "Shutdown to return", func() bool { return h.quics() == 0 })
		if err := recv(t, "Shutdown", shut); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		p := newTestPKI(t)
		h := newHarness(t)
		h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
		addr := h.addr(t, "api")
		c := dialQUIC(t, addr, p.quicTLS())
		reply := c.start(t)
		recv(t, "the request", h.handler.entered)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := h.set.Shutdown(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("Shutdown = %v, want its context's error", err)
		}
		c.closedByServer(t)
		if r := recv(t, "the request to end", reply); r.err == nil {
			t.Error("the request survived the deadline")
		}
		if h.quics() != 0 || !udpFree(t, addr) {
			t.Error("the UDP socket is still open")
		}
	})
}

// TestHTTP3Close closes connections and sockets at once and does not wait for
// a handler that runs on.
func TestHTTP3Close(t *testing.T) {
	p := newTestPKI(t)
	h := newHarness(t)
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
	addr := h.addr(t, "api")
	c := dialQUIC(t, addr, p.quicTLS())
	c.start(t)
	recv(t, "the request", h.handler.entered)
	if err := h.set.Close(); err != nil {
		t.Fatal(err)
	}
	c.closedByServer(t)
	if !udpFree(t, addr) {
		t.Error("the UDP port is still bound")
	}
	if n := h.conns.Open(); n != 0 {
		t.Errorf("%d slots held after Close", n)
	}
}

// TestHTTP3SocketFailure reads a UDP socket again after it failed, with the
// wait of an accept retry, 5 ms and then doubling.
func TestHTTP3SocketFailure(t *testing.T) {
	p := newTestPKI(t)
	log := &captureHandler{}
	h := newHarness(t, func(o *Options) { o.ErrorLog = log })
	h.activate(t, snap(h3Listener("api", 0, p.cert(t, "api", "127.0.0.1"))), p.secrets)
	addr := h.addr(t, "api")
	dialQUIC(t, addr, p.quicTLS())

	u := h.quicOf(t).socks[0]
	_ = u.conn.Close()
	waitFor(t, "the lost connection to leave its slots", func() bool { return h.conns.Open() == 0 })
	now, cancel := context.WithCancel(t.Context())
	cancel()
	for i, wait := range []time.Duration{acceptRetryMin, 2 * acceptRetryMin} {
		at := h.clk.Now().Add(wait)
		if err := h.clk.BlockUntilDue(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		if n := log.count("HTTP/3 accept error, retrying"); n != i+1 {
			t.Errorf("%d failures logged, want %d", n, i+1)
		}
		if i == 1 { // the socket works again
			var lc net.ListenConfig
			pc, err := lc.ListenPacket(t.Context(), "udp", addr)
			if err != nil {
				t.Fatal(err)
			}
			u.mu.Lock()
			u.conn = pc.(*net.UDPConn)
			u.mu.Unlock()
		}
		h.clk.Advance(wait - 1)
		if h.clk.BlockUntilDue(now, at) != nil {
			t.Errorf("wait %d ended before %v", i+1, wait)
		}
		h.clk.Advance(1)
	}
	dialQUIC(t, addr, p.quicTLS())
}
