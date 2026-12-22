// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mtls

import (
	"crypto/x509"
	"encoding/asn1"

	"github.com/ravindu-rev/ruralz/internal/dn"
)

// Subject returns the RFC 4514 string of c's subject (dn.Format), the form
// config.subjects[].subject and credentials.certificates[].subject match
// exactly, source.clientCertSubject shows and the principal mtls:<subject>
// carries. A subject encoding/asn1 cannot read, which crypto/x509
// accepted, falls back to crypto/x509's own rendering. An empty subject is
// "".
func Subject(c *x509.Certificate) string {
	if s, ok := dn.Format(c.RawSubject); ok {
		return s
	}
	return c.Subject.String()
}

// uriSANs returns the URI subject alternative names of c exactly as the
// certificate holds them (GeneralName [6] uniformResourceIdentifier), the
// strings config.subjects[].uriSan and credentials.certificates[].uriSan
// match exactly. An extension encoding/asn1 cannot read, which
// crypto/x509 accepted, falls back to crypto/x509's parsed URIs.
func uriSANs(c *x509.Certificate) []string {
	for _, ext := range c.Extensions {
		if !isSubjectAltName(ext.Id) {
			continue
		}
		var names []asn1.RawValue
		if rest, err := asn1.Unmarshal(ext.Value, &names); err != nil || len(rest) != 0 {
			break
		}
		var out []string
		for _, n := range names {
			if n.Class == asn1.ClassContextSpecific && n.Tag == 6 && !n.IsCompound {
				out = append(out, string(n.Bytes))
			}
		}
		return out
	}
	if len(c.URIs) == 0 {
		return nil
	}
	out := make([]string, len(c.URIs))
	for i, u := range c.URIs {
		out[i] = u.String()
	}
	return out
}

// isSubjectAltName reports the subjectAltName extension, 2.5.29.17.
func isSubjectAltName(oid asn1.ObjectIdentifier) bool {
	return len(oid) == 4 && oid[0] == 2 && oid[1] == 5 && oid[2] == 29 && oid[3] == 17
}
