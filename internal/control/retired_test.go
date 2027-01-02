// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// retirementOf returns the retirement record of n's deployment, or of the
// one at another storeEpoch, signed by root.
func (h *harness) retirementOf(t *testing.T, n *node, root *offlineRoot, epoch signed.Time) signed.Envelope {
	t.Helper()
	ca, err := n.r.ca.CA(pki.KindServer)
	if err != nil {
		t.Fatal(err)
	}
	env, err := signed.ParseEnvelope(h.sign(t, root, map[string]any{"retiredStoreEpoch": epoch, "serverCaFingerprint": pki.Fingerprint(ca)}))
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// serves reports which of 8090, which a relay has not, and 8091 take connections.
func (n *node) serves(t *testing.T) (api, stream bool) {
	t.Helper()
	takes := func(ln net.Listener) bool {
		if ln == nil {
			return false
		}
		c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ln.Addr().String())
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	return takes(n.r.lns[PortAPI]), takes(n.r.lns[PortStream])
}

// retiredInfo returns the value of ruralz_control_retired_info in a new
// collection.
func (n *node) retiredInfo(t *testing.T) string {
	t.Helper()
	n.h.clk.Advance(raft5s())
	_, metrics := n.admin(t, "/metrics", true)
	_, rest, ok := strings.Cut(metrics, "\nruralz_control_retired_info ")
	if !ok {
		return "absent"
	}
	value, _, _ := strings.Cut(rest, "\n")
	return value
}

// retirePace is how long closes waits before it moves the clock on by
// a status report interval. Until it gives up, after waitBound, the clock so
// moves less than the three heartbeats a stream may be silent for, and a
// replica has seconds to end its streams within retireBound of that clock.
const retirePace = 4 * time.Second

// closes waits until the replica serves neither 8090 nor 8091. The clock
// moves now and then, as a replica gives a leader that was not there the
// record again only after a while.
func (n *node) closes(t *testing.T, when string) {
	t.Helper()
	move := time.Now().Add(retirePace)
	waitFor(t, when+": 8090 and 8091 to close", func() bool {
		if api, stream := n.serves(t); !api && !stream {
			return true
		}
		if time.Now().After(move) {
			n.h.clk.Advance(raft5s())
			move = time.Now().Add(retirePace)
		}
		return false
	})
}

// expectRetired waits until the replica serves neither 8090 nor 8091, and
// checks that 9902 says why. The metrics move the clock by more than a
// stream has to end, so a case looks at the streams of every replica first.
func (n *node) expectRetired(t *testing.T, when string) {
	t.Helper()
	n.closes(t, when)
	if code, body := n.admin(t, "/readyz", false); code != http.StatusServiceUnavailable || !strings.Contains(body, `"reason":"listeners_unbound"`) || !strings.Contains(body, detailRetired) {
		t.Errorf("%s: /readyz = %d %s, want 503 and why", when, code, body)
	}
	if code, _ := n.admin(t, "/healthz", false); code != http.StatusOK {
		t.Errorf("%s: /healthz = %d", when, code)
	}
	if got := n.retiredInfo(t); got != "1" {
		t.Errorf("%s: ruralz_control_retired_info = %s, want 1", when, got)
	}
}

// expectServing checks that the replica serves 8090 and 8091, and a relay 8091.
func (n *node) expectServing(t *testing.T, when string) {
	t.Helper()
	if api, stream := n.serves(t); api == n.relay || !stream {
		t.Errorf("%s: serves 8090 %v, 8091 %v, want all that it has", when, api, stream)
	}
	if code, body := n.admin(t, "/readyz", false); code != http.StatusOK {
		t.Errorf("%s: /readyz = %d %s", when, code, body)
	}
	if got := n.retiredInfo(t); got != "0" {
		t.Errorf("%s: ruralz_control_retired_info = %s, want 0", when, got)
	}
}

// retirable starts the first replica of a deployment that its trust root's
// anchor set opened, with the Cluster shop, and returns the retirement
// record that names it.
func (h *harness) retirable(t *testing.T) (*node, *bootstrapped, *offlineRoot, signed.Envelope) {
	t.Helper()
	root := newOfflineRoot(t)
	n := h.firstServe(root.config())
	b := h.bootstrap(t, n)
	trust := h.acceptNextSet(t, b.c, h.operator(t, b, "custodian", access.RoleSecurityAdmin), root)
	n.defineShop(t)
	return n, b, root, h.retirementOf(t, n, root, *trust.StoreEpoch)
}

// present has the Node name a retirement record in its Hello to a replica,
// and returns what ends the stream.
func (g *gateway) present(n *node, record signed.Envelope) error {
	g.t.Helper()
	g.retired = []signed.Envelope{record}
	return g.end(g.open(n))
}

// retirementAudits returns the audit entries of retirement records.
func (n *node) retirementAudits() []audit.Entry {
	var out []audit.Entry
	for _, e := range n.audits() {
		if e.Action == audit.ActionTrustPolicyChanged && strings.Contains(e.Target, "retirement record") {
			out = append(out, e)
		}
	}
	return out
}

// TestRetirement: once a Node presents its deployment's retirement record
// to any replica, that one closes 8090 and 8091 and ends its streams, the
// leader commits the record, audited once with the Node, and every other
// replica closes too. All stay closed after a restart, while 8092 and 9902
// stay up.
func TestRetirement(t *testing.T) {
	h := newGroup(t)
	leader, b, root, record := h.retirable(t)
	follower := h.joined(t, leader, root.config())
	auth := bearer(b.adminToken)
	teller, atFollower, atLeader := h.enrolled(t, follower, b.c.mint(auth)), h.enrolled(t, leader, b.c.mint(auth)), h.enrolled(t, leader, b.c.mint(auth))
	leader.expectServing(t, "the leader before the record")
	follower.expectServing(t, "the follower before the record")
	streams := map[*gateway]controlstream.ClientStream{atFollower: atFollower.open(follower), atLeader: atLeader.open(leader)}
	for g, s := range streams {
		g.beat(s)
	}

	if err := teller.present(follower, record); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("a Hello with the retirement record ended with %v", err)
	}
	follower.closes(t, "the follower a Node told")
	leader.closes(t, "the leader")
	for g, s := range streams {
		if err := g.end(s); !coded(err, controlstream.CodeNoLeader) {
			t.Errorf("a stream of the retired deployment ended with %v", err)
		}
	}
	follower.expectRetired(t, "the follower a Node told")
	leader.expectRetired(t, "the leader")
	for _, n := range []*node{leader, follower} {
		waitFor(t, "the audit entry", func() bool { return len(n.retirementAudits()) > 0 })
		if got := n.retirementAudits(); len(got) != 1 || got[0].Actor != (audit.Actor{Kind: audit.ActorNode, Name: teller.id}) || got[0].Source == "" {
			t.Errorf("the retirement is audited as %+v", got)
		}
	}
	for _, n := range []*node{follower, leader} {
		n.stop()
		n.start()
		n.expectRetired(t, "after a restart")
	}
	if _, held, err := (replicadir.Dir{Root: leader.dir}).Retirement(); err != nil || held {
		t.Errorf("the leader's data directory holds a record nobody presented to it: %v, %v", held, err)
	}
}

// TestRetirementWithoutALeader: a minority that lost its leader and is told
// of the record closes too, keeps the record in its data directory over a
// restart, and has it committed once there is a leader again.
func TestRetirementWithoutALeader(t *testing.T) {
	h := newGroup(t)
	cut, b, root, record := h.retirable(t)
	other := h.joined(t, cut, root.config())
	g := h.enrolled(t, cut, b.c.mint(bearer(b.adminToken)))
	other.stop()
	waitFor(t, "the leader to lose its majority", func() bool { return !cut.leads() })
	if err := g.present(cut, record); !coded(err, controlstream.CodeNoLeader) {
		t.Errorf("a Hello with the retirement record ended with %v", err)
	}
	cut.expectRetired(t, "a replica without a leader")
	if got := cut.retirementAudits(); len(got) != 0 {
		t.Fatalf("without a leader the record is committed: %+v", got)
	}
	cut.stop()
	cut.start()
	cut.expectRetired(t, "a replica without a leader, after a restart")
	other.start()
	other.expectRetired(t, "the other replica, once a leader committed the record")
	waitFor(t, "the audit entry", func() bool { return len(other.retirementAudits()) > 0 })
	if got := other.retirementAudits(); len(got) != 1 || got[0].Actor != (audit.Actor{Kind: audit.ActorReplica, Name: cut.r.id}) {
		t.Errorf("the retirement is audited as %+v", got)
	}
}

// TestRetiredReplicaTakesNothing: a replica told of the record takes no
// forwarded request and, over Raft, no joining replica, also before the leader
// committed the record.
func TestRetiredReplicaTakesNothing(t *testing.T) {
	h := newGroup(t)
	leader, b, root, record := h.retirable(t)
	follower := h.joined(t, leader, root.config())
	var token join.Token
	if h.database == "" {
		var err error
		if token, err = leader.r.joiner.Mint(t.Context(), join.MintOptions{Peer: leader.advertise()}); err != nil {
			t.Fatal(err)
		}
	}
	via := follower.client(t)
	if rep := via.call(http.MethodGet, "/api/v1/replicas", nil, bearer(b.adminToken)); rep.status != http.StatusOK {
		t.Fatalf("a forwarded read = %d %s", rep.status, rep.body)
	}
	leader.r.onRetired(record) // As from a Hello whose record the leader has yet to commit.
	leader.expectRetired(t, "a leader told of the record")
	if !leader.leads() {
		t.Error("the retired leader stopped leading, so no replica can commit the record")
	}
	follower.expectServing(t, "a follower that has not learned of the record")
	if rep := via.call(http.MethodGet, "/api/v1/replicas", nil, bearer(b.adminToken)); rep.status != http.StatusServiceUnavailable || rep.code() != "RZ-CP-004" {
		t.Errorf("a request forwarded to a retired leader = %d %s, want 503 RZ-CP-004", rep.status, rep.body)
	}
	if h.database != "" {
		return
	}
	third := h.newNode(root.config())
	if _, err := (join.Client{Clock: h.clk}).JoinDir(t.Context(), replicadir.Dir{Root: third.dir}, token.String(), "", third.advertise()); err == nil {
		t.Error("a retired replica admitted a joining one")
	}
}

// TestRetirementRecordOfAnotherDeployment: a record in the data directory
// that does not name the deployment, such as one of a storeEpoch it left,
// keeps no replica from serving, and one that cannot be read refuses the
// start.
func TestRetirementRecordOfAnotherDeployment(t *testing.T) {
	h := newHarness(t)
	root := newOfflineRoot(t)
	n := h.firstServe(root.config())
	b := h.bootstrap(t, n)
	custodian := h.operator(t, b, "custodian", access.RoleSecurityAdmin)
	first := h.acceptNextSet(t, b.c, custodian, root)
	record := h.retirementOf(t, n, root, signed.Time{Time: first.StoreEpoch.Add(-1)})
	n.r.onRetired(record)
	n.expectRetired(t, "a replica told to retire")
	n.stop()
	n.start()
	n.expectServing(t, "a record of another storeEpoch")

	n.stop()
	if err := os.WriteFile(filepath.Join(n.dir, replicadir.RetirementFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := start(context.Background(), n.options(), n.out); err == nil || !strings.Contains(err.Error(), "the retirement record in "+n.dir) {
		t.Errorf("start with a broken record = %v", err)
	}
}

// TestLeadUntilRetired: the services' leader half ends with its term or
// once the Control Store holds the retirement record, and starts in no
// later term.
func TestLeadUntilRetired(t *testing.T) {
	var mu sync.Mutex
	var log []string
	note := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, s)
	}
	started := make(chan struct{}, 1)
	r := &replica{retirement: newRetirement(), services: []service{{name: "git", lead: func(ctx context.Context) {
		if ctx.Err() == nil {
			started <- struct{}{}
			<-ctx.Done()
			note("led")
		}
	}}}}
	lead := func(term context.Context) *sync.WaitGroup {
		var wg sync.WaitGroup
		wg.Go(func() { r.leadUntilRetired(term) })
		return &wg
	}
	term, end := context.WithCancel(t.Context())
	defer end()
	first := lead(term)
	<-started
	end()
	first.Wait()
	next, endNext := context.WithCancel(t.Context())
	defer endNext()
	second := lead(next)
	<-started
	close(r.retirement.committed)
	second.Wait()
	if next.Err() != nil || !slices.Equal(log, []string{"led", "led"}) {
		t.Errorf("after two terms: %v, %v", next.Err(), log)
	}
	lead(next).Wait()
	if len(started) != 0 || len(log) != 2 {
		t.Error("a retired deployment's leader started its services again")
	}
}
