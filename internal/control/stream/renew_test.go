// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// askRenewal sends a RenewRequest for a key, which the key of the stream's
// certificate proves.
func (l *link) askRenewal(key *ecdsa.PrivateKey) {
	t := l.n.d.t
	t.Helper()
	csr := must(nodecert.Request(key))(t)
	l.askWith(csr, provenBy(t, l.cert.PrivateKey, csr, l.n.d.clk.Now()))
}

// askWith sends a RenewRequest with a proof, nil for none.
func (l *link) askWith(csr []byte, proof *signed.Envelope) {
	l.n.d.t.Helper()
	m := &controlv1.RenewRequest{Csr: csr}
	if proof != nil {
		m.Proof = controlstream.Signed(*proof)
	}
	l.send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_RenewRequest{RenewRequest: m}})
}

// provenBy returns the proof of a renewal that a key makes at a time.
func provenBy(t testing.TB, key crypto.PrivateKey, csr []byte, at time.Time) *signed.Envelope {
	t.Helper()
	env := must(signed.Sign(context.Background(), signed.KeySigner{Key: key.(*ecdsa.PrivateKey)}, signed.RenewalProofOf(csr, at)))(t)
	return &env
}

// renewed returns the certificate a RenewResponse issues for a key.
func (l *link) renewed(key *ecdsa.PrivateKey) *tls.Certificate {
	t := l.n.d.t
	t.Helper()
	resp := l.renewal()
	if resp.GetError() != nil || len(resp.GetCertificateChain()) != 2 {
		t.Fatalf("the renewal: %v, a chain of %d", resp.GetError(), len(resp.GetCertificateChain()))
	}
	leaf := must(x509.ParseCertificate(resp.GetCertificateChain()[0]))(t)
	if id := must(nodecert.Of(leaf))(t); id != l.n.id || !key.PublicKey.Equal(leaf.PublicKey) {
		t.Fatalf("a certificate of %+v", id)
	}
	return &tls.Certificate{Certificate: resp.GetCertificateChain(), Leaf: leaf, PrivateKey: key}
}

// serial returns a certificate's serial as a Node's record holds it.
func serial(c *tls.Certificate) string { return c.Leaf.SerialNumber.Text(16) }

// TestRenew: a Node renews its certificate over its stream, on any replica,
// under a new key; both certificates admit it until it renews with the new
// one, and its record and the audit log say so.
func TestRenew(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n := d.node(prod)
	d.clk.Advance(20 * 24 * time.Hour)
	first := n.cert
	l := n.open(r)
	l.ack(l.take())
	r.settled(n, ref)

	key := newKey(t)
	l.askRenewal(key)
	second := l.renewed(key)
	if got, want := second.Leaf.NotAfter, d.clk.Now().Add(pki.NodeLifetime); got.After(want) || got.Before(want.Add(-time.Minute)) {
		t.Errorf("the new certificate expires at %s, want about %s", got, want)
	}
	rec := d.record(n.id.NodeID)
	if !slices.Equal(rec.Serials, []string{serial(first), serial(second)}) || !rec.NotAfter.Equal(second.Leaf.NotAfter) {
		t.Errorf("the record holds %v until %s", rec.Serials, rec.NotAfter)
	}
	entries := d.audits(audit.ActionNodeEnrolled)
	if len(entries) != 1 || entries[0].Actor != (audit.Actor{Kind: audit.ActorNode, Name: n.id.NodeID}) || !strings.Contains(entries[0].Target, "certificate renewed") ||
		!strings.HasPrefix(entries[0].Source, "127.0.0.1:") {
		t.Errorf("audited %+v", entries)
	}
	// The stream goes on, and the Node may still dial with the old one.
	l.quiet()
	n.open(r).quiet()

	n.cert = second
	d.clk.Advance(time.Second)
	l = n.open(r)
	third := newKey(t)
	l.askRenewal(third)
	issued := l.renewed(third)
	if got := d.record(n.id.NodeID).Serials; !slices.Equal(got, []string{serial(second), serial(issued)}) {
		t.Errorf("after the second renewal the record holds %v", got)
	}
	n.cert = first
	d.tick(2 * time.Minute)
	n.open(r).refused(controlstream.CodeIdentity)
}

// TestRenewalsAreSpaced: a stream renews once in ten seconds, for the
// newest request that waits.
func TestRenewalsAreSpaced(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n := d.node(prod)
	l := n.open(r)
	first, dropped, newest := newKey(t), newKey(t), newKey(t)
	l.askRenewal(first)
	l.renewed(first)
	l.askRenewal(dropped)
	l.sync()
	l.askRenewal(newest)
	l.sync()
	asked := r.store.requests(kindRenew)
	d.clk.Advance(renewPace - time.Second)
	l.quiet()
	if got := r.store.requests(kindRenew); got != asked {
		t.Fatalf("%d renewals within ten seconds", got-asked)
	}
	d.clk.Advance(time.Second)
	l.renewed(newest)
	d.clk.Advance(renewPace)
	l.quiet()
	if got := r.store.requests(kindRenew); got != asked+1 {
		t.Errorf("%d renewals, want one for the two requests that waited", got-asked)
	}
}

// TestRenewWithoutALeader: a renewal that fails for want of a leader says so
// in its answer, and the stream goes on until the Node asks again.
func TestRenewWithoutALeader(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(r, ref)
	r.store.setCut(true)
	key := newKey(t)
	l.askRenewal(key)
	if resp := l.renewal(); resp.GetError().GetCode() != controlstream.CodeNoLeader || len(resp.GetCertificateChain()) != 0 {
		t.Errorf("the renewal: %v", resp.GetError())
	}
	r.store.setCut(false)
	d.clk.Advance(renewPace)
	l.askRenewal(key)
	n.cert = l.renewed(key)
	n.open(r).quiet()
}

// TestRenewWithoutARequest: a RenewRequest that holds no certificate request
// is malformed and ends the stream.
func TestRenewWithoutARequest(t *testing.T) {
	d := deploy(t, options{})
	l := d.node(prod).open(d.replicas[0])
	l.send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_RenewRequest{RenewRequest: &controlv1.RenewRequest{Csr: []byte("csr")}}})
	if err := l.end(); err == nil || code(err) != "" {
		t.Errorf("the stream ended with %v, want it malformed", err)
	}
}

// TestRenewOfARevokedNode: the leader refuses the renewal of a Node it
// revoked before the replica that holds the stream knows, whose Node reads
// RZ-CP-003 in the answer and as the stream's end.
func TestRenewOfARevokedNode(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	n := d.node(prod)
	l := n.open(r)
	l.sync()
	r.lag()
	if _, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked); err != nil {
		t.Fatal(err)
	}
	l.askRenewal(newKey(t))
	if resp := l.renewal(); resp.GetError().GetCode() != controlstream.CodeIdentity || len(resp.GetCertificateChain()) != 0 {
		t.Errorf("the renewal: %v", resp.GetError())
	}
	l.refused(controlstream.CodeIdentity)
	if got := len(d.record(n.id.NodeID).Serials); got != 1 {
		t.Errorf("the revoked Node holds %d certificates", got)
	}
}

// TestRenewVerifiesTheCertificate: the leader extends only an identity that
// a certificate of the deployment's Node CA proves now, whatever a replica
// forwards.
func TestRenewVerifiesTheCertificate(t *testing.T) {
	d := deploy(t, options{})
	n := d.node(prod)
	csr := must(nodecert.Request(newKey(t)))(t)
	ask := func(der []byte) string {
		t.Helper()
		raw := must(json.Marshal(renewRequest{Certificate: der, CSR: csr, Source: sourceA}))(t)
		answer := must(d.leader.s.Status()[kindRenew].Answer(t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica}, raw))(t)
		var a renewAnswer
		if err := json.Unmarshal(answer, &a); err != nil {
			t.Fatal(err)
		}
		if (len(a.Chain) == 0) != (a.Code != "") {
			t.Errorf("%s with a chain of %d", a.Code, len(a.Chain))
		}
		return a.Code
	}
	uri := n.cert.Leaf.URIs
	forged := &x509.Certificate{
		SerialNumber: n.cert.Leaf.SerialNumber, Subject: pkix.Name{CommonName: "node"}, URIs: uri,
		NotBefore: d.clk.Now().Add(-time.Minute), NotAfter: d.clk.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	selfSigned := must(x509.CreateCertificate(rand.Reader, forged, forged, &n.key.PublicKey, n.key))(t)
	for name, der := range map[string][]byte{"no certificate": []byte("x"), "a certificate of another CA": selfSigned, "a server's certificate": must(d.replicas[0].ca.CA(pki.KindServer))(t).Raw} {
		if got := ask(der); got != controlstream.CodeIdentity {
			t.Errorf("%s: %q, want %s", name, got, controlstream.CodeIdentity)
		}
	}
	if got := ask(n.cert.Leaf.Raw); got != "" {
		t.Errorf("the Node's own certificate: %s", got)
	}
	d.clk.Advance(pki.NodeLifetime + time.Second)
	if got := ask(n.cert.Leaf.Raw); got != controlstream.CodeIdentity {
		t.Errorf("an expired certificate: %q", got)
	}
}

// TestSerials: the certificates older than the presented one lose their
// validity, and a Node that renews without ever using the new ones keeps
// the presented and the newest.
func TestSerials(t *testing.T) {
	cases := map[string]struct {
		held      []string
		presented string
		want      []string
	}{
		"the only one":          {[]string{"1"}, "1", []string{"1", "9"}},
		"the oldest":            {[]string{"1", "2"}, "1", []string{"1", "2", "9"}},
		"a newer one":           {[]string{"1", "2", "3"}, "2", []string{"2", "3", "9"}},
		"one that is not known": {[]string{"1", "2"}, "5", []string{"5", "9"}},
		"past the bound":        {[]string{"1", "2", "3", "4", "5", "6", "7", "8"}, "1", []string{"1", "3", "4", "5", "6", "7", "8", "9"}},
	}
	for name, c := range cases {
		held := slices.Clone(c.held)
		if got := serials(held, c.presented, "9"); !slices.Equal(got, c.want) || len(got) > maxSerials {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		if !slices.Equal(held, c.held) {
			t.Errorf("%s: the record's own serials changed to %v", name, held)
		}
	}
}

// TestRevoke: a revoked Node loses its stream on whichever replica holds it
// as soon as that applies the revocation, and dials none again, while the
// other Nodes stay.
func TestRevoke(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	n, l := d.running(d.replicas[2], ref)
	_, stays := d.running(d.replicas[2], ref)
	got, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked)
	if err != nil || !got.RevokedAt.Equal(d.clk.Now()) || got.ID != n.id.NodeID {
		t.Fatalf("Revoke = %+v, %v", got, err)
	}
	// No time passes: nothing polls for it.
	l.refused(controlstream.CodeIdentity)
	stays.quiet()
	for _, r := range d.replicas {
		n.open(r).refused(controlstream.CodeIdentity)
	}
	if rec := d.record(n.id.NodeID); !rec.RevokedAt.Equal(d.clk.Now()) || len(rec.Serials) != 1 {
		t.Errorf("the record is %+v", rec)
	}
	first := d.clk.Now()
	d.clk.Advance(time.Minute)
	if again, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked); err != nil || !again.RevokedAt.Equal(first) {
		t.Errorf("a second revocation = %+v, %v", again, err)
	}
	if got := len(d.audits(audit.ActionNodeRevoked)); got != 1 {
		t.Errorf("%d revocations were audited, want 1", got)
	}
	if _, err := d.leader.s.Revoke(t.Context(), "01MBG28E80CCTSXNANB98F5EE3", auditRevoked); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("a Node that does not exist: %v", err)
	}
	other := d.node(prod)
	if _, err := d.replicas[1].s.Revoke(t.Context(), other.id.NodeID, auditRevoked); controlstore.CodeOf(err) != controlstream.CodeNoLeader {
		t.Errorf("on a follower: %v", err)
	}
	refused := errors.New("no audit entry")
	if _, err := d.leader.s.Revoke(t.Context(), other.id.NodeID, func(fleet.Node) ([]byte, error) { return nil, refused }); !errors.Is(err, refused) || !d.record(other.id.NodeID).RevokedAt.IsZero() {
		t.Errorf("a revocation without an audit entry: %v", err)
	}
}

// TestRevokeRacesARenewal: a revocation that meets a renewal of the same
// record is read again and never lost.
func TestRevokeRacesARenewal(t *testing.T) {
	d := deploy(t, options{})
	for range 20 {
		n := d.node(prod)
		raw := must(json.Marshal(renewRequest{Certificate: n.cert.Leaf.Raw, CSR: must(nodecert.Request(newKey(t)))(t), Source: sourceA}))(t)
		done := make(chan error, 1)
		go func() {
			_, err := d.leader.s.Status()[kindRenew].Answer(context.Background(), controlstore.PeerIdentity{Role: controlstore.RoleReplica}, raw)
			done <- err
		}()
		if _, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if d.record(n.id.NodeID).RevokedAt.IsZero() {
			t.Fatal("the renewal undid the revocation")
		}
	}
}
