// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package nodecert names a Node in its client certificate
// (docs/architecture/04-control-plane-and-gitops.md "Certificates and
// replica join"): one URI SAN, urn:ruralz:node:<Cluster>:<node.id>, is the
// only source of a Node's identity on the Control Stream. Ruralz Control
// issues certificates by it and the Node checks its own.
package nodecert

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// scheme and prefix start the identity URI.
const (
	scheme = "urn"
	prefix = "ruralz:node:"
)

// ErrIdentity reports a certificate that does not name exactly one Node.
var ErrIdentity = errors.New("nodecert: not a Node certificate")

// Identity is the Node a certificate names.
type Identity struct {
	Cluster string
	NodeID  string
}

// URI returns the identity's URI SAN.
func (i Identity) URI() *url.URL {
	return &url.URL{Scheme: scheme, Opaque: prefix + i.Cluster + ":" + i.NodeID}
}

// Validate checks that the Cluster is a resource name, which holds no
// colon, and the node.id a ULID.
func (i Identity) Validate() error {
	if i.Cluster == "" || len(i.Cluster) > 253 || strings.ContainsFunc(i.Cluster, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.'
	}) {
		return fmt.Errorf("%w: Cluster %q is not a resource name", ErrIdentity, i.Cluster)
	}
	if _, err := ulid.Parse(i.NodeID); err != nil {
		return fmt.Errorf("%w: node.id %q: %w", ErrIdentity, i.NodeID, err)
	}
	return nil
}

// Of returns the Node a certificate names. A certificate with another
// number of URI SANs, or one that is not a Node's, names none.
func Of(cert *x509.Certificate) (Identity, error) {
	if len(cert.URIs) != 1 {
		return Identity{}, fmt.Errorf("%w: it holds %d URI names, not one", ErrIdentity, len(cert.URIs))
	}
	u := cert.URIs[0]
	rest, ok := strings.CutPrefix(u.Opaque, prefix)
	if u.Scheme != scheme || !ok {
		return Identity{}, fmt.Errorf("%w: its URI name is %s", ErrIdentity, u)
	}
	cluster, id, ok := strings.Cut(rest, ":")
	if !ok {
		return Identity{}, fmt.Errorf("%w: its URI name is %s", ErrIdentity, u)
	}
	i := Identity{Cluster: cluster, NodeID: id}
	if err := i.Validate(); err != nil {
		return Identity{}, err
	}
	return i, nil
}

// Request returns the PKCS #10 request, DER, for key, naming nothing: the
// issuer decides what the certificate names.
func Request(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
	if err != nil {
		return nil, fmt.Errorf("nodecert: create a certificate request: %w", err)
	}
	return der, nil
}

// CheckRequest parses a request and returns its key, which must be an
// ECDSA P-256 key that signed it.
func CheckRequest(der []byte) (*ecdsa.PublicKey, error) {
	csr, err := x509.ParseCertificateRequest(der)
	if err != nil {
		return nil, fmt.Errorf("nodecert: the certificate request: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("nodecert: the certificate request's signature: %w", err)
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("nodecert: the certificate request's key is not an ECDSA P-256 key")
	}
	return pub, nil
}
