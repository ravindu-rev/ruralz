// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/quic-go/quic-go/quicvarint"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// h3Listener returns an https listener on port that sets http3.
func h3Listener(name string, port int, certs ...snapshot.Certificate) *snapshot.Listener {
	l := httpsListener(name, false, certs...)
	l.Port, l.HTTP3 = port, true
	return l
}

// withoutHTTP3 returns l with http3 turned off.
func withoutHTTP3(l *snapshot.Listener) *snapshot.Listener {
	next := *l
	next.HTTP3 = false
	return &next
}

// quicTLS returns the TLS configuration of an HTTP/3 client.
func (p *testPKI) quicTLS(certs ...tls.Certificate) *tls.Config {
	return &tls.Config{RootCAs: p.roots(), Certificates: certs, MinVersion: tls.VersionTLS13, NextProtos: []string{http3.NextProtoH3}}
}

// tcpTLS returns the TLS configuration of a TCP client.
func (p *testPKI) tcpTLS() *tls.Config {
	return &tls.Config{RootCAs: p.roots(), MinVersion: tls.VersionTLS13}
}

// quicOf returns the HTTP/3 side of the listener api, or nil.
func (h *harness) quicOf(t *testing.T) *quicEndpoint {
	t.Helper()
	ep := h.endpoint(t, "api")
	h.set.mu.Lock()
	defer h.set.mu.Unlock()
	return ep.quic
}

// quics returns the number of HTTP/3 sides whose sockets are open.
func (h *harness) quics() int {
	h.set.mu.Lock()
	defer h.set.mu.Unlock()
	return len(h.set.quics)
}

// settle advances the fake clock until cond holds: the end of a connection
// that got GOAWAY waits on the Set's clock.
func (h *harness) settle(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitFor(t, what, func() bool {
		if cond() {
			return true
		}
		h.clk.Advance(100 * time.Millisecond)
		return false
	})
}

// quicClient is an HTTP/3 client with one connection.
type quicClient struct {
	qc    *quic.Conn
	h3    *http3.ClientConn
	local net.Addr
}

// quicTransport returns a client's transport on a loopback socket of
// server's address family, which wrap may change.
func quicTransport(t *testing.T, server string, wrap func(net.PacketConn) net.PacketConn) (*quic.Transport, *net.UDPAddr) {
	t.Helper()
	to, err := net.ResolveUDPAddr("udp", server)
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", net.JoinHostPort(to.IP.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	if wrap != nil {
		tr.Conn = wrap(pc)
	}
	t.Cleanup(func() {
		_ = tr.Close()
		_ = pc.Close()
	})
	return tr, to
}

// tryDialQUIC opens an HTTP/3 connection to addr.
func tryDialQUIC(t *testing.T, addr string, cfg *tls.Config) (*quicClient, error) {
	t.Helper()
	return dialThrough(t, addr, cfg, nil)
}

// dialThrough is tryDialQUIC over a socket that wrap changed.
func dialThrough(t *testing.T, addr string, cfg *tls.Config, wrap func(net.PacketConn) net.PacketConn) (*quicClient, error) {
	t.Helper()
	tr, to := quicTransport(t, addr, wrap)
	qc, err := tr.Dial(t.Context(), to, cfg, &quic.Config{})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = qc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "") })
	return &quicClient{qc: qc, h3: (&http3.Transport{}).NewClientConn(qc), local: tr.Conn.LocalAddr()}, nil
}

// dialQUIC opens an HTTP/3 connection to addr and sends one request on it,
// so the listener took the connection when it returns.
func dialQUIC(t *testing.T, addr string, cfg *tls.Config) *quicClient {
	t.Helper()
	c, err := tryDialQUIC(t, addr, cfg)
	if err != nil {
		t.Fatalf("QUIC dial %s: %v", addr, err)
	}
	if status, _ := c.get(t); status != http.StatusOK {
		t.Fatalf("the first request got %d", status)
	}
	return c
}

// try sends GET path.
func (c *quicClient) try(ctx context.Context, path string) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+c.qc.RemoteAddr().String()+path, nil)
	if err != nil {
		return 0, "", err
	}
	resp, err := c.h3.RoundTrip(req)
	if err != nil {
		return 0, "", err
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(b), err
}

// get sends GET / and returns the status and the body.
func (c *quicClient) get(t *testing.T) (int, string) {
	t.Helper()
	status, body, err := c.try(t.Context(), "/")
	if err != nil {
		t.Fatalf("GET / over HTTP/3: %v", err)
	}
	return status, body
}

// quicReply is the outcome of a request sent in the background.
type quicReply struct {
	status int
	body   string
	err    error
}

// start sends GET /block, which the handler holds, in the background.
func (c *quicClient) start(t *testing.T) <-chan quicReply {
	t.Helper()
	done := make(chan quicReply, 1)
	ctx := context.WithoutCancel(t.Context())
	go func() {
		status, body, err := c.try(ctx, "/block")
		done <- quicReply{status: status, body: body, err: err}
	}()
	return done
}

// open reports whether the connection is open.
func (c *quicClient) open() bool { return c.qc.Context().Err() == nil }

// closed waits for the end of the connection and fails unless one side closed it
// with H3_NO_ERROR: the server, or the client, which leaves by itself when GOAWAY
// reaches it without a request in flight.
func (c *quicClient) closed(t *testing.T) (byServer bool) {
	t.Helper()
	recv(t, "the connection to close", c.qc.Context().Done())
	var ae *quic.ApplicationError
	if err := context.Cause(c.qc.Context()); !errors.As(err, &ae) || ae.ErrorCode != quic.ApplicationErrorCode(http3.ErrCodeNoError) {
		t.Fatalf("the connection ended with %v, want H3_NO_ERROR", err)
	}
	return ae.Remote
}

// closedByServer is closed for a connection that its client does not leave.
func (c *quicClient) closedByServer(t *testing.T) {
	t.Helper()
	if !c.closed(t) {
		t.Error("the client closed the connection, want the server to")
	}
}

// sentTrace is the qlog trace of a client's connection. It says how much of
// each stream left, so a test can have each write go out in a packet of its
// own.
type sentTrace struct {
	mu   sync.Mutex
	ends map[quic.StreamID]int64
	more chan struct{}
}

func newSentTrace() *sentTrace {
	return &sentTrace{ends: map[quic.StreamID]int64{}, more: make(chan struct{}, 1)}
}

// trace is the Tracer of a quic.Config.
func (s *sentTrace) trace(context.Context, bool, quic.ConnectionID) qlogwriter.Trace { return s }

// AddProducer implements qlogwriter.Trace.
func (s *sentTrace) AddProducer() qlogwriter.Recorder { return s }

// Close implements qlogwriter.Recorder.
func (s *sentTrace) Close() error { return nil }

// RecordEvent implements qlogwriter.Recorder.
func (s *sentTrace) RecordEvent(ev qlogwriter.Event) {
	p, ok := ev.(qlog.PacketSent)
	if !ok {
		return
	}
	s.mu.Lock()
	for _, f := range p.Frames {
		if f, ok := f.Frame.(*qlog.StreamFrame); ok {
			s.ends[f.StreamID] = max(s.ends[f.StreamID], f.Offset+f.Length)
		}
	}
	s.mu.Unlock()
	select {
	case s.more <- struct{}{}:
	default:
	}
}

// write writes b on rs and waits until all of it left.
func (s *sentTrace) write(ctx context.Context, rs *http3.RequestStream, b []byte) error {
	left := func() int64 {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.ends[rs.StreamID()]
	}
	to := left() + int64(len(b))
	if _, err := rs.Write(b); err != nil {
		return err
	}
	for left() < to {
		select {
		case <-s.more:
		case <-rs.Context().Done():
			return context.Cause(rs.Context()) //nolint:contextcheck // the stream's own end.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// onlyInitial reports whether every packet of the datagram b is an Initial one
// (RFC 9000 sections 12.2 and 17.2.2), in which a client sends its ClientHello
// and no later message of the handshake.
func onlyInitial(b []byte) bool {
	for len(b) > 0 {
		if b[0]&0xf0 != 0xc0 {
			return false
		}
		b = b[5:]           // the first byte and the version
		b = b[1+int(b[0]):] // the connection ID of the destination
		b = b[1+int(b[0]):] // that of the source
		for range 2 {       // the token, then the packet's number and payload
			size, n, err := quicvarint.Parse(b)
			if err != nil {
				return false
			}
			b = b[n+int(size):] //nolint:gosec // G115: a length within a datagram.
		}
	}
	return true
}

// refusedQUIC reports whether err is the server's refusal of a connection.
func refusedQUIC(err error) bool {
	var te *quic.TransportError
	return errors.As(err, &te) && te.Remote && te.ErrorCode == quic.ConnectionRefused
}

// udpFree reports whether a plain UDP socket binds addr, so no other one
// holds it.
func udpFree(t *testing.T, addr string) bool {
	t.Helper()
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(t.Context(), "udp", addr)
	if err != nil {
		return false
	}
	_ = pc.Close()
	return true
}

// freePort returns a loopback address free for TCP and UDP, for a listener
// that turns http3 on after its TCP socket has the port.
func freePort(t *testing.T) string {
	t.Helper()
	for range freePortAttempts {
		if addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(proc.FreePort(t))); udpFree(t, addr) {
			return addr
		}
	}
	t.Fatal("no port is free for both TCP and UDP")
	return ""
}

// quietConn passes on the first datagram its client sends and drops the
// others: a client that never finishes its handshake.
type quietConn struct {
	net.PacketConn
	once sync.Once
}

func (c *quietConn) WriteTo(b []byte, to net.Addr) (int, error) {
	n, err := len(b), error(nil)
	c.once.Do(func() { n, err = c.PacketConn.WriteTo(b, to) })
	return n, err
}

// heldConn holds back its client's second handshake flight and all that comes
// after it, until release: a client whose handshake waits half done. The
// ClientHello, which may take more than one datagram, goes out.
type heldConn struct {
	net.PacketConn

	mu       sync.Mutex
	released bool
	held     []func()
}

func (c *heldConn) WriteTo(b []byte, to net.Addr) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.released || onlyInitial(b) {
		return c.PacketConn.WriteTo(b, to)
	}
	b = append([]byte(nil), b...)
	c.held = append(c.held, func() { _, _ = c.PacketConn.WriteTo(b, to) })
	return len(b), nil
}

func (c *heldConn) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.released = true
	for _, send := range c.held {
		send()
	}
	c.held = nil
}

// firstAnswer records the first byte of the first datagram its client gets.
type firstAnswer struct {
	net.PacketConn
	once sync.Once
	b    chan byte
}

func (c *firstAnswer) ReadFrom(b []byte) (int, net.Addr, error) {
	n, from, err := c.PacketConn.ReadFrom(b)
	if err == nil && n > 0 {
		c.once.Do(func() { c.b <- b[0] })
	}
	return n, from, err
}
