// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/quicvarint"
	"github.com/quic-go/quic-go/testutils/simnet"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// The tests of this package run clients and an Endpoint on a simulated
// network in a synctest bubble, so every timeout runs at its real value in
// virtual time.

const (
	// testHost is the name the server's certificate is for.
	testHost = "api.example.com"
	// latency is the time a packet takes one way.
	latency = 5 * time.Millisecond

	headerTimeout  = 10 * time.Second
	idleTimeout    = 120 * time.Second
	maxHeaderBytes = 256 << 10
)

// router carries every packet but those drop picks.
type router struct {
	simnet.PerfectRouter
	drop atomic.Pointer[func(simnet.Packet) bool]
}

// SendPacket implements simnet.Router.
func (r *router) SendPacket(p simnet.Packet) error {
	if f := r.drop.Load(); f != nil && (*f)(p) {
		return nil
	}
	return r.PerfectRouter.SendPacket(p)
}

// world is one network with an HTTP/3 server on it.
type world struct {
	t      *testing.T
	router *router
	net    *simnet.Simnet
	addr   *net.UDPAddr // the server's
	udp    *simnet.SimConn
	ca     *pki.CA
	cfg    Config
	opts   Options
	logs   *logBuffer

	ep      *Endpoint
	srv     *Server
	wg      sync.WaitGroup
	clients byte
	// admitted receives each connection's context from Admit.
	admitted chan context.Context
	// served receives what Serve returned for each connection.
	served chan bool
	// held is what a handler that has to run on waits for; release closes
	// it, at the latest at the end of the test.
	held    chan struct{}
	release func()
}

// logBuffer collects the server's log.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write implements io.Writer.
func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// bubble runs f in a synctest bubble with a world whose server is not
// started yet, so f can change its settings first.
func bubble(t *testing.T, f func(t *testing.T, w *world)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ca, err := pki.NewCA(pki.CAOptions{})
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := ca.Server(testHost)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := leaf.TLSCertificate()
		if err != nil {
			t.Fatal(err)
		}
		r := &router{}
		w := &world{
			t: t, router: r, net: &simnet.Simnet{Router: r}, ca: ca, logs: &logBuffer{},
			addr:     &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 8443},
			admitted: make(chan context.Context, 64),
			served:   make(chan bool, 64),
			held:     make(chan struct{}),
		}
		w.release = sync.OnceFunc(func() { close(w.held) })
		w.udp = w.net.NewEndpoint(w.addr, simnet.NodeBiDiLinkSettings{Latency: latency})
		w.cfg = Config{
			TLS: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{http3.NextProtoH3}},
			Admit: func(ctx context.Context, _ net.Addr) (context.Context, error) {
				w.admitted <- ctx
				return ctx, nil
			},
			HandshakeTimeout: headerTimeout,
			IdleTimeout:      idleTimeout,
		}
		w.opts = Options{
			ReadHeaderTimeout: headerTimeout, IdleTimeout: idleTimeout, MaxHeaderBytes: maxHeaderBytes,
			ErrorLog: slog.NewJSONHandler(w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}),
		}
		t.Cleanup(func() {
			w.release()
			if w.srv != nil {
				_ = w.srv.Close()
			}
			if w.ep != nil {
				_ = w.ep.Close()
			}
			_ = w.udp.Close()
			w.wg.Wait()
			_ = w.net.Close()
		})
		f(t, w)
	})
}

// start serves h, as a listener does.
func (w *world) start(h http.HandlerFunc) {
	w.t.Helper()
	w.opts.Handler = h
	w.srv = NewServer(w.opts)
	w.listen()
	w.wg.Go(func() {
		for {
			c, err := w.ep.Accept()
			if err != nil {
				return
			}
			w.wg.Go(func() { w.served <- w.srv.Serve(c) })
		}
	})
}

// listen starts the Endpoint alone.
func (w *world) listen() {
	w.t.Helper()
	var err error
	if w.ep, err = Listen(w.udp, w.cfg); err != nil {
		w.t.Fatal(err)
	}
}

// client is one HTTP/3 connection to the world's server.
type client struct {
	t  *testing.T
	qc *quic.Conn
	h3 *http3.ClientConn
}

// transport adds a client address to the network.
func (w *world) transport(t *testing.T) *quic.Transport {
	t.Helper()
	w.clients++
	udp := w.net.NewEndpoint(&net.UDPAddr{IP: net.IPv4(10, 0, 1, w.clients), Port: 40000 + int(w.clients)},
		simnet.NodeBiDiLinkSettings{Latency: latency})
	tr := &quic.Transport{Conn: udp}
	t.Cleanup(func() {
		_ = tr.Close()
		_ = udp.Close()
	})
	return tr
}

// clientTLS returns the TLS configuration of a client.
func (w *world) clientTLS() *tls.Config {
	return &tls.Config{RootCAs: w.ca.Pool(), ServerName: testHost, MinVersion: tls.VersionTLS13, NextProtos: []string{http3.NextProtoH3}}
}

// tryDial opens a QUIC connection with the given settings.
func (w *world) tryDial(t *testing.T, cfg *quic.Config) (*quic.Conn, error) {
	t.Helper()
	return w.transport(t).Dial(t.Context(), w.addr, w.clientTLS(), cfg)
}

// raw opens a QUIC connection with nothing on it that acts on what the
// server sends. Its own idle time ends nothing.
func (w *world) raw(t *testing.T) *quic.Conn {
	t.Helper()
	return w.rawWith(t, &quic.Config{MaxIdleTimeout: time.Hour})
}

func (w *world) rawWith(t *testing.T, cfg *quic.Config) *quic.Conn {
	t.Helper()
	qc, err := w.tryDial(t, cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = qc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "") })
	return qc
}

// dial opens an HTTP/3 connection.
func (w *world) dial(t *testing.T) *client {
	t.Helper()
	return w.dialWith(t, &quic.Config{MaxIdleTimeout: time.Hour})
}

func (w *world) dialWith(t *testing.T, cfg *quic.Config) *client {
	t.Helper()
	qc := w.rawWith(t, cfg)
	return &client{t: t, qc: qc, h3: (&http3.Transport{DisableCompression: true, MaxResponseHeaderBytes: 1 << 20}).NewClientConn(qc)}
}

// request returns a request to the world's server.
func (c *client) request(method, path string, body io.Reader, h http.Header) *http.Request {
	c.t.Helper()
	req, err := http.NewRequestWithContext(c.t.Context(), method, "https://"+testHost+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	for k, vs := range h {
		req.Header[k] = vs
	}
	return req
}

// reply is a response that was read to its end.
type reply struct {
	status          int
	header, trailer http.Header
	content         string
}

// readReply reads the response res to its end, with the error that kept it
// from coming whole.
func readReply(res *http.Response, err error) (reply, error) {
	if err != nil {
		return reply{}, err
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return reply{res.StatusCode, res.Header, res.Trailer, string(b)}, err
}

// do sends req and returns the response.
func (c *client) do(req *http.Request) reply {
	c.t.Helper()
	res, err := readReply(c.h3.RoundTrip(req))
	if err != nil {
		c.t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	return res
}

// get sends a GET request and returns the content of the response.
func (c *client) get(path string) string {
	c.t.Helper()
	return c.do(c.request(http.MethodGet, path, nil, nil)).content
}

// methodReport is the method of a request whose content follows on a stream
// that open returned: under POST, quic-go's client would announce a
// Content-Length of 0.
const methodReport = "REPORT"

// open sends the header section of a request and leaves its stream open.
func (c *client) open(method, path string, h http.Header) *http3.RequestStream {
	c.t.Helper()
	rs, err := c.h3.OpenRequestStream(c.t.Context())
	if err != nil {
		c.t.Fatalf("open a request stream: %v", err)
	}
	if err := rs.SendRequestHeader(c.request(method, path, nil, h)); err != nil {
		c.t.Fatalf("send the request header: %v", err)
	}
	return rs
}

// headers returns the HEADERS frame of a request with extra fields.
func headers(method, path string, fields ...string) []byte {
	s := newSection()
	for _, kv := range [][2]string{{":method", method}, {":scheme", "https"}, {":authority", testHost}, {":path", path}} {
		s.add(kv[0], kv[1])
	}
	for field := range slices.Chunk(fields, 2) {
		s.add(field[0], field[1])
	}
	return s.frame()
}

// data returns a DATA frame.
func data(content string) []byte {
	return append(quicvarint.Append([]byte{0}, uint64(len(content))), content...)
}

// openRaw opens a stream and writes b on it.
func openRaw(t *testing.T, qc *quic.Conn, b []byte) *quic.Stream {
	t.Helper()
	str, err := qc.OpenStream()
	if err != nil {
		t.Fatalf("open a stream: %v", err)
	}
	if _, err := str.Write(b); err != nil {
		t.Fatalf("write on a stream: %v", err)
	}
	return str
}

// resetCode returns the code the server reset its half of a stream with.
func resetCode(t *testing.T, r io.Reader) http3.ErrCode {
	t.Helper()
	_, err := io.Copy(io.Discard, r)
	return streamCode(t, err)
}

// streamCode returns the code of a stream the server reset.
func streamCode(t *testing.T, err error) http3.ErrCode {
	t.Helper()
	var se *quic.StreamError
	if !errors.As(err, &se) || !se.Remote {
		t.Fatalf("the stream ended with %v, not a reset by the server", err)
	}
	return http3.ErrCode(se.ErrorCode)
}

// closeCode waits for the server to close the connection and returns its
// code.
func closeCode(t *testing.T, qc *quic.Conn) http3.ErrCode {
	t.Helper()
	<-qc.Context().Done()
	var ae *quic.ApplicationError
	if err := context.Cause(qc.Context()); !errors.As(err, &ae) || !ae.Remote {
		t.Fatalf("the connection ended with %v, not a close by the server", err)
	}
	return http3.ErrCode(ae.ErrorCode)
}

// within fails unless got is want, or later by at most the round trips the
// packets of the step took.
func within(t *testing.T, what string, got, want time.Duration) {
	t.Helper()
	if got < want || got > want+100*time.Millisecond {
		t.Errorf("%s after %v, want %v", what, got, want)
	}
}

// ok answers every request with 200 and "ok".
func ok(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }
