// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
)

// PEMSpec is the client TLS setting of a connection whose certificates come
// as PEM content instead of secret references, as those of a ruralz test run
// case do: the fields of an Upstream's tls (ClientSpec).
type PEMSpec struct {
	// Host is the host of the connection, without its port.
	Host string
	// SNI is sent and verified instead of Host when set.
	SNI string
	// CACertificate, when not nil, replaces the system roots.
	CACertificate []byte
	// ClientCertificate and ClientKey are the client certificate chain and
	// its key, both or neither.
	ClientCertificate, ClientKey []byte
}

// ClientFromPEM returns the configuration of the connection by the rules of
// Upstream: TLS 1.2 or newer with the TLS12Suites, the server always verified
// against CACertificate or the system roots, and the client certificate, if
// any, of an accepted key type. Its errors are those of the PEM content,
// ErrCABundle, ErrNoCertificate, ErrKeyPair and ErrKeyType, which repeat none
// of it.
func ClientFromPEM(spec PEMSpec) (*tls.Config, error) {
	if (spec.ClientCertificate == nil) != (spec.ClientKey == nil) {
		return nil, errors.New("tlsconf: a client certificate and its key come together")
	}
	var roots *x509.CertPool
	if spec.CACertificate != nil {
		pool, err := parseCertPool(spec.CACertificate)
		if err != nil {
			return nil, err
		}
		roots = pool
	}
	cfg := Client(roots)
	if cfg.ServerName = spec.SNI; cfg.ServerName == "" {
		cfg.ServerName = serverName(spec.Host)
	}
	if spec.ClientCertificate != nil {
		pair, err := parseKeyPair(spec.ClientCertificate, spec.ClientKey)
		if err != nil {
			return nil, err
		}
		cfg.Certificates = []tls.Certificate{*pair}
	}
	return cfg, nil
}
