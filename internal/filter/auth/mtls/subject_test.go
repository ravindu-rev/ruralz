// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mtls

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"net/url"
	"slices"
	"testing"
	"time"
)

// OIDs of the subject tests.
var (
	oidCN = asn1.ObjectIdentifier{2, 5, 4, 3}
	oidO  = asn1.ObjectIdentifier{2, 5, 4, 10}
	oidC  = asn1.ObjectIdentifier{2, 5, 4, 6}
)

// certWith returns a certificate whose RawSubject encodes the RDNs, each
// of one attribute, in order.
func certWith(t *testing.T, members ...pkix.AttributeTypeAndValue) *x509.Certificate {
	t.Helper()
	seq := make(pkix.RDNSequence, len(members))
	for i, m := range members {
		seq[i] = pkix.RelativeDistinguishedNameSET{m}
	}
	der, err := asn1.Marshal(seq)
	if err != nil {
		t.Fatal(err)
	}
	return &x509.Certificate{RawSubject: der}
}

// TestSubjectRFC4514 checks that a subject is its RFC 4514 string, as
// internal/dn writes it: the last RDN first, special characters escaped,
// and an empty subject empty.
func TestSubjectRFC4514(t *testing.T) {
	c := certWith(t, pkix.AttributeTypeAndValue{Type: oidC, Value: "NZ"}, pkix.AttributeTypeAndValue{Type: oidO, Value: "Acme, Ltd."},
		pkix.AttributeTypeAndValue{Type: oidCN, Value: "client"})
	if got, want := Subject(c), `CN=client,O=Acme\, Ltd.,C=NZ`; got != want {
		t.Errorf("Subject = %q, want %q", got, want)
	}
	if got := Subject(certWith(t)); got != "" {
		t.Errorf("Subject of an empty subject = %q, want none", got)
	}
}

// TestSubjectFallback checks that a subject encoding/asn1 cannot read
// falls back to crypto/x509's rendering, so a parsed certificate always
// has a subject string.
func TestSubjectFallback(t *testing.T) {
	c := &x509.Certificate{RawSubject: []byte{0x30, 0x05, 0x01}, Subject: pkix.Name{CommonName: "fallback"}}
	if got := Subject(c); got != "CN=fallback" {
		t.Errorf("Subject = %q, want CN=fallback", got)
	}
	trailing := certWith(t, pkix.AttributeTypeAndValue{Type: oidCN, Value: "x"})
	trailing.RawSubject = append(trailing.RawSubject, 0)
	trailing.Subject = pkix.Name{CommonName: "fallback"}
	if got := Subject(trailing); got != "CN=fallback" {
		t.Errorf("Subject with trailing data = %q, want CN=fallback", got)
	}
}

// TestSubjectOfIssuedCertificate checks Subject on a certificate
// crypto/x509 issued and parsed, a multi-valued RDN included.
func TestSubjectOfIssuedCertificate(t *testing.T) {
	root := newCA(t, "Root")
	c := custom(t, root, &x509.Certificate{
		Subject: pkix.Name{ExtraNames: []pkix.AttributeTypeAndValue{
			{Type: oidC, Value: "NZ"},
			{Type: oidO, Value: "Acme, Ltd."},
			{Type: oidCN, Value: "client"},
		}},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if got, want := Subject(c), `CN=client,O=Acme\, Ltd.,C=NZ`; got != want {
		t.Errorf("Subject = %q, want %q", got, want)
	}
}

// TestURISANsExact checks that URI SANs are read exactly as the
// certificate holds them, in order, other GeneralNames skipped, and that
// an extension encoding/asn1 cannot read falls back to the parsed URIs.
func TestURISANsExact(t *testing.T) {
	san := func(names ...asn1.RawValue) []x509.Certificate {
		der, err := asn1.Marshal(names)
		if err != nil {
			t.Fatal(err)
		}
		return []x509.Certificate{{Extensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 17}, Value: der}}}}
	}
	general := func(tag int, s string) asn1.RawValue {
		return asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: tag, Bytes: []byte(s)}
	}
	c := san(general(2, "dns.example"), general(6, "HTTPS://Example.org/x"), general(6, spiffe))[0]
	if got, want := uriSANs(&c), []string{"HTTPS://Example.org/x", spiffe}; !slices.Equal(got, want) {
		t.Errorf("uriSANs = %q, want %q", got, want)
	}

	root := newCA(t, "Root")
	issued := client(t, root, "client-a", time.Time{}, time.Time{}, spiffe, "https://workload.example/a")
	if got, want := uriSANs(issued), []string{spiffe, "https://workload.example/a"}; !slices.Equal(got, want) {
		t.Errorf("uriSANs of an issued leaf = %q, want %q", got, want)
	}

	u, err := url.Parse(spiffe)
	if err != nil {
		t.Fatal(err)
	}
	broken := x509.Certificate{
		Extensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 17}, Value: []byte{0x30, 0x05}}},
		URIs:       []*url.URL{u},
	}
	if got := uriSANs(&broken); !slices.Equal(got, []string{spiffe}) {
		t.Errorf("uriSANs of an unreadable extension = %q, want the parsed URIs", got)
	}
	if got := uriSANs(&x509.Certificate{}); got != nil {
		t.Errorf("uriSANs without an extension = %q, want none", got)
	}
}
