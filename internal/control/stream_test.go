// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrollcred"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Cluster and Environment of these tests' Nodes.
const (
	shop       = "shop-eu"
	production = "prod"
)

// commit commits a proposal through the replica, which leads.
func (n *node) commit(t *testing.T, p controlstore.Proposal) {
	t.Helper()
	if _, err := n.r.store.Propose(t.Context(), p); err != nil {
		t.Fatal(err)
	}
}

// record returns the Put of a record.
func record(t *testing.T, bucket, key string, rec any) controlstore.Op {
	t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// p256 returns a key.
func p256(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// defineShop defines the Cluster shop.
func (n *node) defineShop(t *testing.T) {
	t.Helper()
	n.commit(t, controlstore.Proposal{Ops: []controlstore.Op{
		record(t, fleet.BucketClusters, shop, fleet.Cluster{Name: shop, Spec: v1alpha1.ClusterSpec{Environment: production}, At: n.h.clk.Now()}),
	}})
}

// openEpoch pins a trust root and accepts its anchor set, which opens a
// storeEpoch and lists the active online key, and returns the epoch.
func (n *node) openEpoch(t *testing.T) uint64 {
	t.Helper()
	root := p256(t)
	if err := n.r.keys.PinRoot(t.Context(), &root.PublicKey, nil); err != nil {
		t.Fatal(err)
	}
	online, err := n.r.keys.EnsureOnlineKey(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	fp, _ := n.r.serverCAFingerprint()
	at := signed.Time{Time: n.h.clk.Now()}
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: root}, signed.AnchorSet{Version: at, StoreEpoch: at, OnlineKeys: []signed.OnlineKey{online}, ServerCAFingerprint: fp})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.r.keys.AcceptAnchorSet(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	epoch, err := at.Nanos()
	if err != nil {
		t.Fatal(err)
	}
	return epoch
}

// signed signs an object with the active online key.
func (n *node) signed(t *testing.T, content func(keyID string) any) signed.Envelope {
	t.Helper()
	s, err := n.r.keys.Signer()
	if err != nil {
		t.Fatal(err)
	}
	id, err := signed.KeyID(s.Public())
	if err != nil {
		t.Fatal(err)
	}
	env, err := signed.Sign(t.Context(), s, content(id))
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// deliver records a signed Revision and assigns it to every Node of the
// Cluster at once.
func (n *node) deliver(t *testing.T, epoch, seq uint64) controlstore.Digest {
	t.Helper()
	o := controlstore.Object{
		Kind: controlstore.KindRevision, Format: canonical.Format,
		Data: []byte(`{"format":"` + canonical.Format + `","resources":[{"kind":"Upstream","metadata":{"name":"cart"},"spec":{"endpoints":[{"address":"cart:80"}]}}]}`),
	}
	d, now := o.Digest(), n.h.clk.Now()
	signature := n.signed(t, func(id string) any {
		return signed.Revision{Digest: d.String(), Environment: production, KeyID: id, Time: signed.Time{Time: now}}
	})
	assignment, err := json.Marshal(n.signed(t, func(string) any {
		return signed.Assignment{Cluster: shop, Environment: production, Digest: d.String(), StoreEpoch: signed.TimeOf(epoch), AssignmentSeq: seq}
	}))
	if err != nil {
		t.Fatal(err)
	}
	n.commit(t, controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: production, Digest: d, RecordedAt: now}},
		record(t, fleet.BucketRevisionSignatures, fleet.Key(production, d.String()), signature),
		controlstore.Assign{Assignment: controlstore.Assignment{
			Cluster: shop, Environment: production, Digest: d, Fence: controlstore.Fence{Epoch: epoch, Seq: seq}, Signed: assignment,
		}},
		record(t, fleet.BucketDeliveries, shop, fleet.Delivery{Cluster: shop, Environment: production, Epoch: epoch, Target: seq}),
	}})
	return d
}

// follower starts a second replica that has joined n and votes, whose
// configuration file holds extra too.
func (h *harness) follower(t *testing.T, n *node, extra ...string) *node {
	t.Helper()
	tok, err := n.r.joiner.Mint(t.Context(), join.MintOptions{Peer: n.advertise()})
	if err != nil {
		t.Fatal(err)
	}
	other := h.newNode(strings.Join(extra, ""))
	res, err := join.Client{Clock: h.clk}.JoinDir(t.Context(), replicadir.Dir{Root: other.dir}, tok.String(), "", other.advertise())
	if err != nil {
		t.Fatal(err)
	}
	other.start()
	waitFor(t, "the joined replica to vote and hold its certificates", func() bool {
		h.walk(raft.ReportInterval)
		voter := false
		_ = n.r.store.View(func(v controlstore.View) {
			for _, m := range v.Members() {
				voter = voter || (string(m.ServerID) == res.ServerID && m.Voter)
			}
		})
		return voter && other.issued()
	})
	return other
}

// gateway is a Node a test plays.
type gateway struct {
	t   *testing.T
	h   *harness
	id  string
	key *ecdsa.PrivateKey
	// pin is the fingerprint of the server CA its token pins.
	pin  string
	res  *controlv1.EnrollResponse
	cert *tls.Certificate
	set  signed.AnchorSet
	// active is the Revision it runs, by the assignment fence.
	active controlstore.Digest
	fence  controlstore.Fence
	// revoked are the items of the revocation entries it holds, up to the
	// mark.
	revoked []string
	mark    signed.HighWaterMark
	// retired are the retirement records it holds, which its Hello names.
	retired []signed.Envelope
}

// client returns the Node's client of a replica's 8091, which pins the
// server CA and offers the certificate once there is one.
func (g *gateway) client(n *node) *controlstream.Client {
	g.t.Helper()
	at := n.r.lns[1].Addr()
	o := controlstream.ClientOptions{
		Address: net.JoinHostPort(n.host(), strconv.Itoa(PortStream)), ServerCAs: func() []string { return []string{g.pin} }, Clock: g.h.clk,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, at.Network(), at.String())
		},
	}
	if g.cert != nil {
		o.Certificate = func() (*tls.Certificate, error) { return g.cert, nil }
	}
	c, err := controlstream.NewClient(o)
	if err != nil {
		g.t.Fatal(err)
	}
	return c
}

// enrolled has a new Node redeem a minted token at a replica.
func (h *harness) enrolled(t *testing.T, n *node, token string) *gateway {
	t.Helper()
	tok, err := enrolltoken.Parse(token)
	if err != nil {
		t.Fatal(err)
	}
	return h.enroll(t, n, token, enrollcred.Pins{ServerCA: tok.ServerCA, TrustRoot: tok.TrustRoot})
}

// newGateway returns a Node that has not enrolled and pins a server CA.
func (h *harness) newGateway(t *testing.T, serverCA string) *gateway {
	t.Helper()
	id, err := ulid.New(h.clk.Now(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &gateway{t: t, h: h, id: id.String(), key: p256(t), pin: serverCA}
}

// enroll presents a token to a replica.
func (g *gateway) enroll(n *node, token string) (*controlv1.EnrollResponse, error) {
	g.t.Helper()
	csr, err := nodecert.Request(g.key)
	if err != nil {
		g.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(g.t.Context(), waitBound)
	defer cancel()
	return g.client(n).Enroll(ctx, &controlv1.EnrollRequest{Token: token, NodeId: g.id, Version: "0.2.0", Csr: csr})
}

// enroll has a new Node enroll at a replica with a token and its pins, and
// checks what the enrollment gives it as a Node does, which asks again while no
// replica leads.
func (h *harness) enroll(t *testing.T, n *node, token string, pins enrollcred.Pins) *gateway {
	t.Helper()
	g := h.newGateway(t, pins.ServerCA)
	var err error
	waitFor(t, "a leader to enroll the Node", func() bool {
		g.res, err = g.enroll(n, token)
		return !coded(err, controlstore.CodeNoLeader)
	})
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if g.res.GetCluster() != shop || g.res.GetEnvironment() != production {
		t.Errorf("enrolled into %s of %s", g.res.GetCluster(), g.res.GetEnvironment())
	}
	root, err := signed.ParsePublicKey(g.res.GetTrustRoot())
	if err != nil {
		t.Fatal(err)
	}
	if fp, _ := signed.KeyID(root); fp != pins.TrustRoot {
		t.Errorf("the trust root is %s, and the Node pins %s", fp, pins.TrustRoot)
	}
	chain, err := signed.NewRootChain(root)
	if err != nil {
		t.Fatal(err)
	}
	env, err := controlstream.Envelope(g.res.GetAnchorSet())
	if err != nil {
		t.Fatal(err)
	}
	if g.set, err = chain.OpenAnchorSet(env); err != nil {
		t.Fatalf("the anchor set: %v", err)
	}
	leaf, err := x509.ParseCertificate(g.res.GetCertificateChain()[0])
	if err != nil {
		t.Fatal(err)
	}
	g.cert = &tls.Certificate{Certificate: g.res.GetCertificateChain(), Leaf: leaf, PrivateKey: g.key}
	return g
}

// open opens a stream to a replica, which must give everything it sends
// within waitBound.
func (g *gateway) open(n *node) controlstream.ClientStream {
	g.t.Helper()
	version, err := g.set.Version.Nanos()
	if err != nil {
		g.t.Fatal(err)
	}
	hello := &controlv1.Hello{
		BinaryVersion: "0.2.0", SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 1}, AnchorSetVersion: controlstream.Timestamp(version),
		StoreEpoch: controlstream.Timestamp(g.fence.Epoch), AssignmentSeq: g.fence.Seq, RevocationSeq: g.mark.Sequence,
		RetirementRecords: controlstream.SignedList(g.retired),
	}
	if !g.active.IsZero() {
		hello.ActiveDigest, hello.LkgDigest = g.active.String(), g.active.String()
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitBound)
	s, err := g.client(n).Open(ctx, hello)
	if err != nil {
		cancel()
		g.t.Fatalf("open: %v", err)
	}
	g.t.Cleanup(func() {
		s.Close()
		cancel()
	})
	return s
}

// receive returns a stream's next message. A RevocationUpdate among them is
// taken and acknowledged at once.
func (g *gateway) receive(s controlstream.ClientStream) *controlv1.StreamResponse {
	g.t.Helper()
	m, err := s.Receive()
	if err != nil {
		g.t.Fatalf("the stream ended: %v", err)
	}
	if u := m.GetRevocationUpdate(); u != nil {
		g.take(s, u)
	}
	return m
}

// next returns a stream's next message that is no RevocationUpdate, which
// comes with every new high-water mark.
func (g *gateway) next(s controlstream.ClientStream) *controlv1.StreamResponse {
	g.t.Helper()
	for {
		if m := g.receive(s); m.GetRevocationUpdate() == nil {
			return m
		}
	}
}

// take verifies a RevocationUpdate with the anchor set the Node trusts,
// holds its entries and acknowledges its mark with the Node's signature.
func (g *gateway) take(s controlstream.ClientStream, u *controlv1.RevocationUpdate) {
	g.t.Helper()
	online, err := g.set.Keys()
	if err != nil {
		g.t.Fatal(err)
	}
	open := func(o *controlv1.Signed, into any) {
		g.t.Helper()
		env, err := controlstream.Envelope(o)
		if err == nil {
			err = signed.Open(env, online, into)
		}
		if err != nil {
			g.t.Fatalf("a revocation: %v", err)
		}
	}
	for _, o := range u.GetEntries() {
		var e signed.RevocationEntry
		open(o, &e)
		if e.Sequence > g.mark.Sequence {
			g.revoked = append(g.revoked, string(e.Item))
		}
	}
	g.mark = signed.HighWaterMark{}
	if open(u.GetHighWaterMark(), &g.mark); g.mark.Cluster != g.res.GetCluster() {
		g.t.Errorf("a mark of %s reached a Node of %s", g.mark.Cluster, g.res.GetCluster())
	}
	env, err := signed.Sign(context.Background(), signed.KeySigner{Key: g.key}, signed.RevocationAck{Nonce: u.GetNonce(), Sequence: g.mark.Sequence})
	if err != nil {
		g.t.Fatal(err)
	}
	g.send(s, &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{Nonce: u.GetNonce(), Signature: controlstream.Signed(env)}}})
}

// end returns what ends a stream, past the messages under way.
func (g *gateway) end(s controlstream.ClientStream) error {
	for {
		if _, err := s.Receive(); err != nil {
			return err
		}
	}
}

// accept receives a Snapshot of a Revision, checks it against the anchor
// set the Node trusts, runs it and acknowledges it.
func (g *gateway) accept(s controlstream.ClientStream, want controlstore.Digest) {
	g.t.Helper()
	m := g.next(s).GetSnapshot()
	if m == nil || uint64(len(m.GetChunk())) != m.GetTotalBytes() {
		g.t.Fatalf("got %v, want a whole Snapshot", m)
	}
	online, err := g.set.Keys()
	if err != nil {
		g.t.Fatal(err)
	}
	var a signed.Assignment
	var r signed.Revision
	for _, o := range []struct {
		wire *controlv1.Signed
		into any
	}{{m.GetAssignment(), &a}, {m.GetSignature(), &r}} {
		env, err := controlstream.Envelope(o.wire)
		if err != nil {
			g.t.Fatal(err)
		}
		if err := signed.Open(env, online, o.into); err != nil {
			g.t.Fatal(err)
		}
	}
	got := controlstore.Object{Kind: controlstore.KindRevision, Format: canonical.Format, Data: m.GetChunk()}.Digest()
	if got != want || a.Digest != want.String() || r.Digest != want.String() || a.Cluster != g.res.GetCluster() || r.Environment != g.res.GetEnvironment() {
		g.t.Fatalf("got content %s, assignment %+v and Revision %+v, want %s", got, a, r, want)
	}
	epoch, err := a.StoreEpoch.Nanos()
	if err != nil {
		g.t.Fatal(err)
	}
	g.active, g.fence = want, controlstore.Fence{Epoch: epoch, Seq: a.AssignmentSeq}
	g.send(s, &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{
		Nonce: m.GetNonce(), Digest: a.Digest, StoreEpoch: controlstream.Timestamp(epoch), AssignmentSeq: a.AssignmentSeq,
	}}})
}

// beat sends the Heartbeat of a Node that runs a Revision and returns its
// reply.
func (g *gateway) beat(s controlstream.ClientStream) *controlv1.HeartbeatReply {
	g.t.Helper()
	g.send(s, &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: &controlv1.Heartbeat{
		ActiveDigest: g.active.String(), LkgDigest: g.active.String(), SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 1}, Ready: true,
		RevocationSeq: g.mark.Sequence,
	}}})
	reply := g.next(s).GetHeartbeatReply()
	if reply == nil {
		g.t.Fatal("a Heartbeat got no reply")
	}
	return reply
}

// send sends a message.
func (g *gateway) send(s controlstream.ClientStream, m *controlv1.StreamRequest) {
	g.t.Helper()
	if err := s.Send(m); err != nil {
		g.t.Fatalf("send: %v", err)
	}
}

// nodeAnswer is what these tests read of a Node in the REST API.
type nodeAnswer struct {
	NodeID  string `json:"nodeId"`
	Cluster string `json:"cluster"`
	State   string `json:"state"`
	Status  struct {
		Replica      string `json:"replica"`
		Connected    bool   `json:"connected"`
		ActiveDigest string `json:"activeDigest"`
		Delivery     string `json:"delivery"`
		Acked        struct {
			AssignmentSeq uint64 `json:"assignmentSeq"`
			Digest        string `json:"digest"`
		} `json:"acked"`
	} `json:"status"`
}

// waitNode polls nodes.get until the Node satisfies cond. A report that did not
// reach the leader goes out again after a second, so the clock moves with the
// polls, but no faster than real time: a test's Node sends no Heartbeat by itself,
// and its stream ends once it was silent for 45 s.
func (c *apiClient) waitNode(id, what string, auth map[string]string, cond func(nodeAnswer) bool) {
	c.t.Helper()
	var rep reply
	defer func() {
		if c.t.Failed() {
			c.t.Logf("nodes.get last answered %d %s", rep.status, rep.body)
		}
	}()
	waitFor(c.t, what, func() bool {
		rep = c.call(http.MethodGet, "/api/v1/nodes/"+id, nil, auth)
		var got nodeAnswer
		if rep.status == http.StatusOK {
			rep.json(c.t, &got)
		}
		if rep.status == http.StatusOK && cond(got) {
			return true
		}
		c.n.h.walk(pollPause)
		return false
	})
}

// mint mints an Enrollment token for the Cluster through the REST API.
func (c *apiClient) mint(auth map[string]string) string {
	c.t.Helper()
	rep := c.call(http.MethodPost, "/api/v1/enrollment-tokens", map[string]string{"cluster": shop}, auth)
	if rep.status != http.StatusCreated {
		c.t.Fatalf("mint = %d %s", rep.status, rep.body)
	}
	var out struct {
		Token string `json:"token"`
	}
	rep.json(c.t, &out)
	return out.Token
}

// TestNodeLifecycle: a started replica mints an Enrollment token once it has
// a Cluster and a trust root, enrolls a Node that dials it by the token's
// fingerprints alone, delivers a Revision the Node verifies with what its
// enrollment gave it, reports the Node over the REST API, and ends its
// stream for good once the Node is revoked; each step is audited.
func TestNodeLifecycle(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	auth := bearer(b.adminToken)
	mint := func() reply {
		return b.c.call(http.MethodPost, "/api/v1/enrollment-tokens", map[string]string{"cluster": shop}, auth)
	}
	if rep := mint(); rep.status != http.StatusNotFound {
		t.Errorf("a token for an undefined Cluster = %d %s", rep.status, rep.body)
	}
	n.defineShop(t)
	if rep := mint(); rep.status != http.StatusServiceUnavailable || rep.code() != "RZ-CP-014" {
		t.Errorf("a token before the first anchor set = %d %s", rep.status, rep.body)
	}
	epoch := n.openEpoch(t)
	g := h.enrolled(t, n, b.c.mint(auth))
	s := g.open(n)
	digest := n.deliver(t, epoch, 1)
	g.accept(s, digest)
	b.c.waitNode(g.id, "the Ack to reach the leader", auth, func(a nodeAnswer) bool {
		return a.State == "connected" && a.Status.Delivery == "settled" && a.Status.Acked.Digest == digest.String() && a.Status.Acked.AssignmentSeq == 1 && a.Status.Replica == n.r.id
	})
	if r := g.beat(s); r.GetHeartbeatInterval().AsDuration() != 15*time.Second {
		t.Errorf("the heartbeat interval is %s", r.GetHeartbeatInterval().AsDuration())
	}
	b.c.waitNode(g.id, "the Heartbeat to reach the leader", auth, func(a nodeAnswer) bool {
		h.walk(raft5s())
		_ = g.beat(s)
		return a.Status.ActiveDigest == digest.String()
	})
	var list struct {
		Nodes []nodeAnswer `json:"nodes"`
	}
	b.c.call(http.MethodGet, "/api/v1/nodes?cluster="+shop+"&state=connected", nil, auth).json(t, &list)
	if len(list.Nodes) != 1 || list.Nodes[0].NodeID != g.id || list.Nodes[0].Cluster != shop {
		t.Errorf("nodes.list = %+v", list.Nodes)
	}
	rep := b.c.call(http.MethodPost, "/api/v1/nodes/"+g.id+"/revoke", nil, auth)
	var revoked nodeAnswer
	rep.json(t, &revoked)
	if rep.status != http.StatusOK || revoked.State != "revoked" {
		t.Errorf("revoke = %d %s", rep.status, rep.body)
	}
	if err := g.end(s); !coded(err, controlstream.CodeIdentity) {
		t.Errorf("the revoked Node's stream ended with %v", err)
	}
	if err := g.end(g.open(n)); !coded(err, controlstream.CodeIdentity) {
		t.Errorf("the revoked Node's next stream ended with %v", err)
	}
	for action, want := range map[string]audit.Actor{
		audit.ActionNodeTokenIssued: {Kind: "token"}, audit.ActionNodeEnrolled: {Kind: audit.ActorNode, Name: g.id}, audit.ActionNodeRevoked: {Kind: "token"},
	} {
		var got []audit.Entry
		for _, e := range n.audits() {
			if e.Action == action {
				got = append(got, e)
			}
		}
		if len(got) != 1 || got[0].Actor.Kind != want.Kind || (want.Name != "" && got[0].Actor.Name != want.Name) || got[0].Source == "" || got[0].Result != audit.ResultSuccess {
			t.Errorf("%s: %+v", action, got)
		}
	}
	h.clk.Advance(time.Second)
	_, metrics := n.admin(t, "/metrics", true)
	for _, want := range []string{
		`ruralz_control_enrollments_total{result="issued"} 1`, `ruralz_control_enrollments_total{result="revoked"} 1`,
		`ruralz_control_connected_nodes{cluster="shop-eu"} 0`,
	} {
		if !strings.Contains(metrics, want+"\n") {
			t.Errorf("/metrics lacks %s", want)
		}
	}
}

// TestStreamSpans: with telemetry.otlp set, a replica exports one root server
// span for each RPC of the Control Stream, and the log records of the RPC
// name it.
func TestStreamSpans(t *testing.T) {
	sink, telemetry := collector(t)
	h := newHarness(t)
	n := h.firstServe(telemetry)
	b := h.bootstrap(t, n)
	n.defineShop(t)
	n.openEpoch(t)
	g := h.enrolled(t, n, b.c.mint(bearer(b.adminToken)))
	s := g.open(n)
	_ = g.beat(s)
	if err := s.CloseSend(); err != nil {
		t.Fatal(err)
	}
	span := func(name string) otlpsink.Span {
		t.Helper()
		var got []otlpsink.Span
		waitFor(t, "the span "+name, func() bool {
			got = nil
			for _, s := range spansOf(t, sink, n) {
				if s.Name() == name {
					got = append(got, s)
				}
			}
			return len(got) > 0
		})
		if len(got) != 1 {
			t.Fatalf("%d spans %s, want 1", len(got), name)
		}
		if got[0].Kind().String() != "SPAN_KIND_SERVER" || got[0].ParentSpanID() != "" {
			t.Errorf("the span %s is a %s under %q, want a root SERVER span", name, got[0].Kind(), got[0].ParentSpanID())
		}
		if got[0].AttrString("ruralz.node") != g.id || got[0].AttrString("ruralz.cluster") != shop {
			t.Errorf("the span %s names the Node %q of %q", name, got[0].AttrString("ruralz.node"), got[0].AttrString("ruralz.cluster"))
		}
		return got[0]
	}
	enroll, stream := span("ControlStream/Enroll"), span("ControlStream/Stream")
	for _, s := range []otlpsink.Span{enroll, stream} {
		if status := s.AttrString("rpc.response.status_code"); status != "OK" {
			t.Errorf("%s ended with %s", s.Name(), status)
		}
	}
	if enroll.TraceID() == stream.TraceID() {
		t.Error("two RPCs share a trace")
	}
	// A replica exports what is left as it stops.
	n.stop()
	if got := sink.FindLogs(func(l otlpsink.LogRecord) bool {
		return l.Body() == "Node enrolled" && hex.EncodeToString(l.Proto.GetTraceId()) == enroll.TraceID() && hex.EncodeToString(l.Proto.GetSpanId()) == enroll.SpanID()
	}); len(got) != 1 {
		t.Errorf("%d log records of the enrollment name its span, want 1", len(got))
	}
}

// TestNodesOnAFollower: a replica that joined a running deployment enrolls
// Nodes, holds their streams and answers for all of them, though the leader
// decides, signs and knows what each reported. A revocation at the leader
// ends a stream there, and as the replica stops it sends the Nodes it holds
// to the others.
func TestNodesOnAFollower(t *testing.T) {
	h := newGroup(t)
	n1 := h.firstServe("")
	b := h.bootstrap(t, n1)
	auth := bearer(b.adminToken)
	n1.defineShop(t)
	epoch := n1.openEpoch(t)
	digest := n1.deliver(t, epoch, 1)
	n2 := h.follower(t, n1)
	h.follower(t, n1)
	c2 := n2.client(t)
	// A replica whose Control Store received the Node CA after it started
	// takes it with the first handshake.
	n2.r.creds.nodePool.Store(nil)
	kept, revoked := h.enrolled(t, n2, c2.mint(auth)), h.enrolled(t, n2, b.c.mint(auth))
	streams := map[*gateway]controlstream.ClientStream{}
	for _, g := range []*gateway{kept, revoked} {
		s := g.open(n2)
		g.accept(s, digest)
		for _, c := range []*apiClient{b.c, c2} {
			c.waitNode(g.id, "the follower's Node to settle", auth, func(a nodeAnswer) bool {
				return a.State == "connected" && a.Status.Replica == n2.r.id && a.Status.Delivery == "settled" && a.Status.Acked.Digest == digest.String()
			})
		}
		streams[g] = s
	}
	if rep := b.c.call(http.MethodPost, "/api/v1/nodes/"+revoked.id+"/revoke", nil, auth); rep.status != http.StatusOK {
		t.Fatalf("revoke = %d %s", rep.status, rep.body)
	}
	if err := revoked.end(streams[revoked]); !coded(err, controlstream.CodeIdentity) {
		t.Errorf("the revoked Node's stream on the follower ended with %v", err)
	}
	id := n2.r.id
	n2.stop()
	if r := kept.next(streams[kept]).GetReconnect(); r.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_DRAIN {
		t.Errorf("the stopping replica sent %v, want a Reconnect to drain", r)
	}
	if err := kept.end(streams[kept]); !errors.Is(err, io.EOF) {
		t.Errorf("the drained stream ended with %v", err)
	}
	h.clk.Advance(time.Second)
	kept.open(n1)
	b.c.waitNode(kept.id, "the Node to settle at another replica", auth, func(a nodeAnswer) bool {
		return a.State == "connected" && a.Status.Replica == n1.r.id && a.Status.Replica != id && a.Status.Delivery == "settled" && a.Status.Acked.Digest == digest.String()
	})
}

// coded reports whether an error carries a code.
func coded(err error, want string) bool {
	code, _ := errcode.CodeOf(err)
	return code == want
}

// TestLeaderSeriesOfAStart: the alert on tampering reads the NACK counter of
// every Cluster from the moment a leader leads, so the leader's families
// start their term before the services record into them.
func TestLeaderSeriesOfAStart(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	n.defineShop(t)
	n.stop()
	n.start()
	waitFor(t, "the restarted replica to lead", n.leads)
	var missing []string
	waitFor(t, "the leader series", func() bool {
		h.walk(time.Second)
		_, metrics := n.admin(t, "/metrics", true)
		missing = slices.DeleteFunc([]string{
			`ruralz_control_nacks_total{cluster="shop-eu",code="RZ-CFG-027",kind="deterministic"} 0`,
			`ruralz_control_nacks_total{cluster="shop-eu",code="RZ-CFG-027",kind="transient"} 0`,
		}, func(want string) bool { return strings.Contains(metrics, want+"\n") })
		return len(missing) == 0
	})
}
