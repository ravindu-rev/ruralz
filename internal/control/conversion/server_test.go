// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package conversion

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
)

// webhookName is the name the API server verifies.
const webhookName = "ruralz-control-webhook.gateways.svc"

// certificateOf returns a certificate for webhookName.
func certificateOf(t *testing.T, ca *pki.CA) *tls.Certificate {
	t.Helper()
	leaf, err := ca.Server(webhookName)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := leaf.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return &cert
}

// serveWebhook serves h on 127.0.0.1 and returns its address.
func serveWebhook(t *testing.T, h *Webhook, certificate func() (*tls.Certificate, error)) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv, limited := h.Server(ln, certificate, slog.DiscardHandler)
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(limited, "", "") }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	return ln.Addr().String()
}

// clientOf is the API server's client of a webhook: it trusts the CAs of the
// definition and verifies the Service's name.
func clientOf(t *testing.T, roots *x509.CertPool, more func(*tls.Config)) *http.Client {
	t.Helper()
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: webhookName, NextProtos: []string{"h2", "http/1.1"}}
	if more != nil {
		more(cfg)
	}
	tr := &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true, DisableKeepAlives: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

// answerOf is what a request got.
type answerOf struct {
	status int
	proto  string
	tls    *tls.ConnectionState
}

// convertOne sends a request and reads its answer to the end.
func convertOne(t *testing.T, c *http.Client, addr, header string) (answerOf, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+addr+Path+"?timeout=30s", strings.NewReader(reviewOf("u", beta, stored(alpha, "Route", "a"))))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if header != "" {
		req.Header.Set("X-Filler", header)
	}
	resp, err := c.Do(req)
	if err != nil {
		return answerOf{}, err
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Error(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Error(err)
	}
	return answerOf{resp.StatusCode, resp.Proto, resp.TLS}, nil
}

// The webhook speaks HTTP/1.1 over TLS 1.3, asks for no client certificate,
// and shows the certificate it holds at the time, which a renewal replaces
// without a restart; while it holds none, no connection comes about.
func TestServer(t *testing.T) {
	ca, err := pki.NewCA(pki.CAOptions{CommonName: "Server CA"})
	if err != nil {
		t.Fatal(err)
	}
	var held atomic.Pointer[tls.Certificate]
	none := errors.New("no certificate yet")
	addr := serveWebhook(t, NewWebhook(WebhookOptions{Converters: versions.All()}), func() (*tls.Certificate, error) {
		if c := held.Load(); c != nil {
			return c, nil
		}
		return nil, none
	})
	c := clientOf(t, ca.Pool(), nil)
	if _, err := convertOne(t, c, addr, ""); err == nil {
		t.Error("a webhook without a certificate answers")
	}
	for range 2 {
		cert := certificateOf(t, ca)
		held.Store(cert)
		got, err := convertOne(t, c, addr, "")
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case got.status != http.StatusOK || got.proto != "HTTP/1.1" || got.tls.Version != tls.VersionTLS13:
			t.Errorf("answer = %d %s over TLS %x, want 200 HTTP/1.1 over TLS 1.3", got.status, got.proto, got.tls.Version)
		case !got.tls.PeerCertificates[0].Equal(cert.Leaf) && cert.Leaf != nil:
			t.Error("the webhook shows another certificate than the one it holds")
		}
	}
	asked := false
	c = clientOf(t, ca.Pool(), func(cfg *tls.Config) {
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			asked = true
			return new(tls.Certificate), nil
		}
	})
	if _, err := convertOne(t, c, addr, ""); err != nil || asked {
		t.Errorf("the webhook asks for a client certificate: %t, %v", asked, err)
	}
	if _, err := convertOne(t, clientOf(t, ca.Pool(), func(cfg *tls.Config) { cfg.MaxVersion = tls.VersionTLS12 }), addr, ""); err == nil {
		t.Error("the webhook speaks TLS 1.2")
	}
	got, err := convertOne(t, clientOf(t, ca.Pool(), nil), addr, strings.Repeat("x", 2*MaxHeaderBytes))
	if err != nil || got.status != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("answer to a header past the bound = %d, %v, want 431", got.status, err)
	}
}

// The server gives every step its time.
func TestServerTimes(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv, limited := NewWebhook(WebhookOptions{}).Server(ln, nil, slog.DiscardHandler)
	if err := limited.Close(); err != nil {
		t.Error(err)
	}
	if srv.ReadHeaderTimeout != 10*time.Second || srv.ReadTimeout != 15*time.Second || srv.WriteTimeout != 30*time.Second ||
		srv.IdleTimeout != 2*time.Minute || srv.MaxHeaderBytes != 16<<10 {
		t.Errorf("the server's bounds are %s, %s, %s, %s and %d bytes", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout, srv.MaxHeaderBytes)
	}
}

// memListener accepts the connections a test sends.
type memListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	default:
	}
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *memListener) Close() error { close(l.done); return nil }
func (*memListener) Addr() net.Addr { return &net.TCPAddr{} }

// The connections are bounded: the next one is accepted once another closed,
// which counts once however often it is closed. Close ends an Accept that
// waits for either.
func TestLimit(t *testing.T) {
	inner := &memListener{conns: make(chan net.Conn, 8), done: make(chan struct{})}
	ln := limit(inner, 2)
	for range 4 {
		c, peer := net.Pipe()
		inner.conns <- c
		t.Cleanup(func() { _ = peer.Close() })
	}
	accept := func() net.Conn {
		t.Helper()
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	first, second := accept(), accept()
	third := make(chan net.Conn)
	go func() {
		c, _ := ln.Accept()
		third <- c
	}()
	select {
	case <-third:
		t.Fatal("a third connection is accepted")
	default:
	}
	if len(inner.conns) != 2 {
		t.Fatalf("%d connections wait, want 2", len(inner.conns))
	}
	_, _ = first.Close(), first.Close()
	c := <-third
	if len(ln.(*limited).slots) != 2 {
		t.Errorf("%d places are taken, want 2", len(ln.(*limited).slots))
	}
	ended := make(chan error)
	go func() {
		_, err := ln.Accept()
		ended <- err
	}()
	if err := ln.Close(); err != nil {
		t.Error(err)
	}
	if err := <-ended; !errors.Is(err, net.ErrClosed) {
		t.Errorf("an Accept that waited ends with %v", err)
	}
	_, _ = second.Close(), c.Close()
	if n := len(ln.(*limited).slots); n != 0 {
		t.Errorf("%d places are taken after every connection closed", n)
	}
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) || len(ln.(*limited).slots) != 0 {
		t.Errorf("Accept of a closed listener = %v with %d places taken", err, len(ln.(*limited).slots))
	}
}
