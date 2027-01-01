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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
	pkiTest "github.com/ravindu-rev/ruralz/internal/testkit/pki"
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

// TestIssueRelay: the peer certificate of a relay opens connections as that
// relay and serves none, and its server certificate names its host, itself and
// its Clusters, also as many of them as a relay may have.
func TestIssueRelay(t *testing.T) {
	a, _ := rig(t)
	if err := a.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	const id = "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"
	at := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	parse := func(der []byte, err error) *x509.Certificate {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	verify := func(cert *x509.Certificate, ca, host string, usage x509.ExtKeyUsage) error {
		t.Helper()
		pool, err := a.Pool(ca)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: host, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: at})
		return err
	}
	peer := parse(a.IssueRelay(csr(t, elliptic.P256()), id))
	if got, err := controlstore.PeerIdentityOf(peer); err != nil || got != (controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: id}) {
		t.Errorf("the peer certificate is of %+v, %v", got, err)
	}
	if len(peer.DNSNames)+len(peer.IPAddresses) != 0 || peer.NotAfter.Sub(peer.NotBefore) < LeafLifetime {
		t.Errorf("the peer certificate names the hosts %v %v, and is valid for %s", peer.DNSNames, peer.IPAddresses, peer.NotAfter.Sub(peer.NotBefore))
	}
	if err := verify(peer, KindPeer, "", x509.ExtKeyUsageClientAuth); err != nil {
		t.Errorf("the relay cannot dial with its peer certificate: %v", err)
	}
	if err := verify(peer, KindPeer, "", x509.ExtKeyUsageServerAuth); err == nil {
		t.Error("the peer certificate of a relay serves")
	}

	most := make([]string, controlstore.MaxRelayClusters)
	for i := range most {
		most[i] = fmt.Sprintf("%0253d", i)
	}
	for name, clusters := range map[string][]string{"one Cluster": {"eu"}, "two": {"eu", "us"}, "the most": most} {
		server := parse(a.IssueRelayServer(csr(t, elliptic.P256()), id, "relay.us-east-1.example", clusters))
		if err := verify(server, KindServer, "relay.us-east-1.example", x509.ExtKeyUsageServerAuth); err != nil {
			t.Errorf("%s: a Node refuses the server certificate: %v", name, err)
		}
		if got, ok := relaycert.Of(server); !ok || got.ServerID != id || !slices.Equal(got.Clusters, clusters) {
			t.Errorf("%s: the server certificate names the relay %q and %d Clusters", name, got.ServerID, len(got.Clusters))
		}
	}
	for name, issue := range map[string]func() ([]byte, error){
		"a relay whose ID is none": func() ([]byte, error) { return a.IssueRelay(csr(t, elliptic.P256()), "a/b") },
		"a host that is none": func() ([]byte, error) {
			return a.IssueRelayServer(csr(t, elliptic.P256()), id, "a host", []string{"eu"})
		},
		"another curve": func() ([]byte, error) { return a.IssueRelay(csr(t, elliptic.P384()), id) },
	} {
		if _, err := issue(); err == nil {
			t.Errorf("%s gets a certificate", name)
		}
	}
}

// TestRelayBeneathABoundCA: a server CA that is bound to the URIs of some
// domains certifies no relay, since no Node would accept that certificate.
func TestRelayBeneathABoundCA(t *testing.T) {
	_, files := supplied(t, pkiTest.CAOptions{PermittedURI: []string{"example.com"}})
	a, _ := rig(t)
	if err := a.Bootstrap(t.Context(), map[string]Supplied{KindServer: files}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.IssueRelayServer(csr(t, elliptic.P256()), "01JR", "relay.example", []string{"eu"}); err == nil || !strings.Contains(err.Error(), "certifies no relay") {
		t.Errorf("IssueRelayServer = %v, want a refusal that says why", err)
	}
	if _, err := a.IssueServer(csr(t, elliptic.P256()), "control.example"); err != nil {
		t.Errorf("a replica beneath the same CA: %v", err)
	}
}

// supplied returns a CA of an operator with the name constraints of o, and the
// files that supply it.
func supplied(t *testing.T, o pkiTest.CAOptions) (*pkiTest.CA, Supplied) {
	t.Helper()
	o.NotBefore, o.NotAfter = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)
	ca, err := pkiTest.NewCA(o)
	if err != nil {
		t.Fatal(err)
	}
	s := Supplied{CertFile: filepath.Join(t.TempDir(), "ca.crt"), KeyFile: filepath.Join(t.TempDir(), "ca.key")}
	for name, b := range map[string][]byte{s.CertFile: ca.CertPEM, s.KeyFile: ca.KeyPEM} {
		if err := os.WriteFile(name, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ca, s
}

// The names that a CA with name constraints may certify are those for which a
// client accepts a certificate of it.
func TestPermits(t *testing.T) {
	const api, letters = "ruralz-control-api.gateways.svc", "Ruralz-Control-API.Gateways.SVC"
	names := []string{"localhost", "a.localhost", "svc", api, letters, "ruralz-control-api.edge.svc", "xsvc", "control.example.com"}
	for name, tc := range map[string]struct{ permitted, excluded, want []string }{
		"a CA for every name":            {want: names},
		"a domain":                       {permitted: []string{"svc"}, want: []string{"svc", api, letters, "ruralz-control-api.edge.svc"}},
		"a domain in other letters":      {permitted: []string{"GateWays.Svc"}, want: []string{api, letters}},
		"the names below a domain":       {permitted: []string{".svc"}, want: []string{api, letters, "ruralz-control-api.edge.svc"}},
		"several domains":                {permitted: []string{"example.com", "localhost"}, want: []string{"localhost", "a.localhost", "control.example.com"}},
		"all but a domain":               {excluded: []string{"localhost"}, want: []string{"svc", api, letters, "ruralz-control-api.edge.svc", "xsvc", "control.example.com"}},
		"all but the names below one":    {excluded: []string{".localhost"}, want: []string{"localhost", "svc", api, letters, "ruralz-control-api.edge.svc", "xsvc", "control.example.com"}},
		"a domain but for a part of it":  {permitted: []string{"svc"}, excluded: []string{"edge.svc"}, want: []string{"svc", api, letters}},
		"a domain that is excluded too":  {permitted: []string{"svc"}, excluded: []string{"svc"}},
		"every name, by an empty domain": {permitted: []string{""}, want: names},
		"no name, by an empty domain":    {excluded: []string{""}},
	} {
		t.Run(name, func(t *testing.T) {
			ca, _ := supplied(t, pkiTest.CAOptions{PermittedDNS: tc.permitted, ExcludedDNS: tc.excluded})
			roots := x509.NewCertPool()
			roots.AddCert(ca.Cert)
			for _, host := range names {
				leaf, err := ca.Issue(pkiTest.LeafOptions{DNSNames: []string{host}, Server: true, NotBefore: ca.Cert.NotBefore, NotAfter: ca.Cert.NotAfter})
				if err != nil {
					t.Fatal(err)
				}
				_, err = leaf.Cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: host, CurrentTime: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)})
				want := slices.Contains(tc.want, host)
				if got := Permits(ca.Cert, host); got != want || (err == nil) != want {
					t.Errorf("Permits(%s) = %t, and a client says %v, want %t", host, got, err, want)
				}
			}
		})
	}
}

// A server certificate names the replica's host first and then those of the
// other names that the CA may certify, so that it verifies for each name in it.
func TestIssueServerNames(t *testing.T) {
	const host, api = "ruralz-control-0.ruralz-control-peers.gateways.svc", "ruralz-control-api.gateways.svc"
	for name, tc := range map[string]struct {
		ca    pkiTest.CAOptions
		host  string
		names []string
		want  []string
	}{
		"no other name":             {host: host, want: []string{host}},
		"two other names":           {host: host, names: []string{api, "localhost"}, want: []string{host, api, "localhost"}},
		"an address and a name":     {host: "10.0.0.7", names: []string{"localhost"}, want: []string{"10.0.0.7", "localhost"}},
		"a CA for the cluster":      {ca: pkiTest.CAOptions{PermittedDNS: []string{"svc"}}, host: host, names: []string{api, "localhost"}, want: []string{host, api}},
		"a CA for the replicas":     {ca: pkiTest.CAOptions{PermittedDNS: []string{"ruralz-control-peers.gateways.svc"}}, host: host, names: []string{api, "localhost"}, want: []string{host}},
		"a CA that keeps one out":   {ca: pkiTest.CAOptions{ExcludedDNS: []string{api}}, host: host, names: []string{api, "localhost"}, want: []string{host, "localhost"}},
		"another that is no name":   {host: host, names: []string{"a name"}},
		"a host that is no name":    {host: "a name", names: []string{"localhost"}},
		"another that is an ending": {host: host, names: []string{".svc"}},
	} {
		t.Run(name, func(t *testing.T) {
			ca, files := supplied(t, tc.ca)
			a, _ := rig(t)
			if err := a.Bootstrap(t.Context(), map[string]Supplied{KindServer: files}); err != nil {
				t.Fatal(err)
			}
			der, err := a.IssueServer(csr(t, elliptic.P256()), tc.host, tc.names...)
			if tc.want == nil {
				if err == nil {
					t.Error("the certificate is issued")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			leaf, err := x509.ParseCertificate(der)
			if err != nil {
				t.Fatal(err)
			}
			got := slices.Clone(leaf.DNSNames)
			for _, ip := range leaf.IPAddresses {
				got = append([]string{ip.String()}, got...)
			}
			if !slices.Equal(got, tc.want) || leaf.Subject.CommonName != tc.host {
				t.Errorf("the certificate of %s names %v, want %v", leaf.Subject.CommonName, got, tc.want)
			}
			roots := x509.NewCertPool()
			roots.AddCert(ca.Cert)
			for _, name := range tc.want {
				if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, CurrentTime: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC)}); err != nil {
					t.Errorf("a client that calls %s: %v", name, err)
				}
			}
		})
	}
}
