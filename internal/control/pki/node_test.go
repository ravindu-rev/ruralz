// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pki

import (
	"crypto/elliptic"
	"crypto/x509"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/nodecert"
)

// TestIssueNode: a Node's certificate names only its URI, is valid 30 days
// for client authentication under the Node CA alone, takes nothing but the
// key from the CSR, and has its own serial each time.
func TestIssueNode(t *testing.T) {
	a, _ := rig(t)
	id := nodecert.Identity{Cluster: "prod-eu-west", NodeID: "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"}
	if _, err := a.IssueNode(csr(t, elliptic.P256()), id); err == nil {
		t.Error("IssueNode before the CAs exist passed")
	}
	if err := a.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	cert, err := a.IssueNode(csr(t, elliptic.P256()), id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	if got, err := nodecert.Of(cert); err != nil || got != id {
		t.Errorf("the certificate names %v, %v, want %v", got, err, id)
	}
	if !cert.NotAfter.Equal(now.Add(30*24*time.Hour)) || !IssuedAt(cert).Equal(now) || !cert.NotBefore.Before(now) {
		t.Errorf("valid from %v to %v, issued at %v", cert.NotBefore, cert.NotAfter, IssuedAt(cert))
	}
	if len(cert.DNSNames)+len(cert.IPAddresses)+len(cert.EmailAddresses) != 0 || cert.Subject.CommonName != id.NodeID {
		t.Errorf("the certificate names %v %v %v %v beside its URI", cert.DNSNames, cert.IPAddresses, cert.EmailAddresses, cert.Subject)
	}
	verify := func(kind string, usage x509.ExtKeyUsage) error {
		pool, err := a.Pool(kind)
		if err != nil {
			t.Fatal(err)
		}
		_, err = cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: now.Add(time.Hour)})
		return err
	}
	if err := verify(KindNode, x509.ExtKeyUsageClientAuth); err != nil {
		t.Errorf("the certificate does not verify under the Node CA: %v", err)
	}
	if verify(KindNode, x509.ExtKeyUsageServerAuth) == nil {
		t.Error("a Node certificate authenticates a server")
	}
	if verify(KindPeer, x509.ExtKeyUsageClientAuth) == nil {
		t.Error("a Node certificate verifies under the peer CA")
	}
	again, err := a.IssueNode(csr(t, elliptic.P256()), id)
	if err != nil {
		t.Fatal(err)
	}
	if again.SerialNumber.Cmp(cert.SerialNumber) == 0 {
		t.Error("two certificates share a serial")
	}
}

// TestIssueNodeRefuses an identity no certificate may name and a key that
// is not ECDSA P-256.
func TestIssueNodeRefuses(t *testing.T) {
	a, _ := rig(t)
	if err := a.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	good := nodecert.Identity{Cluster: "prod", NodeID: "01J9ZK3M7Q8R2T4V6X8Y0A1B2C"}
	for name, tc := range map[string]struct {
		id    nodecert.Identity
		curve elliptic.Curve
	}{
		"a Cluster with a colon": {id: nodecert.Identity{Cluster: "prod:x", NodeID: good.NodeID}, curve: elliptic.P256()},
		"no ULID":                {id: nodecert.Identity{Cluster: "prod", NodeID: "node-1"}, curve: elliptic.P256()},
		"a P-384 key":            {id: good, curve: elliptic.P384()},
	} {
		if cert, err := a.IssueNode(csr(t, tc.curve), tc.id); err == nil {
			t.Errorf("%s: IssueNode issued %v", name, cert.URIs)
		}
	}
	forged := csr(t, elliptic.P256())
	forged[len(forged)-1] ^= 1
	if _, err := a.IssueNode(forged, good); err == nil {
		t.Error("a forged CSR was signed")
	}
}
