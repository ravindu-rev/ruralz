// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mtls

import (
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/identity"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// device returns the sign-in at now of a device over c, which sends a user name and a password too.
func device(c *filter.ConnTLS, now time.Time) *filtertest.Exchange {
	x := request(c, now)
	x.ReceivedV.Connect = &filter.Connect{UserName: "anything", Password: "anything"}
	return x
}

// TestDeviceSignsIn covers docs/architecture/08-security-and-identity.md "Credentials of a device"
// for auth.mtls: the client certificate of the connection decides, with the rules and codes for
// that of a request, and neither user name nor password is read.
func TestDeviceSignsIn(t *testing.T) {
	root, stranger := newCA(t, "Root"), newCA(t, "Stranger")
	fx := newFixture(t, map[secret.Ref][]byte{caRef: bundle(root)})
	f := fx.build(config(false), consumer("acme", v1alpha1.CertificateCredential{Name: "main", Subject: subjectOf("sensor")}))
	expires := t0.Add(time.Hour)
	x := device(conn(client(t, root, "sensor", notBefore, expires)), t0)
	if id := allow(t, f, x); id.Method != filter.MethodMTLS || id.Consumer == nil || id.Consumer.Name != "acme" {
		t.Errorf("identity = %+v, want that of the certificate", id)
	}
	if g := x.ReceivedV.Connect.Grant; g.Proof == nil || !g.Until.Equal(expires) {
		t.Errorf("Grant = %+v, want a proof until %v", g, expires)
	}
	revoked := client(t, root, "gone", time.Time{}, time.Time{})
	fx.revoker.revoke(revoked)
	for _, tt := range []struct {
		name   string
		c      *filter.ConnTLS
		code   string
		status int
	}{
		{"no certificate", conn(), auth.CodeMissing, 401},
		{"a certificate of another CA", conn(client(t, stranger, "sensor", time.Time{}, time.Time{})), auth.CodeInvalid, 401},
		{"an expired certificate", conn(client(t, root, "late", notBefore, t0.Add(-time.Minute))), auth.CodeInvalid, 401},
		{"a revoked certificate", conn(revoked), auth.CodeRevoked, 401},
		{"no TLS", nil, auth.CodeNoCertRequest, 421},
		{"a handshake that asked for none", &filter.ConnTLS{Cache: &filter.ConnCache{}}, auth.CodeNoCertRequest, 421},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := device(tt.c, t0)
			deny(t, f, x, tt.code, tt.status)
			if g := x.ReceivedV.Connect.Grant; g.Proof != nil {
				t.Errorf("a refused device has the Grant %+v", g)
			}
		})
	}
}

// TestKeeps covers docs/architecture/07-multi-protocol.md "Life of a connection" for auth.mtls: what
// a later look says of a device whose certificate the Filter took, by the Filter of each snapshot.
// A rotation of the trust anchors or of the CRLs has the chain verified again, once.
func TestKeeps(t *testing.T) {
	root, next := newCA(t, "Root"), newCA(t, "Next root")
	leaf := client(t, root, "sensor", time.Time{}, time.Time{}, spiffe)
	none := crl(t, root, t0.Add(time.Hour))
	fx := newFixture(t, map[secret.Ref][]byte{caRef: bundle(root), crlRef: none})
	acme := consumer("acme", v1alpha1.CertificateCredential{Name: "main", URISAN: spiffe})
	env := fx.env(config(true), acme)
	f := fx.buildEnv(env)
	signIn := func(f *Filter) *filter.Grant {
		t.Helper()
		x := device(conn(leaf), t0)
		allow(t, f, x)
		return &x.ReceivedV.Connect.Grant
	}
	g := signIn(f)
	check := func(what string, f *Filter, g *filter.Grant, now time.Time, want filter.Standing) {
		t.Helper()
		if got := f.Keeps(g, now); got != want {
			t.Errorf("Keeps with %s = %v, want %v", what, got, want)
		}
	}
	later := func(cs ...*v1alpha1.Consumer) *Filter {
		t.Helper()
		env := fx.env(config(true), cs...)
		env.Previous = f
		return fx.buildEnv(env)
	}
	ruled := func(rules ...v1alpha1.CertificateSubject) *Filter {
		t.Helper()
		env := fx.env(config(true, rules...), acme)
		env.Previous = f
		return fx.buildEnv(env)
	}
	verdictOf := func(g *filter.Grant) *chainVerdict { return g.Proof.(*proof).chain.Load() }

	before := verdictOf(g)
	check("nothing changed", f, g, t0, filter.Kept)
	check("subjects that do not admit it", ruled(v1alpha1.CertificateSubject{Subject: "CN=another"}), g, t0, filter.Withdrawn)
	check("subjects that admit its subject", ruled(v1alpha1.CertificateSubject{Subject: "CN=another"}, v1alpha1.CertificateSubject{Subject: subjectOf("sensor")}), g, t0, filter.Kept)
	check("subjects that admit its URI SAN", ruled(v1alpha1.CertificateSubject{URISAN: spiffe}), g, t0, filter.Kept)
	check("the last moment of the certificate", f, g, notAfter, filter.Kept)
	check("the certificate expired", f, g, notAfter.Add(time.Second), filter.Expired)
	check("another Consumer beside it", later(acme, consumer("other", v1alpha1.CertificateCredential{Name: "x", Subject: "CN=x"})), g, t0, filter.Kept)
	check("the certificate at another Consumer", later(consumer("globex", v1alpha1.CertificateCredential{Name: "main", URISAN: spiffe})), g, t0, filter.Rebound)
	check("no Consumer any more", later(), g, t0, filter.Rebound)
	check("two Consumers", later(acme, consumer("globex", v1alpha1.CertificateCredential{Name: "main", Subject: subjectOf("sensor")})), g, t0, filter.Withdrawn)
	unbound := signIn(later())
	check("no Consumer as before", later(), unbound, t0, filter.Kept)
	check("a Consumer for the first time", f, unbound, t0, filter.Rebound)
	check("the proof of another Policy type", f, &filter.Grant{Proof: 1}, t0, filter.Withdrawn)
	if verdictOf(g) != before {
		t.Error("the chain was verified again although nothing that it was verified against changed")
	}

	rotate := func(ref secret.Ref, value []byte) {
		t.Helper()
		if errs := fx.store.publish(t, []secret.Ref{ref}, value); len(errs) != 0 {
			t.Fatalf("rotation failed: %v", errs)
		}
	}
	rotate(caRef, bundle(next, root))
	check("a new trust anchor beside the old one", f, g, t0, filter.Kept)
	again := verdictOf(g)
	if again == before {
		t.Error("the chain was not verified again after a rotation of the trust anchors")
	}
	check("the same trust anchors", f, g, t0, filter.Kept)
	if verdictOf(g) != again {
		t.Error("the chain was verified twice after one rotation")
	}
	rotate(crlRef, crl(t, root, t0.Add(time.Hour), leaf))
	check("the certificate on the CRL", f, g, t0, filter.Withdrawn)
	rotate(crlRef, none)
	check("the certificate off the CRL again", f, g, t0, filter.Kept)
	fx.revoker.revoke(leaf)
	check("the certificate on the revocation list", f, g, t0, filter.Revoked)
}

// TestKeepsAsHandleDecides checks that a later look says of a certificate what the sign-in would by
// then: for each rule that Handle has on one, the Filter of a later snapshot judges the same chain
// both ways, and keeps the device, or finds another Consumer, exactly where it would sign it in.
func TestKeepsAsHandleDecides(t *testing.T) {
	root, next := newCA(t, "Root"), newCA(t, "Next root")
	leaf := client(t, root, "sensor", time.Time{}, time.Time{}, spiffe)
	none := crl(t, root, t0.Add(time.Hour))
	acme := consumer("acme", v1alpha1.CertificateCredential{Name: "main", URISAN: spiffe})
	globex := consumer("globex", v1alpha1.CertificateCredential{Name: "main", Subject: subjectOf("sensor")})
	for _, tt := range []struct {
		name      string
		rules     []v1alpha1.CertificateSubject
		consumers []*v1alpha1.Consumer
		ca, crl   []byte
		now       time.Time
		revoked   bool
		want      filter.Standing
	}{
		{name: "nothing changed", want: filter.Kept},
		{name: "subjects for another", rules: []v1alpha1.CertificateSubject{{Subject: "CN=another"}}, want: filter.Withdrawn},
		{name: "subjects for its subject", rules: []v1alpha1.CertificateSubject{{Subject: subjectOf("sensor")}}, want: filter.Kept},
		{name: "subjects for its URI SAN", rules: []v1alpha1.CertificateSubject{{URISAN: spiffe}}, want: filter.Kept},
		{name: "subjects for another after a rotation", rules: []v1alpha1.CertificateSubject{{Subject: "CN=another"}}, ca: bundle(root, next), want: filter.Withdrawn},
		{name: "another trust anchor", ca: bundle(next), crl: crl(t, next, t0.Add(time.Hour)), want: filter.Withdrawn},
		{name: "a CRL with it", crl: crl(t, root, t0.Add(time.Hour), leaf), want: filter.Withdrawn},
		{name: "the last moment of its time", now: notAfter, want: filter.Kept},
		{name: "after its time", now: notAfter.Add(time.Second), want: filter.Expired},
		{name: "after its time and a rotation", now: notAfter.Add(time.Second), ca: bundle(root, next), want: filter.Expired},
		{name: "a clock set back before its time", now: notBefore.Add(-time.Second), want: filter.Withdrawn},
		{name: "a clock set back before its time and a rotation", now: notBefore.Add(-time.Second), ca: bundle(root, next), want: filter.Withdrawn},
		{name: "revoked", revoked: true, want: filter.Revoked},
		{name: "another Consumer", consumers: []*v1alpha1.Consumer{globex}, want: filter.Rebound},
		{name: "two Consumers", consumers: []*v1alpha1.Consumer{acme, globex}, want: filter.Withdrawn},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t, map[secret.Ref][]byte{caRef: bundle(root), crlRef: none})
			x := device(conn(leaf), t0)
			allow(t, fx.build(config(true), acme), x)

			values := map[secret.Ref][]byte{caRef: bundle(root), crlRef: none}
			if tt.ca != nil {
				values[caRef] = tt.ca
			}
			if tt.crl != nil {
				values[crlRef] = tt.crl
			}
			if tt.consumers == nil {
				tt.consumers = []*v1alpha1.Consumer{acme}
			}
			if tt.now.IsZero() {
				tt.now = t0
			}
			after := newFixture(t, values)
			later := after.build(config(true, tt.rules...), tt.consumers...)
			if tt.revoked {
				after.revoker.revoke(leaf)
			}
			taken := later.Handle(t.Context(), phase.OnRequestHeaders, device(conn(leaf), tt.now)).Outcome == filter.Continue
			got := later.Keeps(&x.ReceivedV.Connect.Grant, tt.now)
			if got != tt.want {
				t.Errorf("Keeps() = %v, want %v", got, tt.want)
			}
			if kept := got == filter.Kept || got == filter.Rebound; kept != taken {
				t.Errorf("Keeps() = %v, and a sign-in with the same certificate is taken: %v", got, taken)
			}
		})
	}
}

// TestKeepsWhileTheAnchorStands checks that a device whose trust anchor a rotation took away is
// withdrawn, and that one whose chain stands under another anchor by then is not.
func TestKeepsWhileTheAnchorStands(t *testing.T) {
	old, next := newCA(t, "Root"), newCA(t, "Next root")
	issuing := intermediate(t, old)
	leaf := client(t, issuing, "sensor", time.Time{}, time.Time{})
	fx := newFixture(t, map[secret.Ref][]byte{caRef: bundle(old)})
	f := fx.build(config(false))
	x := device(conn(leaf, issuing.Cert), t0)
	allow(t, f, x)
	g := &x.ReceivedV.Connect.Grant
	if errs := fx.store.publish(t, []secret.Ref{caRef}, bundle(next)); len(errs) != 0 {
		t.Fatalf("rotation failed: %v", errs)
	}
	if got := f.Keeps(g, t0); got != filter.Withdrawn {
		t.Errorf("Keeps without the trust anchor = %v, want %v", got, filter.Withdrawn)
	}
	if errs := fx.store.publish(t, []secret.Ref{caRef}, bundle(issuing)); len(errs) != 0 {
		t.Fatalf("rotation failed: %v", errs)
	}
	if got := f.Keeps(g, t0); got != filter.Kept {
		t.Errorf("Keeps with the issuing CA as the trust anchor = %v, want %v", got, filter.Kept)
	}
}

// TestKeepsAllocatesNothing checks that a look at an open connection, which every packet of its
// device costs, allocates nothing.
func TestKeepsAllocatesNothing(t *testing.T) {
	root := newCA(t, "Root")
	fx := newFixture(t, map[secret.Ref][]byte{caRef: bundle(root)})
	f := fx.build(config(false), consumer("acme", v1alpha1.CertificateCredential{Name: "main", URISAN: spiffe}))
	f.revoker = identity.NopRevoker{}
	x := device(conn(client(t, root, "sensor", time.Time{}, time.Time{}, spiffe)), t0)
	allow(t, f, x)
	if a := testing.AllocsPerRun(100, func() { f.Keeps(&x.ReceivedV.Connect.Grant, t0) }); a != 0 {
		t.Errorf("Keeps() allocates %v times", a)
	}
}

// TestRequestAllocations checks that no HTTP request pays for the sign-in of devices: Handle
// allocates for one what it did without.
func TestRequestAllocations(t *testing.T) {
	root := newCA(t, "Root")
	fx := newFixture(t, map[secret.Ref][]byte{caRef: bundle(root)})
	f := fx.build(config(false))
	with, without := conn(client(t, root, "sensor", time.Time{}, time.Time{})), conn()
	for name, tt := range map[string]struct {
		c    *filter.ConnTLS
		want float64
	}{"a certificate": {with, 7}, "no certificate": {without, 2}} {
		if a := testing.AllocsPerRun(100, func() { f.Handle(t.Context(), phase.OnRequestHeaders, request(tt.c, t0)) }); a != tt.want {
			t.Errorf("a request with %s allocates %v times, want %v", name, a, tt.want)
		}
	}
}
