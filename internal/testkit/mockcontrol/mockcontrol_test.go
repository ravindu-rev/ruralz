// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockcontrol

import (
	"bytes"
	"crypto/tls"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// testNode is the node.id of the test Node.
var testNode = ulid.ULID{5: 1}.String()

// node is a Node of the test: a client with or without a certificate.
func node(t *testing.T, s *Server, cert *tls.Certificate) *controlstream.Client {
	t.Helper()
	o := controlstream.ClientOptions{Address: s.Address, ServerCAs: func() []string { return []string{s.ServerCA().Fingerprint()} }, Clock: s.clk}
	if cert != nil {
		o.Certificate = func() (*tls.Certificate, error) { return cert, nil }
	}
	c, err := controlstream.NewClient(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestServer enrolls a Node, delivers a chunked Snapshot over its stream and
// goes through an outage at the same address.
func TestServer(t *testing.T) {
	a := NewAuthority(t, clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)), "prod", "prod")
	s := Serve(t, a)
	key := NewKey(t)
	csr, err := nodecert.Request(key)
	if err != nil {
		t.Fatal(err)
	}
	req := &controlv1.EnrollRequest{Token: a.Token(t), NodeId: testNode, Csr: csr}
	resp, err := node(t, s, nil).Enroll(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	again, err := node(t, s, nil).Enroll(t.Context(), req)
	if err != nil || !bytes.Equal(again.GetCertificateChain()[0], resp.GetCertificateChain()[0]) {
		t.Errorf("the Node that spent the token was answered %v, want its certificate again", err)
	}
	other, err := nodecert.Request(NewKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := node(t, s, nil).Enroll(t.Context(), &controlv1.EnrollRequest{Token: req.GetToken(), NodeId: testNode, Csr: other}); !isCode(err, controlstream.CodeToken) {
		t.Errorf("a token spent for another key was answered %v, want %s", err, controlstream.CodeToken)
	}
	if n := len(s.Enrollments()); n != 3 {
		t.Errorf("%d EnrollRequests recorded, want 3", n)
	}
	cert := &tls.Certificate{Certificate: resp.GetCertificateChain(), PrivateKey: key}

	c := node(t, s, cert)
	cs, err := c.Open(t.Context(), &controlv1.Hello{BinaryVersion: "0.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	st := s.Accept(t)
	if st.Peer.NodeID != testNode || st.Hello.GetBinaryVersion() != "0.2.0" {
		t.Errorf("stream of %+v with %v", st.Peer.Identity, st.Hello)
	}
	content := bytes.Repeat([]byte("0123456789"), controlstream.MaxChunkBytes/5)
	d := a.Deliver(t, revision.Sum(content), "", nil)
	nonce := st.Snapshot(t, content, d)
	var got []byte
	for len(got) < len(content) {
		m, err := cs.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if sn := m.GetSnapshot(); !bytes.Equal(sn.GetNonce(), nonce) || sn.GetOffset() != uint64(len(got)) || (sn.GetOffset() == 0) != (sn.GetAssignment() != nil) {
			t.Fatalf("chunk at %d with %d of %d bytes", sn.GetOffset(), len(got), len(content))
		}
		got = append(got, m.GetSnapshot().GetChunk()...)
	}
	if !bytes.Equal(got, content) {
		t.Error("the Snapshot does not reassemble")
	}
	if err := cs.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: &controlv1.Heartbeat{Ready: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := cs.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{Nonce: nonce}}}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(st.Ack(t).GetNonce(), nonce) || !st.Heartbeat(t).GetReady() {
		t.Error("the Node's messages did not arrive")
	}
	st.End(errcode.Errorf(controlstream.CodeIdentity, "revoked"))
	if _, err := cs.Receive(); !isCode(err, controlstream.CodeIdentity) {
		t.Errorf("the ended stream answers %v, want %s", err, controlstream.CodeIdentity)
	}
	cs.Close()

	s.Down()
	if _, err := c.Open(t.Context(), &controlv1.Hello{}); err == nil {
		t.Error("a stream opened during the outage")
	}
	s.Up()
	cs, err = c.Open(t.Context(), &controlv1.Hello{})
	if err != nil {
		t.Fatalf("no stream after the outage: %v", err)
	}
	st = s.Accept(t)
	cs.Close()
	st.Gone(t)
	s.Refuse(errcode.Errorf(controlstream.CodeShed, "shed"))
	if cs, err = c.Open(t.Context(), &controlv1.Hello{}); err == nil {
		_, err = cs.Receive()
		cs.Close()
	}
	if !isCode(err, controlstream.CodeShed) {
		t.Errorf("a refused stream answers %v, want %s", err, controlstream.CodeShed)
	}
	s.NoStream(t)
}

// TestServerRefusesOneNode: RefuseNode refuses the streams of one Node, and
// another one opens its own.
func TestServerRefusesOneNode(t *testing.T) {
	a := NewAuthority(t, clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)), "prod", "prod")
	s := Serve(t, a)
	enrolled := func(nodeID string) *controlstream.Client {
		t.Helper()
		key := NewKey(t)
		csr, err := nodecert.Request(key)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := node(t, s, nil).Enroll(t.Context(), &controlv1.EnrollRequest{Token: a.Token(t), NodeId: nodeID, Csr: csr})
		if err != nil {
			t.Fatal(err)
		}
		return node(t, s, &tls.Certificate{Certificate: resp.GetCertificateChain(), PrivateKey: key})
	}
	otherNode := ulid.ULID{5: 2}.String()
	revoked, other := enrolled(testNode), enrolled(otherNode)
	s.RefuseNode(testNode, errcode.Errorf(controlstream.CodeIdentity, "revoked"))

	cs, err := revoked.Open(t.Context(), &controlv1.Hello{})
	if err == nil {
		_, err = cs.Receive()
		cs.Close()
	}
	if !isCode(err, controlstream.CodeIdentity) {
		t.Errorf("the refused Node's stream answers %v, want %s", err, controlstream.CodeIdentity)
	}
	s.NoStream(t)
	if cs, err = other.Open(t.Context(), &controlv1.Hello{}); err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if st := s.Accept(t); st.Peer.NodeID != otherNode {
		t.Errorf("a stream of %s, want the other Node's", st.Peer.NodeID)
	}
}

// TestServerSaysWhetherItServes: a Node that asks learns whether Ruralz
// Control would keep a stream of it, which is its relay's base path and so
// stands beside the relay; a client without a certificate learns nothing.
func TestServerSaysWhetherItServes(t *testing.T) {
	a := NewAuthority(t, clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)), "prod", "prod")
	s := Serve(t, a)
	s.Relay(http.NotFoundHandler())
	key := NewKey(t)
	csr, err := nodecert.Request(key)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := node(t, s, nil).Enroll(t.Context(), &controlv1.EnrollRequest{Token: a.Token(t), NodeId: testNode, Csr: csr})
	if err != nil {
		t.Fatal(err)
	}
	c := node(t, s, &tls.Certificate{Certificate: resp.GetCertificateChain(), PrivateKey: key})
	if err := node(t, s, nil).Serves(t.Context()); err == nil || len(s.Asked()) != 0 {
		t.Errorf("a client without a certificate reads %v, and %q asked", err, s.Asked())
	}
	if err := c.Serves(t.Context()); err != nil {
		t.Errorf("the Node reads %v, want that Ruralz Control serves", err)
	}
	s.SetServing(false)
	if err := c.Serves(t.Context()); err == nil {
		t.Error("the Node reads that Ruralz Control serves, which it does not")
	}
	s.SetServing(true)
	if err := c.Serves(t.Context()); err != nil {
		t.Errorf("the Node reads %v, want that Ruralz Control serves again", err)
	}
	if got := s.Asked(); !slices.Equal(got, []string{testNode, testNode, testNode}) {
		t.Errorf("%q asked, want the Node three times", got)
	}
}

// isCode reports whether err carries an RZ code.
func isCode(err error, code string) bool {
	got, ok := errcode.CodeOf(err)
	return ok && got == code
}

// TestAuthorityTrust: every anchor set verifies against the retained chain,
// through root and key rotations.
func TestAuthorityTrust(t *testing.T) {
	a := NewAuthority(t, clocktest.New(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)), "prod", "prod")
	chain, err := signed.NewRootChain(&a.Root(0).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	link := a.RotateRoot(t)
	old := a.Signer()
	a.SignWith(a.AddKey(t))
	env := a.DropKey(t, old, OpenEpoch)
	if chain, _, err = chain.Extend(link); err != nil {
		t.Fatal(err)
	}
	set, err := chain.OpenAnchorSet(env)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := set.Keys()
	if err != nil {
		t.Fatal(err)
	}
	if !set.OpensEpoch() || len(keys) != 1 || keys[KeyID(t, a.Signer())] == nil {
		t.Errorf("the newest set lists %d keys, opens an epoch %t; want the new key alone and a new epoch", len(keys), set.OpensEpoch())
	}
	d := revision.Sum([]byte("a"))
	assignment, record := a.Assign(t, d, "r")
	var as signed.Assignment
	if err := signed.Open(assignment, keys, &as); err != nil || as.AssignmentSeq != 1 || as.Digest != d.String() {
		t.Errorf("assignment = %+v, %v, want the epoch's first", as, err)
	}
	var rv signed.Revision
	if err := signed.Open(record, keys, &rv); err != nil {
		t.Errorf("Revision record: %v", err)
	}
	if err := signed.Open(Tamper(t, record, `"environment":"prod"`, `"environment":"prof"`), keys, &rv); err == nil {
		t.Error("a tampered record verifies")
	}
}
