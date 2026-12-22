// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// codeRevoked is the code a Node refuses a revoked credential with.
const codeRevoked = "RZ-AUTH-004"

// refusedIdentity is how a stream ends whose Node certificate is not
// admitted: the gRPC status PermissionDenied with the code.
const refusedIdentity = "7 " + controlstream.CodeIdentity

// TestIdentity takes credentials through their life on one deployment: those
// of the Nodes' clients, which are revoked for a Cluster
// (docs/architecture/08-security-and-identity.md "Revocation"), and those of
// the Nodes, which are revoked, renewed and replaced
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and mTLS").
func TestIdentity(t *testing.T) {
	s := newSite(t)
	x := newClients(t, s)
	d := s.bringUp(t, "identity", "")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": x.bundle()}, "Add the Bundle")
	t.Run("revoked credentials", func(t *testing.T) { revokedCredentials(t, d, x) })
	t.Run("a revocation that does not verify", func(t *testing.T) { unverified(t, d, x) })
	t.Run("a revoked Node", func(t *testing.T) { revokedNode(t, d) })
	t.Run("a renewed certificate", func(t *testing.T) { renewed(t, d) })
	t.Run("a certificate that ended while away", func(t *testing.T) { lapsed(t, d) })
	t.Run("a Cluster in another Environment", func(t *testing.T) { moved(t, d) })
}

// clients are who calls the Nodes of TestIdentity, and who vouches for them:
// an identity provider for their tokens, a Consumer for their API keys, and
// a CA for their certificates, which the https listener of the Nodes asks
// for.
type clients struct {
	s        *site
	idp      *mockidp.Server
	partners *pki.CA
	shop     *pki.CA
	port     int
	// The files a Node resolves the Bundle's secrets from.
	partnersFile, certFile, keyFile string
}

// shopHost is the name the certificate of the https listener is for.
const shopHost = "shop.test"

// newClients starts the identity provider and gives every Node of the site
// what it needs to know the clients by.
func newClients(t *testing.T, s *site) *clients {
	t.Helper()
	x := &clients{s: s, port: proc.FreePort(t)}
	dir := t.TempDir()
	until := epoch().AddDate(1, 0, 0)
	authority := func(name string, from time.Time) *pki.CA {
		ca, err := pki.NewCA(pki.CAOptions{CommonName: name, NotBefore: from, NotAfter: until})
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	server := func(ca *pki.CA, from time.Time) *pki.Leaf {
		l, err := ca.Issue(pki.LeafOptions{CommonName: "server", DNSNames: []string{shopHost}, IPAddresses: loopback(), Server: true, NotBefore: from, NotAfter: until})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	// The Nodes check the identity provider's certificate on the real clock.
	today, start := time.Now().Add(-time.Hour), epoch().Add(-time.Hour)
	providers := authority("The providers' CA", today)
	conf, err := server(providers, today).ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	if x.idp, err = mockidp.Start(context.WithoutCancel(t.Context()), mockidp.Config{TLS: conf, Now: s.clk.Now}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.idp.Close() })
	x.partners, x.shop = authority("Partners", start), authority("The shop's CA", start)
	x.partnersFile = filepath.Join(dir, "partners.pem")
	if err := x.partners.WriteFile(x.partnersFile); err != nil {
		t.Fatal(err)
	}
	if x.certFile, x.keyFile, err = server(x.shop, start).WriteFiles(dir, "web"); err != nil {
		t.Fatal(err)
	}
	s.nodeCAs = providers.Pool()
	s.nodeEnv = map[string]string{setting.EnvSecretRoot: dir}
	return x
}

// bundle returns the suite's Bundle with an https listener and a Route for
// each kind of credential.
func (x *clients) bundle() string {
	file := func(path string) string { return fmt.Sprintf("{secretRef: {provider: file, name: %q}}", path) }
	x.s.listeners = fmt.Sprintf("{name: secure, protocol: https, port: %d, tls: {certificates: [{name: web, certificate: %s, privateKey: %s}]}}",
		x.port, file(x.certFile), file(x.keyFile))
	return x.s.bundle(
		guard("token", "auth.jwt", fmt.Sprintf("issuers: [{issuer: %q, jwksUrl: %q, audiences: [shop]}]", x.idp.Issuer(), x.idp.JWKSURL()), "web"),
		apiKeys(leakedKey, goodKey),
		guard("partner", "auth.mtls", "caCertificate: "+file(x.partnersFile), "secure"),
	)
}

// guard returns the documents of a Policy and of the Route of the same name
// and path that it guards on a listener.
func guard(name, kind, config, listener string) string {
	return fmt.Sprintf(`apiVersion: ruralz/v1alpha1
kind: Policy
metadata: {name: %[1]s}
spec: {type: %[2]s, config: {%[3]s}}
---
apiVersion: ruralz/v1alpha1
kind: Route
metadata: {name: %[1]s}
spec: {match: {path: {prefix: /%[1]s}}, listeners: [%[4]s], upstreams: [{name: orders}], policies: [{name: %[1]s}]}
`, name, kind, config, listener)
}

// The API keys of the Consumer.
const leakedKey, goodKey = "leaked-key", "good-key"

// apiKeys returns the documents of a Consumer with API keys and of a Route
// that takes them.
func apiKeys(keys ...string) string {
	named := make([]string, 0, len(keys))
	for _, k := range keys {
		named = append(named, fmt.Sprintf("{name: %s, hash: %q}", k, keyHash(k)))
	}
	return guard("key", "auth.api-key", "", "web") + fmt.Sprintf(`---
apiVersion: ruralz/v1alpha1
kind: Consumer
metadata: {name: acme}
spec: {credentials: {apiKeys: [%s]}}
`, strings.Join(named, ", "))
}

// keyHash is what a Consumer and a revocation entry name an API key by.
func keyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// credential is what a client presents to a Route, and the item by which a
// revocation names it, one member of which is its id.
type credential struct {
	path        string
	header      []string
	certificate *tls.Certificate
	item        map[string]string
	id          string
}

// token issues a token that ends in half a day.
func (x *clients) token(t *testing.T, jti string) credential {
	t.Helper()
	end := x.s.clk.Now().Add(12 * time.Hour).Truncate(time.Second)
	tok, err := x.idp.Mint(mockidp.ES256, map[string]any{"aud": "shop", "sub": "ann", "jti": jti, "exp": end.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return credential{path: "/token", header: []string{"Authorization", "Bearer " + tok}, id: jti, item: map[string]string{
		"type": "jwt", "issuer": x.idp.Issuer(), "jti": jti, "exp": end.Format(time.RFC3339),
	}}
}

// apiKey returns an API key.
func apiKey(key string) credential {
	hash := keyHash(key)
	return credential{path: "/key", header: []string{"X-Api-Key", key}, id: hash, item: map[string]string{"type": "api-key", "hash": hash}}
}

// certificate issues a client certificate.
func (x *clients) certificate(t *testing.T, name string) credential {
	t.Helper()
	l, err := x.partners.Issue(pki.LeafOptions{CommonName: name, Client: true, NotBefore: epoch().Add(-time.Hour), NotAfter: epoch().AddDate(1, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	return credential{path: "/partner", certificate: &c, id: serial(&c), item: map[string]string{
		"type": "certificate", "issuer": l.Cert.Issuer.String(), "serial": serial(&c), "notAfter": l.Cert.NotAfter.Format(time.RFC3339),
	}}
}

// present has a client present a credential to a Node.
func (x *clients) present(n *node, c credential) reply {
	if c.certificate == nil {
		return n.request(c.path, c.header...)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+net.JoinHostPort(n.host, strconv.Itoa(x.port))+c.path, nil)
	if err != nil {
		return reply{body: err.Error()}
	}
	return ask(req, &tls.Config{
		MinVersion: tls.VersionTLS13, RootCAs: x.shop.Pool(), ServerName: shopHost, Certificates: []tls.Certificate{*c.certificate}, Time: x.s.clk.Now,
	})
}

// revoked reports whether a Node refuses every credential as revoked.
func (x *clients) revoked(n *node, all []credential) bool {
	return !slices.ContainsFunc(all, func(c credential) bool {
		r := x.present(n, c)
		return r.status != http.StatusUnauthorized || r.code != codeRevoked
	})
}

// admitted reports whether a Node admits every credential.
func (x *clients) admitted(n *node, all []credential) bool {
	return !slices.ContainsFunc(all, func(c credential) bool { return x.present(n, c).status != http.StatusOK })
}

// others are credentials of each kind that nobody revoked.
func (x *clients) others(t *testing.T) []credential {
	t.Helper()
	return []credential{x.token(t, "t-other"), apiKey(goodKey), x.certificate(t, "partner-b")}
}

// enforces waits until a Node refuses what is revoked and admits what is
// not, and checks that no revoked credential passes on the way.
func (x *clients) enforces(t *testing.T, n *node, revoked []credential) {
	t.Helper()
	kept := x.others(t)
	x.s.clk.until(t, "Node "+n.name+" to refuse what is revoked and to admit the rest", 0, func() bool {
		for _, c := range revoked {
			if x.present(n, c).status == http.StatusOK {
				t.Fatalf("Node %s admits a revoked credential on %s", n.name, c.path)
			}
		}
		return x.revoked(n, revoked) && x.admitted(n, kept)
	})
}

// revoke has a security-admin revoke a credential for a Cluster.
func (d *deployment) revoke(t *testing.T, cluster string, c credential) {
	t.Helper()
	d.staff.sec.call(t, http.MethodPost, "/api/v1/revocations", map[string]any{"cluster": cluster, "item": c.item, "reason": "leaked"}, nil)
}

// brings picks the messages that carry the revocation of what an id names,
// signed by a key when it is not "".
func brings(id, key string) func(message) bool {
	return func(m message) bool {
		return slices.ContainsFunc(m.down.GetRevocationUpdate().GetEntries(), func(e *controlv1.Signed) bool {
			var entry struct {
				Item struct {
					JTI    string `json:"jti"`
					Hash   string `json:"hash"`
					Serial string `json:"serial"`
				} `json:"item"`
			}
			if json.Unmarshal(e.GetPayload(), &entry) != nil || key != "" && e.GetKeyId() != key {
				return false
			}
			return slices.Contains([]string{entry.Item.JTI, entry.Item.Hash, entry.Item.Serial}, id)
		})
	}
}

// revokedCredentials: what is revoked for a Cluster reaches its Nodes over
// their streams within seconds, and only them; a Node then refuses it with
// RZ-AUTH-004 and nothing else, also when it starts again while every
// replica is away, and once a rotated online key signs the entries.
func revokedCredentials(t *testing.T, d *deployment, x *clients) {
	eu, us := d.newCluster("eu", ""), d.newCluster("us", "")
	for _, c := range []*cluster{eu, us} {
		c.release(t, "r1")
		c.start(t, 1)
	}
	n, other := eu.nodes[0], us.nodes[0]
	leaked := []credential{x.token(t, "t-leaked"), apiKey(leakedKey), x.certificate(t, "partner-a")}
	d.clk.until(t, "both Nodes to admit every credential", 0, func() bool { return x.admitted(n, leaked) && x.admitted(other, leaked) })
	mark := d.tap.mark()
	for _, c := range leaked {
		d.revoke(t, eu.name, c)
	}
	d.clk.until(t, "the Node to refuse what was revoked", 5*time.Second, func() bool { return x.revoked(n, leaked) })
	x.enforces(t, n, leaked)
	if !x.admitted(other, leaked) {
		t.Error("a Node of another Cluster refuses what was not revoked for it")
	}
	for _, c := range leaked {
		if sent := d.tap.since(mark, brings(c.id, "")); len(sent) != 1 || sent[0].node != n.id() {
			t.Errorf("the revocation of %v went out with %v, want one update to the Node of its Cluster", c.item, sent)
		}
	}
	leader := d.leader(t)
	d.clk.until(t, "the leader to count the entries of the Cluster that has the most", 0, func() bool {
		return leader.metrics().Sum(catalog.ControlRevocationEntries, nil) == float64(len(leaked))
	})

	for _, r := range d.replicas {
		r.kill()
	}
	n.stop(t)
	n.start(t)
	d.clk.until(t, "the Node to serve again", 0, func() bool { return n.ready() && serve(eu.nodes, "r1") })
	x.enforces(t, n, leaked)
	d.clk.until(t, "the Node to say that it may lack a revocation", 0, func() bool { return n.degraded("revocation_sequence_gap") })
	if v, err := n.metrics().Value(catalog.NodeRevocationMarkAgeSeconds, nil); err != nil || v < 30 {
		t.Errorf("%s = %v, %v while every replica is away, want 30 or more", catalog.NodeRevocationMarkAgeSeconds, v, err)
	}
	if !x.revoked(n, leaked) || !n.degraded("detached") {
		t.Error("the detached Node does not refuse what is revoked, or does not say that it is detached")
	}

	for _, r := range d.replicas {
		r.start(t)
	}
	d.leader(t)
	d.clk.until(t, "the Nodes to be attached and to lack nothing", 0, func() bool {
		return !slices.ContainsFunc([]*node{n, other}, func(n *node) bool { return n.degraded("detached") || n.degraded("revocation_sequence_gap") })
	})
	old := d.trust(t).ActiveKeyID
	mark = d.tap.mark()
	d.staff.root.call(t, http.MethodPost, "/api/v1/trust/rotate", nil, nil)
	d.anchor(t)
	d.retires(t, old)
	signing := d.trust(t).ActiveKeyID
	d.anchor(t)
	d.clk.until(t, "the Node to hold the revocations the new key signed", 0, func() bool {
		return !slices.ContainsFunc(leaked, func(c credential) bool { return len(d.tap.since(mark, of(n.id(), brings(c.id, signing)))) == 0 })
	})
	x.enforces(t, n, leaked)
	if !x.admitted(other, leaked[:2]) {
		t.Error("a Node of another Cluster refuses what was not revoked for it once another key signs")
	}
	eu.stop(t)
	us.stop(t)
}

// unverified: a RevocationUpdate with an entry whose signature does not
// verify gets no answer. The Node says that it may lack a revocation and
// goes on serving; it is sent the entry again after a minute, and enforces
// it from then on.
func unverified(t *testing.T, d *deployment, x *clients) {
	c := d.newCluster("unverified", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	leaked := []credential{apiKey(leakedKey)}
	var spoiled atomic.Bool
	mark := d.tap.mark()
	d.tap.inject(func(m message) ([]proto.Message, bool) {
		if m.node != id || !brings(leaked[0].id, "")(m) || spoiled.Swap(true) {
			return nil, false
		}
		down := proto.CloneOf(m.down)
		for _, e := range down.GetRevocationUpdate().GetEntries() {
			e.Signature[len(e.GetSignature())-1] ^= 1
		}
		return []proto.Message{down}, true
	})
	defer d.tap.inject(nil)
	d.revoke(t, c.name, leaked[0])
	sent := func() []message { return d.tap.since(mark, of(id, brings(leaked[0].id, ""))) }
	d.clk.until(t, "the entry to go out", 0, func() bool { return len(sent()) > 0 })
	acknowledged := func(update message) bool {
		return len(d.tap.since(mark, of(id, func(m message) bool {
			return bytes.Equal(m.up.GetAck().GetNonce(), update.down.GetRevocationUpdate().GetNonce())
		}))) > 0
	}
	d.clk.holds(t, "the update to stay without an answer", answerTimeout-5*time.Second, func() bool {
		return len(sent()) == 1 && !acknowledged(sent()[0]) && n.ready()
	})
	if !n.degraded("revocation_sequence_gap") {
		t.Error("a Node that got a revocation it cannot verify does not say that it may lack one")
	}
	d.clk.until(t, "the Node to refuse what is revoked", 0, func() bool { return x.revoked(n, leaked) })
	if all := sent(); len(all) != 2 || all[1].at.Sub(all[0].at) < answerTimeout || !acknowledged(all[1]) {
		t.Errorf("the entry went out with %v, want again after %s and then acknowledged", all, answerTimeout)
	}
	x.enforces(t, n, leaked)
	d.clk.until(t, "the Node to lack nothing", 0, func() bool { return !n.degraded("revocation_sequence_gap") })
	c.stop(t)
}

// revokedNode: ruralz node revoke ends the stream of a Node on whichever
// replica holds it, and its certificate opens no other; the Node goes on
// serving, detached, and enrolls under a new node.id once it is given a new
// token. Another Node of the Cluster, which is told of the certificate as of
// every revoked one, keeps its stream and refuses nobody.
func revokedNode(t *testing.T, d *deployment) {
	c := d.newCluster("ousted", "")
	c.release(t, "r1")
	ousted, stays := c.newNode(t), c.newNode(t)
	ousted.pin(d.follower(t))
	stays.pin(d.leader(t))
	for _, n := range c.nodes {
		n.start(t)
	}
	d.clk.until(t, "both Nodes to be ready", 0, func() bool { return ready(c.nodes) })
	id, certificate := ousted.id(), ousted.certificate(t)
	held, kept := last(d.tap.streamsOf(id)), last(d.tap.streamsOf(stays.id()))
	l := d.load(t, 2, c.nodes...)
	defer l.stop()
	mark, before := d.tap.mark(), d.clk.Now()
	var said struct {
		NodeID string `json:"nodeId"`
	}
	out := d.must(t, d.staff.sec, nil, append([]string{"node", "revoke", id, "--output", "json"}, d.staff.sec.as(t)...)...)
	if err := json.Unmarshal([]byte(out), &said); err != nil || said.NodeID != id {
		t.Errorf("ruralz node revoke printed %s, want the Node %s: %v", out, id, err)
	}
	ended := func() stream {
		all := d.tap.streamsOf(id)
		return all[slices.IndexFunc(all, func(s stream) bool { return s.number == held.number })]
	}
	d.clk.until(t, "the stream of the revoked Node to end", 0, func() bool { return !ended().ended.IsZero() })
	if s := ended(); !strings.HasPrefix(s.status, refusedIdentity) || s.ended.Sub(before) > 2*time.Second {
		t.Errorf("the stream ended with %q %s after the Node was revoked, want %s within a second", s.status, s.ended.Sub(before), refusedIdentity)
	}
	ousted.back(d)
	stays.back(d)
	d.clk.until(t, "the revoked Node to be detached", 0, func() bool { return ousted.degraded("detached") })
	for range d.replicas {
		if code := d.knock(t, ousted, certificate); code != controlstream.CodeIdentity {
			t.Errorf("a stream with the revoked certificate ended with %q, want %s", code, controlstream.CodeIdentity)
		}
	}
	if v := d.view(t, id); v.State != "revoked" || v.RevokedAt.Before(before) {
		t.Errorf("the Node reads %+v, want revoked", v)
	}
	d.clk.until(t, "the other Node to be told of the certificate", 0, func() bool {
		return len(d.tap.since(mark, of(stays.id(), brings(serial(certificate), "")))) > 0
	})
	if got := d.leader(t).metrics().Sum(catalog.ControlEnrollmentsTotal, promtext.L("result", "revoked")); got != 1 {
		t.Errorf("%s = %v revoked, want 1", catalog.ControlEnrollmentsTotal, got)
	}
	d.clk.holds(t, "both Nodes to serve, one of them detached", time.Minute, func() bool {
		return ready(c.nodes) && ousted.degraded("detached") && ousted.id() == id
	})

	c.mint(t, ousted.tokenFile)
	d.clk.until(t, "the revoked Node to enroll again", 0, func() bool { return ousted.id() != id && !ousted.degraded("detached") })
	second := c.release(t, "r2")
	if r := c.reaches(t, second, "complete"); r.Nodes != 2 || !serve(c.nodes, "r2") {
		t.Errorf("the next Rollout went to %d Nodes, want both to serve it", r.Nodes)
	}
	l.stop()
	for _, n := range c.nodes {
		if bad := l.refused(n); bad != 0 {
			t.Errorf("Node %s failed %d requests while a Node of its Cluster was revoked: %v", n.name, bad, l.of(n))
		}
	}
	if s := last(d.tap.streamsOf(stays.id())); s.number != kept.number || !s.ended.IsZero() {
		t.Errorf("the stream of the other Node ended with %q", s.status)
	}
	c.stop(t)
}

// renewed: a Node renews its certificate over its stream once two thirds of
// its lifetime passed, keeps the stream, and presents the new certificate on
// the next one. Until it does, both are good.
func renewed(t *testing.T, d *deployment) {
	c := d.newCluster("renewed", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id, first := n.id(), n.certificate(t)
	due := first.Leaf.NotBefore.Add(first.Leaf.NotAfter.Sub(first.Leaf.NotBefore) / 3 * 2)
	n.leave()
	d.clk.until(t, "the Node to be detached", 0, func() bool { return n.degraded("detached") })
	d.clk.skip(due.Sub(d.clk.Now()) - 2*time.Minute)
	n.back(d)
	d.clk.until(t, "the Node to hold a stream again", 0, func() bool { return !n.degraded("detached") && last(d.tap.streamsOf(id)).ended.IsZero() })
	held, mark := last(d.tap.streamsOf(id)), d.tap.mark()
	l := d.load(t, 2, n)
	defer l.stop()
	d.clk.until(t, "the Node to hold another certificate", 0, func() bool { return serial(n.certificate(t)) != serial(first) })
	second := n.certificate(t)
	d.clk.walk(2 * time.Minute)
	renewals := d.tap.since(mark, of(id, isRenewal))
	if len(renewals) != 1 || renewals[0].at.Before(due) || renewals[0].stream != held.number {
		t.Fatalf("the Node was answered %v, want one renewal on its stream %d at %s or after", renewals, held.number, due)
	}
	if now := last(d.tap.streamsOf(id)); now.number != held.number || !now.ended.IsZero() || held.serial != serial(first) {
		t.Errorf("the stream %+v of the first certificate did not outlive its renewal", now)
	}
	if v := d.view(t, id); !v.CertificateNotAfter.Equal(second.Leaf.NotAfter) || !second.Leaf.NotAfter.After(first.Leaf.NotAfter) || n.id() != id {
		t.Errorf("the certificate of Node %s ends at %s, want %s, after %s", id, v.CertificateNotAfter, second.Leaf.NotAfter, first.Leaf.NotAfter)
	}

	n.leave()
	d.clk.until(t, "the Node to be detached", 0, func() bool { return n.degraded("detached") })
	for _, certificate := range []*tls.Certificate{first, second} {
		if code := d.knock(t, n, certificate); code != "" {
			t.Errorf("a stream with the certificate %s ended with %s, want both certificates admitted until the Node changed over", serial(certificate), code)
		}
	}
	had := len(d.tap.streamsOf(id))
	n.back(d)
	d.clk.until(t, "the Node to hold a stream again", 0, func() bool { return len(d.tap.streamsOf(id)) > had && !n.degraded("detached") })
	if s := last(d.tap.streamsOf(id)); s.serial != serial(second) {
		t.Errorf("the next stream presents the certificate %s, want the renewed %s", s.serial, serial(second))
	}
	l.stop()
	if bad := l.refused(n); bad != 0 {
		t.Errorf("the Node failed %d requests while it changed its certificate: %v", bad, l.of(n))
	}
	c.stop(t)
}

// lapsed: a Node that is away for longer than its certificate lives goes on
// serving. Back again it presents no certificate and is refused, still
// serves, and enrolls under a new node.id once its file holds a fresh token.
func lapsed(t *testing.T, d *deployment) {
	c := d.newCluster("lapsed", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	n.leave()
	d.clk.until(t, "the Node to be detached", 0, func() bool { return n.degraded("detached") })
	d.clk.skip(n.certificate(t).Leaf.NotAfter.Sub(d.clk.Now()) + time.Minute)
	l := d.load(t, 2, n)
	defer l.stop()
	had := len(d.tap.streamsOf(""))
	n.back(d)
	d.clk.until(t, "the Node to dial without a certificate", 0, func() bool { return len(d.tap.streamsOf("")) > had && !last(d.tap.streamsOf("")).ended.IsZero() })
	if s := last(d.tap.streamsOf("")); !strings.HasPrefix(s.status, refusedIdentity) {
		t.Errorf("the stream without a certificate ended with %q, want %s", s.status, refusedIdentity)
	}
	d.clk.holds(t, "the Node to serve under the node.id it had", time.Minute, func() bool { return n.ready() && n.id() == id && n.degraded("detached") })
	c.mint(t, n.tokenFile)
	d.clk.until(t, "the Node to enroll again", 0, func() bool { return n.id() != id && !n.degraded("detached") })
	second := c.release(t, "r2")
	if r := c.reaches(t, second, "complete"); r.Nodes != 1 || !serve(c.nodes, "r2") {
		t.Errorf("the next Rollout went to %d Nodes, want the one to serve it", r.Nodes)
	}
	l.stop()
	if bad := l.refused(n); bad != 0 {
		t.Errorf("the Node failed %d requests while it enrolled again: %v", bad, l.of(n))
	}
	c.stop(t)
}

// moved: a commit that moves a Cluster to another Environment changes
// nothing until approvers released it. From then on the identities of the
// Cluster's Nodes, which are bound to the Environment before, are refused. A
// Node loses its stream, goes on serving, and with a fresh token enrolls
// again and takes what the other Environment has.
func moved(t *testing.T, d *deployment) {
	other := d.newCluster("elsewhere", "")
	other.release(t, "r2")
	c := d.newCluster("moved", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id, held := n.id(), last(d.tap.streamsOf(n.id()))
	l := d.load(t, 2, n)
	defer l.stop()
	c.environment = other.name
	path, definition := c.definition()
	d.commit(t, map[string]string{path: definition}, "Move a Cluster to another Environment")
	d.announce(t)
	change := d.awaiting(t)
	d.clk.holds(t, "the Node to keep its stream until the change is approved", 30*time.Second, func() bool {
		s := last(d.tap.streamsOf(id))
		return s.number == held.number && s.ended.IsZero()
	})
	// Nobody signed the commit, so it takes two approvers.
	for _, p := range []*person{d.staff.appr, d.staff.lead} {
		p.call(t, http.MethodPost, "/api/v1/promotions/"+change+"/approve", struct{}{}, nil)
	}
	d.clk.until(t, "the stream of the Node to end", 0, func() bool { return !last(d.tap.streamsOf(id)).ended.IsZero() })
	if s := last(d.tap.streamsOf(id)); s.number != held.number || !strings.HasPrefix(s.status, refusedIdentity) {
		t.Errorf("the stream %d ended with %q, want %d to end with %s", s.number, s.status, held.number, refusedIdentity)
	}
	d.clk.holds(t, "the Node to serve what it ran", time.Minute, func() bool { return n.ready() && serve(c.nodes, "r1") && n.id() == id })
	c.mint(t, n.tokenFile)
	d.clk.until(t, "the Node to serve what the other Environment has", 0, func() bool { return n.id() != id && serve(c.nodes, "r2") })
	l.stop()
	if bad := l.refused(n); bad != 0 {
		t.Errorf("the Node failed %d requests while its Cluster moved: %v", bad, l.of(n))
	}
	c.stop(t)
}

// awaiting returns the promotion that waits for approvers, once there is
// one.
func (d *deployment) awaiting(t *testing.T) string {
	t.Helper()
	var v struct {
		Promotions []struct {
			ID string `json:"id"`
		} `json:"promotions"`
	}
	d.clk.until(t, "a promotion to wait for its approval", 0, func() bool {
		d.staff.ops.call(t, http.MethodGet, "/api/v1/promotions?state=awaiting-approval", nil, &v)
		return len(v.Promotions) == 1
	})
	return v.Promotions[0].ID
}
