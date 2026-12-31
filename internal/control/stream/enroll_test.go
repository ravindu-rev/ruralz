// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The source addresses of the tests' Enroll requests.
const (
	sourceA = "198.51.100.7:40001"
	sourceB = "198.51.100.8:40001"
)

// auditNothing is the audit entry of a token a test mints.
func auditNothing(t enrolltoken.Token) ([]byte, error) {
	return audit.Entry{Time: t.Expires, Actor: audit.Actor{Kind: audit.ActorSystem, Name: "test"}, Action: audit.ActionNodeTokenIssued, Target: "Cluster " + t.Cluster, Result: audit.ResultSuccess}.Encode()
}

// mint issues a token for a Cluster and returns its text.
func (d *deployment) mint(cluster string) string {
	d.t.Helper()
	text, _, err := d.leader.s.Mint(context.Background(), MintRequest{Cluster: cluster, Audit: auditNothing})
	if err != nil {
		d.t.Fatalf("mint: %v", err)
	}
	return text
}

// newcomer returns a Node that has not enrolled.
func (d *deployment) newcomer(cluster string) *scripted {
	d.t.Helper()
	return &scripted{d: d, id: nodecert.Identity{Cluster: cluster, NodeID: newNodeID(d.t)}, key: newKey(d.t)}
}

// request returns the Enroll request of a Node with a token.
func (n *scripted) request(token string) *controlv1.EnrollRequest {
	n.d.t.Helper()
	return &controlv1.EnrollRequest{Token: token, NodeId: n.id.NodeID, Csr: must(nodecert.Request(n.key))(n.d.t)}
}

// redeem has a Node redeem a token at a replica from sourceA.
func (r *replica) redeem(n *scripted, token string) (*controlv1.EnrollResponse, error) {
	return r.s.Enroll(context.Background(), sourceA, n.request(token))
}

// token returns the record of a token's text.
func (d *deployment) token(text string) fleet.EnrollmentToken {
	d.t.Helper()
	id := must(enrolltoken.Parse(text))(d.t).ID
	var rec fleet.EnrollmentToken
	var err error
	d.view(func(v controlstore.View) {
		rec, _, _, err = fleet.Get[fleet.EnrollmentToken](v, fleet.BucketEnrollmentTokens, id)
	})
	if err != nil {
		d.t.Fatal(err)
	}
	return rec
}

// retryAfter returns when an error says to ask again.
func retryAfter(t testing.TB, err error) time.Duration {
	t.Helper()
	var re *RetryError
	if !errors.As(err, &re) || code(err) != controlstream.CodeShed {
		t.Fatalf("%v does not say when to retry", err)
	}
	return re.After
}

// TestEnroll: a Node redeems a token at a follower over TLS without a
// certificate, is given what it verifies everything after with, and opens
// its stream with the certificate it was issued.
func TestEnroll(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	ref := d.deliver(prod, d.revision(upstream("orders", "v1", 10)))
	d.put(backup.BucketRecovery, backup.RetiredKey(7), d.retirement(d.root, 7, d.serverCA()))
	text := d.mint(prod)
	pins := must(enrolltoken.Parse(text))(t)
	n := d.newcomer(prod)
	resp, err := r.client(nil).Enroll(t.Context(), n.request(text))
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCluster() != prod || resp.GetEnvironment() != live {
		t.Errorf("enrolled into %s of %s", resp.GetCluster(), resp.GetEnvironment())
	}
	if capin.Fingerprint(resp.GetServerCa()) != pins.ServerCA || pins.ServerCA != d.serverCA() {
		t.Error("the server CA is not the one the token pins")
	}
	if capin.Fingerprint(resp.GetTrustRoot()) != pins.TrustRoot {
		t.Error("the trust root is not the one the token pins")
	}
	root, err := signed.ParsePublicKey(resp.GetTrustRoot())
	if err != nil {
		t.Fatal(err)
	}
	var set signed.AnchorSet
	id := must(signed.KeyID(root))(t)
	if err := signed.Open(must(controlstream.Envelope(resp.GetAnchorSet()))(t), map[string]*ecdsa.PublicKey{id: root}, &set); err != nil || set.ServerCAFingerprint != pins.ServerCA {
		t.Errorf("the anchor set %+v: %v", set, err)
	}
	if len(resp.GetRootLinks()) != 0 || len(resp.GetRetirementRecords()) != 1 {
		t.Errorf("%d root links and %d retirement records", len(resp.GetRootLinks()), len(resp.GetRetirementRecords()))
	}

	if len(resp.GetCertificateChain()) != 2 {
		t.Fatalf("a chain of %d certificates", len(resp.GetCertificateChain()))
	}
	leaf := must(x509.ParseCertificate(resp.GetCertificateChain()[0]))(t)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: must(r.ca.Pool(pki.KindNode))(t), CurrentTime: d.clk.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("the certificate: %v", err)
	}
	if got := must(nodecert.Of(leaf))(t); got != n.id || !n.key.PublicKey.Equal(leaf.PublicKey) {
		t.Errorf("a certificate of %+v", got)
	}
	if got := leaf.NotAfter.Sub(d.clk.Now()); got > pki.NodeLifetime || got < pki.NodeLifetime-time.Minute {
		t.Errorf("a certificate for %s", got)
	}

	want := fleet.Node{
		ID: n.id.NodeID, Cluster: prod, Environment: live, Admission: pins.ID, EnrolledAt: d.clk.Now(),
		Serials: []string{leaf.SerialNumber.Text(16)}, NotAfter: leaf.NotAfter,
	}
	got := d.record(n.id.NodeID)
	if got.ID != want.ID || got.Cluster != want.Cluster || got.Environment != want.Environment || got.Admission != want.Admission ||
		!got.EnrolledAt.Equal(want.EnrolledAt) || len(got.Serials) != 1 || got.Serials[0] != want.Serials[0] || !got.NotAfter.Equal(want.NotAfter) || !got.RevokedAt.IsZero() {
		t.Errorf("the record is %+v, want %+v", got, want)
	}
	if rec := d.token(text); rec.UsedAt.IsZero() || rec.NodeID != n.id.NodeID {
		t.Errorf("the token's record is %+v", rec)
	}
	entries := d.audits(audit.ActionNodeEnrolled)
	if len(entries) != 1 || entries[0].Actor != (audit.Actor{Kind: audit.ActorNode, Name: n.id.NodeID}) || entries[0].Result != audit.ResultSuccess ||
		!strings.HasPrefix(entries[0].Source, "127.0.0.1:") || !strings.Contains(entries[0].Target, prod) || !strings.Contains(entries[0].Target, pins.ID) {
		t.Errorf("audited %+v", entries)
	}

	n.cert, n.anchor = &tls.Certificate{Certificate: resp.GetCertificateChain(), Leaf: leaf, PrivateKey: n.key}, must(set.Version.Nanos())(t)
	l := n.open(r)
	l.ack(l.take())
	r.settled(n, ref)
}

// TestEnrollGivesTheRootLinks: a token minted before a root rotation pins
// the root of then, from which the root links lead to the newest.
func TestEnrollGivesTheRootLinks(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	before := d.mint(prod)
	next := d.rotateRoot()
	after := d.mint(prod)
	d.anchor(next, d.clk.Now(), testStart().Add(-time.Hour))
	for name, text := range map[string]string{"minted before": before, "minted after": after} {
		resp, err := r.redeem(d.newcomer(prod), text)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		pin := must(enrolltoken.Parse(text))(t).TrustRoot
		// The first root and what each link leads to are the chain; the pin
		// is one of its roots.
		roots := []string{capin.Fingerprint(resp.GetTrustRoot())}
		for _, l := range resp.GetRootLinks() {
			var link signed.RootLink
			if err := signed.Open(must(controlstream.Envelope(l))(t), map[string]*ecdsa.PublicKey{must(signed.KeyID(&d.root.PublicKey))(t): &d.root.PublicKey}, &link); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			roots = append(roots, capin.Fingerprint(link.RootKey))
		}
		if len(roots) != 2 || roots[0] != must(enrolltoken.Parse(before))(t).TrustRoot || roots[1] != must(enrolltoken.Parse(after))(t).TrustRoot {
			t.Errorf("%s: the chain is %v, want the root of each token", name, roots)
		}
		if pin != roots[0] && pin != roots[1] {
			t.Errorf("%s: the token pins no root of the chain", name)
		}
	}
}

// TestMint: a token admits one Node into its Cluster for an hour, is stored
// as a hash alone, and commits with its audit entry.
func TestMint(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	d.clk.Advance(1500 * time.Millisecond)
	text, tok, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing})
	if err != nil {
		t.Fatal(err)
	}
	if parsed := must(enrolltoken.Parse(text))(t); parsed.ID != tok.ID || !bytes.Equal(parsed.Secret, tok.Secret) || parsed.Cluster != prod {
		t.Errorf("the text holds %+v, want %+v", parsed, tok)
	}
	if want := testStart().Add(TokenLifetime + time.Second); !tok.Expires.Equal(want) {
		t.Errorf("the token expires at %s, want %s", tok.Expires, want)
	}
	rec := d.token(text)
	if rec.Hash != tokenHash(text) || rec.Cluster != prod || !rec.IssuedAt.Equal(d.clk.Now()) || !rec.Expires.Equal(tok.Expires) || !rec.UsedAt.IsZero() {
		t.Errorf("the record is %+v", rec)
	}
	d.view(func(v controlstore.View) {
		r, _ := v.Record(fleet.BucketEnrollmentTokens, tok.ID)
		if bytes.Contains(r.Value, []byte(text)) || bytes.Contains(r.Value, []byte(strings.TrimPrefix(text, enrolltoken.Prefix))) {
			t.Error("the record holds the token's text")
		}
	})
	if got := d.audits(audit.ActionNodeTokenIssued); len(got) != 1 {
		t.Errorf("audited %+v", got)
	}

	if _, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: "staging", Audit: auditNothing}); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("a token for a Cluster that is not defined: %v", err)
	}
	if _, _, err := d.replicas[1].s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing}); code(err) != controlstream.CodeNoLeader {
		t.Errorf("a token of a follower: %v", err)
	}
	unread := errors.New("no audit entry")
	if _, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: func(enrolltoken.Token) ([]byte, error) { return nil, unread }}); !errors.Is(err, unread) {
		t.Errorf("a token whose audit entry fails: %v", err)
	}
	n := 0
	d.view(func(v controlstore.View) { n = len(v.AuditEntries()) })
	if got := len(d.audits(audit.ActionNodeTokenIssued)); got != 1 || n < 1 {
		t.Errorf("%d tokens were audited, want 1", got)
	}
}

// TestMintNeedsTheTrustRoot: a Node could verify nothing before a trust
// root signed an anchor set, so no token is minted.
func TestMintNeedsTheTrustRoot(t *testing.T) {
	d := deploy(t, options{bare: true})
	d.define(prod)
	if _, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing}); code(err) != CodeKeyUnavailable {
		t.Errorf("a token without a trust root: %v", err)
	}
	if err := d.leader.keys.PinRoot(t.Context(), &d.root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing}); code(err) != CodeKeyUnavailable {
		t.Errorf("a token without an anchor set: %v", err)
	}
	d.anchor(d.root, testStart(), testStart())
	d.mint(prod)
}

// TestMintingQuota: a Cluster's quota counts the tokens of the last hour,
// redeemed or not, and the refusal says when the oldest leaves it.
func TestMintingQuota(t *testing.T) {
	d := deploy(t, options{})
	d.limits.set(100, 2)
	first := d.mint(prod)
	if _, err := d.replicas[0].redeem(d.newcomer(prod), first); err != nil {
		t.Fatal(err)
	}
	d.clk.Advance(20 * time.Minute)
	d.mint(prod)
	d.clk.Advance(10 * time.Minute)
	_, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing})
	if got := retryAfter(t, err); got != 30*time.Minute {
		t.Errorf("retry after %s, want 30m: %v", got, err)
	}
	d.mint(other)
	d.clk.Advance(30 * time.Minute)
	d.mint(prod)
	_, _, err = d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing})
	if got := retryAfter(t, err); got != 20*time.Minute {
		t.Errorf("retry after %s, want 20m", got)
	}
	d.limits.set(100, 1)
	_, _, err = d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing})
	if got := retryAfter(t, err); got != time.Hour {
		t.Errorf("after the quota fell: retry after %s, want 1h", got)
	}
}

// TestNodeCap: a Cluster at its cap mints no token and admits no Node. The
// Node is told to ask again: its token locks nobody out and is good once a
// place is free, or the cap rises.
func TestNodeCap(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	d.limits.set(1, 100)
	n, m, last := d.newcomer(prod), d.newcomer(prod), d.newcomer(prod)
	first, second, third := d.mint(prod), d.mint(prod), d.mint(prod)
	if _, err := r.redeem(n, first); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing}); retryAfter(t, err) != capacityAge {
		t.Errorf("a token of a full Cluster: %v", err)
	}
	d.mint(other)
	for range lockFailures + 1 {
		if _, err := r.redeem(m, second); retryAfter(t, err) != capacityAge || !strings.Contains(err.Error(), "as many Nodes as its cap of 1 allows") {
			t.Fatalf("a Node past the cap: %v", err)
		}
	}
	if _, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked); err != nil {
		t.Fatal(err)
	}
	d.clk.Advance(capacityFloor)
	if _, err := r.redeem(m, second); err != nil {
		t.Errorf("after a place was freed: %v", err)
	}
	if _, err := r.redeem(last, third); retryAfter(t, err) != capacityAge {
		t.Errorf("a Node past the cap once more: %v", err)
	}
	d.limits.set(2, 100)
	if _, err := r.redeem(last, third); err != nil {
		t.Errorf("after the cap rose: %v", err)
	}
	// A place is free again once a certificate expired.
	d.clk.Advance(pki.NodeLifetime)
	if _, err := r.redeem(d.newcomer(prod), d.mint(prod)); err != nil {
		t.Errorf("after the certificates expired: %v", err)
	}
}

// TestNodeCapOfAnEarlierLeader: a leader of the release before refuses a good
// token at the Node cap with RZ-CP-001 and says that it was not used. A
// replica of this release tells the Node to ask again all the same, and
// counts no failure.
func TestNodeCapOfAnEarlierLeader(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	const full = "the Cluster is at its Node cap: Cluster " + prod + " holds 1"
	r.store.leaderSays(kindEnroll, `{"code":"RZ-CP-001","detail":"`+full+`","kept":true}`)
	n, text := d.newcomer(prod), d.mint(prod)
	for range lockFailures + 1 {
		if _, err := r.redeem(n, text); retryAfter(t, err) != capacityAge || !strings.Contains(err.Error(), full) {
			t.Fatalf("a Node past the cap: %v", err)
		}
	}
}

// TestNodeCapAfterEnrollingAgain: Nodes that have to enroll again under
// another node.id, since a restore refuses their certificates or their
// Cluster moved to another Environment, find room in a Cluster that was
// full: their earlier records hold no place.
func TestNodeCapAfterEnrollingAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(d *deployment)
	}{
		{"a restore without a revocation list", func(d *deployment) { d.restored(nil) }},
		{"a Cluster that moved", func(d *deployment) {
			d.put(fleet.BucketClusters, prod, fleet.Cluster{Name: prod, Spec: v1alpha1.ClusterSpec{Environment: "staging"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := deploy(t, options{})
			r := d.replicas[0]
			const nodes = 2
			d.limits.set(nodes, 100)
			for range nodes {
				if _, err := r.redeem(d.newcomer(prod), d.mint(prod)); err != nil {
					t.Fatal(err)
				}
			}
			full := func() bool {
				d.clk.Advance(capacityFloor)
				_, _, err := d.leader.s.Mint(t.Context(), MintRequest{Cluster: prod, Audit: auditNothing})
				return code(err) == controlstream.CodeShed
			}
			if !full() {
				t.Fatal("a Cluster at its cap mints a token")
			}
			tc.change(d)
			for i := range nodes {
				if full() {
					t.Fatalf("no room for Node %d of %d that enrolls again", i+1, nodes)
				}
				if _, err := r.redeem(d.newcomer(prod), d.mint(prod)); err != nil {
					t.Fatalf("Node %d enrolls again: %v", i+1, err)
				}
			}
			if !full() {
				t.Error("the Nodes that enrolled again do not count")
			}
		})
	}
}

// auditRevoked is the audit entry of a revocation.
func auditRevoked(n fleet.Node) ([]byte, error) {
	return audit.Entry{Time: n.RevokedAt, Actor: audit.Actor{Kind: audit.ActorSystem, Name: "test"}, Action: audit.ActionNodeRevoked, Target: "node " + n.ID, Result: audit.ResultSuccess}.Encode()
}

// TestEnrollRefusals: each request that admits nobody ends with its code
// and changes nothing.
func TestEnrollRefusals(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	leader, r := d.replicas[0], d.replicas[1]
	good := d.mint(prod)
	changed := func(change func(*enrolltoken.Token)) string {
		tok := must(enrolltoken.Parse(good))(t)
		change(&tok)
		return must(tok.Encode())(t)
	}
	used := d.mint(prod)
	enrolled := d.newcomer(prod)
	if _, err := r.redeem(enrolled, used); err != nil {
		t.Fatal(err)
	}
	revoked := d.node(prod)
	if _, err := leader.s.Revoke(t.Context(), revoked.id.NodeID, auditRevoked); err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	weak := must(x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, p384))(t)
	cases := map[string]struct {
		req  func(n *scripted) *controlv1.EnrollRequest
		want string
	}{
		"no token":            {func(n *scripted) *controlv1.EnrollRequest { return n.request("") }, controlstream.CodeToken},
		"no Enrollment token": {func(n *scripted) *controlv1.EnrollRequest { return n.request("eyJhbGciOiJSUzI1NiJ9.e30.c2ln") }, controlstream.CodeToken},
		"another secret": {func(n *scripted) *controlv1.EnrollRequest {
			return n.request(changed(func(t *enrolltoken.Token) { t.Secret = make([]byte, enrolltoken.SecretBytes) }))
		}, controlstream.CodeToken},
		"another Cluster": {func(n *scripted) *controlv1.EnrollRequest {
			return n.request(changed(func(t *enrolltoken.Token) { t.Cluster = other }))
		}, controlstream.CodeToken},
		"another pin": {func(n *scripted) *controlv1.EnrollRequest {
			return n.request(changed(func(t *enrolltoken.Token) { t.ServerCA = digestText }))
		}, controlstream.CodeToken},
		"an unknown token": {func(n *scripted) *controlv1.EnrollRequest {
			return n.request(changed(func(t *enrolltoken.Token) { t.ID = "01MBG28E80CCTSXNANB98F5EE3" }))
		}, controlstream.CodeToken},
		"a used token": {func(n *scripted) *controlv1.EnrollRequest { return n.request(used) }, controlstream.CodeToken},
		"a node.id that is no ULID": {func(n *scripted) *controlv1.EnrollRequest {
			req := n.request(good)
			req.NodeId = "node-1"
			return req
		}, controlstream.CodeToken},
		"no request to sign": {func(n *scripted) *controlv1.EnrollRequest {
			req := n.request(good)
			req.Csr = []byte("csr")
			return req
		}, controlstream.CodeToken},
		"a key that is not P-256": {func(n *scripted) *controlv1.EnrollRequest {
			req := n.request(good)
			req.Csr = weak
			return req
		}, controlstream.CodeToken},
		"an enrolled node.id": {func(n *scripted) *controlv1.EnrollRequest {
			req := n.request(good)
			req.NodeId = enrolled.id.NodeID
			return req
		}, controlstream.CodeNodeTaken},
		"a revoked node.id": {func(n *scripted) *controlv1.EnrollRequest {
			req := n.request(good)
			req.NodeId = revoked.id.NodeID
			return req
		}, controlstream.CodeNodeTaken},
	}
	before := len(d.audits(audit.ActionNodeEnrolled))
	i := 0
	for name, c := range cases {
		n := d.newcomer(prod)
		// Each case has a source of its own, so none is locked out.
		i++
		_, err := r.s.Enroll(t.Context(), strings.Replace(sourceA, "7:", "1"+string(rune('0'+i%10))+string(rune('0'+i/10))+":", 1), c.req(n))
		if code(err) != c.want {
			t.Errorf("%s: %v, want %s", name, err, c.want)
		}
		if rec := d.record(n.id.NodeID); rec.ID != "" {
			t.Errorf("%s: the Node is enrolled", name)
		}
	}
	if got := len(d.audits(audit.ActionNodeEnrolled)); got != before {
		t.Errorf("%d enrollments were audited", got-before)
	}
	n := d.newcomer(prod)
	r.store.setCut(true)
	if _, err := r.s.Enroll(t.Context(), sourceB, n.request(good)); code(err) != controlstream.CodeNoLeader {
		t.Errorf("without a leader: %v", err)
	}
	r.store.setCut(false)
	if _, err := r.s.Enroll(t.Context(), sourceB, n.request(" "+good+"\n")); err != nil {
		t.Errorf("the token is still good, white space around it or not: %v", err)
	}
	late := d.mint(prod)
	d.clk.Advance(TokenLifetime)
	if _, err := r.s.Enroll(t.Context(), sourceB, d.newcomer(prod).request(late)); code(err) != controlstream.CodeToken {
		t.Errorf("an expired token: %v", err)
	}
}

// TestEnrollAgain: a Node whose answer was lost redeems its token again and
// is given the same certificate, on any replica; nobody else is, and not
// once it is revoked.
func TestEnrollAgain(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	n := d.newcomer(prod)
	text := d.mint(prod)
	first, err := d.replicas[0].redeem(n, text)
	if err != nil {
		t.Fatal(err)
	}
	again, err := d.replicas[1].redeem(n, text)
	if err != nil || len(again.GetCertificateChain()) != 2 || !bytes.Equal(again.GetCertificateChain()[0], first.GetCertificateChain()[0]) {
		t.Fatalf("the second answer: %v", err)
	}
	if got := len(d.audits(audit.ActionNodeEnrolled)); got != 1 {
		t.Errorf("%d enrollments were audited, want 1", got)
	}
	thief := *n
	thief.key = newKey(t)
	if _, err := d.replicas[1].redeem(&thief, text); code(err) != controlstream.CodeToken {
		t.Errorf("another key: %v", err)
	}
	if _, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked); err != nil {
		t.Fatal(err)
	}
	if _, err := d.replicas[1].redeem(n, text); code(err) != controlstream.CodeToken {
		t.Errorf("a revoked Node: %v", err)
	}
}

// TestTokenAdmitsOneNode: of several Nodes that redeem one token at once
// one enrolls.
func TestTokenAdmitsOneNode(t *testing.T) {
	const nodes = 8
	d := deploy(t, options{replicas: 2})
	text := d.mint(prod)
	errs := make([]error, nodes)
	var wg sync.WaitGroup
	for i := range nodes {
		n := d.newcomer(prod)
		wg.Go(func() { _, errs[i] = d.replicas[i%2].redeem(n, text) })
	}
	wg.Wait()
	enrolled := 0
	for _, err := range errs {
		switch code(err) {
		case "":
			enrolled++
		case controlstream.CodeToken:
		default:
			t.Errorf("a Node that came too late reads %v", err)
		}
	}
	if enrolled != 1 || len(d.audits(audit.ActionNodeEnrolled)) != 1 {
		t.Errorf("%d Nodes enrolled with one token", enrolled)
	}
}

// TestEnrollIsLocked: ten rejected tokens lock their address and Cluster on
// every replica for ten minutes, and no other Cluster's Nodes behind that
// address.
func TestEnrollIsLocked(t *testing.T) {
	d := deploy(t, options{replicas: 3})
	forged := func(cluster string) string {
		tok := must(enrolltoken.Parse(d.mint(cluster)))(t)
		tok.Secret = make([]byte, enrolltoken.SecretBytes)
		return must(tok.Encode())(t)
	}
	good, others := d.mint(prod), d.mint(other)
	bad := forged(prod)
	for i := range lockFailures {
		// Half of them at each of two replicas: the leader counts all.
		if _, err := d.replicas[1+i%2].redeem(d.newcomer(prod), bad); code(err) != controlstream.CodeToken {
			t.Fatalf("rejected token %d: %v", i, err)
		}
	}
	for _, r := range d.replicas {
		_, err := r.redeem(d.newcomer(prod), good)
		if got := retryAfter(t, err); got != lockWindow {
			t.Errorf("%s: retry after %s, want %s: %v", r.id, got, lockWindow, err)
		}
	}
	if _, err := d.replicas[1].redeem(d.newcomer(other), others); err != nil {
		t.Errorf("another Cluster behind the address: %v", err)
	}
	if _, err := d.replicas[1].s.Enroll(t.Context(), sourceB, d.newcomer(prod).request(good)); err != nil {
		t.Errorf("another address: %v", err)
	}
	d.clk.Advance(lockWindow)
	if _, err := d.replicas[1].redeem(d.newcomer(prod), d.mint(prod)); err != nil {
		t.Errorf("after the lock: %v", err)
	}
}

// TestEnrollIsLockedOnOneReplica: a replica locks on its own what it
// refuses without the leader.
func TestEnrollIsLockedOnOneReplica(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	asked := r.store.requests(kindEnroll)
	for i := range lockFailures {
		if _, err := r.redeem(d.newcomer(prod), "rznode1.x"); code(err) != controlstream.CodeToken {
			t.Fatalf("malformed token %d: %v", i, err)
		}
	}
	_, err := r.redeem(d.newcomer(prod), "rznode1.x")
	if got := retryAfter(t, err); got != lockWindow {
		t.Errorf("retry after %s: %v", got, err)
	}
	if got := r.store.requests(kindEnroll); got != asked {
		t.Errorf("%d malformed tokens reached the leader", got-asked)
	}
	// A text that names no Cluster locks none.
	if _, err := r.redeem(d.newcomer(prod), d.mint(prod)); err != nil {
		t.Errorf("a good token from the same address: %v", err)
	}
}

// TestEnrollIsPaced: more requests than an address may send for a Cluster read
// RZ-CP-010 with the time to the next.
func TestEnrollIsPaced(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	n := d.newcomer(prod)
	text := d.mint(prod)
	for i := range enrollBurst {
		if _, err := r.redeem(n, text); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	_, err := r.redeem(n, text)
	if got := retryAfter(t, err); got != time.Second {
		t.Errorf("retry after %s: %v", got, err)
	}
	if _, err := r.s.Enroll(t.Context(), sourceB, n.request(text)); err != nil {
		t.Errorf("another address: %v", err)
	}
	d.clk.Advance(time.Second)
	if _, err := r.redeem(n, text); err != nil {
		t.Errorf("a second later: %v", err)
	}
}

// TestEnrollForwards: a replica has a bounded number of requests with the
// leader, and one more reads RZ-CP-010.
func TestEnrollForwards(t *testing.T) {
	d := deploy(t, options{})
	r := d.replicas[0]
	for range maxForwards {
		r.s.forwards <- struct{}{}
	}
	text := d.mint(prod)
	if _, err := r.redeem(d.newcomer(prod), text); retryAfter(t, err) != time.Second {
		t.Errorf("a request past the bound: %v", err)
	}
	<-r.s.forwards
	if _, err := r.redeem(d.newcomer(prod), text); err != nil {
		t.Errorf("a request within it: %v", err)
	}
}

// TestEnrollWaitsForItsReplica: a replica answers an Enroll once its own
// Control Store holds the Node, since the Node dials it next, and after five
// seconds with what it has.
func TestEnrollWaitsForItsReplica(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	enroll := func() <-chan error {
		n, text := d.newcomer(prod), d.mint(prod)
		r.lag()
		done := make(chan error, 1)
		go func() {
			_, err := r.redeem(n, text)
			done <- err
		}()
		waitFor(t, "the enrollment", func() bool { return d.record(n.id.NodeID).ID != "" })
		return done
	}
	// No other timer is due with the wait's.
	d.clk.Advance(300 * time.Millisecond)
	at := d.clk.Now().Add(catchUp)
	done := enroll()
	d.due(at)
	select {
	case err := <-done:
		t.Fatalf("the replica answered before it held the Node: %v", err)
	default:
	}
	r.catchUp()
	if err := d.result(done); err != nil {
		t.Errorf("once the replica caught up: %v", err)
	}
	done = enroll()
	d.due(at)
	d.clk.Set(at)
	if err := d.result(done); err != nil {
		t.Errorf("after five seconds: %v", err)
	}
	r.catchUp()
}

// TestEnrollmentsAreCounted: the leader counts each enrollment issued and
// revoked, and each refusal once, those a follower makes alone included.
func TestEnrollmentsAreCounted(t *testing.T) {
	d := deploy(t, options{replicas: 2})
	r := d.replicas[1]
	n := d.newcomer(prod)
	if _, err := r.redeem(n, d.mint(prod)); err != nil {
		t.Fatal(err)
	}
	// The leader refuses one and the follower two by itself.
	forged := must(enrolltoken.Parse(d.mint(prod)))(t)
	forged.Secret = make([]byte, enrolltoken.SecretBytes)
	for _, text := range []string{must(forged.Encode())(t), "", "rznode1.x"} {
		if _, err := r.redeem(d.newcomer(prod), text); code(err) != controlstream.CodeToken {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := d.leader.s.Revoke(t.Context(), n.id.NodeID, auditRevoked); err != nil {
			t.Fatal(err)
		}
	}
	d.pass(1)
	d.leader.counts(3, catalog.ControlEnrollmentsTotal, resultRejected)
	d.pass(2)
	for result, want := range map[string]float64{resultIssued: 1, resultRejected: 3, resultRevoked: 1} {
		if got := d.leader.value(catalog.ControlEnrollmentsTotal, result); got != want {
			t.Errorf("%s = %v, want %v", result, got, want)
		}
	}
}
