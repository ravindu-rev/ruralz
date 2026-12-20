// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
)

// rig is an authority over an in-memory Control Store.
func rig(t *testing.T) (*Authority, *controlstoretest.Store) {
	t.Helper()
	clk := clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	store := controlstoretest.New(clk)
	b := make([]byte, keys.KEKSize)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	kek, err := keys.NewKEK(b)
	if err != nil {
		t.Fatal(err)
	}
	c, err := keys.New(keys.Options{Store: store, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	return New(store, c, clk, "01JREPLICA"), store
}

// csr returns a CSR for a fresh key on curve.
func csr(t *testing.T, curve elliptic.Curve) []byte {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "r"}}, k)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// TestBootstrapGeneratesTheCAs: the first bootstrap generates three
// 10-year CAs, each committed with its audit entry; a second changes
// nothing.
func TestBootstrapGeneratesTheCAs(t *testing.T) {
	a, store := rig(t)
	if err := a.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	fps := map[string]string{}
	for _, kind := range Kinds() {
		ca, err := a.CA(kind)
		if err != nil {
			t.Fatal(err)
		}
		if !ca.IsCA || ca.NotAfter.Sub(ca.NotBefore) < CALifetime || !strings.Contains(ca.Subject.CommonName, kind) {
			t.Errorf("%s CA = %v to %v, %s", kind, ca.NotBefore, ca.NotAfter, ca.Subject.CommonName)
		}
		fps[kind] = Fingerprint(ca)
	}
	before := store.Proposals
	if err := a.Bootstrap(t.Context(), nil); err != nil || store.Proposals != before {
		t.Errorf("a second Bootstrap = %v after %d proposals", err, store.Proposals-before)
	}
	var entries []controlstore.AuditEntry
	_ = store.View(func(v controlstore.View) { entries = v.AuditEntries() })
	if len(entries) != 3 || !strings.Contains(string(entries[0].Data), `"action":"control.ca.created"`) || !strings.Contains(string(entries[0].Data), fps[KindNode]) {
		t.Errorf("audit entries = %d, first %s", len(entries), entries[0].Data)
	}
}

// TestBootstrapLoadsSuppliedCAs takes a supplied CA and refuses one whose
// key is not the certified key or which cannot sign certificates.
func TestBootstrapLoadsSuppliedCAs(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mk := func(isCA bool) (*x509.Certificate, *ecdsa.PrivateKey) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: "Operator CA"}, NotBefore: time.Unix(0, 0), NotAfter: time.Date(2040, 1, 1, 0, 0, 0, 0, time.UTC),
			BasicConstraintsValid: true, IsCA: isCA, KeyUsage: x509.KeyUsageCertSign,
		}
		if !isCA {
			tmpl.KeyUsage = x509.KeyUsageDigitalSignature
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		return c, k
	}
	pemKey := func(k *ecdsa.PrivateKey) []byte {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	cert, key := mk(true)
	s := Supplied{CertFile: write("ca.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})), KeyFile: write("ca.key", pemKey(key))}
	a, _ := rig(t)
	if err := a.Bootstrap(t.Context(), map[string]Supplied{KindPeer: s}); err != nil {
		t.Fatal(err)
	}
	if got, err := a.CA(KindPeer); err != nil || !got.Equal(cert) {
		t.Errorf("the peer CA is not the supplied one: %v", err)
	}
	_, other := mk(true)
	leaf, leafKey := mk(false)
	for name, bad := range map[string]Supplied{
		"another key":   {CertFile: s.CertFile, KeyFile: write("other.key", pemKey(other))},
		"a leaf":        {CertFile: write("leaf.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})), KeyFile: write("leaf.key", pemKey(leafKey))},
		"a missing key": {CertFile: s.CertFile, KeyFile: filepath.Join(dir, "absent")},
	} {
		a, _ := rig(t)
		if err := a.Bootstrap(t.Context(), map[string]Supplied{KindNode: bad}); err == nil {
			t.Errorf("%s: Bootstrap passed", name)
		}
	}
}

// TestIssue: a peer certificate names the replica URI and the advertised
// address and serves both ways; a server certificate serves; a CSR of
// another curve or a forged signature is refused.
func TestIssue(t *testing.T) {
	a, _ := rig(t)
	if _, err := a.IssuePeer(csr(t, elliptic.P256()), "01JR", "10.0.0.7:8092"); err == nil {
		t.Error("IssuePeer before the CAs exist passed")
	}
	if err := a.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	der, err := a.IssuePeer(csr(t, elliptic.P256()), "01JR", "10.0.0.7:8092")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := a.Pool(KindPeer)
	if err != nil {
		t.Fatal(err)
	}
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
		if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)}); err != nil {
			t.Errorf("the peer certificate does not verify for %v: %v", usage, err)
		}
	}
	if len(cert.URIs) != 1 || cert.URIs[0].String() != "urn:ruralz:replica:01JR" || len(cert.IPAddresses) != 1 || cert.NotAfter.Sub(cert.NotBefore) < LeafLifetime {
		t.Errorf("the peer certificate names %v %v, valid %v", cert.URIs, cert.IPAddresses, cert.NotAfter.Sub(cert.NotBefore))
	}
	sder, err := a.IssueServer(csr(t, elliptic.P256()), "control.example")
	if err != nil {
		t.Fatal(err)
	}
	server, _ := x509.ParseCertificate(sder)
	if len(server.DNSNames) != 1 || server.DNSNames[0] != "control.example" || len(server.ExtKeyUsage) != 1 {
		t.Errorf("the server certificate names %v with %v", server.DNSNames, server.ExtKeyUsage)
	}
	if _, err := a.IssueServer(csr(t, elliptic.P384()), "control.example"); err == nil {
		t.Error("a P-384 CSR was signed")
	}
	forged := csr(t, elliptic.P256())
	forged[len(forged)-1] ^= 1
	if _, err := a.IssueServer(forged, "control.example"); err == nil {
		t.Error("a forged CSR was signed")
	}
}
