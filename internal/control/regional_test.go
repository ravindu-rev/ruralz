// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/regional"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/relaycert"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// newRegion returns the harness of a test whose replicas serve regional relays.
func newRegion(t *testing.T) *harness {
	t.Helper()
	h := newGroup(t)
	h.regional = true
	return h
}

// newRelay prepares a regional relay with an empty data directory and the
// configuration file settings.
func (h *harness) newRelay(settings string) *node {
	h.t.Helper()
	n := &node{
		h: h, relay: true, dir: filepath.Join(h.t.TempDir(), "data"), cfgFile: filepath.Join(h.t.TempDir(), "ruralz-control.yaml"),
		out: &syncBuffer{}, address: "127.0.0.1:" + strconv.Itoa(PortStream),
	}
	h.add(n, settings)
	return n
}

// relayToken mints a token at a replica with which a relay joins there for Clusters.
func (n *node) relayToken(t *testing.T, clusters ...string) string {
	t.Helper()
	return n.relayTokenFor(t, n, clusters...)
}

// relayTokenFor mints a token at the leader with which a relay joins at another
// replica.
func (n *node) relayTokenFor(t *testing.T, at *node, clusters ...string) string {
	t.Helper()
	tok, err := n.r.joiner.Mint(t.Context(), join.MintOptions{Peer: at.advertise(), Role: controlstore.RoleRelay, Clusters: clusters})
	if err != nil {
		t.Fatal(err)
	}
	return tok.String()
}

// redeem has the data directory of a relay join with a token.
func (n *node) redeem(t *testing.T, token string) {
	t.Helper()
	c, serving := n.h.joinClient(), milestone.Preview()
	c.Serving = &serving
	if _, err := c.JoinDir(t.Context(), replicadir.Dir{Root: n.dir}, token, "", n.advertise()); err != nil {
		t.Fatal(err)
	}
}

// relay starts a regional relay that joined at a replica for Clusters, and waits
// until it is ready.
func (h *harness) relay(t *testing.T, at *node, settings string, clusters ...string) *node {
	t.Helper()
	n := h.newRelay(settings)
	n.redeem(t, at.relayToken(t, clusters...))
	n.start()
	n.becomesReady(t)
	return n
}

// certified returns the Clusters that the 8091 certificate of a relay names.
func (n *node) certified() []string {
	leaf := n.r.creds.server.leaf()
	if leaf == nil {
		return nil
	}
	named, ok := relaycert.Of(leaf)
	if !ok || named.ServerID != n.r.id {
		return nil
	}
	return named.Clusters
}

// waits waits until the relay is not ready for one reason alone, which says all of
// want.
func (n *node) waits(t *testing.T, reason string, want ...string) {
	t.Helper()
	var last []adminapi.ReadyReason
	defer func() {
		if t.Failed() {
			t.Logf("the relay is not ready for %+v", last)
		}
	}()
	waitFor(t, "the relay to wait, "+reason+": "+strings.Join(want, ", "), func() bool {
		last = n.unready(t)
		return len(last) == 1 && last[0].Reason == reason && !slices.ContainsFunc(want, func(s string) bool { return !strings.Contains(last[0].Detail, s) })
	})
}

// covers reports whether the state of the relay is of a Cluster.
func (n *node) covers(cluster string) bool {
	has := false
	_ = n.r.store.View(func(v controlstore.View) { has = v.Covers(cluster) })
	return has
}

// names waits until the 8091 certificate of the relay names these Clusters.
func (n *node) names(t *testing.T, want ...string) {
	t.Helper()
	waitFor(t, "a certificate for "+strings.Join(want, " and "), func() bool {
		n.h.walk(time.Second)
		return slices.Equal(n.certified(), want)
	})
}

// TestNodesBehindARelay: a Node enrolls at a relay with a token that a replica
// minted, takes its Revision there and reports to the leader through it. Once an
// operator revokes the Node, the relay ends its stream as a replica does.
func TestNodesBehindARelay(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	auth := bearer(b.adminToken)
	home.defineShop(t)
	epoch := home.openEpoch(t)
	relay := h.relay(t, home, "", shop)
	if got := relay.certified(); !slices.Equal(got, []string{shop}) {
		t.Errorf("the 8091 certificate names the Clusters %q, want %q", got, shop)
	}
	g := h.enrolled(t, relay, b.c.mint(auth))
	s := g.open(relay)
	digest := home.deliver(t, epoch)
	waitFor(t, "the relay to have the Revision", func() bool { return relay.r.store.HasContent(digest) })
	// A stream looks every second whether the content came.
	h.clk.Advance(time.Second)
	g.accept(s, digest)
	b.c.waitNode(g.id, "the Ack to reach the leader", auth, func(a nodeAnswer) bool {
		return a.State == "connected" && a.Status.Delivery == "settled" && a.Status.Acked.Digest == digest.String() && a.Status.Replica == relay.r.id
	})
	if rep := b.c.call(http.MethodPost, "/api/v1/nodes/"+g.id+"/revoke", nil, auth); rep.status != http.StatusOK {
		t.Fatalf("revoke = %d %s", rep.status, rep.body)
	}
	if err := g.end(s); !coded(err, controlstream.CodeIdentity) {
		t.Errorf("the revoked Node's stream ended with %v", err)
	}
	if err := g.end(g.open(relay)); !coded(err, controlstream.CodeIdentity) {
		t.Errorf("the revoked Node's next stream ended with %v", err)
	}
}

// TestRelayAtAFollower: a relay that reaches one address alone, where a follower
// answers, has all there that it needs: the follower passes the join and the requests
// on to the leader, and feeds the relay.
func TestRelayAtAFollower(t *testing.T) {
	h := newRegion(t)
	leader := h.firstServe("")
	b := h.bootstrap(t, leader)
	auth := bearer(b.adminToken)
	leader.defineShop(t)
	epoch := leader.openEpoch(t)
	follower := h.joined(t, leader, "")
	if !leader.leads() {
		t.Fatal("the first replica does not lead any more")
	}
	relay := h.newRelay(`relay: {peers: ["` + follower.advertise() + `"]}` + "\n")
	relay.redeem(t, leader.relayTokenFor(t, follower, shop))
	relay.start()
	relay.becomesReady(t)
	if fed := relay.r.fed.Feed(); fed.Peer != follower.advertise() || string(fed.ServerID) != follower.r.id {
		t.Errorf("replica %s at %s feeds the relay, want %s at %s", fed.ServerID, fed.Peer, follower.r.id, follower.advertise())
	}
	g := h.enrolled(t, relay, b.c.mint(auth))
	s := g.open(relay)
	digest := leader.deliver(t, epoch)
	waitFor(t, "the relay to have the Revision", func() bool { return relay.r.store.HasContent(digest) })
	h.clk.Advance(time.Second)
	g.accept(s, digest)
	b.c.waitNode(g.id, "the Ack to reach the leader", auth, func(a nodeAnswer) bool {
		return a.Status.Acked.Digest == digest.String() && a.Status.Replica == relay.r.id
	})
}

// TestHomeWithoutRelays: a replica of a build that does not serve relays, as there is
// one after a step back to the release before, refuses each of their classes of 8092
// and says why. A relay that has its state stays ready meanwhile.
func TestHomeWithoutRelays(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	relay := h.relay(t, home, "", shop)
	home.stop()
	h.regional = false
	home.start()
	says := func(class controlstore.Class) {
		t.Helper()
		waitFor(t, "class "+string(class)+" to be refused", func() bool {
			return strings.Contains(home.out.String(), "class "+string(class)+" for a regional relay is Planned (M4: Multi-region)")
		})
	}
	says(controlstore.ClassFeed)
	h.walk(controlstore.ReportInterval)
	if got := relay.unready(t); len(got) != 0 {
		t.Errorf("without a feed the relay is not ready: %+v", got)
	}
	handlers := home.r.relayHandlers()
	for _, class := range regional.Classes() {
		ours, theirs := net.Pipe()
		go func() {
			defer func() { _ = ours.Close() }()
			handlers[class](t.Context(), &controlstore.PeerConn{Conn: ours, Class: class, Peer: controlstore.PeerIdentity{ServerID: controlstore.ServerID(relay.r.id), Role: controlstore.RoleRelay}})
		}()
		if got, err := io.ReadAll(theirs); len(got) != 0 || err != nil {
			t.Errorf("class %s answers %q, %v", class, got, err)
		}
		says(class)
	}
}

// TestPortsOfARelay: a relay listens on 8091 and 9902 and on nothing else, also in
// Kubernetes, where a replica has 8093.
func TestPortsOfARelay(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	var mu sync.Mutex
	var bound []int
	h.tweak = func(o *Options) {
		listen := o.Listen
		o.Listen = func(ctx context.Context, port int, loopback bool) (net.Listener, error) {
			mu.Lock()
			defer mu.Unlock()
			bound = append(bound, port)
			return listen(ctx, port, loopback)
		}
	}
	relay := h.relay(t, home, "", shop)
	mu.Lock()
	defer mu.Unlock()
	if slices.Sort(bound); !slices.Equal(bound, []int{PortStream, PortAdmin}) {
		t.Errorf("a relay binds the ports %v, want %d and %d", bound, PortStream, PortAdmin)
	}
	if r := relay.r; r.keys != nil || r.joiner != nil || r.hub != nil || r.rest != nil || r.webhook != nil {
		t.Error("a relay has a part of a replica")
	}
}

// TestRelayWaitsForItsState: a relay is not ready before it has the state of its
// Clusters and the certificate of 8091, and /readyz says what it waits for: what the
// replica that it asked said, and then the port. A relay.clusters[] with a Cluster that
// the relay's record lacks is such an answer, until the file is right.
func TestRelayWaitsForItsState(t *testing.T) {
	h := newRegion(t)
	give := h.withheld()
	home := h.firstServe("")
	h.tweak = nil
	home.defineShop(t)
	relay := h.newRelay("relay:\n  clusters: [" + shop + ", store-us]\n")
	relay.redeem(t, home.relayToken(t, shop))
	relay.launch()
	relay.waits(t, reasonLoading, "no replica gives the relay the state of its Clusters", "at "+home.advertise()+": ", "may not serve Cluster store-us: its record has Cluster "+shop)

	relay.writeConfig("relay:\n  clusters: [" + shop + "]\n")
	waitFor(t, "the state of the Cluster", func() bool {
		h.walk(time.Second)
		return relay.covers(shop)
	})
	relay.waits(t, adminapi.ReasonListenersUnbound, noCertificateFor("8091"))
	if err := relay.reaches(t, PortStream); err == nil {
		t.Error("8091 takes connections without a certificate")
	}
	give()
	relay.becomesReady(t)
	if err := relay.reaches(t, PortStream); err != nil {
		t.Errorf("8091 of a relay that is ready: %v", err)
	}
}

// TestRelayWithoutItsHomeRegion: a relay that loses the home Region stays ready and
// keeps the streams of its Nodes. One that starts without the home Region is not
// ready and says where it asked. It takes the connections of Nodes all the same, asks
// for no certificate, which it could not judge, and answers so that a Node keeps its
// identity and its token and asks again. The first state ends that, for a Node that
// kept its connection too.
func TestRelayWithoutItsHomeRegion(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	home.defineShop(t)
	home.openEpoch(t)
	relay := h.relay(t, home, "", shop)
	g := h.enrolled(t, relay, b.c.mint(bearer(b.adminToken)))
	token := b.c.mint(bearer(b.adminToken))
	roots := home.serverRoots(t)
	s := g.open(relay)
	_ = g.beat(s)

	home.stop()
	waitFor(t, "the relay to lose its feed", func() bool { return relay.r.fed.Feed().Peer == "" })
	h.walk(controlstore.ReportInterval)
	if got := relay.unready(t); len(got) != 0 {
		t.Errorf("without the home Region the relay is not ready: %+v", got)
	}
	_ = g.beat(s)

	relay.stop()
	relay.launch()
	relay.waits(t, reasonLoading, "no replica gives the relay the state of its Clusters", "at "+home.advertise()+": ")
	asked := false
	conn, err := (&tls.Dialer{Config: &tls.Config{
		RootCAs: roots, ServerName: relay.host(), MinVersion: tls.VersionTLS13, NextProtos: []string{"h2"}, Time: h.clk.Now,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			asked = true
			return g.cert, nil
		},
	}}).DialContext(t.Context(), "tcp", relay.at(PortStream))
	if err != nil {
		t.Fatalf("8091 of a relay without a state: %v", err)
	}
	_ = conn.Close()
	if asked {
		t.Error("a relay without a state asks for the certificate of a Node")
	}
	if err := g.end(g.open(relay)); !coded(err, controlstream.CodeNoLeader) || !strings.Contains(err.Error(), errNoState.Error()) {
		t.Errorf("a stream to a relay without a state ended with %v", err)
	}
	late := h.newGateway(t, g.pin)
	if _, err := late.enroll(relay, token); !coded(err, controlstream.CodeNoLeader) || !strings.Contains(err.Error(), errNoState.Error()) {
		t.Errorf("an enrollment at a relay without a state ended with %v", err)
	}
	kept := g.client(relay)
	if err := kept.Serves(t.Context()); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("a relay without a state answers a Node that asks whether it serves it with %v, want 503", err)
	}

	home.start()
	relay.becomesReady(t)
	if err := kept.Serves(t.Context()); err != nil {
		t.Errorf("the client that asked before the state is answered %v", err)
	}
	_ = g.beat(g.open(relay))
	waitFor(t, "the token to enroll the other Node", func() bool {
		// The leader limits the requests of one address by the clock.
		h.walk(time.Second)
		_, err := late.enroll(relay, token)
		if err != nil && !coded(err, controlstream.CodeNoLeader) {
			t.Fatalf("the enrollment with the token: %v", err)
		}
		return err == nil
	})
}

// TestClustersOfARelay: a changed relay.clusters[] applies without a restart: the
// relay has the state of these Clusters alone, and a new certificate that names them.
// A file that names a Cluster that the relay's record lacks is refused, and the settings
// before it stay.
func TestClustersOfARelay(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	home.defineLab(t)
	relay := h.relay(t, home, "", shop, lab)
	relay.names(t, lab, shop)
	relay.writeConfig("relay:\n  clusters: [" + shop + "]\n")
	relay.names(t, shop)
	if !relay.covers(shop) || relay.covers(lab) {
		t.Errorf("the relay covers %s: %v, %s: %v, want the first alone", shop, relay.covers(shop), lab, relay.covers(lab))
	}

	relay.writeConfig("relay:\n  clusters: [" + shop + ", store-us]\n")
	waitFor(t, "the file to be refused", func() bool {
		h.walk(time.Second)
		return strings.Contains(relay.out.String(), "may not serve Cluster store-us")
	})
	h.walk(controlstore.ReportInterval)
	pause()
	if got := relay.certified(); !slices.Equal(got, []string{shop}) || !relay.covers(shop) || len(relay.unready(t)) != 0 {
		t.Errorf("after a refused file the relay names %q, covers %s: %v, and gives the reasons %+v", got, shop, relay.covers(shop), relay.unready(t))
	}

	relay.writeConfig("")
	relay.names(t, lab, shop)
	if !relay.covers(lab) {
		t.Errorf("the relay does not cover %s again", lab)
	}
}

// TestCertificateOfChangedClusters: once the relay has the state of the Clusters that
// its changed settings name, it asks for the certificate that names them, and gets it
// without a second try, for which it would wait.
func TestCertificateOfChangedClusters(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	home.defineLab(t)
	relay := h.relay(t, home, "relay:\n  clusters: ["+shop+"]\n", shop, lab)
	relay.names(t, shop)
	for _, clusters := range [][]string{{lab, shop}, {shop}} {
		relay.writeConfig("relay:\n  clusters: [" + strings.Join(clusters, ", ") + "]\n")
		waitFor(t, "the file to apply", func() bool {
			h.walk(DefaultReloadInterval)
			return slices.Equal(relay.r.cfg.Load().Relay.Clusters, clusters)
		})
		// The clock stands still from here on.
		waitFor(t, "a certificate for "+strings.Join(clusters, " and "), func() bool { return slices.Equal(relay.certified(), clusters) })
	}
}

// allow has an admin change which Clusters a relay may serve.
func (b *bootstrapped) allow(relay *node, clusters ...string) {
	b.c.t.Helper()
	rep := b.c.call(http.MethodPost, "/api/v1/replicas/"+relay.r.id+"/allow", map[string][]string{"clusters": clusters}, bearer(b.adminToken))
	if rep.status != http.StatusOK {
		b.c.t.Fatalf("allow %v = %d %s", clusters, rep.status, rep.body)
	}
}

// TestRecordOfARelayChanges: an admin changes which Clusters a relay may serve, and the
// relay serves these and no other, without a join or a restart. A Node of a Cluster that
// it gained enrolls and stays there. One of a Cluster that it lost loses its stream in
// the way that leaves it its identity, with which a replica takes it. The relay has
// nothing more of that Cluster, and its next 8091 certificate does not name it.
func TestRecordOfARelayChanges(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	auth := bearer(b.adminToken)
	home.defineShop(t)
	home.defineLab(t)
	home.openEpoch(t)
	relay := h.relay(t, home, "", shop)
	first := h.enrolled(t, relay, b.c.mint(auth))
	s := first.open(relay)
	_ = first.beat(s)

	b.allow(relay, shop, lab)
	relay.names(t, lab, shop)
	second := h.enrolled(t, relay, b.c.mintFor(auth, lab))
	kept := second.open(relay)
	_ = second.beat(kept)
	_ = first.beat(s)

	b.allow(relay, lab)
	if err := first.end(s); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("the stream of a Node of the Cluster that the relay lost ended with %v, want %s", err, controlstream.CodeNoLeader)
	}
	relay.names(t, lab)
	if !relay.covers(lab) || relay.covers(shop) {
		t.Errorf("the relay covers %s: %v, %s: %v, want the first alone", lab, relay.covers(lab), shop, relay.covers(shop))
	}
	_ = second.beat(kept)
	_ = first.beat(first.open(home))
	for _, target := range []string{"from Cluster " + shop + " to Clusters " + lab + ", " + shop, "from Clusters " + lab + ", " + shop + " to Cluster " + lab} {
		if target = "relay " + relay.r.id + " " + target; !home.hasAuditTarget(audit.ActionReplicaChanged, target) {
			t.Errorf("no %s names %q", audit.ActionReplicaChanged, target)
		}
	}
	if got := relay.unready(t); len(got) != 0 {
		t.Errorf("the relay is not ready: %+v", got)
	}
}

// TestRecordAndFileOfARelay: where the record of a relay and its relay.clusters[] differ,
// the relay serves what both have. A file that the relay refused for a Cluster that its
// record lacked applies once the record has it. A relay whose record loses a Cluster
// that the file names goes on with the others and says what waits at the next start,
// which begins nothing before the file is right. One that is left without a Cluster is
// not ready, asks for no certificate, and serves again once it has one.
func TestRecordAndFileOfARelay(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	home.defineShop(t)
	home.defineLab(t)
	relay := h.relay(t, home, "relay:\n  clusters: ["+shop+"]\n", shop)
	logs := func(what string, words ...string) {
		t.Helper()
		waitFor(t, what, func() bool {
			h.walk(time.Second)
			for line := range strings.Lines(relay.out.String()) {
				if !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(line, w) }) {
					return true
				}
			}
			return false
		})
	}
	const both = "relay:\n  clusters: [" + lab + ", " + shop + "]\n"
	relay.writeConfig(both)
	logs("the file to be refused", "process configuration refused", "may not serve Cluster "+lab+": its record has Cluster "+shop)
	b.allow(relay, shop, lab)
	relay.names(t, lab, shop)

	b.allow(relay, shop)
	relay.names(t, shop)
	logs("the warning", "the relay goes on without a Cluster that its process configuration names", "may not serve Cluster "+lab)
	if got := relay.unready(t); len(got) != 0 || !relay.covers(shop) || relay.covers(lab) {
		t.Errorf("the relay covers %s: %v, %s: %v, and is not ready for %+v", shop, relay.covers(shop), lab, relay.covers(lab), got)
	}
	relay.stop()
	relay.launch()
	relay.waits(t, reasonLoading, "at "+home.advertise()+": ", "may not serve Cluster "+lab+": its record has Cluster "+shop)
	relay.writeConfig("relay:\n  clusters: [" + shop + "]\n")
	relay.becomesReady(t)

	b.allow(relay, lab)
	relay.waits(t, reasonLoading, "the relay may not serve Cluster "+shop+": its record has Cluster "+lab)
	h.walk(renewRetry)
	pause()
	if got := relay.certified(); !slices.Equal(got, []string{shop}) || relay.covers(shop) || relay.covers(lab) {
		t.Errorf("a relay without a Cluster names %q and covers %s: %v, %s: %v", got, shop, relay.covers(shop), lab, relay.covers(lab))
	}
	if strings.Contains(relay.out.String(), "certificate renewal failed") {
		t.Error("the relay asked for a certificate that names no Cluster")
	}
	b.allow(relay, shop, lab)
	relay.becomesReady(t)
	relay.names(t, shop)
}

// TestNodeOfAnotherCluster: a Node takes no connection to a relay whose certificate
// does not name the Node's Cluster. To a Node that does not look there, as one of a
// release before regional relays, the relay says so itself, in a way that leaves the
// Node its identity. Once the relay serves the Cluster, the Node stays there.
func TestNodeOfAnotherCluster(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	home.defineShop(t)
	home.defineLab(t)
	home.openEpoch(t)
	relay := h.relay(t, home, "relay:\n  clusters: ["+lab+"]\n", shop, lab)
	relay.names(t, lab)
	g := h.enrolled(t, home, b.c.mint(bearer(b.adminToken)))

	other := h.newGateway(t, g.pin)
	other.wants = shop // the Cluster that its token names
	if _, err := other.enroll(relay, b.c.mint(bearer(b.adminToken))); !errors.Is(err, relaycert.ErrCluster) {
		t.Errorf("Enroll at a relay of %s: %v, want %v", lab, err, relaycert.ErrCluster)
	}
	if _, err := g.client(relay).Open(t.Context(), &controlv1.Hello{}); !errors.Is(err, relaycert.ErrCluster) {
		t.Errorf("a stream to a relay of %s: %v, want %v", lab, err, relaycert.ErrCluster)
	}
	if err := g.client(relay).Serves(t.Context()); !errors.Is(err, relaycert.ErrCluster) {
		t.Errorf("the question to a relay of %s: %v, want %v", lab, err, relaycert.ErrCluster)
	}

	g.wants, other.wants = lab, lab
	if _, err := other.enroll(relay, b.c.mint(bearer(b.adminToken))); !coded(err, controlstream.CodeNoLeader) || !strings.Contains(err.Error(), shop) {
		t.Errorf("Enroll of a Node that does not look: %v, want %s and the Cluster", err, controlstream.CodeNoLeader)
	}
	if err := g.end(g.open(relay)); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("a stream of a Node that does not look: %v, want %s", err, controlstream.CodeNoLeader)
	}
	if err := g.client(relay).Serves(t.Context()); err == nil || !strings.Contains(err.Error(), strconv.Itoa(http.StatusServiceUnavailable)) {
		t.Errorf("the question of a Node that does not look: %v, want %d", err, http.StatusServiceUnavailable)
	}

	relay.writeConfig("")
	relay.names(t, lab, shop)
	g.wants = ""
	s := g.open(relay)
	g.beat(s)
	if err := g.client(relay).Serves(t.Context()); err != nil {
		t.Errorf("the relay serves %s and answers the Node's question with %v", shop, err)
	}
}

// TestRelayRenewsItsCertificates: a relay has both of its certificates renewed at two
// thirds of their validity and not before, and starts with them again.
func TestRelayRenewsItsCertificates(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	relay := h.relay(t, home, "", shop)
	creds := map[string]*credential{"8092": relay.r.creds.peer, "8091": relay.r.creds.server}
	before := map[string]*x509.Certificate{}
	for port, c := range creds {
		before[port] = c.leaf()
	}
	h.clk.Advance(pki.LeafLifetime*2/3 - time.Hour)
	for range 5 {
		h.walk(time.Second)
		pause()
	}
	for port, c := range creds {
		if serial(c).Cmp(before[port].SerialNumber) != 0 {
			t.Errorf("the certificate for %s was renewed before two thirds of its validity", port)
		}
	}
	h.clk.Advance(2 * time.Hour)
	waitFor(t, "both certificates to be renewed", func() bool {
		h.walk(controlstore.ReportInterval)
		for port, c := range creds {
			if serial(c).Cmp(before[port].SerialNumber) == 0 {
				return false
			}
		}
		return true
	})
	for port, c := range creds {
		if leaf := c.leaf(); !leaf.NotAfter.After(before[port].NotAfter) {
			t.Errorf("the renewed certificate for %s ends at %s, as the one before", port, leaf.NotAfter)
		}
	}
	if got := relay.certified(); !slices.Equal(got, []string{shop}) {
		t.Errorf("the renewed certificate names %q", got)
	}
	relay.stop()
	relay.start()
	relay.becomesReady(t)
}

// TestRelayRefusesToStart: a data directory that a relay joined with is a relay's
// alone. The process does not start in a build without relays, on a join that is not
// complete, on one that holds anything of a replica, under another address, or with a
// setting of a replica, and says which it is.
func TestRelayRefusesToStart(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	file := func(n *node, body string, path ...string) {
		t.Helper()
		name := filepath.Join(append([]string{n.dir}, path...)...)
		if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	without := func(path ...string) func(*node, *Options) {
		return func(n *node, _ *Options) {
			if err := os.Remove(filepath.Join(append([]string{n.dir}, path...)...)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		mod  func(n *node, o *Options)
		want string
	}{
		"a build without relays":      {func(_ *node, o *Options) { o.Serving = nil }, "belongs to a regional relay, which is Planned (M4: Multi-region)"},
		"another role":                {func(n *node, _ *Options) { file(n, "witness\n", replicadir.RoleFile) }, `holds "witness"`},
		"no peer certificate":         {without(string(replicadir.Peer), replicadir.ChainFile), "a join of a regional relay that is not complete"},
		"no server ID":                {without(replicadir.ServerIDFile), "a join of a regional relay that is not complete"},
		"no peer that it joined at":   {without(replicadir.JoinPeerFile), "a join of a regional relay that is not complete"},
		"a Control Store over Raft":   {func(n *node, _ *Options) { file(n, "", "raft", "raft.db") }, "holds the Control Store of a replica"},
		"a Control Store in Postgres": {func(n *node, _ *Options) { file(n, "{}", "postgres", "applied.json") }, "holds the Control Store of a replica"},
		"another address":             {func(n *node, _ *Options) { n.env[EnvAdvertise] = "relay.test:8091" }, "a relay at another address joins anew"},
		"another relay's certificate": {func(n *node, _ *Options) { file(n, relayID(7)+"\n", replicadir.ServerIDFile) }, "the peer certificate in"},
		"a key-encryption key":        {func(n *node, _ *Options) { n.writeConfig("keyEncryptionKeyFile: " + h.kek + "\n") }, "keyEncryptionKeyFile"},
		"a setting of a replica":      {func(n *node, _ *Options) { n.writeConfig("controlStore:\n  finalizeAfter: 48h\n") }, "controlStore"},
	} {
		relay := h.newRelay("")
		relay.redeem(t, home.relayToken(t, shop))
		o := relay.options()
		tc.mod(relay, &o)
		r, err := start(context.Background(), o, io.Discard)
		if err == nil {
			r.stop(t.Context(), nil, ExitOK)
		}
		if exitOf(err) != ExitRefused || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: start = %v, want a refusal that says %q", name, err, tc.want)
		}
	}
	replica := h.newNode("relay:\n  clusters: [" + shop + "]\n")
	replica.env[EnvAdvertise] = replica.advertise()
	if _, err := start(context.Background(), replica.options(), io.Discard); exitOf(err) != ExitRefused || !strings.Contains(err.Error(), "relay") {
		t.Errorf("a replica with a setting of a relay: start = %v, want a refusal", err)
	}
	if replica.peerLn != nil {
		_ = replica.peerLn.Close()
	}
}

// TestRetirementOfARelay: a relay whose Node presents the retirement record of the
// deployment closes 8091 at once and has the leader commit it, and every other relay
// learns of it from its feed. Both stay closed after a restart.
func TestRetirementOfARelay(t *testing.T) {
	h := newRegion(t)
	home, b, _, record := h.retirable(t)
	told, other := h.relay(t, home, "", shop), h.relay(t, home, "", shop)
	auth := bearer(b.adminToken)
	teller, listener := h.enrolled(t, told, b.c.mint(auth)), h.enrolled(t, other, b.c.mint(auth))
	s := listener.open(other)
	_ = listener.beat(s)
	told.expectServing(t, "the relay that is told")
	other.expectServing(t, "the other relay")

	if err := teller.present(told, record); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("a Hello with the retirement record ended with %v", err)
	}
	if err := listener.end(s); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("the stream of the other relay ended with %v", err)
	}
	for what, n := range map[string]*node{"the relay that was told": told, "the other relay": other} {
		n.expectRetired(t, what)
		n.stop()
		n.start()
		n.expectRetired(t, what+", after a restart")
	}
	waitFor(t, "the audit entry", func() bool { return len(home.retirementAudits()) > 0 })
	if got := home.retirementAudits(); len(got) != 1 || got[0].Actor != (audit.Actor{Kind: audit.ActorNode, Name: teller.id}) || !strings.HasSuffix(got[0].Source, "through regional relay "+told.r.id) {
		t.Errorf("the retirement is audited as %+v", got)
	}
}

// TestStopOfARelay: a relay that stops fails /readyz, sends its Nodes to another
// address, and ends with exit code 0. It has nothing to hand over.
func TestStopOfARelay(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	home.defineShop(t)
	home.openEpoch(t)
	relay, other := h.relay(t, home, "", shop), h.relay(t, home, "", shop)
	g := h.enrolled(t, relay, b.c.mint(bearer(b.adminToken)))
	s := g.open(relay)
	_ = g.beat(s)
	relay.sigs <- syscall.SIGTERM
	g.drained(s)
	if code := relay.exits(); code != ExitOK {
		t.Errorf("the relay ended with %d, want %d", code, ExitOK)
	}
	h.clk.Advance(time.Second)
	_ = g.beat(g.open(other))
}

// stalled is a connection that brings a number of bytes and then nothing more until it
// is closed.
type stalled struct {
	net.Conn
	left    int
	stalls  func()
	blocked chan struct{}
	closing sync.Once
}

func (c *stalled) Read(b []byte) (int, error) {
	if c.left <= 0 {
		c.stalls()
		<-c.blocked
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(b[:min(len(b), c.left)])
	c.left -= n
	return n, err
}

func (c *stalled) Close() error {
	c.closing.Do(func() { close(c.blocked) })
	return c.Conn.Close()
}

// TestRelayStopsWhileItsStateArrives: SIGTERM ends a relay with exit code 0 while the
// first whole state is under way, and the next start takes the state.
func TestRelayStopsWhileItsStateArrives(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	relay := h.newRelay("")
	relay.redeem(t, home.relayToken(t, shop))
	under := make(chan struct{})
	h.tweak = func(o *Options) {
		o.Relay = func(sc *regional.StoreConfig) {
			arrives := sync.OnceFunc(func() { close(under) })
			sc.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				c, err := (&net.Dialer{}).DialContext(ctx, network, address)
				if err != nil {
					return nil, err
				}
				// The handshake takes less than that, and the state more.
				return &stalled{Conn: c, left: 5 << 10, stalls: arrives, blocked: make(chan struct{})}, nil
			}
		}
	}
	relay.launch()
	select {
	case <-under:
	case <-time.After(waitBound):
		t.Fatal("no state arrives")
	}
	relay.waits(t, reasonLoading)
	relay.sigs <- syscall.SIGTERM
	if code := relay.exits(); code != ExitOK {
		t.Errorf("the relay ended with %d, want %d", code, ExitOK)
	}
	h.tweak = nil
	relay.start()
	relay.becomesReady(t)
}

// TestMetricsOfRelays: a relay has the metric families of its own work alone, and
// counts by the reason how often it took the whole state. Each replica says how many
// relays it feeds, and the leader how many of those on record do not report. One that
// was taken off the record is missed no more.
func TestMetricsOfRelays(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	home.defineShop(t)
	home.defineLab(t)
	home.openEpoch(t)
	relay := h.relay(t, home, "", shop, lab)
	h.enrolled(t, home, b.c.mint(bearer(b.adminToken)))

	set := relay.metrics(t)
	var got []string
	for _, f := range catalog.ControlFamilies() {
		if fam := set.Families[strings.TrimSuffix(f.Name, "_total")]; fam != nil && len(fam.Samples) > 0 || set.Has(f.Name, nil) {
			got = append(got, f.Name)
		}
	}
	want := []string{
		catalog.ControlLeaderContactAgeSeconds, catalog.ControlConfigReloadsTotal, catalog.ControlConfigInfo, catalog.ControlRetiredInfo,
		catalog.ControlConnections, catalog.ControlConnectionsRefusedTotal, catalog.ControlRelayRequestsTotal, catalog.ControlRelayFetchesTotal,
		catalog.ControlRelayCacheBytes, catalog.ControlConnectedNodes, catalog.ControlStreamReconnectsTotal,
		catalog.ControlHeartbeatAggregatesDroppedTotal, catalog.ControlFeedStatesTotal,
	}
	if !slices.Equal(got, want) {
		t.Errorf("the families of a relay are\n%q, want\n%q", got, want)
	}
	states := func(reason feed.WholeReason) float64 {
		return relay.metrics(t).Sum(catalog.ControlFeedStatesTotal, promtext.L("reason", string(reason)))
	}
	for _, reason := range feed.WholeReasons() {
		if n, want := states(reason), map[feed.WholeReason]float64{feed.WholeStart: 1}[reason]; n != want || !set.Has(catalog.ControlFeedStatesTotal, promtext.L("reason", string(reason))) {
			t.Errorf("the relay counts %v whole states for the reason %s, want %v", n, reason, want)
		}
	}
	relay.writeConfig("relay:\n  clusters: [" + shop + "]\n")
	relay.names(t, shop)
	h.walk(raft5s())
	if n := states(feed.WholeSight); n != 1 {
		t.Errorf("after a change of its Clusters the relay counts %v whole states for what it may see, want 1", n)
	}

	// gauges waits until the leader says how many relays it feeds and misses.
	gauges := func(what string, fed, silent float64) {
		t.Helper()
		waitFor(t, what, func() bool {
			h.walk(raft5s())
			set := home.metrics(t)
			f, err1 := set.Value(catalog.ControlFeedRelays, nil)
			s, err2 := set.Value(catalog.ControlFeedSilentRelays, nil)
			return err1 == nil && err2 == nil && f == fed && s == silent
		})
	}
	gauges("a relay that is fed and reports", 1, 0)
	id := relay.r.id
	relay.stop()
	h.walk(controlstore.ReportFresh)
	gauges("a relay that does not report", 0, 1)
	if err := home.removeRelay(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	gauges("no relay", 0, 0)
}

// TestHaltOfARelay: a relay that must not go on ends with exit code 1, so that
// whatever started it starts it again, and with exit code 2 before it has a state.
func TestHaltOfARelay(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	home.defineShop(t)
	var halt func(*controlstore.HaltError)
	h.tweak = func(o *Options) {
		o.Relay = func(sc *regional.StoreConfig) { halt = sc.OnHalt }
	}
	relay := h.relay(t, home, "", shop)
	halt(&controlstore.HaltError{Reason: controlstore.HaltHistory, Err: errors.New("the deployment lost a part of the history")})
	if code := relay.exits(); code != ExitFailure {
		t.Errorf("a relay that halts ended with %d, want %d", code, ExitFailure)
	}
	home.stop()
	relay.launch()
	halt(&controlstore.HaltError{Reason: controlstore.HaltVersion, Err: errors.New("the Control Store version is newer")})
	if code := relay.exits(); code != ExitRefused {
		t.Errorf("a relay that halts before it has a state ended with %d, want %d", code, ExitRefused)
	}
}

// TestRelayFault has a relay that holds the stream of a Node panic. A call of 8091
// ends alone, and a try of the relay feed is a failed one, after which the relay asks
// again. What panics anywhere else stops the relay in the order of any stop, with the
// exit code of a failure: the Node goes on at its second address, and the log tells
// of the panic once and without its value.
func TestRelayFault(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	home.defineShop(t)
	home.openEpoch(t)
	other := h.relay(t, home, "", shop)
	var breaks atomic.Pointer[func()]
	used := func() {
		if use := breaks.Load(); use != nil {
			(*use)()
		}
	}
	// trap has the next use of a fake below this function panic.
	trap := func(place string) {
		use := goroutinetest.PanicIn(place)
		breaks.Store(&use)
	}
	h.tweak = func(o *Options) {
		o.Stream = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/faulted" {
					goroutinetest.Panic()
				}
				next.ServeHTTP(w, r)
			})
		}
		o.Relay = func(sc *regional.StoreConfig) {
			digest := sc.ConfigDigest
			sc.ConfigDigest = func() string { used(); return digest() }
			sc.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				used()
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}
		}
	}
	relay := h.relay(t, home, "", shop)
	g := h.enrolled(t, relay, b.c.mint(bearer(b.adminToken)))
	s := g.open(relay)
	_ = g.beat(s)
	// told waits until the log of the relay tells of a panic, and checks that it
	// does so once, at error, with the stack of the goroutine and what else of want.
	told := func(message string, want ...string) {
		t.Helper()
		var records []string
		waitFor(t, "a record that says "+message, func() bool {
			records = nil
			for line := range strings.Lines(relay.out.String()) {
				if strings.Contains(line, message) {
					records = append(records, line)
				}
			}
			return len(records) > 0
		})
		if len(records) != 1 {
			t.Errorf("%d records say %q, want 1", len(records), message)
		}
		for _, w := range append(want, `"level":"ERROR"`, `"panic_type":"string"`, goroutinetest.Place) {
			if !strings.Contains(records[0], w) {
				t.Errorf("the record is\n%s\nwithout %s", records[0], w)
			}
		}
	}
	// serves checks that the relay goes on and has its Node's stream.
	serves := func(after string) {
		t.Helper()
		if relay.r.faulted() || relay.r.draining.Load() {
			t.Fatalf("%s stops the relay", after)
		}
		_ = g.beat(s)
	}

	c := relay.caller(t, PortStream, "h2")
	if status, err := c.get("/faulted"); err == nil {
		t.Errorf("a call whose handler panicked is answered %d", status)
	}
	told("request handling panic recovered", `"component":"`+componentStream+`"`)
	serves("the panic of a call")

	trap("(*Follower).follow(")
	relay.r.fed.Restart()
	told("relay feed panic recovered", home.advertise())
	waitFor(t, "the feed to come again", func() bool { return relay.r.fed.Feed().Peer != "" })
	serves("the panic of a try of the feed")

	trap("(*Store).reportOnce(")
	h.clk.Advance(controlstore.ReportInterval)
	g.drained(s)
	if code := relay.exits(); code != ExitFailure {
		t.Errorf("the relay ended with %d, want %d", code, ExitFailure)
	}
	told(partPanicked, `"part":"Control Store"`, "(*Store).reportOnce")
	goroutinetest.NoValue(t, "the log of the relay", relay.out.String())
	h.clk.Advance(time.Second)
	_ = g.beat(g.open(other))
}

// TestRemovedRelay: once an operator removes a relay, the membership does not show it
// and the replicas tell it so. It sends its Nodes to another address and ends with exit
// code 1, and every later start of it ends with exit code 2. One that was removed
// before it ever had a state does not become ready, and says why.
func TestRemovedRelay(t *testing.T) {
	h := newRegion(t)
	home := h.firstServe("")
	b := h.bootstrap(t, home)
	home.defineShop(t)
	home.openEpoch(t)
	relay, other := h.relay(t, home, "", shop), h.relay(t, home, "", shop)
	late := h.newRelay("")
	late.redeem(t, home.relayToken(t, shop))
	lateID, _, err := replicadir.Dir{Root: late.dir}.ServerID()
	if err != nil {
		t.Fatal(err)
	}
	g := h.enrolled(t, relay, b.c.mint(bearer(b.adminToken)))
	s := g.open(relay)
	_ = g.beat(s)
	list := func() string {
		t.Helper()
		rep := b.c.call(http.MethodGet, "/api/v1/replicas", nil, bearer(b.adminToken))
		if rep.status != http.StatusOK {
			t.Fatalf("replicas.list = %d %s", rep.status, rep.body)
		}
		return string(rep.body)
	}
	remove := func(id string) {
		t.Helper()
		if got := list(); !strings.Contains(got, id) {
			t.Errorf("the membership does not show relay %s: %s", id, got)
		}
		h.nextStep()
		auth := with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI))
		if rep := b.c.call(http.MethodDelete, "/api/v1/replicas/"+id, nil, auth); rep.status != http.StatusNoContent {
			t.Fatalf("replicas.delete = %d %s", rep.status, rep.body)
		}
		if got := list(); strings.Contains(got, id) {
			t.Errorf("the membership shows the removed relay %s: %s", id, got)
		}
		if !home.hasAuditTarget(audit.ActionReplicaRemoved, "relay "+id) {
			t.Errorf("the removal of relay %s is not audited", id)
		}
	}

	id := relay.r.id
	remove(id)
	g.drained(s)
	if code := relay.exits(); code != ExitFailure {
		t.Errorf("the removed relay ended with %d, want %d", code, ExitFailure)
	}
	h.clk.Advance(time.Second)
	_ = g.beat(g.open(other))
	relay.launch()
	if code := relay.exits(); code != ExitRefused {
		t.Errorf("the next start of the removed relay ended with %d, want %d", code, ExitRefused)
	}
	if out := relay.out.String(); !strings.Contains(out, "no relay "+id+" is on record") {
		t.Errorf("the removed relay does not say why it ends: %s", out)
	}
	remove(lateID)
	late.launch()
	late.waits(t, reasonLoading, "at "+home.advertise()+": ", "no relay "+lateID+" is on record")
}

// drained expects the end of a stream at a relay that stops: a Reconnect to drain.
func (g *gateway) drained(s controlstream.ClientStream) {
	g.t.Helper()
	for {
		m, err := s.Receive()
		if err != nil {
			g.t.Fatalf("the stream ended without a Reconnect: %v", err)
		}
		if r := m.GetReconnect(); r != nil {
			if r.GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_DRAIN {
				g.t.Errorf("the stopping relay sent %v, want a Reconnect to drain", r)
			}
			break
		}
	}
	if err := g.end(s); !errors.Is(err, io.EOF) {
		g.t.Errorf("the drained stream ended with %v", err)
	}
}
