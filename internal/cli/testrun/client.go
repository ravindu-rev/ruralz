// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// connect gives the case its client: one of its own for a case with tls,
// whose settings no other case shares, and else the target's client for the
// protocol.
func (p *prepared) connect(t *target, base *url.URL) error {
	if p.tls == nil {
		kind := p.protocol
		if kind == protocolSSE {
			// A stream is the response of an ordinary request.
			kind = protocolHTTP
		}
		c, ok := t.clients[kind]
		if !ok {
			c = t.newClient(kind, base, nil)
			t.clients[kind] = c
		}
		p.client = c
		return nil
	}
	cfg, err := p.tls.config(p.serverName(base), t.clock)
	if err != nil {
		return err
	}
	p.client, p.own = t.newClient(p.protocol, base, cfg), true
	return nil
}

// serverName returns the name that a case with tls sends and verifies unless
// it sets sni: the host header's without its port, else the target's.
func (p *prepared) serverName(base *url.URL) string {
	if p.host == "" {
		return base.Hostname()
	}
	if host, _, err := net.SplitHostPort(p.host); err == nil {
		return host
	}
	return p.host
}

// config returns the TLS configuration of a case that talks to host, by the
// rules of an Upstream's tls: the server is always verified, against
// caCertificate or the system roots.
func (f *tlsFiles) config(host string, clk clock.Clock) (*tls.Config, error) {
	spec := tlsconf.PEMSpec{Host: host, SNI: f.sni}
	for _, file := range []struct {
		field string
		from  *localFile
		to    *[]byte
	}{
		{"caCertificate", f.ca, &spec.CACertificate},
		{"clientCertificate", f.cert, &spec.ClientCertificate},
		{"clientKey", f.key, &spec.ClientKey},
	} {
		if file.from == nil {
			continue
		}
		b, err := file.from.read()
		if err != nil {
			return nil, fmt.Errorf("tls %s: %w", file.field, err)
		}
		*file.to = b
	}
	cfg, err := tlsconf.ClientFromPEM(spec)
	if err != nil {
		return nil, fmt.Errorf("tls: %s", strings.TrimPrefix(err.Error(), "tlsconf: "))
	}
	cfg.Time = clk.Now
	return cfg, nil
}

// client is an HTTP client with the connections that its transport opens.
type client struct {
	*http.Client
	conns *connections
}

// close ends the client's connections: the idle ones as their protocol does
// it, then all that are left.
func (c *client) close() {
	c.CloseIdleConnections()
	c.conns.close()
}

// newClient returns a client that speaks p with base, over TLS with cfg when
// it is set: HTTP/1.1, or HTTP/2 where TLS negotiates it, for http and sse
// cases, HTTP/2 alone for gRPC, with prior knowledge without TLS, and
// HTTP/1.1 alone for the handshake of a WebSocket session. Redirects are
// never followed, and https is verified against the system roots unless cfg
// says otherwise.
func (t *target) newClient(p protocol, base *url.URL, cfg *tls.Config) *client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	conns := &connections{}
	tr.Proxy, tr.DialContext = nil, conns.keep(tr.DialContext)
	tunnel := cfg != nil
	switch p {
	case protocolGRPC, protocolWebSocket:
		tunnel = true
		if cfg == nil {
			cfg = tlsconf.Client(nil)
			cfg.Time = t.clock.Now
		}
		tr.Protocols = new(http.Protocols)
		if p == protocolWebSocket {
			tr.Protocols.SetHTTP1(true)
			cfg.NextProtos = []string{tlsconf.ProtoHTTP11}
			break
		}
		tr.Protocols.SetHTTP2(base.Scheme == "https")
		tr.Protocols.SetUnencryptedHTTP2(base.Scheme == "http")
		// The messages of a call name their own compression.
		tr.DisableCompression = true
	case protocolHTTP, protocolSSE, protocolMQTT, protocolMessage:
		// The last two send no request (mqtt.go, message.go).
	}
	if cfg != nil {
		tr.TLSClientConfig = cfg
	}
	switch {
	case t.proxy == nil:
	case tunnel:
		throughTunnel(tr, t.proxy, base, t.clock)
	default:
		tr.Proxy = t.proxy
	}
	if p == protocolGRPC && base.Scheme == "http" {
		tr.DialContext = conns.watch(tr.DialContext)
	}
	return &client{
		Client: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		conns: conns,
	}
}

// connections are the open connections of one client. Its transport alone
// would keep some of them after the last case: one whose HTTP/2 stream it has
// yet to clean up, for which it does not wait when an answer has no body, and
// one that a dial opens once its request has ended.
type connections struct {
	mu     sync.Mutex
	open   map[*keptConn]struct{}
	closed bool
	// http1 reports an HTTP/1.1 answer on a connection of HTTP/2.
	http1 atomic.Bool
}

// keep returns dial with every connection that it opens kept in c until the
// connection closes. Once c is closed it opens none.
func (c *connections) keep(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		kept := &keptConn{Conn: conn, in: c}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			_ = conn.Close()
			return nil, net.ErrClosed
		}
		if c.open == nil {
			c.open = map[*keptConn]struct{}{}
		}
		c.open[kept] = struct{}{}
		return kept, nil
	}
}

// close ends every connection of c, whatever is still sent on it.
func (c *connections) close() {
	c.mu.Lock()
	open := c.open
	c.open, c.closed = nil, true
	c.mu.Unlock()
	for conn := range open {
		_ = conn.Close()
	}
}

// keptConn is a connection that its client's connections hold.
type keptConn struct {
	net.Conn
	in *connections
}

func (c *keptConn) Close() error {
	c.in.mu.Lock()
	delete(c.in.open, c)
	c.in.mu.Unlock()
	return c.Conn.Close()
}

// preface is what a client that speaks HTTP/2 with prior knowledge sends first
// (RFC 9113 section 3.4).
const preface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

// startHTTP1 is how an HTTP/1.1 answer starts. No frame of HTTP/2 does: its
// first bytes are a length far beyond what a client takes.
const startHTTP1 = "HTTP/1."

// watch returns dial with every connection that it opens, one of HTTP/2 with
// prior knowledge, watched for a target that answers in HTTP/1.1. The
// transport names that reason only when it happens to read the answer before
// its next write to such a target fails.
func (c *connections) watch(dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &watchedConn{Conn: conn, http1: &c.http1}, nil
	}
}

// watchedConn is a connection that sets http1 when what the target sends on it
// starts as an HTTP/1.1 answer does.
type watchedConn struct {
	net.Conn
	http1 *atomic.Bool
	// begun reports that the client sent its preface. What comes before it is
	// the answer of a SOCKS proxy, with which the transport speaks first.
	begun atomic.Bool

	mu sync.Mutex
	// start holds the first bytes that came then, no more than startHTTP1
	// has.
	start []byte
}

func (c *watchedConn) Read(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, err := c.Conn.Read(b)
	c.look(b[:n])
	return n, err
}

// Write looks for the answer itself once it fails: a target without HTTP/2
// often hangs up over the first bytes that it does not know, and what it said
// before may wait unread. Nothing waits here for more, since a connection that
// takes no bytes brings none either.
func (c *watchedConn) Write(b []byte) (int, error) {
	if bytes.HasPrefix(b, []byte(preface)) {
		c.begun.Store(true)
	}
	n, err := c.Conn.Write(b)
	if err != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		rest := make([]byte, len(startHTTP1)-len(c.start))
		got, _ := io.ReadFull(c.Conn, rest)
		c.look(rest[:got])
	}
	return n, err
}

// look takes the bytes b, the next that came, with the lock held.
func (c *watchedConn) look(b []byte) {
	missing := len(startHTTP1) - len(c.start)
	if missing == 0 || !c.begun.Load() {
		return
	}
	c.start = append(c.start, b[:min(missing, len(b))]...)
	if string(c.start) == startHTTP1 {
		c.http1.Store(true)
	}
}

// proxyFunc returns the proxy of a request, nil for none, as the Proxy of an
// http.Transport does.
type proxyFunc = func(*http.Request) (*url.URL, error)

// dialFunc opens a connection, as the DialContext of an http.Transport does.
type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// throughTunnel sends what tr says to base through the proxy that proxy gives
// it, as a tunnel. A forwarding proxy could take neither HTTP/2 with prior
// knowledge nor a WebSocket handshake, for which RFC 6455 section 4.1 asks for
// a tunnel, and the server name and CA certificates of a case with tls are the
// target's, never the proxy's. An HTTP proxy opens the tunnel with CONNECT; a
// SOCKS proxy relays every connection as it is.
func throughTunnel(tr *http.Transport, proxy proxyFunc, base *url.URL, clk clock.Clock) {
	dial := tr.DialContext
	tr.Proxy = func(r *http.Request) (*url.URL, error) {
		u, err := proxy(r)
		if err != nil || u == nil || !isSOCKS(u) {
			return nil, err
		}
		return u, nil
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		u, err := proxy(&http.Request{URL: base})
		switch {
		case err != nil:
			return nil, err
		case u == nil || isSOCKS(u):
			return dial(ctx, network, addr)
		case u.Scheme != "http" && u.Scheme != "https":
			return nil, fmt.Errorf("proxy: the scheme %q is none of http, https, socks5 and socks5h", u.Scheme)
		}
		conn, err := connectTunnel(ctx, dial, u, addr, clk)
		if err != nil {
			return nil, fmt.Errorf("proxy: %w", err)
		}
		return conn, nil
	}
}

// isSOCKS reports a SOCKS proxy, which the transport itself speaks to.
func isSOCKS(u *url.URL) bool { return u.Scheme == "socks5" || u.Scheme == "socks5h" }

// maxConnectAnswer bounds the header of a proxy's answer to CONNECT, as
// net/http bounds a response header by default.
const maxConnectAnswer = 10 << 20

// connectTunnel opens a tunnel to addr through the HTTP proxy u (RFC 9110
// section 9.3.6), whose user information it sends as basic credentials.
func connectTunnel(ctx context.Context, dial dialFunc, u *url.URL, addr string, clk clock.Clock) (net.Conn, error) {
	// A transport lets a dial outlast the request that asked for it, so a
	// proxy that never answers needs a bound of its own.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	limit := clk.AfterFunc(RequestTimeout, func() { cancel(errTimeout) })
	defer limit.Stop()
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	conn, err := dial(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return nil, err
	}
	// Closing the connection as ctx ends stops what waits for the proxy.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	tunnel, err := requestTunnel(ctx, conn, u, addr, clk)
	if !stop() {
		err = context.Cause(ctx)
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return tunnel, nil
}

// requestTunnel asks the proxy u at the end of conn for a tunnel to addr.
func requestTunnel(ctx context.Context, conn net.Conn, u *url.URL, addr string, clk clock.Clock) (net.Conn, error) {
	if u.Scheme == "https" {
		cfg, err := tlsconf.ClientFromPEM(tlsconf.PEMSpec{Host: u.Hostname()})
		if err != nil {
			return nil, err
		}
		cfg.Time, cfg.NextProtos = clk.Now, []string{tlsconf.ProtoHTTP11}
		secured := tls.Client(conn, cfg)
		if err := secured.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		conn = secured
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: http.Header{}}
	if u.User != nil {
		password, _ := u.User.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+password)))
	}
	if err := req.Write(conn); err != nil {
		return nil, err
	}
	br := bufio.NewReader(&io.LimitedReader{R: conn, N: maxConnectAnswer})
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		// The connection closes first: nothing waits for the rest of the
		// answer.
		_ = conn.Close()
		_ = resp.Body.Close()
		return nil, fmt.Errorf("it answered CONNECT with %s", resp.Status)
	}
	// What the target sent first may have come with the answer.
	early, err := br.Peek(br.Buffered())
	if err != nil {
		return nil, err
	}
	if len(early) == 0 {
		return conn, nil
	}
	return &tunnelConn{Conn: conn, r: io.MultiReader(bytes.NewReader(bytes.Clone(early)), conn)}, nil
}

// tunnelConn is a tunnel whose first bytes were read with the proxy's answer.
type tunnelConn struct {
	net.Conn
	r io.Reader
}

func (c *tunnelConn) Read(b []byte) (int, error) { return c.r.Read(b) }
