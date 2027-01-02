// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package capin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"strings"
	"testing"
	"time"
)

// proto is the test's ALPN protocol.
const proto = "h2"

func TestClient(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, caKey := pinnedCA(t, now)
	other, _ := pinnedCA(t, now)
	leaf := pinnedLeaf(t, now, ca, caKey, x509.ExtKeyUsageServerAuth)
	client := pinnedLeaf(t, now, ca, caKey, x509.ExtKeyUsageClientAuth)
	cases := []struct {
		name  string
		chain []*x509.Certificate
		pins  []string
		at    time.Time
		ok    bool
	}{
		{"the pinned CA", []*x509.Certificate{leaf, ca}, []string{Fingerprint(ca.Raw)}, now, true},
		{"one of two pins", []*x509.Certificate{leaf, ca}, []string{Fingerprint(other.Raw), Fingerprint(ca.Raw)}, now, true},
		{"no certificate", nil, []string{Fingerprint(ca.Raw)}, now, false},
		{"no CA in the chain", []*x509.Certificate{leaf}, []string{Fingerprint(ca.Raw)}, now, false},
		{"the leaf's own fingerprint", []*x509.Certificate{leaf}, []string{Fingerprint(leaf.Raw)}, now, false},
		{"another CA", []*x509.Certificate{leaf, ca}, []string{Fingerprint(other.Raw)}, now, false},
		{"a pinned CA that did not sign the leaf", []*x509.Certificate{leaf, other}, []string{Fingerprint(other.Raw)}, now, false},
		{"no pin", []*x509.Certificate{leaf, ca}, nil, now, false},
		{"an expired leaf", []*x509.Certificate{leaf, ca}, []string{Fingerprint(ca.Raw)}, now.Add(2 * time.Hour), false},
		{"a client certificate", []*x509.Certificate{client, ca}, []string{Fingerprint(ca.Raw)}, now, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := Client(func() []string { return c.pins }, func() time.Time { return c.at }, proto)
			if err := cfg.VerifyConnection(tls.ConnectionState{PeerCertificates: c.chain}); (err == nil) != c.ok {
				t.Errorf("VerifyConnection = %v, want accepted %t", err, c.ok)
			}
		})
	}
	if cfg := Client(nil, nil, proto); cfg.MinVersion != tls.VersionTLS13 || len(cfg.NextProtos) != 1 || cfg.NextProtos[0] != proto {
		t.Errorf("Client = TLS %x with %q, want TLS 1.3 with %q", cfg.MinVersion, cfg.NextProtos, proto)
	}
}

// TestClientOf: with the CAs at hand a server is taken whether its chain holds
// them or not, and a CA that only the chain holds counts for nothing.
func TestClientOf(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, caKey := pinnedCA(t, now)
	other, otherKey := pinnedCA(t, now)
	leaf := pinnedLeaf(t, now, ca, caKey, x509.ExtKeyUsageServerAuth)
	client := pinnedLeaf(t, now, ca, caKey, x509.ExtKeyUsageClientAuth)
	stranger := pinnedLeaf(t, now, other, otherKey, x509.ExtKeyUsageServerAuth)
	cas := x509.NewCertPool()
	cas.AddCert(ca)
	for _, c := range []struct {
		name  string
		chain []*x509.Certificate
		at    time.Time
		ok    bool
	}{
		{"the leaf alone", []*x509.Certificate{leaf}, now, true},
		{"the leaf and the CA", []*x509.Certificate{leaf, ca}, now, true},
		{"no certificate", nil, now, false},
		{"a leaf of another CA", []*x509.Certificate{stranger, other}, now, false},
		{"a leaf of another CA beside this one", []*x509.Certificate{stranger, ca}, now, false},
		{"an expired leaf", []*x509.Certificate{leaf}, now.Add(2 * time.Hour), false},
		{"a leaf of the future", []*x509.Certificate{leaf}, now.Add(-2 * time.Hour), false},
		{"a client certificate", []*x509.Certificate{client}, now, false},
	} {
		cfg := ClientOf(func() *x509.CertPool { return cas }, func() time.Time { return c.at }, proto)
		if err := cfg.VerifyConnection(tls.ConnectionState{PeerCertificates: c.chain}); (err == nil) != c.ok {
			t.Errorf("%s: VerifyConnection = %v, want accepted %t", c.name, err, c.ok)
		}
	}
	none := ClientOf(func() *x509.CertPool { return nil }, func() time.Time { return now }, proto)
	if err := none.VerifyConnection(tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf, ca}}); err == nil || !strings.Contains(err.Error(), "no CA") {
		t.Errorf("without a CA: VerifyConnection = %v, want that there is none", err)
	}
	if cfg := ClientOf(nil, nil, proto); cfg.MinVersion != tls.VersionTLS13 || len(cfg.NextProtos) != 1 || cfg.NextProtos[0] != proto {
		t.Errorf("ClientOf = TLS %x with %q, want TLS 1.3 with %q", cfg.MinVersion, cfg.NextProtos, proto)
	}
}

// pinnedCA returns a CA valid around now.
func pinnedCA(t *testing.T, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
	}
	return signPinned(t, tmpl, tmpl, key, key), key
}

// pinnedLeaf returns a leaf of the CA for usage, valid for an hour.
func pinnedLeaf(t *testing.T, now time.Time, ca *x509.Certificate, caKey *ecdsa.PrivateKey, usage x509.ExtKeyUsage) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return signPinned(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
	}, ca, key, caKey)
}

// signPinned signs a certificate for key.
func signPinned(t *testing.T, tmpl, parent *x509.Certificate, key, signer *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}
