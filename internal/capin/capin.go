// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package capin trusts a TLS server by its CA's fingerprint alone, as a
// join token, an Enrollment token and an anchor set pin Ruralz Control's
// CAs (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS" and "Certificates and replica join").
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
	return &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: protos,
		InsecureSkipVerify: true, //nolint:gosec // G402: VerifyConnection verifies the chain against the pinned CA.
		VerifyConnection:   func(cs tls.ConnectionState) error { return verify(cs, pins(), now()) },
	}
}

// Fingerprint returns the fingerprint a pin names: sha256: and the hex
// SHA-256 of der.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// verify checks a presented chain against the pins.
func verify(cs tls.ConnectionState, pins []string, now time.Time) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("the peer presented no certificate")
	}
	roots := x509.NewCertPool()
	pinned := false
	for _, c := range cs.PeerCertificates[1:] {
		if slices.Contains(pins, Fingerprint(c.Raw)) {
			roots.AddCert(c)
			pinned = true
		}
	}
	if !pinned {
		return errors.New("the peer's chain does not hold the pinned CA")
	}
	opts := x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, CurrentTime: now}
	if _, err := cs.PeerCertificates[0].Verify(opts); err != nil {
		return fmt.Errorf("the peer's certificate: %w", err)
	}
	return nil
}
