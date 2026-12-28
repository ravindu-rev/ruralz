// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/coder/websocket"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// newCA returns a CA whose certificates are valid for ten days around epoch.
func newCA(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{NotBefore: epoch().AddDate(0, 0, -5), NotAfter: epoch().AddDate(0, 0, 5)})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// issue returns a certificate of ca, valid as long as ca is.
func issue(t *testing.T, ca *pki.CA, o pki.LeafOptions) *pki.Leaf {
	t.Helper()
	o.NotBefore, o.NotAfter = ca.Cert.NotBefore, ca.Cert.NotAfter
	leaf, err := ca.Issue(o)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// serverTLS returns the configuration of a server for api.shop.example, whose
// certificate is one of ca, and which asks for a client certificate of clients
// when it is set.
func serverTLS(t *testing.T, ca, clients *pki.CA) *tls.Config {
	t.Helper()
	cfg, err := issue(t, ca, pki.LeafOptions{CommonName: "server", DNSNames: []string{"api.shop.example"}, Server: true}).ServerTLS(clients)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Time = epoch
	return cfg
}

// serveTLS serves h over TLS with cfg, by HTTP/2 and HTTP/1.1, and returns the
// server's URL.
func serveTLS(t *testing.T, cfg *tls.Config, h http.Handler) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2, srv.TLS = true, cfg
	// Handshakes that a test makes fail are no log noise.
	srv.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestTLS checks the tls member of a case: which name it sends and verifies,
// which certificates it trusts, and the client certificate it shows. No
// setting leaves the server unverified.
func TestTLS(t *testing.T) {
	ca, clients := newCA(t), newCA(t)
	var name, client string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, client = r.TLS.ServerName, ""
		if len(r.TLS.PeerCertificates) > 0 {
			client = r.TLS.PeerCertificates[0].Subject.CommonName
		}
		w.Header().Set("X-Proto", r.Proto)
	})
	open, mutual := serveTLS(t, serverTLS(t, ca, nil), h), serveTLS(t, serverTLS(t, ca, clients), h)
	dir := t.TempDir()
	other := newCA(t)
	pem := issue(t, clients, pki.LeafOptions{CommonName: "checkout", Client: true})
	stranger := issue(t, other, pki.LeafOptions{CommonName: "stranger", Client: true})
	for file, content := range map[string][]byte{
		"ca.pem": ca.CertPEM, "both.pem": append(slices.Clone(other.CertPEM), ca.CertPEM...), "other.pem": other.CertPEM,
		"client.pem": pem.ChainPEM, "client.key": pem.KeyPEM, "stranger.pem": stranger.ChainPEM, "stranger.key": stranger.KeyPEM, "text.pem": []byte("s3cr3t\n"),
	} {
		write(t, dir, file, string(content))
	}
	const sni = "sni: api.shop.example"
	for _, tc := range []struct {
		name, base, tls, host string
		sni, client           string
		// want starts the one failure; "" is none.
		want string
	}{
		{name: "the name and the certificates of the case", base: open, tls: "{" + sni + ", caCertificate: {file: ca.pem}}", sni: "api.shop.example"},
		{name: "several CA certificates", base: open, tls: "{" + sni + ", caCertificate: {file: ./both.pem}}", sni: "api.shop.example"},
		{name: "the name of the host header", base: open, tls: "{caCertificate: {file: ca.pem}}", host: "api.shop.example:8443", sni: "api.shop.example"},
		{name: "sni before the host header", base: open, tls: "{" + sni + ", caCertificate: {file: ca.pem}}", host: "www.shop.example", sni: "api.shop.example"},
		{name: "a client certificate", base: mutual, tls: "{" + sni + ", caCertificate: {file: ca.pem}, clientCertificate: {file: client.pem}, clientKey: {file: client.key}}", sni: "api.shop.example", client: "checkout"},

		{name: "the name of the target", base: open, tls: "{caCertificate: {file: ca.pem}}", want: "request failed: %s: tls: failed to verify certificate: x509: cannot validate certificate for 127.0.0.1 because it doesn't contain any IP SANs"},
		{name: "another name", base: open, tls: "{sni: www.shop.example, caCertificate: {file: ca.pem}}", want: "request failed: %s: tls: failed to verify certificate: x509: certificate is valid for api.shop.example, not www.shop.example"},
		{name: "the system roots", base: open, tls: "{" + sni + "}", want: "request failed: %s: tls: failed to verify certificate: x509: "},
		{name: "nothing said", base: open, tls: "{}", want: "request failed: %s: tls: failed to verify certificate: x509: "},
		{name: "another CA", base: open, tls: "{" + sni + ", caCertificate: {file: other.pem}}", want: "request failed: %s: tls: failed to verify certificate: x509: certificate signed by unknown authority"},
		{name: "no client certificate", base: mutual, tls: "{" + sni + ", caCertificate: {file: ca.pem}}", want: "request failed: %s: "},
		{name: "a client certificate of another CA", base: mutual, tls: "{" + sni + ", caCertificate: {file: ca.pem}, clientCertificate: {file: stranger.pem}, clientKey: {file: stranger.key}}", want: "request failed: %s: "},

		{name: "no CA certificate in the file", base: open, tls: "{caCertificate: {file: text.pem}}", want: "tls: "},
		{name: "the key of another certificate", base: mutual, tls: "{clientCertificate: {file: client.pem}, clientKey: {file: stranger.key}}", want: "tls: "},
		{name: "no file", base: open, tls: "{caCertificate: {file: none.pem}}", want: "tls caCertificate: "},
		{name: "no key file", base: mutual, tls: "{clientCertificate: {file: client.pem}, clientKey: {file: none.key}}", want: "tls clientKey: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, client = "", ""
			headers := ""
			if tc.host != "" {
				headers = ", headers: {host: '" + tc.host + "'}"
			}
			got := failures(t, targetAt(t, tc.base, clocktest.New(epoch())), dir, caseFileOf(
				"{name: c, tls: "+tc.tls+", request: {method: GET, path: /x"+headers+"}, expect: {status: 200, headers: {x-proto: HTTP/2.0}}}"))
			if tc.want == "" {
				check(t, got)
				if name != tc.sni || client != tc.client {
					t.Errorf("the server saw the name %q and the client %q, want %q and %q", name, client, tc.sni, tc.client)
				}
				return
			}
			want := strings.Replace(tc.want, "%s", `Get "`+tc.base+`/x"`, 1)
			if len(got) != 1 || !strings.HasPrefix(got[0], want) || strings.Contains(got[0], "s3cr3t") {
				t.Errorf("failures %q, want the one %q", got, want)
			}
		})
	}
}

// TestTLSOfEveryProtocol checks that a case of each protocol runs over TLS,
// over the HTTP version that it needs, and that a certificate which is out of
// date by the clock of the run fails it.
func TestTLSOfEveryProtocol(t *testing.T) {
	ca := newCA(t)
	base := serveTLS(t, serverTLS(t, ca, nil), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
		switch r.URL.Path {
		case "/events":
			stream("data: a\n\n", nil)(w, r)
		case "/chat":
			if c, err := websocket.Accept(w, r, nil); err == nil {
				session{c}.echo(r.Context())
			}
		}
	}))
	cfg := serverTLS(t, ca, nil)
	calls := "https://" + serveShop(t, cfg, answerShop)
	dir := shopDir(t)
	write(t, dir, "ca.pem", string(ca.CertPEM))
	const secure = "tls: {sni: api.shop.example, caCertificate: {file: ca.pem}}"
	for name, tc := range map[string]struct{ base, one string }{
		"http":      {base, "{name: c, " + secure + ", request: {method: GET, path: /x}, expect: {headers: {x-proto: HTTP/2.0}}}"},
		"sse":       {base, "{name: c, protocol: sse, " + secure + ", request: {method: GET, path: /events}, expect: {headers: {x-proto: HTTP/2.0}, events: [{data: a}]}}"},
		"websocket": {base, "{name: c, protocol: websocket, " + secure + ", request: {path: /chat}, steps: [{send: {text: a}}, {expect: {text: a}}], expect: {headers: {x-proto: HTTP/1.1}}}"},
		"grpc":      {calls, "{name: c, protocol: grpc, " + secure + ", request: {path: /shop.cart.v1.CartService/GetCart, descriptors: {file: shop.binpb}, messages: [{cartId: '42'}]}, expect: {messages: [{id: '42'}]}}"},
	} {
		t.Run(name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			check(t, failures(t, targetAt(t, tc.base, clk), dir, caseFileOf(tc.one)))
			clk.Advance(6 * 24 * time.Hour)
			got := failures(t, targetAt(t, tc.base, clk), dir, caseFileOf(tc.one))
			if len(got) != 1 || !strings.HasPrefix(got[0], "request failed: ") || !strings.Contains(got[0], "x509: certificate has expired or is not yet valid") {
				t.Errorf("failures %q, want an expired certificate", got)
			}
		})
	}
}

// TestCasesGoToTheirListener checks that the cases with tls and those without
// it each go to their own URL, and that a case with tls leaves no connection
// behind for another case, whose certificates may differ.
func TestCasesGoToTheirListener(t *testing.T) {
	ca := newCA(t)
	var mu sync.Mutex
	var seen []string
	closed := make(chan struct{}, 2)
	h := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Proto+" "+r.URL.Path)
	})
	plain := httptest.NewServer(h)
	t.Cleanup(plain.Close)
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = serverTLS(t, ca, nil)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			closed <- struct{}{}
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	write(t, dir, "ca.pem", string(ca.CertPEM))
	files := load(t, dir, `format: ruralz.test.v1
name: n
cases:
  - {name: a, request: {method: GET, path: /plain}, expect: {status: 200}}
  - {name: b, tls: {sni: api.shop.example, caCertificate: {file: ca.pem}}, repeat: 2, request: {method: GET, path: /secure}, expect: {status: 200}}
  - {name: c, request: {method: GET, path: /plain}, expect: {status: 200}}
`)
	tg := targetAt(t, plain.URL, clocktest.New(epoch()))
	var err error
	if tg.secure, err = url.Parse(srv.URL); err != nil {
		t.Fatal(err)
	}
	for _, c := range files[0].cases {
		check(t, tg.runCase(t.Context(), c))
		if c.tls != nil {
			<-closed
		}
	}
	if want := []string{"HTTP/1.1 /plain", "HTTP/1.1 /secure", "HTTP/1.1 /secure", "HTTP/1.1 /plain"}; !slices.Equal(seen, want) {
		t.Errorf("requests %q, want %q", seen, want)
	}
	if n := len(closed); n != 0 {
		t.Errorf("%d more connections of the case with tls, want its two runs to share one", n)
	}
}

// proxyServer is a proxy that records what it is asked for: it forwards
// requests, and opens a tunnel for a CONNECT with the credentials user:s3cr3t.
type proxyServer struct {
	url  *url.URL
	mu   sync.Mutex
	asks []string
}

func newProxyServer(t *testing.T) *proxyServer {
	t.Helper()
	p := &proxyServer{}
	forward := &http.Transport{Protocols: new(http.Protocols)}
	forward.Protocols.SetHTTP1(true)
	t.Cleanup(forward.CloseIdleConnections)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.asks = append(p.asks, r.Method+" "+r.RequestURI)
		p.mu.Unlock()
		if user, password, ok := (&http.Request{Header: http.Header{"Authorization": r.Header["Proxy-Authorization"]}}).BasicAuth(); !ok || user != "user" || password != "s3cr3t" {
			w.WriteHeader(http.StatusProxyAuthRequired)
			_, _ = io.WriteString(w, strings.Repeat("no\n", 1000))
			return
		}
		if r.Method != http.MethodConnect {
			r.RequestURI = ""
			r.Header.Del("Proxy-Authorization")
			resp, err := forward.RoundTrip(r)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			for name, values := range resp.Header {
				w.Header()[name] = values
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
			return
		}
		to, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", r.URL.Host)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		from, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = rw.Flush()
		relay(from, rw, to)
	}))
	t.Cleanup(srv.Close)
	p.url, _ = url.Parse(srv.URL)
	p.url.User = url.UserPassword("user", "s3cr3t")
	return p
}

// relay copies what each side sends to the other, from being read through r,
// until both are done.
func relay(from net.Conn, r io.Reader, to net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(to, r)
		_ = to.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(from, to)
	_ = from.Close()
	<-done
	_ = to.Close()
}

// asked returns what the proxy was asked for since the last call.
func (p *proxyServer) asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	asks := p.asks
	p.asks = nil
	return asks
}

// TestProxies checks how a case reaches its target through an HTTP proxy: the
// proxy forwards the requests of http and sse cases, and relays what it cannot
// speak itself in a tunnel, with the credentials that the variable gives.
func TestProxies(t *testing.T) {
	ca := newCA(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/events":
			stream("data: a\n\n", nil)(w, r)
		case "/chat":
			if c, err := websocket.Accept(w, r, nil); err == nil {
				session{c}.echo(r.Context())
			}
		}
	})
	plain := httptest.NewServer(h)
	t.Cleanup(plain.Close)
	secure := serveTLS(t, serverTLS(t, ca, nil), h)
	calls := serveShop(t, nil, answerShop)
	dir := shopDir(t)
	write(t, dir, "ca.pem", string(ca.CertPEM))
	const tlsOf = "tls: {sni: api.shop.example, caCertificate: {file: ca.pem}}, "
	host := func(base string) string { return strings.TrimPrefix(base, "https://") }
	for _, tc := range []struct{ name, base, one, asks string }{
		{"http", plain.URL, "{name: c, request: {method: GET, path: /x}, expect: {status: 200}}", "GET " + plain.URL + "/x"},
		{"sse", plain.URL, "{name: c, protocol: sse, request: {method: GET, path: /events}, expect: {events: [{data: a}]}}", "GET " + plain.URL + "/events"},
		{"http with tls", secure, "{name: c, " + tlsOf + "request: {method: GET, path: /x}, expect: {status: 200}}", "CONNECT " + host(secure)},
		{"sse with tls", secure, "{name: c, protocol: sse, " + tlsOf + "request: {method: GET, path: /events}, expect: {events: [{data: a}]}}", "CONNECT " + host(secure)},
		{"websocket", plain.URL, "{name: c, protocol: websocket, request: {path: /chat}, steps: [{send: {text: a}}, {expect: {text: a}}]}", "CONNECT " + strings.TrimPrefix(plain.URL, "http://")},
		{"websocket with tls", secure, "{name: c, protocol: websocket, " + tlsOf + "request: {path: /chat}, steps: [{send: {text: a}}, {expect: {text: a}}]}", "CONNECT " + host(secure)},
		{"grpc", "http://" + calls, "{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/GetCart, descriptors: {file: shop.binpb}, messages: [{cartId: '42'}]}, expect: {messages: [{id: '42'}]}}", "CONNECT " + calls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := newProxyServer(t)
			tg := targetAt(t, tc.base, clocktest.New(epoch()))
			tg.proxy = http.ProxyURL(proxy.url)
			check(t, failures(t, tg, dir, caseFileOf(tc.one)))
			if got := proxy.asked(); !slices.Equal(got, []string{tc.asks}) {
				t.Errorf("the proxy was asked for %q, want %q", got, tc.asks)
			}

			refused := *proxy.url
			refused.User = url.UserPassword("user", "wr0ng")
			tg = targetAt(t, tc.base, clocktest.New(epoch()))
			tg.proxy = http.ProxyURL(&refused)
			got := failures(t, tg, dir, caseFileOf(tc.one))
			want := "proxy: it answered CONNECT with 407 Proxy Authentication Required"
			if strings.HasPrefix(tc.asks, "GET ") {
				want = "status 407, want 200"
			}
			if len(got) != 1 || !strings.HasSuffix(got[0], want) || strings.Contains(got[0], "wr0ng") {
				t.Errorf("failures %q, want the refusal of the proxy, %q", got, want)
			}

			direct := targetAt(t, tc.base, clocktest.New(epoch()))
			direct.proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
			_ = proxy.asked()
			check(t, failures(t, direct, dir, caseFileOf(tc.one)))
			if got := proxy.asked(); got != nil {
				t.Errorf("the proxy was asked for %q by a case that uses none", got)
			}
		})
	}
}

// TestSOCKSProxies checks that a SOCKS proxy relays the connection of a case
// that an HTTP proxy would tunnel.
func TestSOCKSProxies(t *testing.T) {
	calls := serveShop(t, nil, answerShop)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	asked := make(chan string, 1)
	served := make(chan struct{})
	go func() {
		defer close(served)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		// RFC 1928: a greeting without authentication, and a CONNECT to an
		// IPv4 address.
		b := make([]byte, 13)
		if _, err := io.ReadFull(c, b[:3]); err != nil {
			t.Error(err)
			return
		}
		_, _ = c.Write([]byte{5, 0})
		if _, err := io.ReadFull(c, b[3:]); err != nil {
			t.Error(err)
			return
		}
		to := net.JoinHostPort(net.IP(b[7:11]).String(), strconv.Itoa(int(binary.BigEndian.Uint16(b[11:]))))
		asked <- to
		target, err := (&net.Dialer{}).DialContext(context.WithoutCancel(t.Context()), "tcp", to)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		relay(c, c, target)
	}()
	tg := targetAt(t, "http://"+calls, still())
	tg.proxy = http.ProxyURL(&url.URL{Scheme: "socks5", Host: ln.Addr().String()})
	check(t, failures(t, tg, t.TempDir(), caseFileOf("{name: c, protocol: grpc, request: {path: /shop.cart.v1.CartService/GetCart}, expect: {grpcStatus: 5}}")))
	if got := <-asked; got != calls {
		t.Errorf("the proxy was asked for %s, want %s", got, calls)
	}
	tg.close()
	_ = ln.Close()
	<-served
}

// TestProxyProblems checks the failures of a proxy that no case can use, none
// of which shows its password.
func TestProxyProblems(t *testing.T) {
	ca := newCA(t)
	secure := serveTLS(t, serverTLS(t, ca, nil), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, tc := range []struct {
		name  string
		proxy proxyFunc
		want  string
	}{
		{"another scheme", http.ProxyURL(&url.URL{Scheme: "ftp", User: url.UserPassword("user", "s3cr3t"), Host: "proxy.example"}), `proxy: the scheme "ftp" is none of http, https, socks5 and socks5h`},
		{"variables that no proxy may come from", func(*http.Request) (*url.URL, error) { return nil, errors.New("refusing to use HTTP_PROXY") }, "refusing to use HTTP_PROXY"},
		{"a proxy with a certificate that nobody trusts", func(*http.Request) (*url.URL, error) { return url.Parse(secure) }, "proxy: tls: failed to verify certificate: x509: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, one := range []string{
				"{name: c, protocol: grpc, request: {path: /a.B/C}}",
				"{name: c, protocol: websocket, request: {path: /ws}}",
				"{name: c, tls: {}, request: {method: GET, path: /x}, expect: {status: 200}}",
			} {
				tg := targetAt(t, "https://gateway.example", clocktest.New(epoch()))
				tg.proxy = tc.proxy
				got := failures(t, tg, t.TempDir(), caseFileOf(one))
				if len(got) != 1 || !strings.HasPrefix(got[0], "request failed: ") || !strings.Contains(got[0], tc.want) || strings.Contains(got[0], "s3cr3t") {
					t.Errorf("failures %q of %s, want %q", got, one, tc.want)
				}
			}
		})
	}
}

// TestTunnels checks the tunnel itself: what the target sent together with the
// proxy's answer comes first, and a proxy that never answers, or answers with
// a header without an end, gives none.
func TestTunnels(t *testing.T) {
	proxy := &url.URL{Scheme: "http", Host: "proxy.example"}
	// open opens a tunnel through a proxy that speaks as answer does.
	open := func(clk clock.Clock, answer func(c net.Conn, r *bufio.Reader)) (net.Conn, error) {
		here, there := net.Pipe()
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			r := bufio.NewReader(there)
			req, err := http.ReadRequest(r)
			if err != nil || req.Method != http.MethodConnect || req.Host != "gateway.example:443" || req.Header.Get("Proxy-Authorization") != "" {
				t.Errorf("the proxy got %v, %v", req, err)
			}
			answer(there, r)
		}()
		t.Cleanup(func() {
			_, _ = here.Close(), there.Close()
			<-answered
		})
		return connectTunnel(t.Context(), func(_ context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != "proxy.example:80" {
				t.Errorf("dialed %s %s, want tcp proxy.example:80", network, addr)
			}
			return here, nil
		}, proxy, "gateway.example:443", clk)
	}

	c, err := open(still(), func(c net.Conn, r *bufio.Reader) {
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\nearly, ")
		_, _ = io.WriteString(c, "late, ")
		b := make([]byte, 5)
		_, _ = io.ReadFull(r, b)
		_, _ = c.Write(b)
	})
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 18)
	if _, err := io.ReadFull(c, b[:13]); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, "hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(c, b[13:]); err != nil || string(b) != "early, late, hello" {
		t.Errorf("the tunnel gave %q, %v", b, err)
	}

	clk := clocktest.New(epoch())
	if _, err := open(clk, func(net.Conn, *bufio.Reader) { clk.Advance(RequestTimeout) }); !errors.Is(err, errTimeout) {
		t.Errorf("a proxy that never answers: %v, want the end of the time", err)
	}
	if _, err := open(still(), func(c net.Conn, _ *bufio.Reader) {
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nX-A: ")
		for {
			if _, err := io.WriteString(c, strings.Repeat("a", 1<<16)); err != nil {
				return
			}
		}
	}); err == nil {
		t.Error("a proxy whose header has no end opened a tunnel")
	}
}

// scriptedConn is a connection that brings answer and then fails, takes writes
// until it is broken, and counts how often it closes.
type scriptedConn struct {
	net.Conn
	answer io.Reader
	broken bool
	closed int
}

func (c *scriptedConn) Read(b []byte) (int, error) { return c.answer.Read(b) }

func (c *scriptedConn) Write(b []byte) (int, error) {
	if c.broken {
		return 0, net.ErrClosed
	}
	return len(b), nil
}

func (c *scriptedConn) Close() error {
	c.closed++
	return nil
}

// TestConnectionsEndWithTheirClient checks that a client closes every
// connection that is still open, each once, and that one which a dial opens
// after that closes at once.
func TestConnectionsEndWithTheirClient(t *testing.T) {
	var opened []*scriptedConn
	conns := &connections{}
	dial := conns.keep(func(_ context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != "gateway.example:80" {
			return nil, errors.New("dialed " + network + " " + addr)
		}
		opened = append(opened, &scriptedConn{})
		return opened[len(opened)-1], nil
	})
	for range 3 {
		c, err := dial(t.Context(), "tcp", "gateway.example:80")
		if err != nil {
			t.Fatal(err)
		}
		if len(opened) == 2 {
			_ = c.Close()
		}
	}
	if len(conns.open) != 2 {
		t.Errorf("%d connections are kept, want the 2 that are open", len(conns.open))
	}
	conns.close()
	if _, err := dial(t.Context(), "tcp", "gateway.example:80"); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a dial of a closed client: %v, want %v", err, net.ErrClosed)
	}
	if _, err := dial(t.Context(), "tcp", "other.example:80"); err == nil || errors.Is(err, net.ErrClosed) {
		t.Errorf("a dial that fails: %v, want its own error", err)
	}
	for i, c := range opened {
		if c.closed != 1 {
			t.Errorf("connection %d closed %d times, want once", i, c.closed)
		}
	}
	if len(opened) != 4 {
		t.Errorf("%d connections, want 4", len(opened))
	}
}

// TestWatchedConnections checks when a connection of HTTP/2 counts as answered
// in HTTP/1.1: by the first bytes that come once the client has sent its
// preface, however they are cut, also when only a failed write finds them.
func TestWatchedConnections(t *testing.T) {
	const http1 = "HTTP/1.1 505 HTTP Version Not Supported\r\n\r\n"
	for _, tc := range []struct {
		// before comes ahead of the preface.
		name, before, answer string
		// read is how many bytes are read before the target hangs up.
		read int
		want bool
	}{
		{"an answer in HTTP/1.1", "", http1, len(http1), true},
		{"no answer yet", "", http1, 0, false},
		{"its start alone", "", http1, len(startHTTP1) - 1, false},
		{"HTTP/2", "", frame(4, 0, 0, "") + http1, 9 + len(http1), false},
		{"nothing", "", "", 0, false},
		{"behind a SOCKS proxy", "\x05\x00", http1, len(http1), true},
		{"a proxy that speaks as HTTP/1.1 does", http1, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One byte comes at a time.
			raw := &scriptedConn{answer: iotest.OneByteReader(strings.NewReader(tc.before + tc.answer))}
			conns := &connections{}
			c, err := conns.watch(func(context.Context, string, string) (net.Conn, error) { return raw, nil })(t.Context(), "tcp", "a:1")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(c, make([]byte, len(tc.before))); err != nil {
				t.Fatal(err)
			}
			if n, err := io.WriteString(c, preface); n != len(preface) || err != nil {
				t.Errorf("Write = %d, %v", n, err)
			}
			got := make([]byte, tc.read)
			if _, err := io.ReadFull(c, got); err != nil || string(got) != tc.answer[:tc.read] {
				t.Errorf("Read gave %q, %v, want %q", got, err, tc.answer[:tc.read])
			}
			if got := conns.http1.Load(); got != tc.want {
				t.Errorf("answered in HTTP/1.1 = %t after %d bytes, want %t", got, tc.read, tc.want)
			}
			raw.broken = true
			if _, err := io.WriteString(c, preface); !errors.Is(err, net.ErrClosed) {
				t.Errorf("Write = %v, want the error of the connection", err)
			}
			if got, want := conns.http1.Load(), strings.HasPrefix(tc.answer, startHTTP1); got != want {
				t.Errorf("answered in HTTP/1.1 = %t after a failed write, want %t", got, want)
			}
		})
	}
	conns := &connections{}
	refused := errors.New("refused")
	if _, err := conns.watch(func(context.Context, string, string) (net.Conn, error) { return nil, refused })(t.Context(), "tcp", "a:1"); !errors.Is(err, refused) {
		t.Errorf("a dial that fails: %v, want its own error", err)
	}
}

// TestProxyVariables checks that the proxy of --target comes from the proxy
// variables, whose password no failure shows. The variables are read once in a
// process, so the command runs in one of its own.
func TestProxyVariables(t *testing.T) {
	const file = "RURALZ_TEST_PROXY_CASES"
	if cases := os.Getenv(file); cases != "" {
		r := execute(t, "linux", "--target", "http://gateway.example", cases)
		_, _ = io.WriteString(os.Stdout, r.stdout+r.stderr)
		return
	}
	proxy := newProxyServer(t)
	cases := write(t, t.TempDir(), "cases.yaml", caseFileOf("{name: c, protocol: websocket, request: {path: /ws}}"))
	for name, tc := range map[string]struct{ variable, want string }{
		"a proxy":        {strings.Replace(proxy.url.String(), "s3cr3t", "wr0ng", 1), "proxy: it answered CONNECT with 407 Proxy Authentication Required"},
		"another scheme": {"ftp://user:wr0ng@proxy.example", `proxy: the scheme "ftp" is none of http, https, socks5 and socks5h`},
	} {
		t.Run(name, func(t *testing.T) {
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestProxyVariables$", "-test.count=1") //nolint:gosec // G204: the test binary itself
			cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
				name, _, _ := strings.Cut(strings.ToLower(v), "=")
				return strings.HasSuffix(name, "_proxy") || name == "request_method"
			})
			cmd.Env = append(cmd.Env, "HTTP_PROXY="+tc.variable, file+"="+cases)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := string(out); !strings.Contains(got, "FAIL "+cases+": c: request failed: ") || !strings.Contains(got, tc.want) || strings.Contains(got, "wr0ng") {
				t.Errorf("output %s, want a failure with %q", got, tc.want)
			}
		})
	}
}
