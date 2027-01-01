// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstream

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// testNode is the node.id of the test Node.
const testNode = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"

// testTime is when every test certificate is valid.
func testTime() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// authority is a test CA.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// newKey returns an ECDSA P-256 key.
func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// newAuthority returns a CA named name.
func newAuthority(t *testing.T, name string) authority {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: testTime().Add(-time.Hour), NotAfter: testTime().Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return authority{cert: cert, key: key}
}

// issue returns a leaf of the CA with its CA certificate behind it.
func (a authority) issue(t *testing.T, usage x509.ExtKeyUsage, uris ...*url.URL) *tls.Certificate {
	t.Helper()
	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: testTime().Add(-time.Hour), NotAfter: testTime().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, URIs: uris,
	}, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der, a.cert.Raw}, PrivateKey: key}
}

// pin returns the CA's fingerprint.
func (a authority) pin() string { return capin.Fingerprint(a.cert.Raw) }

// server is an in-process 8091 listener.
type server struct {
	addr           string
	serverCA, node authority
	// mux serves what shares the port with the Control Stream.
	mux *http.ServeMux
}

// handlerFuncs is a Handler of two functions.
type handlerFuncs struct {
	enroll func(ctx context.Context, source string, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error)
	stream func(ctx context.Context, p Peer, s ServerStream) error
}

// Enroll calls enroll.
func (h handlerFuncs) Enroll(ctx context.Context, source string, req *controlv1.EnrollRequest) (*controlv1.EnrollResponse, error) {
	return h.enroll(ctx, source, req)
}

// Stream calls stream.
func (h handlerFuncs) Stream(ctx context.Context, p Peer, s ServerStream) error {
	return h.stream(ctx, p, s)
}

// serve serves h over TLS as port 8091 does, with a server certificate that has
// the URI SANs names.
func serve(t *testing.T, h Handler, names ...*url.URL) server {
	t.Helper()
	s := server{serverCA: newAuthority(t, "server CA"), node: newAuthority(t, "node CA"), mux: http.NewServeMux()}
	pool := x509.NewCertPool()
	pool.AddCert(s.node.cert)
	s.mux.Handle(NewHandler(h))
	protos := new(http.Protocols)
	protos.SetHTTP2(true)
	srv := &http.Server{
		Handler: s.mux, Protocols: protos, HTTP2: HTTP2(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, NextProtos: []string{tlsconf.ProtoH2}, Certificates: []tls.Certificate{*s.serverCA.issue(t, x509.ExtKeyUsageServerAuth, names...)},
			ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: pool, Time: testTime,
		},
	}
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ServeTLS(ln, "", "")
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	s.addr = ln.Addr().String()
	return s
}

// client returns a Client of the server; cert is its Node certificate, nil
// for none.
func (s server) client(t *testing.T, cert *tls.Certificate) *Client {
	t.Helper()
	o := ClientOptions{Address: s.addr, ServerCAs: func() []string { return []string{s.serverCA.pin()} }, Clock: clocktest.New(testTime())}
	if cert != nil {
		o.Certificate = func() (*tls.Certificate, error) { return cert, nil }
	}
	c, err := NewClient(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// nodeCertificate returns the test Node's certificate.
func (s server) nodeCertificate(t *testing.T) *tls.Certificate {
	t.Helper()
	return s.node.issue(t, x509.ExtKeyUsageClientAuth, nodecert.Identity{Cluster: "prod", NodeID: testNode}.URI())
}
