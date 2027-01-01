// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	pkiTest "github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// apiHost is the name by which a client in the cluster calls 8090 of the
// deployment ruralz in the namespace gateways.
const apiHost = "ruralz-control-api.gateways.svc"

// accepts returns the certificate that 8090 shows a client that calls the
// replica by name and trusts the server CA alone, or why the client refuses it.
func (n *node) accepts(t *testing.T, name string) (*x509.Certificate, error) {
	t.Helper()
	d := &tls.Dialer{Config: &tls.Config{RootCAs: n.serverRoots(t), ServerName: name, MinVersion: tls.VersionTLS13, Time: n.h.clk.Now}}
	conn, err := d.DialContext(t.Context(), "tcp", n.r.lns[PortAPI].Addr().String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates[0], nil
}

// expectNames checks that clients accept the 8090 certificate of a replica for
// these names and for no other one.
func (n *node) expectNames(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range []string{n.host(), apiHost, "localhost", "ruralz-control-stream.gateways.svc", "ruralz-control-api.edge.svc"} {
		if _, err := n.accepts(t, name); (err == nil) != slices.Contains(names, name) {
			t.Errorf("a client that calls %s by %s: %v, want it accepted for %v alone", n.address, name, err, names)
		}
	}
}

// serial returns the serial number of a credential's certificate.
func serial(c *credential) *big.Int { return c.leaf().SerialNumber }

// The leader names the Service that leads to 8090, and localhost, in the 8090
// certificate of a replica of the Helm chart, by the address that the
// membership holds. Every other certificate names the replica alone, and so
// does that of 8090 on any other machine.
func TestAPICertificateNames(t *testing.T) {
	h := newHarness(t)
	h.install("v1alpha1")
	n := h.firstServe("")
	n.expectNames(t, n.host(), apiHost, "localhost")

	csr, err := n.r.dir.CSR(replicadir.API)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		id, address, host string
		others            []string
	}{
		{"01JRBPNC0000000000000000AA", "ruralz-control-7.ruralz-control-peers.gateways.svc:8092", "ruralz-control-7.ruralz-control-peers.gateways.svc", []string{apiHost, "localhost"}},
		{"01JRBPNC0000000000000000AB", "edge-control-0.edge-control-peers.edge.svc:8092", "edge-control-0.edge-control-peers.edge.svc", []string{"edge-control-api.edge.svc", "localhost"}},
		{"01JRBPNC0000000000000000AC", "control-2.example.com:8092", "control-2.example.com", nil},
		{"01JRBPNC0000000000000000AD", "10.0.0.7:8092", "10.0.0.7", nil},
	} {
		n.propose(nil, controlstore.AddPending{Member: controlstore.PendingMember{ServerID: controlstore.ServerID(m.id), Address: m.address, At: h.clk.Now()}})
		a, err := n.r.issue(m.id, certificatesRequest{Peer: csr, Server: csr, API: csr})
		if err != nil {
			t.Fatal(err)
		}
		for name, tc := range map[string]struct {
			chain [][]byte
			want  []string
		}{
			"8090": {a.API, append([]string{m.host}, m.others...)},
			"8091": {a.Server, []string{m.host}},
			"8092": {a.Peer, []string{m.host}},
		} {
			leaf, err := x509.ParseCertificate(tc.chain[0])
			if err != nil {
				t.Fatal(err)
			}
			got := slices.Clone(leaf.DNSNames)
			for _, ip := range leaf.IPAddresses {
				got = append(got, ip.String())
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("the certificate for %s of a replica at %s names %v, want %v", name, m.address, got, tc.want)
			}
		}
	}
}

// A leader that sets the deployment up still has no CA. It answers a replica
// that asks for certificates then as one that is no leader yet, so the replica
// asks again and warns of nothing.
func TestCertificatesBeforeTheCAs(t *testing.T) {
	clk := clocktest.New(testStart)
	dir := replicadir.Dir{Root: t.TempDir()}
	r := &replica{id: testServerID, advertise: "127.0.0.1:8092", ca: pki.New(controlstoretest.New(clk), nil, clk, testServerID)}
	r.up.Store(true)
	csr, err := dir.CSR(replicadir.Server)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(certificatesRequest{Server: csr, API: csr})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.handleStatus(t.Context(), controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: testServerID}, statusCertificates, payload)
	if code, _ := errcode.CodeOf(err); code != controlstore.CodeNoLeader || !errors.Is(err, pki.ErrNoCA) {
		t.Errorf("a leader without a CA answers %v, want %s and why", err, controlstore.CodeNoLeader)
	}
}

// unnamed puts the 8090 certificate of an earlier release, which names the
// replica alone, into the data directory of a replica, and stops the replica.
func (n *node) unnamed(t *testing.T) *x509.Certificate {
	t.Helper()
	csr, err := n.r.dir.CSR(replicadir.API)
	if err != nil {
		t.Fatal(err)
	}
	der, err := n.r.ca.IssueServer(csr, n.host())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	dir := n.r.dir
	n.stop()
	if err := dir.WriteChain(replicadir.API, [][]byte{der, ca.Raw}); err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

// A replica of the chart whose 8090 certificate is of a release that named the
// replica alone starts with it and has the leader issue one with the other
// names. Its other certificates stay, and so does this one from then on.
func TestAPICertificateAfterAnUpgrade(t *testing.T) {
	h := newHarness(t)
	h.install("v1alpha1")
	n := h.firstServe("")
	server, dir, cfg := serial(n.r.creds.server), n.r.dir, n.r.start
	older := n.unnamed(t)

	c, err := loadCredentials(dir, cfg, "", apiNames(n.address)...)
	if err != nil {
		t.Fatal(err)
	}
	if leaf := c.api.leaf(); leaf == nil || !leaf.Equal(older) || !c.api.unnamed.Load() {
		t.Errorf("the replica starts with the 8090 certificate %v, want the one it has", leaf)
	}
	n.start()
	waitFor(t, "the certificate with the other names", func() bool { return !n.r.creds.api.unnamed.Load() })
	n.expectNames(t, n.host(), apiHost, "localhost")
	if serial(n.r.creds.server).Cmp(server) != 0 {
		t.Error("the upgrade replaced the 8091 certificate")
	}

	current := serial(n.r.creds.api)
	n.stop()
	n.start()
	waitFor(t, "the replica to lead again", n.leads)
	for range 5 {
		h.walk(controlstore.ReportInterval)
		pause()
	}
	if serial(n.r.creds.api).Cmp(current) != 0 {
		t.Error("a certificate with every name was replaced")
	}
}

// hostOnly has the replicas that start next issue every 8090 certificate as an
// earlier release does, naming the replica alone, and counts the requests.
func (h *harness) hostOnly() *atomic.Int64 {
	asked := &atomic.Int64{}
	h.onStatus(func(answer controlstore.StatusHandler) controlstore.StatusHandler {
		return func(ctx context.Context, from controlstore.PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error) {
			var req certificatesRequest
			if kind != statusCertificates {
				return answer(ctx, from, kind, payload)
			}
			if err := decodeStrict(payload, &req); err != nil {
				return nil, errcode.Errorf(join.CodeRefused, "a malformed certificates request: %v", err)
			}
			if len(req.API) == 0 {
				return answer(ctx, from, kind, payload)
			}
			asked.Add(1)
			// An 8091 certificate for the key names the replica alone.
			var api, rest certificatesAnswer
			for _, part := range []struct {
				req certificatesRequest
				out *certificatesAnswer
			}{{certificatesRequest{Server: req.API}, &api}, {certificatesRequest{Peer: req.Peer, Server: req.Server, Webhook: req.Webhook}, &rest}} {
				b, err := json.Marshal(part.req)
				if err != nil {
					return nil, err
				}
				if b, err = answer(ctx, from, kind, b); err != nil {
					return nil, err
				}
				if err := json.Unmarshal(b, part.out); err != nil {
					return nil, err
				}
			}
			rest.API = api.Server
			return json.Marshal(rest)
		}
	})
	return asked
}

// While an upgrade restarts one replica after the other, a leader of the
// earlier release leaves the other names out. An upgraded replica takes such a
// certificate when it has none or its own falls due, asks for no other one, and
// warns of nothing; it has the names once a leader knows them.
func TestAPICertificateUnderAnEarlierLeader(t *testing.T) {
	h := newGroup(t)
	h.install("v1alpha1")
	h.binary = "0.4.0"
	asked := h.hostOnly()
	first := h.firstServe("")
	h.binary, h.tweak = "0.5.0", nil
	second := h.joined(t, first, "")
	if leader, _ := second.r.store.Leader(); string(leader) != first.r.id {
		t.Fatalf("%s leads, want the earlier replica", leader)
	}
	quiet := func(when string) {
		t.Helper()
		before, has := asked.Load(), serial(second.r.creds.api)
		for range 10 {
			h.walk(controlstore.ReportInterval)
			pause()
		}
		if got := asked.Load(); got != before || serial(second.r.creds.api).Cmp(has) != 0 {
			t.Errorf("%s the replica asked %d more times for a certificate that its leader does not know", when, got-before)
		}
		second.expectNames(t, second.host())
	}
	quiet("after its start")

	before := second.r.creds.api.leaf().NotBefore
	h.clk.Advance(pki.LeafLifetime * 2 / 3)
	waitFor(t, "the certificates to be renewed", func() bool {
		h.walk(controlstore.ReportInterval)
		return second.r.creds.api.leaf().NotBefore.After(before) && second.issued()
	})
	quiet("after the renewal")
	if out := second.out.String(); strings.Contains(out, "certificate renewal failed") {
		t.Errorf("the replica tells of what the upgrade will bring:\n%s", out)
	}

	first.stop()
	first.start()
	for _, n := range []*node{first, second} {
		waitFor(t, "the certificate with the other names", func() bool {
			h.walk(controlstore.ReportInterval)
			return !n.r.creds.api.unnamed.Load()
		})
		n.expectNames(t, n.host(), apiHost, "localhost")
	}
}

// A leader of the same release leaves out a name that the certificate is to
// have: the replica keeps the one it serves until that falls due, says what is
// missing and asks again with its next report.
func TestAPICertificateWithoutItsNames(t *testing.T) {
	h := newGroup(t)
	h.install("v1alpha1")
	asked := h.hostOnly()
	first := h.firstServe("")
	h.tweak = nil
	second := h.joined(t, first, "")
	has, want := serial(second.r.creds.api), asked.Load()+3
	waitFor(t, "three more requests", func() bool {
		h.walk(controlstore.ReportInterval)
		return asked.Load() >= want
	})
	waitFor(t, "the warning", func() bool {
		return strings.Contains(second.out.String(), "the issued api certificate: the certificate does not name "+apiHost)
	})
	if serial(second.r.creds.api).Cmp(has) != 0 {
		t.Error("a certificate without the names took the place of another one")
	}
	second.expectNames(t, second.host())
}

// A server CA that an operator binds to some domains certifies none beyond
// them: the 8090 certificate leaves those names out, verifies for the others,
// and is not asked for again.
func TestAPICertificateOfABoundCA(t *testing.T) {
	for name, tc := range map[string]struct {
		permitted, excluded, names []string
	}{
		"the names of the cluster": {permitted: []string{"svc"}, names: []string{apiHost}},
		"the replicas alone":       {permitted: []string{"ruralz-control-peers.gateways.svc"}},
		"all but the Service":      {excluded: []string{apiHost}, names: []string{"localhost"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.install("v1alpha1")
			ca, err := pkiTest.NewCA(pkiTest.CAOptions{NotBefore: testStart.AddDate(-1, 0, 0), NotAfter: testStart.AddDate(9, 0, 0), PermittedDNS: tc.permitted, ExcludedDNS: tc.excluded})
			if err != nil {
				t.Fatal(err)
			}
			cert, key := filepath.Join(t.TempDir(), "ca.crt"), filepath.Join(t.TempDir(), "ca.key")
			for file, b := range map[string][]byte{cert: ca.CertPEM, key: ca.KeyPEM} {
				if err := os.WriteFile(file, b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			n := h.firstServe("ca:\n  server:\n    certFile: " + cert + "\n    keyFile: " + key + "\n")
			n.expectNames(t, append([]string{n.host()}, tc.names...)...)
			has := serial(n.r.creds.api)
			for range 5 {
				h.walk(controlstore.ReportInterval)
				pause()
			}
			if serial(n.r.creds.api).Cmp(has) != 0 || strings.Contains(n.out.String(), "certificate renewal failed") {
				t.Errorf("the replica asks again for names that the CA may not certify:\n%s", n.out.String())
			}
		})
	}
}

// operatorHost is the host name of operatorCertificate.
const operatorHost = "control.example.com"

// operatorCertificate returns the settings that give a replica a certificate
// of an operator's CA for 8090, which names operatorHost, that certificate and
// the pool that verifies it.
func operatorCertificate(t *testing.T) (string, *x509.Certificate, *x509.CertPool) {
	t.Helper()
	ca, err := pkiTest.NewCA(pkiTest.CAOptions{NotBefore: testStart.AddDate(-1, 0, 0), NotAfter: testStart.AddDate(9, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Issue(pkiTest.LeafOptions{DNSNames: []string{operatorHost}, Server: true, NotBefore: testStart.AddDate(-1, 0, 0), NotAfter: testStart.AddDate(9, 0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	cert, key := filepath.Join(t.TempDir(), "tls.crt"), filepath.Join(t.TempDir(), "tls.key")
	for file, b := range map[string][]byte{cert: leaf.ChainPEM, key: leaf.KeyPEM} {
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return "api:\n  tlsCertFile: " + cert + "\n  tlsKeyFile: " + key + "\n", leaf.Cert, ca.Pool()
}

// The certificate that an operator supplies for 8090 is theirs: a replica of
// the chart serves it whatever it names, and asks for no other one.
func TestAPICertificateOfTheOperator(t *testing.T) {
	h := newHarness(t)
	h.install("v1alpha1")
	settings, leaf, _ := operatorCertificate(t)
	n := h.firstServe(settings)
	for range 5 {
		h.walk(controlstore.ReportInterval)
		pause()
	}
	if got := n.r.creds.api.leaf(); !got.Equal(leaf) {
		t.Errorf("8090 serves a certificate for %v, want the operator's", got.DNSNames)
	}
	if _, err := n.r.dir.Chain(replicadir.API); err == nil {
		t.Error("the leader issued a certificate for 8090 all the same")
	}
}
