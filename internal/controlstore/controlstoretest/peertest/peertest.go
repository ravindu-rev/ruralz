// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package peertest supports the tests of what speaks on port 8092 of Ruralz
// Control: the peer CA beside a disjoint Node CA (TB-11), peer certificates
// of replicas and relays, and bounded waits.
package peertest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// WaitBound bounds every wait of these tests on the real clock.
const WaitBound = 30 * time.Second

// PKI is the disjoint peer CA and Node CA of TB-11.
type PKI struct {
	Peer, Node *pki.CA
}

// validity is the certificate lifetime of these tests: around both the fake
// clocks and the real one.
func validity() (time.Time, time.Time) {
	return time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
}

// NewPKI returns the two CAs.
func NewPKI(t testing.TB) *PKI {
	t.Helper()
	ca := func(name string) *pki.CA {
		nb, na := validity()
		c, err := pki.NewCA(pki.CAOptions{CommonName: name, NotBefore: nb, NotAfter: na})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	return &PKI{Peer: ca("Ruralz Test Peer CA"), Node: ca("Ruralz Test Node CA")}
}

// Leaf issues a certificate from ca for 127.0.0.1 with the given URI SANs.
func Leaf(t testing.TB, ca *pki.CA, uris ...string) tls.Certificate {
	t.Helper()
	return Issue(t, ca, pki.LeafOptions{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, URIs: uris})
}

// Issue issues a certificate from ca with o, which is valid as the others are
// where o does not say when.
func Issue(t testing.TB, ca *pki.CA, o pki.LeafOptions) tls.Certificate {
	t.Helper()
	nb, na := validity()
	if o.NotBefore.IsZero() {
		o.NotBefore = nb
	}
	if o.NotAfter.IsZero() {
		o.NotAfter = na
	}
	o.CommonName = "peer"
	l, err := ca.Issue(o)
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Cert issues the peer certificate of id in role.
func (p *PKI) Cert(t testing.TB, role controlstore.Role, id controlstore.ServerID) tls.Certificate {
	t.Helper()
	u, err := controlstore.PeerURI(role, id)
	if err != nil {
		t.Fatal(err)
	}
	return Leaf(t, p.Peer, u.String())
}

// Replica issues the peer certificate of a replica.
func (p *PKI) Replica(t testing.TB, id controlstore.ServerID) tls.Certificate {
	t.Helper()
	return p.Cert(t, controlstore.RoleReplica, id)
}

// ReplicaAt issues the peer certificate of a replica that advertises a name
// instead of 127.0.0.1.
func (p *PKI) ReplicaAt(t testing.TB, id controlstore.ServerID, host string) tls.Certificate {
	t.Helper()
	u, err := controlstore.PeerURI(controlstore.RoleReplica, id)
	if err != nil {
		t.Fatal(err)
	}
	return Issue(t, p.Peer, pki.LeafOptions{DNSNames: []string{host}, URIs: []string{u.String()}})
}

// Relay issues the peer certificate of a relay.
func (p *PKI) Relay(t testing.TB, id controlstore.ServerID) tls.Certificate {
	t.Helper()
	return p.Cert(t, controlstore.RoleRelay, id)
}

// Source is the peernet.TLSSource of one process.
type Source struct {
	cert tls.Certificate
	pool *x509.CertPool
}

// Source returns the credentials that cert makes on 8092.
func (p *PKI) Source(cert tls.Certificate) Source { return Source{cert: cert, pool: p.Peer.Pool()} }

// Certificate returns the certificate.
func (s Source) Certificate() (*tls.Certificate, error) { return &s.cert, nil }

// PeerCAs returns the pool.
func (s Source) PeerCAs() *x509.CertPool { return s.pool }

// Context bounds a step of a test.
func Context(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), WaitBound)
	t.Cleanup(cancel)
	return ctx
}

// WaitFor polls cond until it holds or WaitBound passes.
func WaitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(WaitBound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		pause := time.NewTimer(5 * time.Millisecond)
		<-pause.C
	}
}
