// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package capin trusts a TLS server by its CA alone and not by the name that
// was dialed (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS" and "Certificates and replica join"). A join token, an Enrollment token
// and an anchor set pin the CA's fingerprint; a regional relay has the peer CA
// itself.
package capin

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Client returns the client configuration of a pinned dial: TLS 1.3, and
// the server's chain must hold a CA certificate that pins names, which
// signed the server's certificate for server authentication at now. The
// pin stands in for name verification, as the pinned CA signs only Ruralz
// Control's certificates; it is never an unverified dial.
func Client(pins func() []string, now func() time.Time, protos ...string) *tls.Config {
	return client(now, protos, func(chain []*x509.Certificate) (*x509.CertPool, error) { return pinned(chain, pins()) })
}

// ClientOf does the same with the CAs themselves, which the server's chain need
// not hold. Whoever dials so reads from the certificate who answered.
func ClientOf(cas func() *x509.CertPool, now func() time.Time, protos ...string) *tls.Config {
	return client(now, protos, func([]*x509.Certificate) (*x509.CertPool, error) { return cas(), nil })
}

// client returns the configuration that takes a server whose certificate one of
// the CAs signed that roots returns for the chain it presents.
func client(now func() time.Time, protos []string, roots func(chain []*x509.Certificate) (*x509.CertPool, error)) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: protos,
		InsecureSkipVerify: true, //nolint:gosec // G402: VerifyConnection verifies the chain against the CA.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the peer presented no certificate")
			}
			cas, err := roots(cs.PeerCertificates)
			if err != nil {
				return err
			}
			if cas == nil {
				// Verify would take the CAs of the host then.
				return errors.New("there is no CA to verify the peer with")
			}
			opts := x509.VerifyOptions{Roots: cas, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, CurrentTime: now()}
			if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
				return fmt.Errorf("the peer's certificate: %w", err)
			}
			return nil
		},
	}
}

// Fingerprint returns the fingerprint a pin names: sha256: and the hex
// SHA-256 of der.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// pinned returns the CAs of a presented chain that pins name.
func pinned(chain []*x509.Certificate, pins []string) (*x509.CertPool, error) {
	cas := x509.NewCertPool()
	found := false
	for _, c := range chain[1:] {
		if slices.Contains(pins, Fingerprint(c.Raw)) {
			cas.AddCert(c)
			found = true
		}
	}
	if !found {
		return nil, errors.New("the peer's chain does not hold the pinned CA")
	}
	return cas, nil
}
