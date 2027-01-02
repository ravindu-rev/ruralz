// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package pki issues the test certificates the harness needs: a test CA
// (and intermediates), server certificates for Node listeners, the admin
// listener, mock Upstreams, the mock IdP, the OTLP sink and TLS State
// Stores, client certificates for auth.mtls, CRLs and PEM files.
//
// Keys are ECDSA P-256. Everything is standard library crypto; nothing
// here is fit for production use.
package pki

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// Default validity: from one day ago, so a certificate is valid on a
// controllable clock that starts behind real time, for 120 days, past a walk
// of that clock over the lifetime of every certificate that Ruralz issues but
// its CAs'.
const (
	DefaultBackdate = 24 * time.Hour
	DefaultValidity = 120 * 24 * time.Hour
)

// CAOptions configures NewCA and CA.Intermediate.
type CAOptions struct {
	// CommonName defaults to "Ruralz Test CA".
	CommonName string
	// NotBefore and NotAfter default to now - DefaultBackdate and
	// NotBefore + DefaultValidity.
	NotBefore, NotAfter time.Time
	// PermittedDNS and ExcludedDNS are the domains that the CA's name
	// constraints bind it to and keep it from, and PermittedURI those whose URIs
	// it may certify.
	PermittedDNS, ExcludedDNS, PermittedURI []string
}

// CA is a certificate authority.
type CA struct {
	Cert *x509.Certificate
	Key  crypto.Signer
	// CertPEM is the CA certificate in PEM.
	CertPEM []byte
	// KeyPEM is the CA key in PKCS #8 PEM.
	KeyPEM []byte
	// Parent is the issuing CA of an intermediate; nil for a root.
	Parent *CA
}

// LeafOptions configures CA.Issue.
type LeafOptions struct {
	CommonName string
	// Organizations are the subject's; "Ruralz tests" alone when empty.
	Organizations []string
	DNSNames      []string
	IPAddresses   []net.IP
	// URIs are URI SANs, for example "spiffe://example.org/ns/a".
	URIs []string
	// Server and Client select the extended key usages; with neither set
	// the certificate is for both.
	Server, Client bool
	// NotBefore and NotAfter default like CAOptions'.
	NotBefore, NotAfter time.Time
}

// Leaf is an issued end-entity certificate.
type Leaf struct {
	Cert *x509.Certificate
	// CertPEM is the leaf certificate alone.
	CertPEM []byte
	// ChainPEM is the leaf followed by every intermediate up to (not
	// including) the root, the form TLS servers present.
	ChainPEM []byte
	// KeyPEM is the key in PKCS #8 PEM.
	KeyPEM []byte
}

// NewCA creates a self-signed root CA.
func NewCA(o CAOptions) (*CA, error) { return newCA(o, nil) }

// Intermediate creates a CA signed by ca.
func (ca *CA) Intermediate(o CAOptions) (*CA, error) { return newCA(o, ca) }

func newCA(o CAOptions, parent *CA) (*CA, error) {
	if o.CommonName == "" {
		o.CommonName = "Ruralz Test CA"
		if parent != nil {
			o.CommonName = "Ruralz Test Intermediate CA"
		}
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	nb, na := validity(o.NotBefore, o.NotAfter)
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: o.CommonName, Organization: []string{"Ruralz tests"}},
		NotBefore:             nb,
		NotAfter:              na,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,

		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         o.PermittedDNS,
		ExcludedDNSDomains:          o.ExcludedDNS,
		PermittedURIDomains:         o.PermittedURI,
	}
	issuerCert, issuerKey := tmpl, key
	if parent != nil {
		issuerCert, issuerKey = parent.Cert, parent.Key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuerCert, key.Public(), issuerKey)
	if err != nil {
		return nil, fmt.Errorf("pki: create CA %q: %w", o.CommonName, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("pki: parse CA %q: %w", o.CommonName, err)
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return nil, err
	}
	return &CA{Cert: cert, Key: key, CertPEM: encodeCert(der), KeyPEM: keyPEM, Parent: parent}, nil
}

// Root returns the root of ca's chain.
func (ca *CA) Root() *CA {
	for ca.Parent != nil {
		ca = ca.Parent
	}
	return ca
}

// Issue signs a leaf certificate.
func (ca *CA) Issue(o LeafOptions) (*Leaf, error) {
	if len(o.Organizations) == 0 {
		o.Organizations = []string{"Ruralz tests"}
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	nb, na := validity(o.NotBefore, o.NotAfter)
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: o.CommonName, Organization: o.Organizations},
		NotBefore:    nb,
		NotAfter:     na,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		DNSNames:     o.DNSNames,
		IPAddresses:  o.IPAddresses,
	}
	switch {
	case o.Server && !o.Client:
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	case o.Client && !o.Server:
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	default:
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	}
	for _, s := range o.URIs {
		u, err := url.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("pki: URI SAN %q: %w", s, err)
		}
		tmpl.URIs = append(tmpl.URIs, u)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, key.Public(), ca.Key)
	if err != nil {
		return nil, fmt.Errorf("pki: issue %q: %w", o.CommonName, err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("pki: parse %q: %w", o.CommonName, err)
	}
	keyPEM, err := encodeKey(key)
	if err != nil {
		return nil, err
	}
	certPEM := encodeCert(der)
	chain := bytes.Clone(certPEM)
	for c := ca; c.Parent != nil; c = c.Parent {
		chain = append(chain, c.CertPEM...)
	}
	return &Leaf{Cert: cert, CertPEM: certPEM, ChainPEM: chain, KeyPEM: keyPEM}, nil
}

// Server issues a server certificate for hosts, each a DNS name or an IP
// address; no hosts means "localhost", 127.0.0.1 and ::1.
func (ca *CA) Server(hosts ...string) (*Leaf, error) { return ca.server(LeafOptions{}, hosts...) }

// server is Server with the validity of o.
func (ca *CA) server(o LeafOptions, hosts ...string) (*Leaf, error) {
	if len(hosts) == 0 {
		hosts = []string{"localhost", "127.0.0.1", "::1"}
	}
	o.CommonName, o.Server = hosts[0], true
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			o.IPAddresses = append(o.IPAddresses, ip)
		} else {
			o.DNSNames = append(o.DNSNames, h)
		}
	}
	return ca.Issue(o)
}

// Client issues a client certificate with common name cn and optional URI
// SANs.
func (ca *CA) Client(cn string, uris ...string) (*Leaf, error) {
	return ca.Issue(LeafOptions{CommonName: cn, URIs: uris, Client: true})
}

// Pool returns a pool holding the root of ca's chain.
func (ca *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.Root().Cert)
	return p
}

// CRL returns a PEM certificate revocation list signed by ca revoking
// certs, valid from thisUpdate to nextUpdate (zero values mean now minus
// DefaultBackdate and one day from now).
func (ca *CA) CRL(revoked []*x509.Certificate, thisUpdate, nextUpdate time.Time) ([]byte, error) {
	if thisUpdate.IsZero() {
		thisUpdate = time.Now().Add(-DefaultBackdate)
	}
	if nextUpdate.IsZero() {
		nextUpdate = time.Now().Add(24 * time.Hour)
	}
	num, err := newSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.RevocationList{Number: num, ThisUpdate: thisUpdate, NextUpdate: nextUpdate}
	for _, c := range revoked {
		tmpl.RevokedCertificateEntries = append(tmpl.RevokedCertificateEntries, x509.RevocationListEntry{
			SerialNumber: c.SerialNumber, RevocationTime: thisUpdate,
		})
	}
	der, err := x509.CreateRevocationList(rand.Reader, tmpl, ca.Cert, ca.Key)
	if err != nil {
		return nil, fmt.Errorf("pki: create CRL: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der}), nil
}

// NewServer serves h over TLS on a free port of address, an IP address, with
// a certificate from ca that is valid as long as ca is; the caller closes the
// server. An address other than
// a loopback one is what the hosts of a test's network reach, and the server's
// URL then names it.
func (ca *CA) NewServer(ctx context.Context, address string, h http.Handler) (*httptest.Server, error) {
	hosts := []string{address}
	if ip := net.ParseIP(address); ip == nil || ip.IsLoopback() {
		hosts = append(hosts, "localhost")
	}
	leaf, err := ca.server(LeafOptions{NotBefore: ca.Cert.NotBefore, NotAfter: ca.Cert.NotAfter}, hosts...)
	if err != nil {
		return nil, err
	}
	cfg, err := leaf.ServerTLS(nil)
	if err != nil {
		return nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(address, "0"))
	if err != nil {
		return nil, fmt.Errorf("pki: serve on %s: %w", address, err)
	}
	s := httptest.NewUnstartedServer(h)
	_ = s.Listener.Close()
	s.Listener, s.TLS = ln, cfg
	// Handshakes that tests make fail on purpose are not log noise.
	s.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	s.StartTLS()
	return s, nil
}

// TLSCertificate returns the leaf and its chain as a tls.Certificate.
func (l *Leaf) TLSCertificate() (tls.Certificate, error) {
	c, err := tls.X509KeyPair(l.ChainPEM, l.KeyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("pki: key pair: %w", err)
	}
	return c, nil
}

// ServerTLS returns a server configuration presenting l. When clientCAs is
// non-nil, client certificates are required and verified against it.
func (l *Leaf) ServerTLS(clientCAs *CA) (*tls.Config, error) {
	c, err := l.TLSCertificate()
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{c}, MinVersion: tls.VersionTLS12}
	if clientCAs != nil {
		cfg.ClientCAs = clientCAs.Pool()
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return cfg, nil
}

// ClientTLS returns a client configuration trusting roots, presenting l
// when l is non-nil.
func ClientTLS(roots *CA, l *Leaf) (*tls.Config, error) {
	cfg := &tls.Config{RootCAs: roots.Pool(), MinVersion: tls.VersionTLS12}
	if l != nil {
		c, err := l.TLSCertificate()
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{c}
	}
	return cfg, nil
}

// WriteFiles writes <name>.crt (the chain) and <name>.key (mode 0600) into
// dir and returns their paths.
func (l *Leaf) WriteFiles(dir, name string) (certPath, keyPath string, err error) {
	certPath = filepath.Join(dir, name+".crt")
	keyPath = filepath.Join(dir, name+".key")
	if err := os.WriteFile(certPath, l.ChainPEM, 0o600); err != nil {
		return "", "", fmt.Errorf("pki: %w", err)
	}
	if err := os.WriteFile(keyPath, l.KeyPEM, 0o600); err != nil {
		return "", "", fmt.Errorf("pki: %w", err)
	}
	return certPath, keyPath, nil
}

// WriteFile writes the CA certificate to path.
func (ca *CA) WriteFile(path string) error {
	if err := os.WriteFile(path, ca.CertPEM, 0o600); err != nil {
		return fmt.Errorf("pki: %w", err)
	}
	return nil
}

func newSerial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("pki: serial: %w", err)
	}
	return n.Add(n, big.NewInt(1)), nil
}

func validity(nb, na time.Time) (time.Time, time.Time) {
	if nb.IsZero() {
		nb = time.Now().Add(-DefaultBackdate)
	}
	if na.IsZero() {
		na = nb.Add(DefaultValidity)
	}
	return nb.UTC(), na.UTC()
}

func encodeCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func encodeKey(k crypto.Signer) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, fmt.Errorf("pki: marshal key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// newKey generates an ECDSA key on P-256.
func newKey() (crypto.Signer, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("pki: generate key: %w", err)
	}
	return k, nil
}
