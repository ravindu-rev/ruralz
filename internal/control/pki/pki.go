// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pki is the certificate authority of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Certificates and
// replica join"): three ECDSA P-256 CAs, the Node CA, the 8091 server CA
// and the 8092 peer CA, which the first serve of an empty Control Store
// generates, valid CALifetime, or loads from process configuration's ca
// settings. Each CA's key is sealed under the key-encryption key and its
// certificate kept in the Control Store, committed with its audit entry in
// one entry. The leader issues every replica's 8092 peer certificate, for a
// Control Store that the replicas keep over Raft, naming
// urn:ruralz:replica:<server ID> and its advertised host, and its
// 8091, 8090 and 8093 server certificates, each valid LeafLifetime, for a key
// that never leaves the replica; a regional relay's peer certificate, naming
// urn:ruralz:relay:<server ID> alone, and its 8091 server certificate, which
// also names its Clusters; and every Node's client certificate,
// naming urn:ruralz:node:<Cluster>:<node.id>, valid NodeLifetime, for a key
// that never leaves the Node.
package pki

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
)

// The CA kinds.
const (
	KindNode   = "node"
	KindServer = "server"
	KindPeer   = "peer"
)

// Kinds returns the CA kinds in bootstrap order.
func Kinds() []string { return []string{KindNode, KindServer, KindPeer} }

// Lifetimes (targets).
const (
	// CALifetime is a generated CA's validity.
	CALifetime = 10 * 365 * 24 * time.Hour
	// LeafLifetime is a replica certificate's validity.
	LeafLifetime = 90 * 24 * time.Hour
	// NodeLifetime is a Node client certificate's validity.
	NodeLifetime = 30 * 24 * time.Hour
)

// backdate is how long before its issue a certificate is valid, so a peer
// whose clock runs behind the leader's accepts a new one.
const backdate = time.Minute

// IssuedAt returns when a certificate of this authority was issued.
func IssuedAt(cert *x509.Certificate) time.Time { return cert.NotBefore.Add(backdate) }

// purposeCA is the sealed-key purpose of CA keys.
const purposeCA = "ca"

// bucketPKI holds the CA certificates.
const bucketPKI = "pki"

// Keys is what the authority needs of key custody.
type Keys interface {
	SealOp(purpose, id string, priv *ecdsa.PrivateKey) (controlstore.Put, error)
	PrivateKey(purpose, id string) (*ecdsa.PrivateKey, bool, error)
}

// Store is what the authority needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
}

// Supplied is a CA process configuration supplies: certificate and key
// files, PEM.
type Supplied struct {
	CertFile, KeyFile string
}

// Authority is the CA of one replica's Control Store.
type Authority struct {
	store Store
	keys  Keys
	clk   clock.Clock
	id    string
}

// New returns the authority; serverID names the replica in audit
// entries.
func New(store Store, keys Keys, clk clock.Clock, serverID string) *Authority {
	if clk == nil {
		clk = clock.Real()
	}
	return &Authority{store: store, keys: keys, clk: clk, id: serverID}
}

// caRecord is a CA certificate in the Control Store.
type caRecord struct {
	Certificate []byte `json:"certificate"`
}

// Bootstrap gives every CA the Control Store lacks a key and certificate,
// loaded from supplied when it names the kind, else generated; each CA
// commits with its audit entry in one entry. CAs already present stay.
func (a *Authority) Bootstrap(ctx context.Context, supplied map[string]Supplied) error {
	for _, kind := range Kinds() {
		if _, err := a.CA(kind); err == nil {
			continue
		}
		cert, key, err := a.material(kind, supplied)
		if err != nil {
			return err
		}
		seal, err := a.keys.SealOp(purposeCA, kind, key)
		if err != nil {
			return err
		}
		rec, err := json.Marshal(caRecord{Certificate: cert.Raw})
		if err != nil {
			return err
		}
		entry, err := audit.Entry{
			Time: a.clk.Now(), Actor: audit.Actor{Kind: audit.ActorReplica, Name: a.id}, Action: audit.ActionCACreated,
			Target: "ca " + kind, Digests: []string{Fingerprint(cert)}, Result: audit.ResultSuccess,
		}.Encode()
		if err != nil {
			return err
		}
		ops := []controlstore.Op{
			seal,
			controlstore.Put{Bucket: bucketPKI, Key: "ca/" + kind, Value: rec, Cond: controlstore.Cond{Absent: true}},
			controlstore.AppendAudit{Entries: [][]byte{entry}},
		}
		if _, err := a.store.Propose(ctx, controlstore.Proposal{Ops: ops}); err != nil {
			return fmt.Errorf("pki: store the %s CA: %w", kind, err)
		}
	}
	return nil
}

// material loads or generates one CA.
func (a *Authority) material(kind string, supplied map[string]Supplied) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	if s, ok := supplied[kind]; ok {
		return loadCA(kind, s)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("pki: generate the %s CA key: %w", kind, err)
	}
	now := a.clk.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "Ruralz Control " + kind + " CA"},
		NotBefore: now.Add(-backdate), NotAfter: now.Add(CALifetime),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("pki: create the %s CA: %w", kind, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

// loadCA reads a supplied CA: a CA certificate and the ECDSA P-256 key it
// certifies.
func loadCA(kind string, s Supplied) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	certPEM, err := os.ReadFile(s.CertFile)
	if err != nil {
		return nil, nil, fmt.Errorf("ca.%s.certFile: %w", kind, err)
	}
	keyPEM, err := os.ReadFile(s.KeyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("ca.%s.keyFile: %w", kind, err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, nil, fmt.Errorf("ca.%s.certFile holds no PEM CERTIFICATE", kind)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, fmt.Errorf("ca.%s.certFile: %w", kind, err)
	}
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, nil, fmt.Errorf("ca.%s.certFile is not a CA certificate that signs certificates", kind)
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, nil, fmt.Errorf("ca.%s.keyFile holds no PEM key", kind)
	}
	var key *ecdsa.PrivateKey
	switch kb.Type {
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
		if err != nil {
			return nil, nil, fmt.Errorf("ca.%s.keyFile: %w", kind, err)
		}
		key, _ = k.(*ecdsa.PrivateKey)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(kb.Bytes)
		if err != nil {
			return nil, nil, fmt.Errorf("ca.%s.keyFile: %w", kind, err)
		}
	}
	if key == nil || key.Curve != elliptic.P256() {
		return nil, nil, fmt.Errorf("ca.%s.keyFile is not an ECDSA P-256 key", kind)
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, nil, fmt.Errorf("ca.%s.keyFile is not the key ca.%s.certFile certifies", kind, kind)
	}
	return cert, key, nil
}

// serial returns a random 128-bit serial number.
func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		panic(fmt.Sprintf("pki: random serial: %v", err))
	}
	return n
}

// ErrNoCA reports a CA the Control Store does not hold yet.
var ErrNoCA = errors.New("pki: the CA does not exist yet")

// CA returns a CA's certificate.
func (a *Authority) CA(kind string) (*x509.Certificate, error) {
	var rec caRecord
	var found bool
	var decodeErr error
	if err := a.store.View(func(v controlstore.View) {
		r, ok := v.Record(bucketPKI, "ca/"+kind)
		if !ok {
			return
		}
		found = true
		decodeErr = json.Unmarshal(r.Value, &rec)
	}); err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrNoCA, kind)
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("pki: the %s CA record: %w", kind, decodeErr)
	}
	return x509.ParseCertificate(rec.Certificate)
}

// CAOf reads a CA's certificate from a view.
func CAOf(v controlstore.View, kind string) (*x509.Certificate, error) {
	r, ok := v.Record(bucketPKI, "ca/"+kind)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoCA, kind)
	}
	var rec caRecord
	if err := json.Unmarshal(r.Value, &rec); err != nil {
		return nil, fmt.Errorf("pki: the %s CA record: %w", kind, err)
	}
	return x509.ParseCertificate(rec.Certificate)
}

// Fingerprint returns sha256: and the hex SHA-256 of a certificate's DER
// bytes, as tokens and anchor sets pin CAs.
func Fingerprint(cert *x509.Certificate) string { return capin.Fingerprint(cert.Raw) }

// Pool returns a pool holding one CA.
func (a *Authority) Pool(kind string) (*x509.CertPool, error) {
	ca, err := a.CA(kind)
	if err != nil {
		return nil, err
	}
	p := x509.NewCertPool()
	p.AddCert(ca)
	return p, nil
}

// PeerURI returns the URI SAN of a replica's peer certificate.
func PeerURI(serverID string) *url.URL {
	return &url.URL{Scheme: "urn", Opaque: "ruralz:replica:" + serverID}
}

// CheckAdvertise checks an advertised peer address, HOST:PORT, and
// returns its host: an IP address or a DNS name, with a port from 1 to
// 65535.
func CheckAdvertise(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("advertised address %q: %w", addr, err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("advertised address %q: port %q is not 1 to 65535", addr, port)
	}
	if err := CheckHost(host); err != nil {
		return "", fmt.Errorf("advertised address %q: %w", addr, err)
	}
	return host, nil
}

// CheckHost checks that host is an IP address or a DNS name: dot-separated
// labels of 1 to 63 letters, digits and inner hyphens, 253 bytes at most.
func CheckHost(host string) error {
	if net.ParseIP(host) != nil {
		return nil
	}
	if host == "" || len(host) > 253 {
		return fmt.Errorf("host %q is not an IP address or DNS name", host)
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("host %q is not an IP address or DNS name", host)
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return fmt.Errorf("host %q is not an IP address or DNS name", host)
			}
		}
	}
	return nil
}

// IssuePeer issues a replica's 8092 peer certificate for its CSR: client
// and server authentication, the replica URI and the advertised host.
func (a *Authority) IssuePeer(csrDER []byte, serverID, advertise string) ([]byte, error) {
	host, err := CheckAdvertise(advertise)
	if err != nil {
		return nil, fmt.Errorf("pki: %w", err)
	}
	return a.issue(KindPeer, csrDER, host, []string{host}, []*url.URL{PeerURI(serverID)}, x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth)
}

// IssueRelay issues a regional relay's 8092 peer certificate for its CSR: client
// authentication alone and the relay's URI, its only name, since a relay dials
// and nobody dials it.
func (a *Authority) IssueRelay(csrDER []byte, serverID string) ([]byte, error) {
	uri, err := controlstore.PeerURI(controlstore.RoleRelay, controlstore.ServerID(serverID))
	if err != nil {
		return nil, fmt.Errorf("pki: %w", err)
	}
	return a.issue(KindPeer, csrDER, serverID, nil, []*url.URL{uri}, x509.ExtKeyUsageClientAuth)
}

// IssueRelayServer issues a regional relay's 8091 server certificate for its
// CSR, naming host, the relay and the Clusters that it serves.
func (a *Authority) IssueRelayServer(csrDER []byte, serverID, host string, clusters []string) ([]byte, error) {
	ca, err := a.CA(KindServer)
	if err != nil {
		return nil, err
	}
	// A URN has no domain, so a CA that is bound to some certifies none
	// (RFC 5280, section 4.2.1.10).
	if len(ca.PermittedURIDomains)+len(ca.ExcludedURIDomains) > 0 {
		return nil, errors.New("pki: the server CA is bound to the URIs of some domains, so it certifies no relay")
	}
	if err := CheckHost(host); err != nil {
		return nil, fmt.Errorf("pki: %w", err)
	}
	return a.issue(KindServer, csrDER, host, []string{host}, relaycert.Relay{ServerID: serverID, Clusters: clusters}.URIs(), x509.ExtKeyUsageServerAuth)
}

// IssueServer issues a replica's 8091, 8090 or 8093 server certificate for
// its CSR, naming host and those of the other hosts that the server CA may
// certify.
func (a *Authority) IssueServer(csrDER []byte, host string, others ...string) ([]byte, error) {
	ca, err := a.CA(KindServer)
	if err != nil {
		return nil, err
	}
	hosts := []string{host}
	for _, h := range others {
		if Permits(ca, h) {
			hosts = append(hosts, h)
		}
	}
	for _, h := range hosts {
		if err := CheckHost(h); err != nil {
			return nil, fmt.Errorf("pki: %w", err)
		}
	}
	return a.issue(KindServer, csrDER, host, hosts, nil, x509.ExtKeyUsageServerAuth)
}

// Permits reports whether ca may certify the DNS name host. A CA that process
// configuration supplies can be bound to some domains (RFC 5280, section
// 4.2.1.10), and a certificate of it that holds a name beyond them verifies
// for none of its names.
func Permits(ca *x509.Certificate, host string) bool {
	within := func(domain string) bool {
		// A domain with a leading period holds the names below it alone.
		below := "." + strings.TrimPrefix(domain, ".")
		return domain == "" || strings.EqualFold(host, domain) ||
			len(host) > len(below) && strings.EqualFold(host[len(host)-len(below):], below)
	}
	return !slices.ContainsFunc(ca.ExcludedDNSDomains, within) &&
		(len(ca.PermittedDNSDomains) == 0 || slices.ContainsFunc(ca.PermittedDNSDomains, within))
}

// IssueNode issues the client certificate of the Node id names for its
// CSR: client authentication and the Node's URI, its only name, valid
// NodeLifetime.
func (a *Authority) IssueNode(csrDER []byte, id nodecert.Identity) (*x509.Certificate, error) {
	if err := id.Validate(); err != nil {
		return nil, fmt.Errorf("pki: %w", err)
	}
	now := a.clk.Now().UTC()
	der, err := a.sign(KindNode, csrDER, &x509.Certificate{
		Subject:   pkix.Name{CommonName: id.NodeID},
		NotBefore: now.Add(-backdate), NotAfter: now.Add(NodeLifetime),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{id.URI()},
	})
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}

// issue signs the leaf of a replica or a relay with the kind's CA for a CSR,
// naming hosts and uris, valid LeafLifetime.
func (a *Authority) issue(kind string, csrDER []byte, subject string, hosts []string, uris []*url.URL, usages ...x509.ExtKeyUsage) ([]byte, error) {
	now := a.clk.Now().UTC()
	tmpl := &x509.Certificate{
		Subject:   pkix.Name{CommonName: subject},
		NotBefore: now.Add(-backdate), NotAfter: now.Add(LeafLifetime),
		ExtKeyUsage: usages, URIs: uris,
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, host)
		}
	}
	return a.sign(kind, csrDER, tmpl)
}

// sign signs tmpl with the kind's CA for a CSR holding an ECDSA P-256 key,
// taking nothing but the key from the CSR.
func (a *Authority) sign(kind string, csrDER []byte, tmpl *x509.Certificate) ([]byte, error) {
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, fmt.Errorf("pki: the CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("pki: the CSR's signature: %w", err)
	}
	if pub, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("pki: the CSR's key is not an ECDSA P-256 key")
	}
	ca, err := a.CA(kind)
	if err != nil {
		return nil, err
	}
	key, ok, err := a.keys.PrivateKey(purposeCA, kind)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: the %s CA's key", ErrNoCA, kind)
	}
	tmpl.SerialNumber, tmpl.KeyUsage = serial(), x509.KeyUsageDigitalSignature
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, csr.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("pki: issue: %w", err)
	}
	return der, nil
}
