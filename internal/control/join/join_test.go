// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package join

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// lead is a settable Leadership.
type lead struct {
	mu     sync.Mutex
	leads  bool
	leader string
}

func (l *lead) Leads() bool           { l.mu.Lock(); defer l.mu.Unlock(); return l.leads }
func (l *lead) LeaderAddress() string { l.mu.Lock(); defer l.mu.Unlock(); return l.leader }

// rig is a leader's Control Store, CAs and Joiner.
type rig struct {
	t      *testing.T
	clk    *clocktest.Fake
	store  *controlstoretest.Store
	ca     *pki.Authority
	joiner *Joiner
	lead   *lead

	mu sync.Mutex
	// hello, unless nil, sees every handshake of serve (guarded by mu).
	hello func(*tls.ClientHelloInfo)
}

func newRig(t *testing.T) *rig {
	t.Helper()
	clk := clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	store := controlstoretest.New(clk)
	b := make([]byte, keys.KEKSize)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	kek, err := keys.NewKEK(b)
	if err != nil {
		t.Fatal(err)
	}
	custodian, err := keys.New(keys.Options{Store: store, KEK: kek, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	ca := pki.New(store, custodian, clk, "01JLEADER")
	if err := ca.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	l := &lead{leads: true}
	return &rig{t: t, clk: clk, store: store, ca: ca, joiner: New(store, l, ca, clk), lead: l}
}

// csr returns a CSR for a new P-256 key.
func csr(t *testing.T) []byte {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "joiner"}}, k)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// serve runs a Join server with a peer certificate the rig's peer CA
// issued, presenting the CA in its chain unless leafOnly, and returns its
// address.
func (r *rig) serve(j *Joiner, leafOnly bool) string {
	r.t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(r.t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		r.t.Fatal(err)
	}
	req, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
	if err != nil {
		r.t.Fatal(err)
	}
	leaf, err := r.ca.IssuePeer(req, "01JSERVER", ln.Addr().String())
	if err != nil {
		r.t.Fatal(err)
	}
	ca, err := r.ca.CA(pki.KindPeer)
	if err != nil {
		r.t.Fatal(err)
	}
	chain := [][]byte{leaf, ca.Raw}
	if leafOnly {
		chain = chain[:1]
	}
	cert := tls.Certificate{Certificate: chain, PrivateKey: k}
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, NextProtos: []string{ALPN}, GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.hello != nil {
			r.hello(h)
		}
		return &cert, nil
	}}
	tl := tls.NewListener(ln, cfg)
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	wg.Go(func() {
		for {
			c, err := tl.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = c.Close() }()
				j.Serve(ctx, c, c.RemoteAddr().String())
			})
		}
	})
	r.t.Cleanup(func() {
		cancel()
		_ = tl.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

// mint mints a token for peer.
func (r *rig) mint(peer string) Token {
	r.t.Helper()
	tok, err := r.joiner.Mint(r.t.Context(), MintOptions{Peer: peer, Audit: func(string) ([]byte, error) { return []byte(`{"action":"control.joinToken.minted"}`), nil }})
	if err != nil {
		r.t.Fatal(err)
	}
	return tok
}

// client is a Join client on the rig's clock.
func (r *rig) client() Client { return Client{Clock: r.clk} }

// codeOf returns err's RZ code.
func codeOf(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// TestToken round-trips a minted token, stores only its hash with the
// minting's audit entry, and refuses malformed tokens.
func TestToken(t *testing.T) {
	r := newRig(t)
	tok := r.mint("10.0.0.1:8092")
	got, err := ParseToken(tok.String())
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := r.ca.CA(pki.KindPeer)
	if got.ID != tok.ID || !bytes.Equal(got.Secret, tok.Secret) || got.PeerCA != pki.Fingerprint(ca) || !got.Expires.Equal(r.clk.Now().Add(TokenLifetime)) {
		t.Errorf("ParseToken = %+v, want %+v", got, tok)
	}
	_ = r.store.View(func(v controlstore.View) {
		rec, ok := v.Record(bucketTokens, tok.ID)
		if !ok || bytes.Contains(rec.Value, []byte(hash(tok.Secret))) == false || strings.Contains(string(rec.Value), string(tok.Secret)) {
			t.Errorf("the token record %s does not hold only the secret's hash", rec.Value)
		}
		es := v.AuditEntries()
		if len(es) == 0 || !strings.Contains(string(es[len(es)-1].Data), "joinToken.minted") {
			t.Error("the minting's audit entry did not commit")
		}
	})
	if _, err := r.joiner.Mint(t.Context(), MintOptions{Peer: "nohost"}); err == nil {
		t.Error("Mint for a peer without a port passed")
	}
	bad := tok
	bad.PeerCA = "sha256:ABC"
	short := tok
	short.Secret = short.Secret[:8]
	for name, s := range map[string]string{
		"no prefix":       strings.TrimPrefix(tok.String(), TokenPrefix),
		"bad base64":      TokenPrefix + "!!",
		"an unknown key":  TokenPrefix + "eyJpZCI6IngiLCJ4Ijp0cnVlfQ",
		"a short secret":  short.String(),
		"a bad pin":       bad.String(),
		"an empty object": TokenPrefix + "e30",
	} {
		if _, err := ParseToken(s); err == nil {
			t.Errorf("%s: ParseToken passed", name)
		}
	}
}

// TestJoin redeems a token once: the leader assigns a server ID, issues a
// peer certificate for the advertised address, records the pending
// member, consumes the token and audits, in one entry.
func TestJoin(t *testing.T) {
	r := newRig(t)
	addr := r.serve(r.joiner, false)
	tok := r.mint(addr)
	before := r.store.Proposals
	res, err := r.client().Join(t.Context(), tok.String(), "", csr(t), "10.0.0.9:8092")
	if err != nil {
		t.Fatal(err)
	}
	if r.store.Proposals != before+1 {
		t.Errorf("the join took %d entries, want one", r.store.Proposals-before)
	}
	leaf, err := x509.ParseCertificate(res.CertificateChain[0])
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(res.PeerCA)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, CurrentTime: r.clk.Now()}); err != nil {
		t.Errorf("the peer certificate does not verify: %v", err)
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != "urn:ruralz:replica:"+res.ServerID || len(leaf.IPAddresses) != 1 || leaf.IPAddresses[0].String() != "10.0.0.9" {
		t.Errorf("the peer certificate names %v %v", leaf.URIs, leaf.IPAddresses)
	}
	_ = r.store.View(func(v controlstore.View) {
		p, ok := v.PendingMember(controlstore.ServerID(res.ServerID))
		if !ok || p.Address != "10.0.0.9:8092" {
			t.Errorf("pending member = %+v, %v", p, ok)
		}
		if _, ok := v.Record(bucketTokens, tok.ID); ok {
			t.Error("the token was not consumed")
		}
		es := v.AuditEntries()
		last := string(es[len(es)-1].Data)
		if !strings.Contains(last, `"action":"control.replica.joined"`) || !strings.Contains(last, res.ServerID) || !strings.Contains(last, `"source":"127.0.0.1:`) {
			t.Errorf("audit entry = %s", last)
		}
	})
	if _, err := r.client().Join(t.Context(), tok.String(), "", csr(t), "10.0.0.10:8092"); codeOf(err) != CodeRefused {
		t.Errorf("a second redemption = %v, want %s", err, CodeRefused)
	}
}

// TestJoinRefuses an expired or forged token, a member's address, a
// malformed CSR and an advertised address without a port.
func TestJoinRefuses(t *testing.T) {
	r := newRig(t)
	addr := r.serve(r.joiner, false)
	r.store.SetMembers([]controlstore.Member{{ServerID: "01JLEADER", Address: "10.0.0.1:8092", Voter: true}})
	forged := r.mint(addr)
	forged.Secret = bytes.Repeat([]byte{7}, secretBytes)
	for name, tc := range map[string]struct {
		token, advertise string
		csr              []byte
		want             string
	}{
		"a forged secret":  {token: forged.String(), advertise: "10.0.0.9:8092", csr: csr(t), want: tokenRefused},
		"a member address": {token: r.mint(addr).String(), advertise: "10.0.0.1:8092", csr: csr(t), want: "address of server 01JLEADER"},
		"a malformed CSR":  {token: r.mint(addr).String(), advertise: "10.0.0.9:8092", csr: []byte("csr"), want: "CSR"},
		"an unknown token": {token: Token{ID: "x", Secret: forged.Secret, Peer: addr, PeerCA: forged.PeerCA, Expires: forged.Expires}.String(), advertise: "10.0.0.9:8092", csr: csr(t), want: tokenRefused},
	} {
		_, err := r.client().Join(t.Context(), tc.token, "", tc.csr, tc.advertise)
		if codeOf(err) != CodeRefused || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Join = %v, want %s naming %q", name, err, CodeRefused, tc.want)
		}
	}
	expiring := r.mint(addr)
	r.clk.Advance(TokenLifetime)
	if _, err := r.client().Join(t.Context(), expiring.String(), "", csr(t), "10.0.0.9:8092"); codeOf(err) != CodeRefused {
		t.Errorf("an expired token = %v, want %s", err, CodeRefused)
	}
	if _, err := r.client().Join(t.Context(), r.mint(addr).String(), "", csr(t), "10.0.0.9"); err == nil || codeOf(err) != "" {
		t.Errorf("an address without a port = %v, want a local error", err)
	}
}

// TestJoinDirRefuses a data directory that is a replica's already or an
// unfinished restore's, before it redeems the token or writes a key.
func TestJoinDirRefuses(t *testing.T) {
	r := newRig(t)
	tok := r.mint(r.serve(r.joiner, false))
	ca, err := r.ca.CA(pki.KindPeer)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		fill func(d replicadir.Dir) error
		want string
	}{
		{"a server ID", func(d replicadir.Dir) error { return d.Init("01KE5A3P00000000000000000A", "10.0.0.9:8092") }, "already holds a server ID"},
		{"a peer certificate", func(d replicadir.Dir) error {
			req, err := d.CSR(replicadir.Peer)
			if err != nil {
				return err
			}
			leaf, err := r.ca.IssuePeer(req, "01JANOTHER", "10.0.0.9:8092")
			if err != nil {
				return err
			}
			return d.WriteChain(replicadir.Peer, [][]byte{leaf, ca.Raw})
		}, "already holds a peer certificate"},
		{"a Control Store", func(d replicadir.Dir) error {
			return os.MkdirAll(filepath.Join(d.Root, "snapshots", "1-1-1"), 0o700)
		}, "already holds a Control Store"},
		{"an unfinished restore", func(d replicadir.Dir) error {
			return os.WriteFile(filepath.Join(d.Root, "restore-online-key"), []byte("{}\n"), 0o600)
		}, "holds restore-online-key, the online key of an unfinished restore"},
	} {
		d := replicadir.Dir{Root: t.TempDir()}
		if err := tc.fill(d); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, err := r.client().JoinDir(t.Context(), d, tok.String(), "", "10.0.0.9:8092"); err == nil || codeOf(err) != "" || !strings.Contains(err.Error(), d.Root+" "+tc.want) {
			t.Errorf("%s: JoinDir = %v, want a local refusal naming %q", tc.name, err, tc.want)
		}
	}
	if _, err := r.client().JoinDir(t.Context(), replicadir.Dir{Root: t.TempDir()}, tok.String(), "", "10.0.0.9:8092"); err != nil {
		t.Errorf("JoinDir with the token no refusal redeemed = %v", err)
	}
}

// TestJoinRefusesAPendingMembersAddress: a second join at a pending
// member's address is refused naming it, and keeps the token.
func TestJoinRefusesAPendingMembersAddress(t *testing.T) {
	r := newRig(t)
	addr := r.serve(r.joiner, false)
	first, err := r.client().Join(t.Context(), r.mint(addr).String(), "", csr(t), "10.0.0.9:8092")
	if err != nil {
		t.Fatal(err)
	}
	tok := r.mint(addr)
	if _, err := r.client().Join(t.Context(), tok.String(), "", csr(t), "10.0.0.9:8092"); codeOf(err) != CodeRefused || !strings.Contains(err.Error(), first.ServerID) {
		t.Errorf("Join at a pending member's address = %v", err)
	}
	if _, err := r.client().Join(t.Context(), tok.String(), "", csr(t), "10.0.0.12:8092"); err != nil {
		t.Errorf("the refused token was consumed: %v", err)
	}
}

// TestJoinFollowsTheLeader: a follower answers RZ-CP-004 naming the
// leader, which the client dials under the same pin; without a leader the
// join fails with RZ-CP-004.
func TestJoinFollowsTheLeader(t *testing.T) {
	r := newRig(t)
	leaderAddr := r.serve(r.joiner, false)
	follower := &lead{leads: false, leader: leaderAddr}
	followerAddr := r.serve(New(r.store, follower, r.ca, r.clk), false)
	if _, err := r.client().Join(t.Context(), r.mint(followerAddr).String(), "", csr(t), "10.0.0.9:8092"); err != nil {
		t.Fatalf("Join through a follower = %v", err)
	}
	follower.mu.Lock()
	follower.leader = ""
	follower.mu.Unlock()
	if _, err := r.client().Join(t.Context(), r.mint(followerAddr).String(), "", csr(t), "10.0.0.10:8092"); codeOf(err) != CodeNoLeader {
		t.Errorf("Join without a leader = %v, want %s", err, CodeNoLeader)
	}
	// --peer overrides the token's peer.
	if _, err := r.client().Join(t.Context(), r.mint("10.255.255.1:8092").String(), leaderAddr, csr(t), "10.0.0.11:8092"); err != nil {
		t.Errorf("Join with a peer override = %v", err)
	}
}

// TestJoinPinsThePeerCA: a token pinning another CA, or a peer that does
// not present the pinned CA, fails the handshake before any secret is
// sent.
func TestJoinPinsThePeerCA(t *testing.T) {
	r := newRig(t)
	addr := r.serve(r.joiner, false)
	other := newRig(t)
	wrong := r.mint(addr)
	otherCA, _ := other.ca.CA(pki.KindPeer)
	wrong.PeerCA = pki.Fingerprint(otherCA)
	if _, err := r.client().Join(t.Context(), wrong.String(), "", csr(t), "10.0.0.9:8092"); err == nil || !strings.Contains(err.Error(), "pinned CA") {
		t.Errorf("Join pinned to another CA = %v", err)
	}
	leafOnly := r.serve(r.joiner, true)
	if _, err := r.client().Join(t.Context(), r.mint(leafOnly).String(), "", csr(t), "10.0.0.9:8092"); err == nil || !strings.Contains(err.Error(), "pinned CA") {
		t.Errorf("Join to a peer hiding its CA = %v", err)
	}
	_ = r.store.View(func(v controlstore.View) {
		if len(v.Pending()) != 0 {
			t.Error("a pinned-out join recorded a member")
		}
	})
}

// TestMessageCap refuses a request over 16 KiB without reading it, and
// never writes an answer over it.
func TestMessageCap(t *testing.T) {
	r := newRig(t)
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.joiner.Serve(t.Context(), server, "pipe")
	}()
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], MaxMessage+1)
	go func() { _, _ = client.Write(n[:]) }()
	var a answer
	if err := readMessage(client, &a); err != nil || a.Code != CodeRefused || !strings.Contains(a.Detail, "malformed") {
		t.Errorf("answer = %+v, %v", a, err)
	}
	_ = client.Close()
	<-done
	if err := writeMessage(&bytes.Buffer{}, request{CSR: make([]byte, MaxMessage)}); err == nil {
		t.Error("writeMessage wrote a message over the cap")
	}
	if err := readMessage(bytes.NewReader([]byte{0, 0, 0, 0}), &a); err == nil {
		t.Error("readMessage read an empty message")
	}
	if !errors.Is(readMessage(bytes.NewReader(nil), &a), io.EOF) {
		t.Error("readMessage of nothing is not EOF")
	}
}
