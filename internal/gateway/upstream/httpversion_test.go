// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/h3"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// version is one way to reach an Upstream: its httpVersion, with tls or
// without, and the protocol its server then sees.
type version struct {
	name  string
	value v1alpha1.UpstreamHTTPVersion
	tls   bool
	proto string
}

// versions returns every way. What Upstream.spec says about timeouts,
// retries, breakers, bulkheads, health checks and TLS means the same under
// each (docs/architecture/07-multi-protocol.md "Upstream HTTP versions").
func versions() []version {
	return []version{
		{"auto in cleartext", v1alpha1.UpstreamHTTPVersionAuto, false, "HTTP/1.1"},
		{"auto with tls", v1alpha1.UpstreamHTTPVersionAuto, true, "HTTP/2.0"},
		{"h2c", v1alpha1.UpstreamHTTPVersionH2C, false, "HTTP/2.0"},
		{"http3", v1alpha1.UpstreamHTTPVersionHTTP3, true, "HTTP/3.0"},
	}
}

// eachVersion runs f for every version that pick chooses.
func eachVersion(t *testing.T, pick func(version) bool, f func(t *testing.T, v version)) {
	t.Helper()
	for _, v := range versions() {
		if pick == nil || pick(v) {
			t.Run(v.name, func(t *testing.T) { f(t, v) })
		}
	}
}

// multiplexed picks the versions that share a connection among requests, and
// encrypted those with tls.
func multiplexed(v version) bool { return v.proto != "HTTP/1.1" }
func encrypted(v version) bool   { return v.tls }

// endpointOptions change a server before it starts.
type endpointOptions struct {
	// streams is how many requests a client may have open on a connection;
	// 0 leaves the server's default.
	streams int
	// clientCAs makes the server require a client certificate.
	clientCAs *pki.CA
	// ca issues the server's certificate; nil makes a CA for it.
	ca *pki.CA
}

// endpoint is a server that speaks one version.
type endpoint struct {
	*server
	v  version
	ca *pki.CA
}

// newEndpoint starts a loopback server that speaks v and nothing else.
func newEndpoint(t *testing.T, v version, h http.HandlerFunc, o endpointOptions) *endpoint {
	t.Helper()
	if o.ca == nil {
		o.ca = newCA(t)
	}
	e := &endpoint{server: &server{}, v: v, ca: o.ca}
	record := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.record(r)
		h(w, r)
	})
	leaf, err := o.ca.Server("127.0.0.1", "orders.internal")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := leaf.ServerTLS(o.clientCAs)
	if err != nil {
		t.Fatal(err)
	}
	if v.value == v1alpha1.UpstreamHTTPVersionHTTP3 {
		var lc net.ListenConfig
		pc, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http3.Server{Handler: record, TLSConfig: http3.ConfigureTLSConfig(cfg), QUICConfig: &quic.Config{MaxIncomingStreams: int64(o.streams)}}
		var wg sync.WaitGroup
		wg.Go(func() { _ = srv.Serve(pc) })
		t.Cleanup(func() {
			_ = srv.Close()
			_ = pc.Close()
			wg.Wait()
		})
		e.addr = pc.LocalAddr().String()
		return e
	}
	s := httptest.NewUnstartedServer(record)
	s.Config.HTTP2 = &http.HTTP2Config{MaxConcurrentStreams: o.streams}
	// Refused connections are expected; keep them out of the test output.
	s.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	if v.tls {
		s.EnableHTTP2 = v.proto == "HTTP/2.0"
		s.TLS = cfg
		s.StartTLS()
	} else {
		if v.value == v1alpha1.UpstreamHTTPVersionH2C {
			s.Config.Protocols = new(http.Protocols)
			s.Config.Protocols.SetUnencryptedHTTP2(true)
		}
		s.Start()
	}
	t.Cleanup(s.Close)
	e.Server, e.addr = s, s.Listener.Addr().String()
	return e
}

// newCA returns a CA.
func newCA(t *testing.T) *pki.CA {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// upstream returns the Upstream orders with e as its Endpoint and no retry.
func (e *endpoint) upstream() *v1alpha1.Upstream {
	u := newUpstream("orders", e.addr)
	u.Spec.HTTPVersion = ptr(e.v.value)
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
	if e.v.tls {
		u.Spec.TLS = &v1alpha1.UpstreamTLS{CACertificate: secretValue(caRef())}
	}
	return u
}

// secrets returns a store with the CA of e.
func (e *endpoint) secrets() secretStore { return secretStore{caRef(): e.ca.CertPEM} }

// secretValue returns the configuration's reference to r.
func secretValue(r secret.Ref) *v1alpha1.SecretValue {
	return &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: r.Provider, Name: r.Name}}
}

// wantLegError fails unless err is the leg's error of one attempt with the
// given code and kind.
func wantLegError(t *testing.T, err error, code string, kind resilience.Kind) {
	t.Helper()
	var le *LegError
	if !errors.As(err, &le) || codeOf(err) != code || le.Kind != kind || le.Attempts != 1 {
		t.Errorf("Leg = %v, want %s of kind %v after 1 attempt", err, code, kind)
	}
}

// connections returns how many Upstream connections m counts, by state.
func (m *metrics) connections() (active, idle int64) {
	return m.pool[emit.PoolActive].get(), m.pool[emit.PoolIdle].get()
}

// waitConnections waits until m counts the given connections.
func (m *metrics) waitConnections(t *testing.T, active, idle int64) {
	t.Helper()
	defer func() {
		if t.Failed() {
			a, i := m.connections()
			t.Logf("%d connections active and %d idle, want %d and %d", a, i, active, idle)
		}
	}()
	waitFor(t, "the connection counts", func() bool {
		a, i := m.connections()
		return a == active && i == idle
	})
}

// TestHTTPVersionMessage: a request reaches its Endpoint in the version of
// its Upstream and in no other, and what it and its response carry is the same
// under each: target, fields, content, trailers and early hints.
func TestHTTPVersionMessage(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		content := strings.Repeat("0123456789", 20_000)
		var trailer atomic.Value
		srv := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Link", "</a.css>")
			w.WriteHeader(http.StatusEarlyHints)
			w.Header().Del("Link")
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read the request: %v", err)
			}
			trailer.Store(r.Trailer.Get("X-Checksum"))
			w.Header().Set("Trailer", "X-End")
			w.Header().Set("X-Answer", "a")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(b)
			w.Header().Set("X-End", "over")
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})

		fields := http.Header{"X-Checksum": nil}
		q := &body.Request{}
		q.SetStream(&fillAtEOF{r: strings.NewReader(content), t: fields}, -1, 1<<20)
		hints := &hintsRecorder{}
		var reached atomic.Bool
		o := outbound(exchange(http.MethodPost, "/v1/a%2Fb"), nil)
		o.Body, o.Trailer, o.Via, o.Hints, o.Reached = q, fields, "1.1 ruralz", hints, &reached
		r, err := f.upstream(s, "orders").Leg(t.Context(), o, Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		if active, idle := met.connections(); active != 1 || idle != 0 {
			t.Errorf("%d connections active and %d idle while the body is open, want 1 and 0", active, idle)
		}
		if got := readAll(t, r); got != content || r.Status != http.StatusCreated || r.Header.Get("X-Answer") != "a" {
			t.Errorf("status %d, %d bytes, header %v", r.Status, len(got), r.Header)
		}
		end, ok := r.Body.(interface{ Trailer() http.Header })
		if !ok || end.Trailer().Get("X-End") != "over" {
			t.Errorf("the response's trailer is missing (%v)", ok)
		}
		met.waitConnections(t, 0, 1)

		got := srv.last()
		if got.Proto != v.proto || (got.TLS != nil) != v.tls || got.Host != srv.addr || got.RequestURI != "/v1/a%2Fb" {
			t.Errorf("the Endpoint got %s with TLS %v, Host %s, target %s", got.Proto, got.TLS != nil, got.Host, got.RequestURI)
		}
		for name, want := range map[string]string{"Via": "1.1 ruralz", "User-Agent": "client/1.0", "Upgrade": "", "Http2-Settings": "", "Connection": ""} {
			if g := strings.Join(got.Header.Values(name), ","); g != want {
				t.Errorf("the Endpoint got %s = %q, want %q", name, g, want)
			}
		}
		if got := trailer.Load(); got != "late" {
			t.Errorf("the Endpoint got the trailer %q, want late", got)
		}
		if got := hints.list(); !slices.Equal(got, []string{"</a.css> #1"}) {
			t.Errorf("relayed the hints %q", got)
		}
		if a := met.attempts.list(); !slices.Equal(a, []string{"201"}) || !reached.Load() {
			t.Errorf("attempts = %v, reached: %v", a, reached.Load())
		}
	})
}

// TestHTTPVersionWithoutContent: a response without content by its method or
// status ends at once, whatever length it declares, keeps that length and
// frees its attempt.
func TestHTTPVersionWithoutContent(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		srv := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/none":
				w.WriteHeader(http.StatusNoContent)
			case "/same":
				w.Header().Set("Content-Length", "1234")
				w.WriteHeader(http.StatusNotModified)
			default:
				w.Header().Set("Content-Length", "1234")
				w.WriteHeader(http.StatusOK)
			}
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})
		same := "1234"
		if v.proto == "HTTP/1.1" {
			// The server's net/http leaves the field out of a 304.
			same = ""
		}
		for _, tt := range []struct {
			method, path string
			status       int
			length       string
		}{
			{http.MethodHead, "/", http.StatusOK, "1234"},
			{http.MethodGet, "/same", http.StatusNotModified, same},
			{http.MethodGet, "/none", http.StatusNoContent, ""},
		} {
			r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(tt.method, tt.path), nil), Target{})
			if err != nil {
				t.Fatalf("%s %s: %v", tt.method, tt.path, err)
			}
			if b := readAll(t, r); b != "" || r.Status != tt.status || r.Header.Get("Content-Length") != tt.length {
				t.Errorf("%s %s: status %d, %q, Content-Length %q", tt.method, tt.path, r.Status, b, r.Header.Get("Content-Length"))
			}
			met.waitConnections(t, 0, 1)
		}
	})
}

// silentUDP is a UDP socket that takes datagrams and answers none; got
// receives a value for each.
func silentUDP(t *testing.T) (c net.PacketConn, got <-chan net.Addr) {
	t.Helper()
	var lc net.ListenConfig
	c, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan net.Addr, 64)
	var wg sync.WaitGroup
	wg.Go(func() {
		b := make([]byte, 1500)
		for {
			_, from, err := c.ReadFrom(b)
			if err != nil {
				return
			}
			select {
			case ch <- from:
			default:
			}
		}
	})
	t.Cleanup(func() {
		_ = c.Close()
		wg.Wait()
	})
	return c, ch
}

// received waits for a datagram on got and returns where it came from.
func received(t *testing.T, got <-chan net.Addr) net.Addr {
	t.Helper()
	select {
	case from := <-got:
		return from
	case <-time.After(10 * time.Second):
		t.Fatal("no datagram came")
		return nil
	}
}

// http3Upstream returns an HTTP/3 Upstream orders at addr without retries.
func http3Upstream(addr string) *v1alpha1.Upstream {
	u := newUpstream("orders", addr)
	u.Spec.HTTPVersion = ptr(v1alpha1.UpstreamHTTPVersionHTTP3)
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
	u.Spec.TLS = &v1alpha1.UpstreamTLS{}
	return u
}

// TestHTTPVersionNoFallback: an Endpoint that speaks another version fails the
// attempt, and gets no request in the version it speaks.
func TestHTTPVersionNoFallback(t *testing.T) {
	for _, tt := range []struct {
		name           string
		speaks         version
		configured     v1alpha1.UpstreamHTTPVersion
		configuredCode string
	}{
		{"h2c to HTTP/1.1", versions()[0], v1alpha1.UpstreamHTTPVersionH2C, "RZ-UP-004"},
		{"h2c to TLS", versions()[1], v1alpha1.UpstreamHTTPVersionH2C, "RZ-UP-004"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := newEndpoint(t, tt.speaks, status(http.StatusOK, ""), endpointOptions{})
			f := newFixture(t)
			met := newMetrics()
			u := srv.upstream()
			u.Spec.HTTPVersion, u.Spec.TLS = ptr(tt.configured), nil
			s := f.compile(nil, Config{Upstream: u, Metrics: met.m})
			_, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
			wantLegError(t, err, tt.configuredCode, resilience.KindReset)
			if a := met.attempts.list(); !slices.Equal(a, []string{"reset"}) {
				t.Errorf("attempts = %v, want [reset]", a)
			}
			srv.mu.Lock()
			defer srv.mu.Unlock()
			for _, r := range srv.reqs {
				// net/http's HTTP/1.1 server hands the preface of HTTP/2 to
				// its handler as the request PRI *.
				if r.Method != "PRI" {
					t.Errorf("the Endpoint got %s %s", r.Method, r.RequestURI)
				}
			}
		})
	}
	t.Run("http3 to TLS over TCP", func(t *testing.T) {
		// The Endpoint's UDP port is silent.
		udp, got := silentUDP(t)
		srv := newEndpoint(t, versions()[1], status(http.StatusOK, ""), endpointOptions{})
		f := newFixture(t)
		f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if network == "udp" {
				address = udp.LocalAddr().String()
			}
			return f.dial.dial(ctx, network, address)
		}})
		met := newMetrics()
		u := srv.upstream()
		u.Spec.HTTPVersion = ptr(v1alpha1.UpstreamHTTPVersionHTTP3)
		s := f.compile(srv.secrets(), Config{Upstream: u, Metrics: met.m})
		ch := goLeg(t.Context(), f.upstream(s, "orders"), outbound(exchange(http.MethodGet, "/"), nil))
		received(t, got)
		f.clk.Advance(time.Second)
		wantLegError(t, await(t, ch).err, "RZ-UP-001", resilience.KindConnect)
		if srv.hits.Load() != 0 {
			t.Errorf("the Endpoint got %d requests, want 0", srv.hits.Load())
		}
	})
}

// TestHTTPVersionConnectTimeout: a server that stays silent on UDP for
// connectTimeout fails the attempt as error kind connect.
func TestHTTPVersionConnectTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout *v1alpha1.Duration
		want    time.Duration
	}{
		{"default 1s", nil, time.Second},
		{"configured 3s", dur(3 * time.Second), 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			udp, got := silentUDP(t)
			f := newFixture(t)
			met := newMetrics()
			u := http3Upstream(udp.LocalAddr().String())
			u.Spec.ConnectTimeout = tc.timeout
			s := f.compile(nil, Config{Upstream: u, Metrics: met.m})
			var reached atomic.Bool
			o := outbound(exchange(http.MethodGet, "/"), nil)
			o.Reached = &reached
			ch := goLeg(t.Context(), f.upstream(s, "orders"), o)
			received(t, got)
			f.clk.Advance(tc.want - time.Nanosecond)
			notReturned(t, ch, "connectTimeout")
			f.clk.Advance(time.Nanosecond)
			wantLegError(t, await(t, ch).err, "RZ-UP-001", resilience.KindConnect)
			if a := met.attempts.list(); !slices.Equal(a, []string{"connect"}) || reached.Load() {
				t.Errorf("attempts = %v, want [connect]; reached: %v", a, reached.Load())
			}
			met.waitConnections(t, 0, 0)
		})
	}
}

// TestHTTPVersionHandshakeTimeout: a server that answered on UDP has
// tls.handshakeTimeout from its first answer to complete the handshake,
// whatever is left of connectTimeout, and fails it as error kind tls.
func TestHTTPVersionHandshakeTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout *v1alpha1.Duration
		want    time.Duration
	}{
		{"default 2s", nil, 2 * time.Second},
		{"configured 5s", dur(5 * time.Second), 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			udp, got := silentUDP(t)
			f := newFixture(t)
			met := newMetrics()
			u := http3Upstream(udp.LocalAddr().String())
			u.Spec.TLS.HandshakeTimeout = tc.timeout
			s := f.compile(nil, Config{Upstream: u, Metrics: met.m})
			ch := goLeg(t.Context(), f.upstream(s, "orders"), outbound(exchange(http.MethodGet, "/"), nil))
			from := received(t, got)
			f.clk.Advance(time.Second - time.Nanosecond)
			armed := f.clk.Pending()
			if _, err := udp.WriteTo([]byte("no handshake"), from); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the handshake's bound", func() bool { return f.clk.Pending() == armed+1 })
			f.clk.Advance(tc.want - time.Nanosecond)
			notReturned(t, ch, "tls.handshakeTimeout")
			f.clk.Advance(time.Nanosecond)
			res := await(t, ch)
			wantLegError(t, res.err, "RZ-UP-002", resilience.KindTLS)
			if !errors.Is(res.err, h3.ErrHandshakeTimeout) {
				t.Errorf("Leg = %v, want the handshake timeout as its cause", res.err)
			}
			if a := met.attempts.list(); !slices.Equal(a, []string{"tls"}) {
				t.Errorf("attempts = %v, want [tls]", a)
			}
		})
	}
}

// TestHTTPVersionDialsEachAddress: a dial over UDP goes through the addresses
// of an Endpoint until a server answers, and the handshake with that server
// decides, as over TCP.
func TestHTTPVersionDialsEachAddress(t *testing.T) {
	v := versions()[3]
	good := newEndpoint(t, v, status(http.StatusOK, ""), endpointOptions{})
	other := newEndpoint(t, v, status(http.StatusOK, ""), endpointOptions{})
	const refused = "127.0.0.1:1"
	for _, tt := range []struct {
		name  string
		addrs []string
		kind  resilience.Kind
		code  string
		dials int
	}{
		{"the first refuses", []string{refused, good.addr}, resilience.KindNone, "", 1},
		{"every one refuses", []string{refused, refused}, resilience.KindConnect, "RZ-UP-001", 0},
		{"the first has another certificate", []string{other.addr, good.addr}, resilience.KindTLS, "RZ-UP-002", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, refused)
			s := f.compile(good.secrets(), Config{Upstream: good.upstream()})
			st, ok := f.upstream(s, "orders").rt.lookup(good.addr)
			if !ok {
				t.Fatal("no Endpoint")
			}
			n := *st.net.Load()
			n.addrs = nil
			for _, a := range tt.addrs {
				n.addrs = append(n.addrs, netip.MustParseAddrPort(a))
			}
			st.net.Store(&n)
			r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
			switch {
			case tt.code != "":
				wantLegError(t, err, tt.code, tt.kind)
			case err != nil:
				t.Errorf("Leg: %v", err)
			default:
				readAll(t, r)
			}
			if got := f.dial.count(good.addr); got != tt.dials {
				t.Errorf("%d dials to the last address, want %d", got, tt.dials)
			}
		})
	}
}

// TestHTTPVersionTLS: the TLS settings of an Upstream mean the same over TCP
// and QUIC: the server is verified, the name is the SNI, and the client
// certificate is presented. Over QUIC a server that refuses the client's
// certificate, which TLS 1.3 tells only after the client's part of the
// handshake, fails it as error kind tls all the same; over TCP its refusal may
// be lost in the reset of the connection.
func TestHTTPVersionTLS(t *testing.T) {
	eachVersion(t, encrypted, func(t *testing.T, v version) {
		clients := newCA(t)
		leaf, err := clients.Client("gateway")
		if err != nil {
			t.Fatal(err)
		}
		srv := newEndpoint(t, v, status(http.StatusOK, "secure"), endpointOptions{clientCAs: clients})
		crt := secret.Ref{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/client.crt"}
		key := secret.Ref{Provider: v1alpha1.SecretProviderFile, Name: "/etc/ruralz/client.key"}
		secrets := srv.secrets()
		secrets[crt], secrets[key] = leaf.ChainPEM, leaf.KeyPEM
		type handshake struct {
			name string
			tls  *v1alpha1.UpstreamTLS
			ok   bool
		}
		tests := []handshake{
			{"mutual", &v1alpha1.UpstreamTLS{SNI: "orders.internal", CACertificate: secretValue(caRef()), ClientCertificate: secretValue(crt), ClientKey: secretValue(key)}, true},
			{"another name", &v1alpha1.UpstreamTLS{SNI: "billing.internal", CACertificate: secretValue(caRef()), ClientCertificate: secretValue(crt), ClientKey: secretValue(key)}, false},
			{"untrusted", &v1alpha1.UpstreamTLS{ClientCertificate: secretValue(crt), ClientKey: secretValue(key)}, false},
		}
		if v.proto == "HTTP/3.0" {
			tests = append(tests, handshake{"no client certificate", &v1alpha1.UpstreamTLS{CACertificate: secretValue(caRef())}, false})
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				f := newFixture(t)
				met := newMetrics()
				u := srv.upstream()
				u.Spec.TLS = tt.tls
				s := f.compile(secrets, Config{Upstream: u, Metrics: met.m})
				before := srv.hits.Load()
				r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodPost, "/"), nil), Target{})
				if !tt.ok {
					wantLegError(t, err, "RZ-UP-002", resilience.KindTLS)
					if a := met.attempts.list(); !slices.Equal(a, []string{"tls"}) || srv.hits.Load() != before {
						t.Errorf("attempts = %v, want [tls]; %d requests came through", a, srv.hits.Load()-before)
					}
					return
				}
				if err != nil {
					t.Fatalf("Leg: %v", err)
				}
				if b := readAll(t, r); b != "secure" {
					t.Errorf("body = %q", b)
				}
				got := srv.last().TLS
				if got.ServerName != "orders.internal" || len(got.PeerCertificates) == 0 || got.PeerCertificates[0].Subject.CommonName != "gateway" {
					t.Errorf("the server saw the name %q and %d certificates", got.ServerName, len(got.PeerCertificates))
				}
				if got.Version != tls.VersionTLS13 {
					t.Errorf("TLS version %x, want TLS 1.3", got.Version)
				}
			})
		}
	})
}

// TestHTTPVersionStreamLimit: a request over the stream limit of the server
// opens another connection instead of waiting for the one before.
func TestHTTPVersionStreamLimit(t *testing.T) {
	eachVersion(t, multiplexed, func(t *testing.T, v version) {
		release := make(chan struct{})
		stop := sync.OnceFunc(func() { close(release) })
		srv := newEndpoint(t, v, blocking(release), endpointOptions{streams: 1})
		t.Cleanup(stop)
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})
		up := f.upstream(s, "orders")
		var held []<-chan legResult
		for i := range int64(3) {
			held = append(held, goLeg(t.Context(), up, outbound(exchange(http.MethodGet, "/"), nil)))
			waitFor(t, "the request", func() bool {
				// A server that gives no stream over QUIC is found out by a
				// short wait.
				f.clk.Advance(time.Millisecond)
				return srv.hits.Load() == i+1
			})
		}
		if active, idle := met.connections(); active != 3 || idle != 0 {
			t.Errorf("%d connections active and %d idle for 3 requests, want 3 and 0", active, idle)
		}
		stop()
		for _, ch := range held {
			if res := await(t, ch); res.err != nil {
				t.Errorf("Leg: %v", res.err)
			} else {
				readAll(t, res.r)
			}
		}
		met.waitConnections(t, 0, 3)
	})
}

// TestHTTPVersionHotReload: a Hot Reload that changes httpVersion reaches the
// Endpoint in the new version at once, while the attempts of the old one
// finish, and their connections close with the last of them; one that only
// spells out the default keeps them.
func TestHTTPVersionHotReload(t *testing.T) {
	for _, tt := range []struct {
		name     string
		from, to version
	}{
		{"auto to h2c", versions()[0], versions()[2]},
		{"h2c to auto", versions()[2], versions()[0]},
		{"auto to http3", versions()[1], versions()[3]},
		{"http3 to auto", versions()[3], versions()[1]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			stop := sync.OnceFunc(func() { close(release) })
			first := newEndpoint(t, tt.from, blocking(release), endpointOptions{})
			t.Cleanup(stop)
			f := newFixture(t)
			met := newMetrics()
			u := first.upstream()
			if tt.from.value == v1alpha1.UpstreamHTTPVersionAuto {
				u.Spec.HTTPVersion = nil
			}
			a := f.compile(first.secrets(), Config{Upstream: u, Metrics: met.m})
			ch := goLeg(t.Context(), f.upstream(a, "orders"), outbound(exchange(http.MethodGet, "/old"), nil))
			waitFor(t, "the first request", func() bool { return first.hits.Load() == 1 })

			if tt.from.value == v1alpha1.UpstreamHTTPVersionAuto {
				same := f.compile(first.secrets(), Config{Upstream: first.upstream(), Metrics: met.m})
				if poolOf(t, f, same, first.addr) != poolOf(t, f, a, first.addr) {
					t.Error("httpVersion auto does not keep the pool of an Upstream without one")
				}
				if err := same.Close(); err != nil {
					t.Fatal(err)
				}
			}

			// The Endpoint keeps its address and speaks both versions, each
			// on a port of its own, which the pool's dialer is told.
			second := newEndpoint(t, tt.to, status(http.StatusOK, "new"), endpointOptions{ca: first.ca})
			u = first.upstream()
			u.Spec.HTTPVersion = ptr(tt.to.value)
			b := f.compile(first.secrets(), Config{Upstream: u, Metrics: met.m})
			if poolOf(t, f, b, first.addr) == poolOf(t, f, a, first.addr) {
				t.Fatal("the reload kept the pool of the other version")
			}
			st, ok := f.upstream(b, "orders").rt.lookup(first.addr)
			if !ok {
				t.Fatal("no Endpoint")
			}
			n := *st.net.Load()
			n.addrs = []netip.AddrPort{netip.MustParseAddrPort(second.addr)}
			st.net.Store(&n)
			r, err := f.upstream(b, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/new"), nil), Target{})
			if err != nil {
				t.Fatalf("Leg after the reload: %v", err)
			}
			if got := readAll(t, r); got != "new" || second.last().Proto != tt.to.proto {
				t.Errorf("got %q over %s, want new over %s", got, second.last().Proto, tt.to.proto)
			}

			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			met.waitConnections(t, 1, 1)
			stop()
			if res := await(t, ch); res.err != nil {
				t.Errorf("the attempt of the old Revision ended with %v", res.err)
			} else if got := readAll(t, res.r); got != "ok" || first.last().Proto != tt.from.proto {
				t.Errorf("the attempt of the old Revision got %q over %s", got, first.last().Proto)
			}
			met.waitConnections(t, 0, 1)
		})
	}
}

// TestHTTPVersionResponseHeaderCap: a response header block over 256 KiB fails
// the attempt as a protocol error under every version.
func TestHTTPVersionResponseHeaderCap(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		srv := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			size := 200 << 10
			if r.URL.Path == "/large" {
				size = 300 << 10
			}
			w.Header().Set("X-Big", strings.Repeat("v", size))
			w.WriteHeader(http.StatusOK)
		}, endpointOptions{})
		f := newFixture(t)
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream()})
		r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
		if err != nil {
			t.Fatalf("Leg with a header under the bound: %v", err)
		}
		readAll(t, r)
		_, err = f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/large"), nil), Target{})
		wantLegError(t, err, "RZ-UP-004", resilience.KindReset)
	})
}

// TestHTTPVersionRequestBodyFails: a client body that fails while an attempt
// sends it ends the attempt with the client's fault under every version, and
// the Endpoint never takes the request as complete.
func TestHTTPVersionRequestBodyFails(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		var complete atomic.Int64
		srv := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err == nil {
				complete.Add(1)
			}
			w.WriteHeader(http.StatusOK)
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})
		broken := errors.New("the client's body broke")
		for _, tt := range []struct {
			name  string
			body  io.Reader
			limit int64
			code  string
			err   error
		}{
			{"over the limit", strings.NewReader(strings.Repeat("x", 4096)), 1024, "RZ-RT-003", nil},
			{"broken", io.MultiReader(strings.NewReader(strings.Repeat("x", 2048)), iotest.ErrReader(broken)), 1 << 20, "", ErrClientBody},
		} {
			o := outbound(exchange(http.MethodPut, "/orders"), nil)
			q := &body.Request{}
			q.SetStream(tt.body, -1, tt.limit)
			o.Body = q
			_, err := f.upstream(s, "orders").Leg(t.Context(), o, Target{})
			if err == nil || codeOf(err) != tt.code || (tt.err != nil && !errors.Is(err, tt.err)) {
				t.Errorf("%s: Leg = %v, want code %q", tt.name, err, tt.code)
			}
		}
		if a := met.attempts.list(); len(a) != 0 {
			t.Errorf("attempts counted = %v, want none", a)
		}
		if n := complete.Load(); n != 0 {
			t.Errorf("the Endpoint took %d requests as complete", n)
		}
	})
}

// TestHTTPVersionAttemptTimeout: an attempt without response headers in time
// is reset, and its Endpoint sees it end.
func TestHTTPVersionAttemptTimeout(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		ended := make(chan struct{}, 1)
		srv := newEndpoint(t, v, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			ended <- struct{}{}
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		u := srv.upstream()
		u.Spec.Retries.PerTryTimeout = dur(time.Second)
		s := f.compile(srv.secrets(), Config{Upstream: u, Metrics: met.m})
		ch := goLeg(t.Context(), f.upstream(s, "orders"), outbound(exchange(http.MethodGet, "/"), nil))
		waitFor(t, "the attempt", func() bool { return srv.hits.Load() == 1 })
		f.clk.Advance(time.Second)
		wantLegError(t, await(t, ch).err, "RZ-UP-003", resilience.KindTimeout)
		signaled(t, "the end of the request at the Endpoint", ended)
	})
}

// TestHTTPVersionReset: an Endpoint that ends the exchange before the response
// fails the attempt as a reset, and one that does so within the response cuts
// its content.
func TestHTTPVersionReset(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		srv := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/within" {
				_, _ = io.WriteString(w, "begin")
				_ = http.NewResponseController(w).Flush()
			}
			panic(http.ErrAbortHandler)
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})
		_, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodPost, "/before"), nil), Target{})
		wantLegError(t, err, "RZ-UP-004", resilience.KindReset)
		r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodPost, "/within"), nil), Target{})
		if err != nil {
			// The reset may overtake the response header over QUIC.
			wantLegError(t, err, "RZ-UP-004", resilience.KindReset)
			return
		}
		if b, err := io.ReadAll(r.Body); err == nil {
			t.Errorf("read %q to its end, want an error", b)
		}
		_ = r.Body.Close()
	})
}

// TestHTTPVersionRetry: a request whose attempt was reset goes again, with its
// whole body, and counts two attempts, under every version.
func TestHTTPVersionRetry(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		var n atomic.Int64
		srv := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil || n.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
			_, _ = w.Write(b)
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		u := srv.upstream()
		u.Spec.Retries.Attempts = ptr[int32](1)
		s := f.compile(srv.secrets(), Config{Upstream: u, Metrics: met.m})
		o := outbound(exchange(http.MethodPut, "/orders/42"), nil)
		o.Body = gatedBody(t, "quantity=2")
		r, err := f.upstream(s, "orders").Leg(t.Context(), o, Target{})
		if err != nil {
			t.Fatalf("Leg: %v", err)
		}
		if b := readAll(t, r); b != "quantity=2" || r.Attempts != 2 {
			t.Errorf("the second attempt sent %q, want the whole body; %d attempts, want 2", b, r.Attempts)
		}
		if a := met.attempts.list(); !slices.Equal(a, []string{"reset", "200"}) {
			t.Errorf("attempts = %v, want [reset 200]", a)
		}
	})
}

// TestHTTPVersionHealthCheck: active checks probe the Endpoint in the version
// of its Upstream.
func TestHTTPVersionHealthCheck(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		srv := newEndpoint(t, v, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "down")
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		u := srv.upstream()
		u.Spec.HealthCheck = &v1alpha1.HealthCheck{Active: &v1alpha1.ActiveHealthCheck{Path: ptr("/healthz"), UnhealthyThreshold: ptr[int32](1)}}
		s := f.compile(srv.secrets(), Config{Upstream: u, Metrics: met.m})
		runManager(t, f.m)
		waitFor(t, "the failed probe", func() bool { return met.eject[emit.EjectActive].get() == 1 })
		if f.upstream(s, "orders").rt.tracker.Status(f.clk.Now())[0].Healthy {
			t.Error("the Endpoint is healthy after a failed probe")
		}
		if got := srv.last(); got.Method != http.MethodGet || got.URL.Path != "/healthz" || got.Proto != v.proto {
			t.Errorf("probe = %s %s over %s, want GET /healthz over %s", got.Method, got.URL.Path, got.Proto, v.proto)
		}
	})
}

// TestHTTPVersionMirror: a mirror leg sends its copy in the version of the
// mirror Upstream.
func TestHTTPVersionMirror(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		var got atomic.Value
		srv := newEndpoint(t, v, func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got.Store(string(b))
			w.WriteHeader(http.StatusOK)
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})
		if err := s.Mirror(t.Context(), "orders", &snapshot.MirrorCopy{Request: mirrorRequest(http.MethodPut, "order=42"), Deadline: epoch().Add(15 * time.Second)}); err != nil {
			t.Fatalf("Mirror: %v", err)
		}
		if b := got.Load(); b != "order=42" || srv.last().Proto != v.proto {
			t.Errorf("the mirror got %q over %s, want order=42 over %s", b, srv.last().Proto, v.proto)
		}
		met.waitConnections(t, 0, 1)
	})
}

// TestHTTPVersionEgressGuard: the egress guard refuses a denied address over
// UDP before a datagram leaves.
func TestHTTPVersionEgressGuard(t *testing.T) {
	srv := newEndpoint(t, versions()[3], status(http.StatusOK, ""), endpointOptions{})
	silent, got := silentUDP(t)
	for _, tc := range []struct {
		allow, addr, code string
	}{
		{"", silent.LocalAddr().String(), "RZ-UP-001"},
		{"127.0.0.0/8", srv.addr, ""},
	} {
		t.Run("allow="+tc.allow, func(t *testing.T) {
			g, err := egress.ParseAllow(tc.allow)
			if err != nil {
				t.Fatal(err)
			}
			f := newFixture(t)
			f.m = NewManager(Options{Clock: f.clk, Rand: lowSource{}, Guard: g})
			u := srv.upstream()
			u.Spec.Endpoints[0].Address = tc.addr
			s := f.compile(srv.secrets(), Config{Upstream: u})
			r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
			if tc.code != "" {
				wantLegError(t, err, tc.code, resilience.KindConnect)
				if !errors.Is(err, egress.ErrDenied) || len(got) != 0 {
					t.Errorf("Leg = %v, want ErrDenied; %d datagrams left", err, len(got))
				}
				return
			}
			if err != nil {
				t.Fatalf("Leg: %v", err)
			}
			readAll(t, r)
		})
	}
}

// pipe is one connection of an in-memory network, a stream or, since a write
// is one read of the other end, a path of datagrams. A silent one loses what
// either end sends.
type pipe struct {
	net.Conn
	silent *atomic.Bool
}

func (p pipe) Write(b []byte) (int, error) {
	if p.silent.Load() {
		return len(b), nil
	}
	return p.Conn.Write(b)
}

// ReadFrom and WriteTo make a server's end a net.PacketConn of one peer.
func (p pipe) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := p.Read(b)
	return n, p.RemoteAddr(), err
}

func (p pipe) WriteTo(b []byte, _ net.Addr) (int, error) { return p.Write(b) }

// LocalAddr and RemoteAddr return addresses quic-go takes for those of UDP.
func (pipe) LocalAddr() net.Addr  { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (pipe) RemoteAddr() net.Addr { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2} }

// pipeListener accepts the one connection c.
type pipeListener struct {
	c      chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipe{}.LocalAddr() }

// pipeServer is a server that speaks one version at the far end of an in-memory
// network, for tests on a simulated clock.
type pipeServer struct {
	v    version
	ca   *pki.CA
	near net.Conn
	// silent loses what either end sends.
	silent atomic.Bool
	// stop closes the server and both ends of its one connection.
	stop func()
}

// newPipeServer starts a server that speaks v and has the handler h. The test
// has turned off quic-go's warning, which would tell that a pipe has no socket
// buffer.
func newPipeServer(t *testing.T, v version, h http.HandlerFunc) *pipeServer {
	t.Helper()
	p := &pipeServer{v: v, ca: newCA(t)}
	leaf, err := p.ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	near, far := net.Pipe()
	p.near = near
	var wg sync.WaitGroup
	var srv io.Closer
	if v.value == v1alpha1.UpstreamHTTPVersionHTTP3 {
		s := &http3.Server{Handler: h, TLSConfig: http3.ConfigureTLSConfig(cfg)}
		wg.Go(func() { _ = s.Serve(pipe{far, &p.silent}) })
		srv = s
	} else {
		ln := &pipeListener{c: make(chan net.Conn, 1), closed: make(chan struct{})}
		ln.c <- pipe{far, &p.silent}
		s := &http.Server{Handler: h, TLSConfig: cfg, ReadHeaderTimeout: time.Hour, Protocols: new(http.Protocols)}
		s.Protocols.SetHTTP2(v.tls)
		s.Protocols.SetUnencryptedHTTP2(!v.tls)
		wg.Go(func() {
			if v.tls {
				_ = s.ServeTLS(ln, "", "")
			} else {
				_ = s.Serve(ln)
			}
		})
		srv = s
	}
	p.stop = func() {
		_, _, _ = srv.Close(), near.Close(), far.Close()
		wg.Wait()
	}
	return p
}

// upstream returns the Upstream orders whose Endpoint is the server.
func (p *pipeServer) upstream(t *testing.T, met *metrics, check *v1alpha1.HealthCheck) *Upstream {
	t.Helper()
	f := &fixture{t: t}
	f.m = NewManager(Options{Clock: clock.Real(), Rand: lowSource{}, Dial: func(context.Context, string, string) (net.Conn, error) {
		return pipe{p.near, &p.silent}, nil
	}})
	u := (&endpoint{server: &server{addr: "127.0.0.1:8443"}, v: p.v}).upstream()
	u.Spec.HealthCheck = check
	return f.upstream(f.compile(secretStore{caRef(): p.ca.CertPEM}, Config{Upstream: u, Metrics: met.m}), "orders")
}

// TestHTTPVersionPing: a connection whose server falls silent is pinged after
// 1 s and closed once the ping went unanswered for healthCheck.pingTimeout. Its
// attempt is a reset, and its Endpoint is ejected as one that cannot be
// reached: past the ejection cap, which spares the only Endpoint.
func TestHTTPVersionPing(t *testing.T) {
	eachVersion(t, multiplexed, func(t *testing.T, v version) {
		t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
		synctest.Test(t, func(t *testing.T) {
			srv := newPipeServer(t, v, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
			met := newMetrics()
			u := srv.upstream(t, met, &v1alpha1.HealthCheck{
				PingTimeout: dur(3 * time.Second),
				Passive:     &v1alpha1.PassiveHealthCheck{ConsecutiveErrors: ptr[int32](1)},
			})
			o := outbound(exchange(http.MethodGet, "/"), nil)
			o.Deadline = time.Now().Add(time.Minute)
			ch := goLeg(t.Context(), u, o)

			// A server that answers its pings keeps a request without a
			// response as long as its deadlines last.
			time.Sleep(10*time.Second + 500*time.Millisecond)
			select {
			case res := <-ch:
				t.Fatalf("Leg returned while the server answered pings: %v", res.err)
			default:
			}
			srv.silent.Store(true)
			since := time.Now()
			res := <-ch
			wantLegError(t, res.err, "RZ-UP-004", resilience.KindReset)
			// The last ping was answered less than 1 s before.
			if d := time.Since(since); d < 3*time.Second || d > 4*time.Second+100*time.Millisecond {
				t.Errorf("the connection closed %v after its server fell silent, want 3s to 4s", d)
			}
			if n := met.eject[emit.EjectPassive].get(); n != 1 {
				t.Errorf("%d ejections after a ping went unanswered, want 1", n)
			}
			synctest.Wait()
			if active, idle := met.connections(); active != 0 || idle != 0 {
				t.Errorf("%d connections active and %d idle, want none", active, idle)
			}
			srv.stop()
		})
	})
}

// TestHTTPVersionResponseAhead: an Endpoint gets 256 KiB of a response out
// before somebody reads it, the rest as it is read, and responses that nobody
// reads do not hold up another one on their connection.
func TestHTTPVersionResponseAhead(t *testing.T) {
	const size, piece = 5 << 20, 4 << 10
	eachVersion(t, multiplexed, func(t *testing.T, v version) {
		t.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "true")
		synctest.Test(t, func(t *testing.T) {
			var sent [8]atomic.Int64
			srv := newPipeServer(t, v, func(w http.ResponseWriter, r *http.Request) {
				i, err := strconv.Atoi(r.URL.Path[1:])
				if err != nil {
					return
				}
				for range size / piece {
					n, err := w.Write(make([]byte, piece))
					if sent[i].Add(int64(n)); err != nil {
						return
					}
				}
			})
			u := srv.upstream(t, newMetrics(), nil)
			get := func(path string) *snapshot.UpstreamResponse {
				o := outbound(exchange(http.MethodGet, path), nil)
				o.Deadline = time.Now().Add(time.Hour)
				r, err := u.Leg(t.Context(), o, Target{})
				if err != nil {
					t.Fatalf("Leg: %v", err)
				}
				return r
			}
			var waiting []*snapshot.UpstreamResponse
			for i := range sent {
				waiting = append(waiting, get("/"+strconv.Itoa(i)))
			}
			time.Sleep(time.Second)
			for i := range sent {
				// The server's net/http holds up to a piece, and quic-go a packet.
				if n := sent[i].Load(); n < 256<<10-piece || n > 256<<10+2*piece {
					t.Errorf("the Endpoint got %d bytes of the response %d out, want 256 KiB", n, i)
				}
			}
			if b := readAll(t, get("/none")); b != "" {
				t.Errorf("got %q", b)
			}
			for i, r := range waiting {
				if b := readAll(t, r); len(b) != size {
					t.Errorf("read %d bytes of the response %d, want %d", len(b), i, size)
				}
			}
			srv.stop()
		})
	})
}

// TestHTTPVersionIdleTimeout: a connection of every version closes after 90 s
// without an attempt, on the clock of the Manager under http3.
func TestHTTPVersionIdleTimeout(t *testing.T) {
	srv := newEndpoint(t, versions()[3], status(http.StatusOK, ""), endpointOptions{})
	f := newFixture(t)
	met := newMetrics()
	s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})
	r, err := f.upstream(s, "orders").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
	if err != nil {
		t.Fatal(err)
	}
	readAll(t, r)
	met.waitConnections(t, 0, 1)
	f.clk.Advance(IdleConnTimeout - time.Nanosecond)
	time.Sleep(20 * time.Millisecond)
	if _, idle := met.connections(); idle != 1 {
		t.Errorf("%d idle connections before the idle time is over, want 1", idle)
	}
	f.clk.Advance(time.Nanosecond)
	met.waitConnections(t, 0, 0)
}

// TestHTTPVersionCanceled: a leg the caller cancels ends the attempt at its
// Endpoint under every version.
func TestHTTPVersionCanceled(t *testing.T) {
	eachVersion(t, nil, func(t *testing.T, v version) {
		ended := make(chan struct{}, 1)
		srv := newEndpoint(t, v, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			ended <- struct{}{}
		}, endpointOptions{})
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(srv.secrets(), Config{Upstream: srv.upstream(), Metrics: met.m})
		ctx, cancel := context.WithCancel(t.Context())
		ch := goLeg(ctx, f.upstream(s, "orders"), outbound(exchange(http.MethodGet, "/"), nil))
		waitFor(t, "the attempt", func() bool { return srv.hits.Load() == 1 })
		cancel()
		if res := await(t, ch); !errors.Is(res.err, context.Canceled) {
			t.Errorf("Leg = %v, want the caller's cancellation", res.err)
		}
		signaled(t, "the end of the request at the Endpoint", ended)
		if a := met.attempts.list(); len(a) != 0 {
			t.Errorf("attempts = %v, want none", a)
		}
	})
}
