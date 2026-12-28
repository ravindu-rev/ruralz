// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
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
	"github.com/quic-go/quic-go/testutils/simnet"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// The tests of this package run a pool and a server on a simulated network in
// a synctest bubble, so every timeout runs at its real value in virtual time.

const (
	// testHost is the name the server's certificate is for.
	testHost = "backend.example.com"
	// latency is the time a packet takes one way.
	latency = 5 * time.Millisecond

	connectTimeout   = time.Second
	handshakeTimeout = 2 * time.Second
	pingAfter        = time.Second
	pingTimeout      = 5 * time.Second
	idleTimeout      = 90 * time.Second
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

// dropping sets which packets are lost; nil carries all of them again.
func (r *router) dropping(f func(simnet.Packet) bool) {
	if f == nil {
		r.drop.Store(nil)
		return
	}
	r.drop.Store(&f)
}

// all is the drop rule of a network that is down.
func all(simnet.Packet) bool { return true }

// world is one network with an HTTP/3 server and a pool of connections to it.
type world struct {
	t      *testing.T
	router *router
	net    *simnet.Simnet
	ca     *pki.CA
	addr   *net.UDPAddr // the server's

	// tls, quic, tr and srv are the server's settings, to be changed before
	// start, and ln is its listener.
	tls  *tls.Config
	quic *quic.Config
	tr   *quic.Transport
	srv  *http3.Server
	ln   *quic.EarlyListener
	wg   sync.WaitGroup

	// cfg are the settings of the client's connections.
	cfg     Config
	pool    *Pool
	clients atomic.Int32

	mu sync.Mutex
	// dialer stands in for dial.
	dialer func(ctx context.Context) (*Conn, error)
	// conns are the server's ends of the connections and seen the requests
	// it got, in order.
	conns []*quic.Conn
	seen  []string
	// tracked is what the pool was given for each connection.
	tracked []*tracked
}

// tracked is a connection as the pool's owner sees it.
type tracked struct {
	net.Conn
	closed atomic.Int32
}

// Close implements net.Conn.
func (c *tracked) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

// connected is a client's node of the network as the kernel gives a connected
// UDP socket.
type connected struct {
	*simnet.SimConn
	peer net.Addr
}

func (c *connected) Read(b []byte) (int, error) {
	n, _, err := c.ReadFrom(b)
	return n, err
}

func (c *connected) Write(b []byte) (int, error) { return c.WriteTo(b, c.peer) }

func (c *connected) RemoteAddr() net.Addr { return c.peer }

// bubble runs f in a synctest bubble with a world whose server is not started
// yet.
func bubble(t *testing.T, f func(t *testing.T, w *world)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ca, err := pki.NewCA(pki.CAOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r := &router{}
		w := &world{
			t: t, router: r, net: &simnet.Simnet{Router: r}, ca: ca,
			addr: &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 8443},
			quic: &quic.Config{MaxIdleTimeout: time.Hour},
			srv:  &http3.Server{},
		}
		w.tls = &tls.Config{Certificates: []tls.Certificate{certificate(t, ca, testHost)}, MinVersion: tls.VersionTLS13}
		w.tr = &quic.Transport{Conn: w.net.NewEndpoint(w.addr, simnet.NodeBiDiLinkSettings{Latency: latency})}
		w.cfg = Config{
			Clock:            clock.Real(),
			TLS:              &tls.Config{RootCAs: ca.Pool(), ServerName: testHost, MinVersion: tls.VersionTLS13},
			HandshakeTimeout: handshakeTimeout,
			PingAfter:        pingAfter, PingTimeout: pingTimeout,
			MaxResponseHeaderBytes: 16 << 10, MaxAhead: 256 << 10,
		}
		w.pool = NewPool(Options{Clock: clock.Real(), Dial: w.dialForPool, Track: w.track, IdleTimeout: idleTimeout})
		t.Cleanup(func() {
			w.pool.CloseIdleConnections()
			_ = w.srv.Close()
			_ = w.tr.Close()
			_ = w.tr.Conn.Close()
			w.wg.Wait()
			// What a failed test left open ends for want of answers.
			time.Sleep(time.Hour)
			_ = w.net.Close()
		})
		f(t, w)
	})
}

// certificate issues a certificate for host.
func certificate(t *testing.T, ca *pki.CA, host string) tls.Certificate {
	t.Helper()
	leaf, err := ca.Server(host)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// identify gives the client's next connections a client certificate that the
// server takes.
func (w *world) identify() {
	w.t.Helper()
	leaf, err := w.ca.Client("gateway")
	if err != nil {
		w.t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		w.t.Fatal(err)
	}
	w.cfg.TLS.Certificates = []tls.Certificate{cert}
}

// start serves h.
func (w *world) start(h http.HandlerFunc) {
	w.t.Helper()
	w.srv.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.seen = append(w.seen, r.Method+" "+r.URL.Path)
		w.mu.Unlock()
		h(rw, r)
	})
	w.srv.ConnContext = func(ctx context.Context, c *quic.Conn) context.Context {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.conns = append(w.conns, c)
		return ctx
	}
	w.listen()
	w.wg.Go(func() { _ = w.srv.ServeListener(w.ln) })
}

// listen opens the server's listener.
func (w *world) listen() {
	w.t.Helper()
	var err error
	if w.ln, err = w.tr.ListenEarly(http3.ConfigureTLSConfig(w.tls), w.quic); err != nil {
		w.t.Fatal(err)
	}
}

// drain makes the server send GOAWAY on its connections and leaves the network
// to a new one, which serves h.
func (w *world) drain(h http.HandlerFunc) {
	w.t.Helper()
	old := w.srv
	w.wg.Go(func() { _ = old.Shutdown(context.Background()) })
	w.t.Cleanup(func() { _ = old.Close() })
	synctest.Wait()
	_ = w.ln.Close()
	w.srv = &http3.Server{}
	w.start(h)
}

// raw serves request streams by hand: h gets each of them.
func (w *world) raw(h func(str *quic.Stream)) {
	w.t.Helper()
	w.listen()
	w.t.Cleanup(func() { _ = w.ln.Close() })
	w.wg.Go(func() {
		for {
			c, err := w.ln.Accept(context.Background())
			if err != nil {
				return
			}
			w.wg.Go(func() {
				for {
					str, err := c.AcceptStream(context.Background())
					if err != nil {
						return
					}
					w.wg.Go(func() { h(str) })
				}
			})
		}
	})
}

// rawOK is the HEADERS frame of a 200 response without a field.
func rawOK() []byte { return []byte{0x01, 0x03, 0x00, 0x00, 0xd9} }

// socket adds a client to the network, connected to the server.
func (w *world) socket() net.Conn {
	n := int(w.clients.Add(1))
	c := w.net.NewEndpoint(&net.UDPAddr{IP: net.IPv4(10, 0, 1, byte(n)), Port: 40000 + n}, simnet.NodeBiDiLinkSettings{Latency: latency}) //nolint:gosec // G115: a few Endpoints.
	return &connected{SimConn: c, peer: w.addr}
}

// dial opens a connection within connectTimeout.
func (w *world) dial(ctx context.Context) (*Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	return Dial(ctx, w.socket(), w.cfg)
}

// onDial makes the pool dial with f.
func (w *world) onDial(f func(ctx context.Context) (*Conn, error)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.dialer = f
}

func (w *world) dialForPool(ctx context.Context) (*Conn, error) {
	w.mu.Lock()
	f := w.dialer
	w.mu.Unlock()
	if f == nil {
		f = w.dial
	}
	return f(ctx)
}

// track records what the pool opened.
func (w *world) track(c net.Conn) net.Conn {
	w.mu.Lock()
	defer w.mu.Unlock()
	tc := &tracked{Conn: c}
	w.tracked = append(w.tracked, tc)
	return tc
}

// dials returns how many connections were dialed.
func (w *world) dials() int { return int(w.clients.Load()) }

// serverConns returns the server's ends of the connections so far.
func (w *world) serverConns() []*quic.Conn {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.conns)
}

// requests returns the method and path of each request the server got.
func (w *world) requests() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.seen)
}

// open returns how many of the pool's connections were not closed yet.
func (w *world) open() int {
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.tracked {
		if c.closed.Load() == 0 {
			n++
		}
	}
	return n
}

// request returns a request to the server.
func (w *world) request(ctx context.Context, method, path string, body io.Reader) *http.Request {
	w.t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, "https://"+testHost+path, body)
	if err != nil {
		w.t.Fatal(err)
	}
	return req
}

// reply is a response with its content, or an error.
type reply struct {
	*http.Response
	body string
	err  error
}

// send sends req through the pool and reads the response.
func (w *world) send(req *http.Request) reply {
	res, err := w.pool.RoundTrip(req)
	if err != nil {
		return reply{err: err}
	}
	b, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return reply{Response: res, body: string(b), err: err}
}

// get sends a GET request.
func (w *world) get(path string) reply {
	w.t.Helper()
	return w.send(w.request(w.t.Context(), http.MethodGet, path, nil))
}

// mustGet sends a GET request that has to succeed.
func (w *world) mustGet(path string) reply {
	w.t.Helper()
	r := w.get(path)
	if r.err != nil {
		w.t.Fatalf("GET %s: %v", path, r.err)
	}
	return r
}

// background sends req on a goroutine.
func (w *world) background(req *http.Request) <-chan reply {
	ch := make(chan reply, 1)
	w.wg.Go(func() { ch <- w.send(req) })
	return ch
}

// gate holds handlers back until it is opened.
type gate struct {
	ch   chan struct{}
	open func()
}

func newGate(t *testing.T) gate {
	t.Helper()
	g := gate{ch: make(chan struct{})}
	g.open = sync.OnceFunc(func() { close(g.ch) })
	t.Cleanup(g.open)
	return g
}

// body is a request body that counts how often it is closed. Its Read fails
// once it was closed, also one that waits, as the bodies of the request path
// do.
type body struct {
	io.Reader
	closed atomic.Int32
	done   chan struct{}
}

func newBody(r io.Reader) *body { return &body{Reader: r, done: make(chan struct{})} }

// Close implements io.Closer.
func (b *body) Close() error {
	if b.closed.Add(1) == 1 {
		close(b.done)
	}
	return nil
}

// errBodyClosed is what a waiting Read returns once the body was closed.
var errBodyClosed = errors.New("the body was closed")

// feed is a reader that gives what it is sent, then ends with err. It waits
// for more until b, the body around it, is closed.
type feed struct {
	b    *body
	next chan string
	err  error
}

func newFeed() (*body, *feed) {
	r := &feed{next: make(chan string, 8), err: io.EOF}
	r.b = newBody(r)
	return r.b, r
}

// Read implements io.Reader.
func (r *feed) Read(p []byte) (int, error) {
	select {
	case s, more := <-r.next:
		if !more {
			return 0, r.err
		}
		return copy(p, s), nil
	case <-r.b.done:
		return 0, errBodyClosed
	}
}

// ok answers every request with 200 and "ok".
func ok(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }

// within fails unless got is want, or later by at most the round trips the
// packets of the step took.
func within(t *testing.T, what string, got, want time.Duration) {
	t.Helper()
	if got < want || got > want+100*time.Millisecond {
		t.Errorf("%s after %v, want %v", what, got, want)
	}
}

// wantHandshake fails unless err is a HandshakeError.
func wantHandshake(t *testing.T, err error, want bool) {
	t.Helper()
	var he *HandshakeError
	if got := errors.As(err, &he); err == nil || got != want {
		t.Errorf("error %v (%T), a HandshakeError: %v, want %v", err, err, got, want)
	}
}
