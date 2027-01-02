// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package peernet

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
)

// testStart is the start of the clocks of these tests; certificates are valid
// around it.
var testStart = time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)

// netFixture is one Net with recording handlers.
type netFixture struct {
	t    *testing.T
	pki  *peertest.PKI
	net  *Net
	addr string
	// clock judges certificates, and peerClock times the waits of the Net.
	clock, peerClock *clocktest.Fake
	// calls has the connections that reached a handler, which holds each until
	// release is closed.
	calls   chan *controlstore.PeerConn
	release chan struct{}

	mu      sync.Mutex
	refused map[controlstore.ServerID]bool
	// addresses are those that the Net named with each peer last.
	addresses map[controlstore.ServerID]string
	changed   chan struct{}
}

// newNetFixture returns the started Net of server ID "server", whose handlers
// return at once.
func newNetFixture(t *testing.T) *netFixture {
	t.Helper()
	f := newIdleFixture(t)
	close(f.release)
	f.net.Start()
	return f
}

// newIdleFixture returns a Net that accepts nothing yet, whose handlers hold
// their connections.
func newIdleFixture(t *testing.T) *netFixture {
	t.Helper()
	f := &netFixture{
		t: t, pki: peertest.NewPKI(t), refused: map[controlstore.ServerID]bool{}, addresses: map[controlstore.ServerID]string{}, changed: make(chan struct{}),
		calls: make(chan *controlstore.PeerConn, 16), release: make(chan struct{}), clock: clocktest.New(testStart), peerClock: clocktest.New(testStart),
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = ln.Addr().String()
	f.net = New(Config{
		Listener: ln, TLS: f.pki.Source(f.pki.Replica(t, "server")), Clock: f.clock, PeerClock: f.peerClock,
		Logger: slog.New(slog.DiscardHandler), Authorize: f.authorize, Changed: f.changes, Handlers: f.handlers(),
	})
	t.Cleanup(f.net.Close)
	return f
}

// handlers are recording handlers for every class that a role may open.
func (f *netFixture) handlers() Handlers {
	hs := Handlers{}
	for _, role := range []controlstore.Role{"", controlstore.RoleReplica, controlstore.RoleRelay} {
		hs[role] = map[controlstore.Class]controlstore.Handler{}
		for _, class := range controlstore.Classes() {
			hs[role][class] = func(ctx context.Context, pc *controlstore.PeerConn) {
				f.calls <- pc
				select {
				case <-f.release:
				case <-ctx.Done():
				}
			}
		}
	}
	return hs
}

// authorize refuses the peers of refuse.
func (f *netFixture) authorize(p controlstore.PeerIdentity, address string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addresses[p.ServerID] = address
	if f.refused[p.ServerID] {
		return errors.New("revoked")
	}
	return nil
}

// changes returns the channel that the next refuse closes.
func (f *netFixture) changes() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed
}

// refuse changes the state so that it refuses a peer.
func (f *netFixture) refuse(id controlstore.ServerID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refused[id] = true
	close(f.changed)
	f.changed = make(chan struct{})
}

// client dials with cert (nil for none), offering protos, as TLS 1.3 or
// tls12, and returns the connection after the handshake, or the error.
func (f *netFixture) client(cert *tls.Certificate, tls12 bool, protos ...string) (*tls.Conn, error) {
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS13, RootCAs: f.pki.Peer.Pool(), ServerName: "127.0.0.1",
		NextProtos: protos, Time: func() time.Time { return testStart },
	}
	if tls12 {
		cfg.MaxVersion = tls.VersionTLS12
	}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	c, err := (&tls.Dialer{Config: cfg}).DialContext(peertest.Context(f.t), "tcp", f.addr)
	if err != nil {
		return nil, err
	}
	f.t.Cleanup(func() { _ = c.Close() })
	return c.(*tls.Conn), nil
}

// served returns the next connection that reached a handler.
func (f *netFixture) served() *controlstore.PeerConn {
	f.t.Helper()
	select {
	case pc := <-f.calls:
		return pc
	case <-peertest.Context(f.t).Done():
		f.t.Fatal("no connection reached a handler")
		return nil
	}
}

// unserved fails the test when a connection reached a handler. A refused
// connection closes only after it could not, so once refused reported the
// close this is exact.
func (f *netFixture) unserved() {
	f.t.Helper()
	select {
	case pc := <-f.calls:
		f.t.Errorf("a refused connection reached the handler of class %s as %+v", pc.Class, pc.Peer)
	default:
	}
}

// refused reports whether the server ends the connection: the handshake
// fails, or the first read gets the alert or EOF of a refused connection.
func refused(c *tls.Conn, err error) bool {
	if err != nil {
		return true
	}
	_ = c.SetReadDeadline(time.Now().Add(peertest.WaitBound))
	_, rerr := c.Read(make([]byte, 1))
	return rerr != nil && !errors.Is(rerr, os.ErrDeadlineExceeded)
}

// TestClassesOfRoles: a replica opens every class but the relay feed; a relay
// opens the feed, the status class and the content class alone; a caller
// without a certificate opens only Join. The handler learns who opened it.
func TestClassesOfRoles(t *testing.T) {
	f := newNetFixture(t)
	replica, relay := f.pki.Replica(t, "r2"), f.pki.Relay(t, "relay-eu")
	for _, tc := range []struct {
		name  string
		cert  *tls.Certificate
		peer  controlstore.PeerIdentity
		opens []controlstore.Class
	}{
		{"replica", &replica, controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "r2"}, []controlstore.Class{
			controlstore.ClassRaft, controlstore.ClassForward, controlstore.ClassStatus, controlstore.ClassContent, controlstore.ClassJoin,
		}},
		{"relay", &relay, controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: "relay-eu"}, []controlstore.Class{
			controlstore.ClassStatus, controlstore.ClassContent, controlstore.ClassFeed,
		}},
		{"no certificate", nil, controlstore.PeerIdentity{}, []controlstore.Class{controlstore.ClassJoin}},
	} {
		for _, class := range controlstore.Classes() {
			c, err := f.client(tc.cert, false, string(class))
			if !slices.Contains(tc.opens, class) {
				if !refused(c, err) {
					t.Errorf("%s: class %s is open", tc.name, class)
				}
				f.unserved()
				continue
			}
			if err != nil {
				t.Fatalf("%s: class %s: %v", tc.name, class, err)
			}
			if pc := f.served(); pc.Class != class || pc.Peer != tc.peer || (pc.Certificate != nil) != (tc.cert != nil) {
				t.Errorf("%s: the handler of class %s got %+v", tc.name, class, pc)
			}
		}
	}
}

// TestRefusesNodeCertificates: a Node CA certificate, even one naming a
// replica or a relay (TB-11), opens what a caller without a certificate may
// open, Join, and nothing else.
func TestRefusesNodeCertificates(t *testing.T) {
	f := newNetFixture(t)
	for _, uri := range []string{"urn:ruralz:replica:rogue", "urn:ruralz:relay:rogue", "spiffe://ruralz/node/01J"} {
		cert := peertest.Leaf(t, f.pki.Node, uri)
		for _, class := range controlstore.Classes() {
			c, err := f.client(&cert, false, string(class))
			if class == controlstore.ClassJoin && err == nil {
				if pc := f.served(); pc.Peer != (controlstore.PeerIdentity{}) || pc.Certificate != nil {
					t.Errorf("a Node CA certificate that names %s joins as %+v", uri, pc.Peer)
				}
				continue
			}
			if !refused(c, err) {
				t.Errorf("class %s admitted a Node CA certificate that names %s", class, uri)
			}
			f.unserved()
		}
	}
}

// TestRefusesPeers: a peer CA certificate without an identity opens no class,
// and neither does a server ID that the committed state refuses, but for the
// relay feed, whose handler tells the relay so.
func TestRefusesPeers(t *testing.T) {
	f := newNetFixture(t)
	f.refuse("old")
	f.refuse("gone")
	for name, cert := range map[string]tls.Certificate{
		"anonymous": peertest.Leaf(t, f.pki.Peer), "revoked replica": f.pki.Replica(t, "old"), "removed relay": f.pki.Relay(t, "gone"),
	} {
		for _, class := range controlstore.Classes() {
			if name == "removed relay" && class == controlstore.ClassFeed {
				continue
			}
			if !refused(f.client(&cert, false, string(class))) {
				t.Errorf("%s: class %s is open", name, class)
			}
		}
	}
	f.unserved()
}

// ending waits until every feed of a refused relay is about to end.
func (f *netFixture) ending(id controlstore.ServerID) {
	f.t.Helper()
	peertest.WaitFor(f.t, "the farewell to "+string(id), func() bool {
		f.net.mu.Lock()
		defer f.net.mu.Unlock()
		for _, l := range f.net.links {
			if l.peer.ServerID == id && l.feed && l.ending == nil {
				return false
			}
		}
		return true
	})
}

// TestRefusedRelayHearsWhy: the handler of the relay feed can still tell a
// relay something once the committed state refuses it, on the feed that is open
// and on one that the relay opens afterwards, and each ends after farewell,
// whatever the handler does.
func TestRefusedRelayHearsWhy(t *testing.T) {
	f := newIdleFixture(t)
	f.net.Start()
	cert := f.pki.Relay(t, "gone")
	for _, when := range []string{"before", "after"} {
		if when == "after" {
			f.refuse("gone")
		}
		c, err := f.client(&cert, false, string(controlstore.ClassFeed))
		if err != nil {
			t.Fatal(err)
		}
		pc := f.served()
		if when == "before" {
			f.refuse("gone")
		}
		f.ending("gone")
		if _, err := pc.Write([]byte("x")); err != nil {
			t.Fatalf("a feed opened %s the removal ended at once: %v", when, err)
		}
		_ = c.SetReadDeadline(time.Now().Add(peertest.WaitBound))
		if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
			t.Fatalf("a feed opened %s the removal: %v", when, err)
		}
		f.peerClock.Advance(farewell - time.Millisecond)
		if _, err := pc.Write([]byte("x")); err != nil {
			t.Fatalf("a feed opened %s the removal ended early: %v", when, err)
		}
		f.peerClock.Advance(time.Millisecond)
		if _, err := io.Copy(io.Discard, c); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("a feed opened %s the removal goes on", when)
		}
		peertest.WaitFor(t, "the handler to let go of the feed", func() bool {
			_, err := pc.Write([]byte("x"))
			return err != nil
		})
		f.mu.Lock()
		f.refused["gone"] = false
		f.mu.Unlock()
	}
}

// TestNoHandlerNoClass: a listener that serves relays alone, as the one of a
// replica whose Control Store is a database, opens nothing to a replica.
func TestNoHandlerNoClass(t *testing.T) {
	f := newIdleFixture(t)
	close(f.release)
	delete(f.net.cfg.Handlers, controlstore.RoleReplica)
	f.net.Start()
	replica, relay := f.pki.Replica(t, "r2"), f.pki.Relay(t, "relay-eu")
	for _, class := range controlstore.Classes() {
		if !refused(f.client(&replica, false, string(class))) {
			t.Errorf("class %s is open to a replica", class)
		}
	}
	f.unserved()
	if _, err := f.client(&relay, false, string(controlstore.ClassFeed)); err != nil {
		t.Fatal(err)
	}
	f.served()
}

// TestOneClassTLS13: a connection names exactly one known class, over TLS 1.3
// only.
func TestOneClassTLS13(t *testing.T) {
	f := newNetFixture(t)
	cert := f.pki.Replica(t, "r2")
	for name, protos := range map[string][]string{
		"no class":      nil,
		"two classes":   {string(controlstore.ClassRaft), string(controlstore.ClassContent)},
		"unknown class": {"h2"},
	} {
		if !refused(f.client(&cert, false, protos...)) {
			t.Errorf("%s was admitted", name)
		}
	}
	if !refused(f.client(&cert, true, string(controlstore.ClassRaft))) {
		t.Error("TLS 1.2 was admitted")
	}
}

// fakePeer is a TLS server presenting cert for one class. It closes nothing,
// and ended has a connection once the other side closed it.
func fakePeer(t *testing.T, cert tls.Certificate, class controlstore.Class) (address string, ended <-chan struct{}) {
	t.Helper()
	return fakePeers(t, class, cert)
}

// fakePeers is an address that leads to as many of them in turn, one for each
// certificate.
func fakePeers(t *testing.T, class controlstore.Class, certs ...tls.Certificate) (address string, ended <-chan struct{}) {
	t.Helper()
	var turn atomic.Uint64
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{string(class)}, ClientAuth: tls.RequireAnyClientCert,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return &certs[(turn.Add(1)-1)%uint64(len(certs))], nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ctx := t.Context()
	over := make(chan struct{}, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = c.(*tls.Conn).HandshakeContext(ctx)
				_, _ = io.Copy(io.Discard, c)
				over <- struct{}{}
			}()
		}
	}()
	return ln.Addr().String(), over
}

// TestDialVerifiesPeer: a dialed peer must chain to the peer CA, carry the
// identity of a replica and not be refused.
func TestDialVerifiesPeer(t *testing.T) {
	f := newNetFixture(t)
	f.refuse("old")
	for name, cert := range map[string]tls.Certificate{
		"Node CA": peertest.Leaf(t, f.pki.Node, "urn:ruralz:replica:x"), "relay": f.pki.Relay(t, "relay"),
		"anonymous": peertest.Leaf(t, f.pki.Peer), "revoked": f.pki.Replica(t, "old"),
	} {
		addr, _ := fakePeer(t, cert, controlstore.ClassFeed)
		if c, _, err := f.net.Dial(peertest.Context(t), addr, controlstore.ClassFeed); err == nil {
			_ = c.Close()
			t.Errorf("%s: dial succeeded", name)
		}
	}
	addr, _ := fakePeer(t, f.pki.Replica(t, "good"), controlstore.ClassFeed)
	c, id, err := f.net.Dial(peertest.Context(t), addr, controlstore.ClassFeed)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if id != (controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: "good"}) {
		t.Errorf("identity = %+v", id)
	}
	if got := f.addresses["good"]; got != addr {
		t.Errorf("the replica dialed at %s is authorized at %q", addr, got)
	}
	if n := f.open(); n != 0 {
		t.Errorf("%d connections are still on the books", n)
	}
}

// anyReplica returns the Net of a relay, whose dials may lead to any replica.
func (f *netFixture) anyReplica() *Net {
	f.t.Helper()
	n := New(Config{
		AnyReplica: true, TLS: f.pki.Source(f.pki.Relay(f.t, "relay-eu")), Clock: f.clock, PeerClock: f.peerClock,
		Logger: slog.New(slog.DiscardHandler), Authorize: f.authorize,
	})
	n.Start()
	f.t.Cleanup(n.Close)
	return n
}

// dialsAs dials address for a class, and returns who answered.
func dialsAs(t *testing.T, n *Net, address string, class controlstore.Class) (controlstore.ServerID, error) {
	t.Helper()
	tc, id, err := n.dial(peertest.Context(t), address, class)
	if err != nil {
		var dial *DialError
		if !errors.As(err, &dial) || dial.Address != address {
			t.Errorf("a failed dial of %s returns %v, want a DialError", address, err)
		}
		return "", err
	}
	n.release(tc)
	return id.ServerID, nil
}

// TestRelayDialsAnyReplica: one address leads a relay to one replica after
// another, whose certificates name other hosts, in each class that a relay opens.
func TestRelayDialsAnyReplica(t *testing.T) {
	f := newNetFixture(t)
	n := f.anyReplica()
	for _, class := range []controlstore.Class{controlstore.ClassFeed, controlstore.ClassStatus, controlstore.ClassContent} {
		addr, _ := fakePeers(t, class, f.pki.ReplicaAt(t, "cp-1", "cp-1.peers.svc"), f.pki.ReplicaAt(t, "cp-2", "cp-2.peers.svc"), f.pki.Replica(t, "cp-3"))
		for _, want := range []controlstore.ServerID{"cp-1", "cp-2", "cp-3", "cp-1"} {
			if got, err := dialsAs(t, n, addr, class); err != nil || got != want {
				t.Errorf("class %s: %q answers, %v, want %q", class, got, err, want)
			}
		}
	}
}

// TestRelayRefusesCertificates holds what answers a relay to the certificate of
// a replica of its deployment: one that is valid, for a server, from the peer CA,
// and names one replica, which is not removed.
func TestRelayRefusesCertificates(t *testing.T) {
	f := newNetFixture(t)
	n := f.anyReplica()
	f.refuse("old")
	replica := func(id string) []string { return []string{"urn:ruralz:replica:" + id} }
	names := []string{"cp-1.peers.svc"}
	other := peertest.NewPKI(t)
	for name, tc := range map[string]struct {
		cert tls.Certificate
		want string
	}{
		"another relay":                {peertest.Issue(t, f.pki.Peer, pki.LeafOptions{DNSNames: names, URIs: []string{"urn:ruralz:relay:relay-us"}}), "role relay"},
		"a Node":                       {peertest.Issue(t, f.pki.Node, pki.LeafOptions{DNSNames: names, URIs: replica("cp-1")}), "unknown authority"},
		"the server CA":                {peertest.Issue(t, peertest.NewPKI(t).Node, pki.LeafOptions{DNSNames: names, URIs: replica("cp-1")}), "unknown authority"},
		"another deployment":           {other.ReplicaAt(t, "cp-1", names[0]), "unknown authority"},
		"a client":                     {peertest.Issue(t, f.pki.Peer, pki.LeafOptions{DNSNames: names, URIs: replica("cp-1"), Client: true}), "incompatible key usage"},
		"one that is over":             {peertest.Issue(t, f.pki.Peer, pki.LeafOptions{DNSNames: names, URIs: replica("cp-1"), NotAfter: testStart.Add(-time.Second)}), "expired"},
		"one that is not valid yet":    {peertest.Issue(t, f.pki.Peer, pki.LeafOptions{DNSNames: names, URIs: replica("cp-1"), NotBefore: testStart.Add(time.Second)}), "not yet valid"},
		"nobody":                       {peertest.Issue(t, f.pki.Peer, pki.LeafOptions{DNSNames: names}), "this one 0"},
		"two replicas":                 {peertest.Issue(t, f.pki.Peer, pki.LeafOptions{DNSNames: names, URIs: append(replica("cp-1"), replica("cp-2")...)}), "this one 2"},
		"a replica and something else": {peertest.Issue(t, f.pki.Peer, pki.LeafOptions{DNSNames: names, URIs: append(replica("cp-1"), "spiffe://ruralz/x")}), "2 names of a URI"},
		"a replica that the relay knows as removed": {f.pki.ReplicaAt(t, "old", names[0]), "revoked"},
	} {
		for _, class := range []controlstore.Class{controlstore.ClassFeed, controlstore.ClassStatus, controlstore.ClassContent} {
			addr, _ := fakePeer(t, tc.cert, class)
			if id, err := dialsAs(t, n, addr, class); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("class %s takes the certificate of %s as %q: %v, want an error with %q", class, name, id, err, tc.want)
			}
		}
	}
	if got := len(n.links); got != 0 {
		t.Errorf("%d refused connections are still on the books", got)
	}
}

// TestReplicasKeepTheName: between replicas the certificate still has to name the
// host that was dialed, in every class.
func TestReplicasKeepTheName(t *testing.T) {
	f := newNetFixture(t)
	for _, class := range []controlstore.Class{controlstore.ClassRaft, controlstore.ClassForward, controlstore.ClassStatus, controlstore.ClassContent} {
		addr, _ := fakePeers(t, class, f.pki.ReplicaAt(t, "cp-1", "cp-1.peers.svc"), f.pki.Replica(t, "cp-1"))
		if id, err := dialsAs(t, f.net, addr, class); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("class %s: a replica takes %q whose certificate names another host: %v", class, id, err)
		}
		if id, err := dialsAs(t, f.net, addr, class); err != nil || id != "cp-1" {
			t.Errorf("class %s: a replica does not take one whose certificate names its host: %q, %v", class, id, err)
		}
	}
}

// open returns how many connections the Net holds.
func (f *netFixture) open() int {
	f.net.mu.Lock()
	defer f.net.mu.Unlock()
	return len(f.net.links)
}

// TestAcceptsOnlyOnceStarted is the regression test of a status report
// reaching its handler while the replica was still opening, before raft
// existed: until Start, a connecting peer is never accepted, so no handler
// runs.
func TestAcceptsOnlyOnceStarted(t *testing.T) {
	f := newIdleFixture(t)
	tcp, err := (&net.Dialer{}).DialContext(peertest.Context(t), "tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcp.Close() })
	if n := f.open(); n != 0 {
		t.Fatalf("a Net that was not started accepted %d connections", n)
	}
	f.net.Start()
	peertest.WaitFor(t, "the started Net to accept", func() bool { return f.open() == 1 })
}

// TestRefusedPeerLosesConnections: once the committed state refuses a peer,
// every connection that it has open ends, whoever opened it, and so does one
// whose handshake the change overtook. A request that it forwarded still gets
// its answer, and other peers keep theirs.
func TestRefusedPeerLosesConnections(t *testing.T) {
	type opened struct {
		role  controlstore.Role
		id    controlstore.ServerID
		class controlstore.Class
		ends  bool
	}
	cases := []opened{
		{controlstore.RoleReplica, "old", controlstore.ClassRaft, true},
		{controlstore.RoleReplica, "old", controlstore.ClassStatus, true},
		{controlstore.RoleReplica, "old", controlstore.ClassContent, true},
		{controlstore.RoleReplica, "old", controlstore.ClassForward, false},
		{controlstore.RoleRelay, "gone", controlstore.ClassFeed, true},
		{controlstore.RoleRelay, "gone", controlstore.ClassStatus, true},
		{controlstore.RoleRelay, "gone", controlstore.ClassContent, true},
		{controlstore.RoleReplica, "r2", controlstore.ClassRaft, false},
		{controlstore.RoleRelay, "relay-eu", controlstore.ClassFeed, false},
	}
	f := newIdleFixture(t)
	f.net.Start()
	conns, served := make([]*tls.Conn, len(cases)), make([]*controlstore.PeerConn, len(cases))
	for i, tc := range cases {
		cert := f.pki.Cert(t, tc.role, tc.id)
		c, err := f.client(&cert, false, string(tc.class))
		if err != nil {
			t.Fatal(err)
		}
		conns[i], served[i] = c, f.served()
	}
	addr, ended := fakePeer(t, f.pki.Replica(t, "old"), controlstore.ClassForward)
	dialed, _, err := f.net.Dial(peertest.Context(t), addr, controlstore.ClassForward)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dialed.Close() })

	f.refuse("old")
	f.refuse("gone")
	f.ending("gone")
	f.peerClock.Advance(farewell)
	for i, tc := range cases {
		if tc.ends && !refused(conns[i], nil) {
			t.Errorf("the connection of class %s of %s %s goes on", tc.class, tc.role, tc.id)
		}
	}
	select {
	case <-ended:
	case <-peertest.Context(t).Done():
		t.Error("the connection that was dialed to a refused replica goes on")
	}
	// Those that stay still carry what the handler writes.
	for i, tc := range cases {
		if tc.ends {
			continue
		}
		if _, err := served[i].Write([]byte("x")); err != nil {
			t.Errorf("the connection of class %s of %s %s ended: %v", tc.class, tc.role, tc.id, err)
			continue
		}
		_ = conns[i].SetReadDeadline(time.Now().Add(peertest.WaitBound))
		if _, err := io.ReadFull(conns[i], make([]byte, 1)); err != nil {
			t.Errorf("the connection of class %s of %s %s ended: %v", tc.class, tc.role, tc.id, err)
		}
	}
}

// TestConnectionEndsWithCertificate: every connection ends with the certificate
// that its peer presented, whoever opened it, and not before.
func TestConnectionEndsWithCertificate(t *testing.T) {
	f := newIdleFixture(t)
	f.net.Start()
	type opened struct {
		role  controlstore.Role
		class controlstore.Class
		conn  *tls.Conn
		pc    *controlstore.PeerConn
	}
	var all []opened
	for _, role := range []controlstore.Role{controlstore.RoleReplica, controlstore.RoleRelay} {
		cert := f.pki.Cert(t, role, "peer")
		for _, class := range controlstore.Classes() {
			if !class.Admits(role) {
				continue
			}
			c, err := f.client(&cert, false, string(class))
			if err != nil {
				t.Fatal(err)
			}
			pc := f.served()
			if got, want := f.addresses["peer"], c.LocalAddr().String(); got != want {
				t.Errorf("the peer that connects from %s is authorized at %q", want, got)
			}
			all = append(all, opened{role: role, class: class, conn: c, pc: pc})
		}
	}
	addr, ended := fakePeer(t, f.pki.Replica(t, "r2"), controlstore.ClassRaft)
	dialed, _, err := f.net.Dial(peertest.Context(t), addr, controlstore.ClassRaft)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dialed.Close() })

	until := all[0].pc.Certificate.NotAfter
	f.clock.Set(until.Add(-time.Millisecond))
	for _, o := range all {
		if _, err := o.pc.Write([]byte("x")); err != nil {
			t.Errorf("the connection of class %s of a %s ended before the certificate: %v", o.class, o.role, err)
		}
		_ = o.conn.SetReadDeadline(time.Now().Add(peertest.WaitBound))
		if _, err := io.ReadFull(o.conn, make([]byte, 1)); err != nil {
			t.Errorf("the connection of class %s of a %s ended before the certificate: %v", o.class, o.role, err)
		}
	}
	f.clock.Set(until)
	for _, o := range all {
		if !refused(o.conn, nil) {
			t.Errorf("the connection of class %s of a %s outlasts the certificate", o.class, o.role)
		}
	}
	select {
	case <-ended:
	case <-peertest.Context(t).Done():
		t.Error("the connection to a replica that was dialed outlasts its certificate")
	}
	_ = dialed.Close()
	close(f.release)
	peertest.WaitFor(t, "the connections to be forgotten", func() bool { return f.open() == 0 })
	if n := f.clock.Pending(); n != 0 {
		t.Errorf("%d timers of closed connections are left", n)
	}
}

// TestCloseEndsDials: closing the Net ends a dial under way, whoever waits for
// it, and every later one fails.
func TestCloseEndsDials(t *testing.T) {
	pki := peertest.NewPKI(t)
	dialing := make(chan struct{})
	n := New(Config{
		TLS: pki.Source(pki.Relay(t, "relay-eu")), Clock: clocktest.New(testStart), PeerClock: clocktest.New(testStart), Logger: slog.New(slog.DiscardHandler),
		Authorize: func(controlstore.PeerIdentity, string) error { return nil },
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialing)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	n.Start()
	result := make(chan error, 1)
	go func() {
		_, _, err := n.Dial(context.Background(), "127.0.0.1:8092", controlstore.ClassFeed)
		result <- err
	}()
	<-dialing
	n.Close()
	select {
	case err := <-result:
		if err == nil {
			t.Error("the dial succeeded")
		}
	case <-peertest.Context(t).Done():
		t.Fatal("the dial goes on")
	}
	if n.Go(func() {}) {
		t.Error("a closed Net still runs something")
	}
}
