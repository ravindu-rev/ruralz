// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tlsconf

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
)

// TestClientFromPEM checks a client configuration from PEM content against a
// server that asks for a client certificate: the name it sends and verifies,
// the certificates it trusts, and the one it shows.
func TestClientFromPEM(t *testing.T) {
	ca, clients, stranger := newCA(t, "server-ca"), newCA(t, "client-ca"), newCA(t, "stranger-ca")
	srv := ca.issue(t, leafOpts{cn: "api", dns: []string{"api.shop.example"}, ips: []net.IP{net.IPv4(127, 0, 0, 1)}})
	pair, err := tls.X509KeyPair(srv.certPEM, srv.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	server := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: clients.pool()}
	client := clients.issue(t, leafOpts{cn: "runner", eku: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	for _, tc := range []struct {
		name string
		spec PEMSpec
		// sni and shown are what the server saw, for a handshake that
		// succeeds.
		sni, shown string
		fails      bool
	}{
		{"the host", PEMSpec{Host: "API.shop.example.", CACertificate: ca.pem}, "api.shop.example", "", false},
		{"an address", PEMSpec{Host: "127.0.0.1", CACertificate: ca.pem}, "", "", false},
		{"sni before the host", PEMSpec{Host: "gateway.example", SNI: "api.shop.example", CACertificate: ca.pem}, "api.shop.example", "", false},
		{"a client certificate", PEMSpec{Host: "api.shop.example", CACertificate: ca.pem, ClientCertificate: client.certPEM, ClientKey: client.keyPEM}, "api.shop.example", "runner", false},
		{"one CA of several", PEMSpec{Host: "api.shop.example", CACertificate: slices.Concat(stranger.pem, ca.pem)}, "api.shop.example", "", false},
		{"another host", PEMSpec{Host: "gateway.example", CACertificate: ca.pem}, "", "", true},
		{"another sni", PEMSpec{Host: "api.shop.example", SNI: "gateway.example", CACertificate: ca.pem}, "", "", true},
		{"another CA", PEMSpec{Host: "api.shop.example", CACertificate: stranger.pem}, "", "", true},
		{"the system roots", PEMSpec{Host: "api.shop.example"}, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ClientFromPEM(tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.InsecureSkipVerify || cfg.MinVersion != tls.VersionTLS12 || !slices.Equal(cfg.CipherSuites, TLS12Suites()) || (cfg.RootCAs == nil) != (tc.spec.CACertificate == nil) {
				t.Errorf("the configuration is not that of Client with the CA certificate: %+v", cfg)
			}
			cr, sr := handshake(t, server, cfg)
			if tc.fails {
				if _, ok := errors.AsType[*tls.CertificateVerificationError](cr.err); !ok {
					t.Errorf("the handshake ended with %v, want a server that is not trusted", cr.err)
				}
				return
			}
			if cr.err != nil || sr.err != nil {
				t.Fatalf("handshake: %v, %v", cr.err, sr.err)
			}
			shown := ""
			if certs := sr.state.PeerCertificates; len(certs) > 0 {
				shown = certs[0].Subject.CommonName
			}
			if sr.state.ServerName != tc.sni || shown != tc.shown {
				t.Errorf("the server saw the name %q and the certificate %q, want %q and %q", sr.state.ServerName, shown, tc.sni, tc.shown)
			}
		})
	}
}

// TestClientFromPEMRefuses checks that content that forms no client
// configuration is refused with the error of its kind, which repeats none of
// it.
func TestClientFromPEMRefuses(t *testing.T) {
	ca := newCA(t, "ca")
	client, other, weak := ca.issue(t, leafOpts{cn: "a"}), ca.issue(t, leafOpts{cn: "b"}), ca.issue(t, leafOpts{cn: "c", key: "p224"})
	const junk = "s3cr3t-canary"
	broken := append([]byte("-----BEGIN CERTIFICATE-----\nczNjcjN0LWNhbmFyeQ==\n-----END CERTIFICATE-----\n"), ca.pem...)
	for _, tc := range []struct {
		name string
		spec PEMSpec
		want error
	}{
		{"a CA certificate that is no PEM", PEMSpec{CACertificate: []byte(junk)}, ErrCABundle},
		{"an empty CA certificate", PEMSpec{CACertificate: []byte{}}, ErrCABundle},
		{"a CA certificate that does not parse", PEMSpec{CACertificate: broken}, ErrCABundle},
		{"a client certificate that is no PEM", PEMSpec{ClientCertificate: []byte(junk), ClientKey: client.keyPEM}, ErrNoCertificate},
		{"a key that is no PEM", PEMSpec{ClientCertificate: client.certPEM, ClientKey: []byte(junk)}, ErrKeyPair},
		{"the key of another certificate", PEMSpec{ClientCertificate: client.certPEM, ClientKey: other.keyPEM}, ErrKeyPair},
		{"a key of a type that no Node accepts", PEMSpec{ClientCertificate: weak.certPEM, ClientKey: weak.keyPEM}, ErrKeyType},
		{"a certificate without its key", PEMSpec{ClientCertificate: client.certPEM}, nil},
		{"a key without its certificate", PEMSpec{ClientKey: client.keyPEM}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.Host = "api.shop.example"
			cfg, err := ClientFromPEM(tc.spec)
			if err == nil || cfg != nil {
				t.Fatalf("ClientFromPEM = %v, %v, want an error", cfg, err)
			}
			if tc.want == nil {
				if err.Error() != "tlsconf: a client certificate and its key come together" {
					t.Errorf("the error is %q", err)
				}
			} else if !errors.Is(err, tc.want) {
				t.Errorf("the error is %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), junk) || bytes.Contains([]byte(err.Error()), []byte("BEGIN")) {
				t.Errorf("the error %q repeats the content", err)
			}
		})
	}
}
