// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/control/replicadir"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/gateway/setting"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestRegionalRelays takes Nodes behind the regional relays of a deployment
// (docs/architecture/04-control-plane-and-gitops.md "The regional relay") through
// what Nodes at home go through, and a relay through what somebody tries who took
// it over, with the Control Store of either driver.
func TestRegionalRelays(t *testing.T) {
	t.Run("raft", func(t *testing.T) { regionalRelays(t, func(*testing.T, *site) {}) })
	t.Run("postgres", func(t *testing.T) { regionalRelays(t, func(t *testing.T, s *site) { s.onDatabase(t) }) })
}

// regionalRelays runs the cases on a deployment with two relays, one of which
// knows the replicas by the load balancer before them alone.
func regionalRelays(t *testing.T, store func(*testing.T, *site)) {
	s := newSite(t)
	x := newClients(t, s)
	preview := milestone.Preview()
	s.serving, s.runs.serving = &preview, &preview
	store(t, s)
	d := s.bringUp(t, "home", "")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": x.bundle()}, "Add the Bundle")
	abroad, leaks, beside, travels := d.newCluster("abroad", "{strategy: canary, canary: {percent: 25, bake: 1m}}"),
		d.newCluster("leaks", ""), d.newCluster("beside", ""), d.newCluster("travels", "")
	var served []string
	for _, c := range []*cluster{abroad, leaks, beside, travels} {
		c.reaches(t, c.release(t, "r1"), "complete")
		served = append(served, c.name)
	}
	east, west := d.newRelay(t, "east", "", served...), d.newRelay(t, "west", peersAddress, served...)
	t.Run("a Rollout through to the Nodes and back", func(t *testing.T) { relayedRollout(t, abroad, east, west) })
	t.Run("a revocation", func(t *testing.T) { relayedRevocation(t, x, leaks, beside, west) })
	t.Run("a Node that moves", func(t *testing.T) { relayedMoves(t, travels, east, west) })
	t.Run("a relay whose Clusters change", func(t *testing.T) { relayedChange(t, d) })
	t.Run("a relay that somebody took over", func(t *testing.T) { takenOver(t, d) })
}

// newRelay joins a regional relay for Clusters as an operator does, with a
// one-time token of an admin, and waits until it serves. It finds the replicas
// at peer, or for "" where its token says and by what the feed names.
func (d *deployment) newRelay(t *testing.T, name, peer string, clusters ...string) *replica {
	t.Helper()
	r := d.instance(name, control.PortStream, control.PortAdmin)
	var minted struct {
		Token    string   `json:"token"`
		Role     string   `json:"role"`
		Clusters []string `json:"clusters"`
	}
	d.staff.root.call(t, http.MethodPost, "/api/v1/replicas", map[string]any{"role": "relay", "clusters": clusters}, &minted)
	if minted.Role != "relay" || !slices.Equal(minted.Clusters, slices.Sorted(slices.Values(clusters))) {
		t.Fatalf("the join token is for a %s of %v, want a relay of %v", minted.Role, minted.Clusters, clusters)
	}
	token := filepath.Join(t.TempDir(), "join-token")
	writeFile(t, token, minted.Token+"\n")
	args, settings := []string{"control", "join", "--data-dir", r.dir, "--advertise", r.address(control.PortStream), "--join-token-file", token}, ""
	if peer != "" {
		args, settings = append(args, "--peer", peer), "relay: {peers: ["+peer+"]}\n"
	}
	writeFile(t, r.config, settings)
	d.must(t, nil, nil, args...)
	d.relays = append(d.relays, r)
	r.start(t)
	d.clk.until(t, "the relay "+name+" to be ready", 0, r.ready)
	return r
}

// behind returns a Node of the Cluster that knows regional relays by its first
// address and the replicas of the home Region by its second.
func (c *cluster) behind(t *testing.T, relays ...*replica) *node {
	t.Helper()
	n := c.newNode(t)
	home := newFront(n.s.owner, len(c.nodes), c.d.streams)
	n.env[setting.EnvConfig] = "ruralz-control://" + n.front.address() + "," + home.address()
	n.pin(relays...)
	return n
}

// at reports whether the Node holds a stream on one of these instances.
func (n *node) at(instances ...*replica) bool {
	all := n.s.tap.streamsOf(n.id())
	return len(all) > 0 && last(all).ended.IsZero() && slices.ContainsFunc(instances, func(r *replica) bool { return r.name == last(all).replica })
}

// takes publishes a release of the Node's Cluster, waits until the Node serves
// it, and checks that one of these instances sent it.
func (n *node) takes(t *testing.T, c *cluster, release string, from ...*replica) {
	t.Helper()
	mark := n.s.tap.mark()
	c.reaches(t, c.release(t, release), "complete")
	n.s.clk.until(t, "Node "+n.name+" to serve "+release, 0, func() bool { return serve([]*node{n}, release) })
	sent := n.s.tap.since(mark, of(n.id(), isRevision))
	if len(sent) == 0 || !slices.ContainsFunc(from, func(r *replica) bool { return r.name == last(sent).replica }) {
		t.Errorf("Node %s got %s with %v, want it from one of %v", n.name, release, sent, names(from))
	}
}

// names returns the names of instances.
func names(instances []*replica) []string {
	var out []string
	for _, r := range instances {
		out = append(out, r.name)
	}
	return out
}

// relayedRollout: Nodes that reach Ruralz Control by regional relays enroll
// through them and take the Rollouts of their Cluster as Nodes at home do: a
// canary set first, then batch after batch, past gates that count what the Nodes
// served. Each gets its Revisions from the relay that holds its stream, and the
// leader has its answer. What an operator reverts goes back to every Node, and a
// release whose requests fail leaves the canary set again.
func relayedRollout(t *testing.T, c *cluster, relays ...*replica) {
	const nodes, canaries = 4, 1
	d, behind := c.d, map[*node]*replica{}
	for i := range nodes {
		r := relays[i%len(relays)]
		behind[c.behind(t, r)] = r
	}
	for _, n := range c.nodes {
		n.start(t)
	}
	d.clk.until(t, "the Nodes behind the relays to be ready", 0, func() bool { return ready(c.nodes) && serve(c.nodes, "r1") })
	first := c.rollouts(t)[0].Digest
	l := d.load(t, gateRate, c.nodes...)
	defer l.stop()

	mark := d.tap.mark()
	second := c.release(t, "r2")
	c.reaches(t, second, "canary")
	d.clk.until(t, "the canary Node to serve the next release", 0, func() bool { return l.on("r2") == canaries })
	done := d.detail(t, c.reaches(t, second, "complete").ID)
	if done.Nodes != nodes || done.Batches < 2 || done.Dispatched != done.Batches || len(done.Gates) != done.Batches {
		t.Errorf("the Rollout dispatched %d of %d batches over %d Nodes past %d gates", done.Dispatched, done.Batches, done.Nodes, len(done.Gates))
	}
	for _, g := range done.Gates {
		if g.Outcome != "passed" || g.Requests < rollout.MinSample || g.ServerErrors != 0 {
			t.Errorf("the gate of batch %d ended %q (%s) on %d requests with %d errors, want passed", g.Batch, g.Outcome, g.Reason, g.Requests, g.ServerErrors)
		}
	}
	for n, r := range behind {
		sent := d.tap.since(mark, of(n.id(), isRevision))
		if len(sent) == 0 || slices.ContainsFunc(sent, func(m message) bool { return m.replica != r.name }) {
			t.Errorf("Node %s got the release with %v, want it from its relay %s", n.name, sent, r.name)
		}
		if v := d.view(t, n.id()).Status; !v.Connected || v.Replica != r.id(t) || v.ActiveDigest != second || v.Acked.Digest != second || v.Owed.Digest != second {
			t.Errorf("the leader reads Node %s as %+v, want it on %s with the answer to it, by relay %s", n.name, v, second, r.id(t))
		}
	}

	d.staff.ops.call(t, http.MethodPost, "/api/v1/rollouts", map[string]string{"cluster": c.name, "digest": first}, nil)
	c.reaches(t, first, "complete")
	d.clk.until(t, "every Node to serve the first release again", 0, func() bool { return l.on("r1") == nodes })
	for _, n := range c.nodes {
		if bad := l.refused(n); bad != 0 {
			t.Errorf("Node %s failed %d requests while its Cluster took a release and went back: %v", n.name, bad, l.of(n))
		}
	}

	c.variables["ORDERS_ADDR"] = d.broken.Addr()
	third := c.release(t, "r3")
	failed := d.detail(t, c.reaches(t, third, "rolled-back").ID)
	if failed.Previous != first || failed.Dispatched != 1 || len(failed.Gates) != 1 || failed.Gates[0].Outcome != "failed" || failed.Gates[0].ServerErrors == 0 {
		t.Errorf("the failed Rollout reads %+v, want the canary gate failed and %s delivered again", failed, first)
	}
	d.clk.until(t, "every Node to serve the release before", 0, func() bool { return l.on("r1") == nodes })
	hit := 0
	for _, n := range c.nodes {
		if l.refused(n) > 0 {
			hit++
		}
	}
	if hit != canaries {
		t.Errorf("%d Nodes failed requests, want the %d of the canary set", hit, canaries)
	}
	l.stop()
	c.stop(t)
}

// relayedRevocation: what is revoked for a Cluster reaches its Node behind a relay
// in the time in which it reaches one at home, and the leader learns from the
// Node's own signature that the Node holds it. A Node of another Cluster behind
// the same relay hears nothing of it.
func relayedRevocation(t *testing.T, x *clients, c, other *cluster, relay *replica) {
	d := c.d
	n, beside := c.behind(t, relay), other.behind(t, relay)
	n.start(t)
	beside.start(t)
	leaked := []credential{x.token(t, "t-abroad"), apiKey(leakedKey), x.certificate(t, "partner-abroad")}
	d.clk.until(t, "both Nodes to admit every credential", 0, func() bool { return x.admitted(n, leaked) && x.admitted(beside, leaked) })
	before, mark := d.heard(t, n, 0), d.tap.mark()
	for _, credential := range leaked {
		d.revoke(t, c.name, credential)
	}
	d.clk.until(t, "the Node to refuse what was revoked", 5*time.Second, func() bool { return x.revoked(n, leaked) })
	x.enforces(t, n, leaked)
	if !x.admitted(beside, leaked) {
		t.Error("a Node of another Cluster refuses what was not revoked for it")
	}
	for _, credential := range leaked {
		if sent := d.tap.since(mark, brings(credential.id, "")); len(sent) != 1 || sent[0].node != n.id() || sent[0].replica != relay.name {
			t.Errorf("the revocation of %v went out with %v, want one update of relay %s to the Node of its Cluster", credential.item, sent, relay.name)
		}
	}
	if want, last := before+uint64(len(leaked)), d.heard(t, n, before+uint64(len(leaked))-1); last != want {
		t.Errorf("the leader reads that the Node holds the entries up to %d, want %d", last, want)
	}
	c.stop(t)
	other.stop(t)
}

// heard waits until the leader knows that a Node holds the revocations of its
// Cluster past a sequence, and returns the sequence of the newest that it holds. The
// feed of a Cluster begins where its storeEpoch does, and not at 0.
func (d *deployment) heard(t *testing.T, n *node, past uint64) uint64 {
	t.Helper()
	var held uint64
	d.clk.until(t, "the leader to know which revocations Node "+n.name+" holds", 0, func() bool {
		held = d.view(t, n.id()).Status.RevocationSeq
		return held > past
	})
	return held
}

// relayedMoves: a Node goes from one relay to the other, and the next release
// finds it there. Once no relay of its Region is left it serves what it has and
// turns to the home Region, its second address, after 5 to 7 minutes. It goes back
// once a relay answers that it would serve the Node.
func relayedMoves(t *testing.T, c *cluster, east, west *replica) {
	d := c.d
	n := c.behind(t, east)
	n.start(t)
	d.clk.until(t, "the Node to be ready", 0, n.ready)
	l := d.load(t, trickle, n)
	defer l.stop()
	n.moveTo(t, west)
	n.takes(t, c, "r2", west)

	n.pin(east, west)
	for _, r := range []*replica{east, west} {
		r.kill()
	}
	lost := d.clk.Now()
	d.clk.until(t, "the Node to turn to the home Region", 8*time.Minute, func() bool { return n.at(d.replicas...) })
	if took := d.clk.Now().Sub(lost); took < 5*time.Minute {
		t.Errorf("the Node turned to its second address after %s, want it to wait 5 minutes for the first", took)
	}
	n.takes(t, c, "r3", d.replicas...)

	for _, r := range []*replica{east, west} {
		r.start(t)
	}
	d.clk.until(t, "the relays to be ready", 0, func() bool { return east.ready() && west.ready() })
	d.clk.until(t, "the Node to go back to a relay", 3*time.Minute, func() bool { return n.at(east, west) })
	n.takes(t, c, "r4", east, west)
	l.stop()
	l.served(c.nodes)
	c.stop(t)
}

// relayedChange: an admin changes which Clusters a relay may serve, while the relay
// runs, and the Nodes follow. A Node of a Cluster that the relay may not serve is at
// its second address. It goes to the relay once that may serve the Cluster, and leaves
// it, told to look elsewhere, once the relay may not any more. Nothing happens to the
// stream of a Node whose Cluster the relay keeps, no Node misses a request, and the
// audit log has each change with what was before and after it.
func relayedChange(t *testing.T, d *deployment) {
	kept, lent := d.newCluster("kept", ""), d.newCluster("lent", "")
	kept.reaches(t, kept.release(t, "r1"), "complete")
	lent.reaches(t, lent.release(t, "r1-of-lent"), "complete")
	relay := d.newRelay(t, "shared", peersAddress, kept.name)
	stays, moves := kept.behind(t, relay), lent.behind(t, relay)
	stays.start(t)
	moves.start(t)
	d.clk.until(t, "the Node of the relay's Cluster to be ready", 0, stays.ready)
	d.clk.until(t, "the Node of the other Cluster to enroll at its second address", 8*time.Minute, func() bool { return moves.ready() && moves.at(d.replicas...) })
	if !stays.at(relay) {
		t.Fatalf("Node %s has the streams %v, want one at its relay", stays.name, d.tap.streamsOf(stays.id()))
	}
	stream := last(d.tap.streamsOf(stays.id())).number
	l := d.load(t, trickle, stays, moves)
	defer l.stop()

	id, root := relay.id(t), d.staff.root
	allow := func(want string, clusters ...*cluster) {
		t.Helper()
		args := []string{"control", "allow", id}
		for _, c := range clusters {
			args = append(args, c.name)
		}
		if out, want := d.must(t, root, nil, append(args, root.as(t)...)...), "relay "+id+" may serve "+want+"\n"; out != want {
			t.Errorf("ruralz control allow printed %q, want %q", out, want)
		}
	}
	allow("Clusters kept, lent; before: Cluster kept", lent, kept)
	d.clk.until(t, "the Node to go to the relay that may serve its Cluster now", 10*time.Minute, func() bool { return moves.at(relay) })
	moves.takes(t, lent, "r2-of-lent", relay)
	if v := d.view(t, moves.id()).Status; !v.Connected || v.Replica != id {
		t.Errorf("the leader reads the Node of the Cluster that the relay gained as %+v, want it connected there", v)
	}
	// An address that kept a stream for that long serves the Node, which does not leave
	// it for the other one at the first refusal.
	d.clk.walk(controlstream.HeartbeatInterval)

	allow("Cluster kept; before: Clusters kept, lent", kept)
	d.clk.until(t, "the relay to send away the Node of the Cluster that it lost", 0, func() bool { return !moves.at(relay) })
	if s := last(d.tap.streamsOf(moves.id())); s.replica != relay.name || !strings.Contains(s.status, codeNoLeader) {
		t.Errorf("the stream of the Node ended at %s with %q, want %s of its relay", s.replica, s.status, codeNoLeader)
	}
	if code, body := relay.admin("/readyz"); code != http.StatusOK {
		t.Errorf("the relay answers /readyz with %d and %s after it lost one of two Clusters", code, body)
	}
	d.clk.until(t, "the Node to turn to its second address again", 8*time.Minute, func() bool { return moves.at(d.replicas...) })
	moves.takes(t, lent, "r3-of-lent", d.replicas...)
	stays.takes(t, kept, "r2", relay)
	if s := last(d.tap.streamsOf(stays.id())); s.number != stream || !s.ended.IsZero() {
		t.Errorf("the stream of the Node whose Cluster the relay kept is now %+v, want number %d, still open", s, stream)
	}
	l.stop()
	l.served([]*node{stays, moves})

	var changes []string
	for _, e := range d.audited(t, audit.ActionReplicaChanged) {
		if e.Result != audit.ResultSuccess || e.Actor.Name == "" {
			t.Errorf("the audit entry of a change reads %+v", e)
		}
		changes = append(changes, e.Target)
	}
	if want := []string{"relay " + id + " from Clusters kept, lent to Cluster kept", "relay " + id + " from Cluster kept to Clusters kept, lent"}; !slices.Equal(changes, want) {
		t.Errorf("the audit log has the changes %q, want %q", changes, want)
	}
	kept.stop(t)
	lent.stop(t)
}

// taker is somebody with the data directory of a regional relay, and so with its
// key and its certificate, who asks the home Region for what they like.
type taker struct {
	d   *deployment
	id  string
	net *peernet.Net
	// reports counts what the taker reported of a Node.
	reports int
}

// takeOver gives the data directory of a relay to somebody.
func (d *deployment) takeOver(t *testing.T, relay *replica) *taker {
	t.Helper()
	dir := replicadir.Dir{Root: relay.dir}
	key, _, err := dir.Key(replicadir.Peer)
	chain, chainErr := dir.Chain(replicadir.Peer)
	ca, caErr := dir.PeerCA()
	if err := errors.Join(err, chainErr, caErr); err != nil {
		t.Fatal(err)
	}
	identity, pool := tls.Certificate{PrivateKey: key, Leaf: chain[0]}, x509.NewCertPool()
	for _, c := range chain {
		identity.Certificate = append(identity.Certificate, c.Raw)
	}
	pool.AddCert(ca)
	u := &taker{d: d, id: relay.id(t), net: peernet.New(peernet.Config{
		Dial: d.dial, AnyReplica: true, TLS: peernet.StaticTLS{Cert: identity, Pool: pool}, Clock: d.clk, PeerClock: clock.Real(),
		Logger: slog.New(slog.DiscardHandler), Authorize: func(controlstore.PeerIdentity, string) error { return nil },
	})}
	t.Cleanup(u.net.Close)
	return u
}

// ask sends the leader a request of a kind by the next replica, and reads its
// answer into out. It returns the refusal, nil for none.
func (u *taker) ask(t *testing.T, kind string, in, out any) *problem {
	t.Helper()
	payload, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var resp controlstore.StatusResponse
	u.d.clk.run(t, "the request "+kind+" of a relay", func() {
		resp, err = u.net.Ask(t.Context(), peersAddress, controlstore.StatusRequest{Kind: kind, Payload: payload})
	})
	if err != nil {
		t.Fatalf("the request %s: %v", kind, err)
	}
	if !resp.Accepted {
		return &problem{Code: resp.Code, Detail: resp.Detail}
	}
	var refused problem
	if len(resp.Payload) == 0 {
		return nil
	}
	if err := json.Unmarshal(resp.Payload, &refused); err != nil {
		t.Fatalf("the answer to %s: %s: %v", kind, resp.Payload, err)
	}
	if refused.Code != "" {
		return &refused
	}
	if out != nil {
		if err := json.Unmarshal(resp.Payload, out); err != nil {
			t.Fatalf("the answer to %s: %s: %v", kind, resp.Payload, err)
		}
	}
	return nil
}

// refused checks that the leader refuses a request with a code, for a reason that
// its detail names.
func (u *taker) refused(t *testing.T, what, kind string, in any, code, reason string) {
	t.Helper()
	if p := u.ask(t, kind, in, nil); p == nil || p.Code != code || !strings.Contains(p.Detail, reason) {
		t.Errorf("%s: %v, want %s for %q", what, p, code, reason)
	}
}

// says reports a status of a Node with a stream that just opened.
func (u *taker) says(t *testing.T, status fleet.NodeStatus, proof any) {
	t.Helper()
	status.Replica, status.Delivery = controlstore.ServerID(u.id), fleet.DeliverySettled
	u.reports++
	node := map[string]any{"stream": u.reports, "rev": 1, "opened": 0, "seen": 0, "connected": 0, "interval": controlstream.HeartbeatInterval.Milliseconds(), "status": status}
	if proof != nil {
		node["proof"] = proof
	}
	in := map[string]any{
		"instance": "01JTAKER000000000000000001", "fresh": 1, "streams": 1, "nodes": []any{node},
		"beats":  []any{map[string]any{"nodeId": status.NodeID, "stream": u.reports, "interval": 1}},
		"events": []any{map[string]any{"seq": u.reports, "kind": "nack", "cluster": status.Cluster, "nodeId": status.NodeID, "code": "RZ-CFG-012", "digest": controlstore.Sum(nil).String(), "detail": "made up"}},
	}
	if p := u.ask(t, "nodeReport", in, nil); p != nil {
		t.Errorf("the report on Node %s: %v", status.NodeID, p)
	}
}

// request makes a key of a Node and the certificate request for it.
func request(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := nodecert.Request(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, csr
}

// signs returns what a Node signs with a key.
func signs(t *testing.T, key *ecdsa.PrivateKey, content interface{ Validate() error }) signed.Envelope {
	t.Helper()
	env, err := signed.Sign(t.Context(), signed.KeySigner{Key: key}, content)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

// claim returns what a replica tells the leader of the Enrollment token in a file.
func claim(t *testing.T, file string) map[string]string {
	t.Helper()
	text := strings.TrimSpace(string(readFile(t, file)))
	token, err := enrolltoken.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(text))
	return map[string]string{"id": token.ID, "cluster": token.Cluster, "hash": hex.EncodeToString(sum[:])}
}

// takenOver: who has the data directory of a relay has its word for the Nodes of
// the Clusters in its record and no other: the home Region enrolls, renews and
// certifies nobody in another Cluster for them, counts nothing that they say of
// its Nodes, and gives them nothing of it. They cannot move a Node of their own
// Clusters to another key either, nor say for it which revocations it holds. Once
// the relay is removed they are heard nowhere, and the audit log names the Nodes
// that came through it.
func takenOver(t *testing.T, d *deployment) {
	c, lab := d.newCluster("taken", ""), d.newCluster("lab", "")
	own := c.release(t, "r1")
	c.reaches(t, own, "complete")
	foreign := lab.release(t, "r1-of-lab")
	lab.reaches(t, foreign, "complete")
	relay := d.newRelay(t, "taken", peersAddress, c.name)
	n, m := c.behind(t, relay), lab.start(t, 1)[0]
	n.start(t)
	d.clk.until(t, "the Node to be ready", 0, n.ready)
	none := d.heard(t, n, 0)
	d.revoke(t, c.name, apiKey(leakedKey))
	entry := d.heard(t, n, none)

	// Its settings open no other Cluster to it.
	relay.stop(t)
	writeFile(t, relay.config, "relay: {peers: ["+peersAddress+"], clusters: ["+lab.name+"]}\n")
	relay.start(t)
	d.clk.until(t, "the relay to say what it waits for", 0, func() bool {
		code, body := relay.admin("/readyz")
		return code == http.StatusServiceUnavailable && strings.Contains(body, lab.name)
	})
	d.clk.holds(t, "the relay to stay without a Cluster that it may not serve", 30*time.Second, func() bool { return !relay.ready() })
	relay.stop(t)
	n.stop(t)

	// What the leader dropped of other relays until here, such as the last word of
	// one on a Node of a Cluster that it lost.
	dropped := func(kind string) float64 { return d.counter(catalog.ControlFeedDroppedTotal, promtext.L("kind", kind)) }
	had := map[string]float64{}
	for _, kind := range catalog.FeedDropKinds() {
		had[kind] = dropped(kind)
	}
	u := d.takeOver(t, relay)
	const elsewhere = "does not serve the Cluster of the Node"
	enrolls, renews := "nodeEnroll", "nodeRenew"

	// Enrollment: the token of another Cluster is not used, and a service account
	// that no entry of the leader admits opens no Cluster.
	late := lab.newNode(t)
	_, csr := request(t)
	enroll := func(id string, by map[string]any) map[string]any {
		out := map[string]any{"nodeId": id, "csr": csr, "source": "203.0.113.7:4711"}
		for k, v := range by {
			out[k] = v
		}
		return out
	}
	u.refused(t, "an Enrollment token of another Cluster", enrolls, enroll("01JTAKEN000000000000000001", map[string]any{"token": claim(t, late.tokenFile)}), controlstream.CodeNoLeader, elsewhere)
	for _, cluster := range []*cluster{c, lab} {
		code, reason := controlstream.CodeToken, ""
		if cluster == lab {
			code, reason = controlstream.CodeNoLeader, elsewhere
		}
		u.refused(t, "a service account of the Cluster "+cluster.name, enrolls, enroll("01JTAKEN000000000000000002", map[string]any{
			"account": map[string]string{"cluster": cluster.name, "account": "shop/edge", "issuer": "https://issuer.test", "pod": "edge-0"},
		}), code, reason)
	}
	late.start(t)
	d.clk.until(t, "the token to enroll its Node at home", 0, late.ready)

	// A renewal: none for a Node of another Cluster, whoever signed it, and none for
	// one of its own that the Node did not sign.
	theirs, mine := m.certificate(t), n.certificate(t)
	before := map[*node]nodeView{m: d.view(t, m.id()), n: d.view(t, n.id())}
	strange, csr := request(t)
	proof := func(key *ecdsa.PrivateKey) signed.Envelope {
		return signs(t, key, signed.RenewalProofOf(csr, d.clk.Now()))
	}
	renew := func(certificate *tls.Certificate, proof any) map[string]any {
		out := map[string]any{"certificate": certificate.Leaf.Raw, "csr": csr, "source": "203.0.113.7:4711"}
		if proof != nil {
			out["proof"] = proof
		}
		return out
	}
	u.refused(t, "the renewal of a Node of another Cluster, with the signature of the Node", renews, renew(theirs, proof(theirs.PrivateKey.(*ecdsa.PrivateKey))), controlstream.CodeNoLeader, elsewhere)
	u.refused(t, "a renewal without the signature of the Node", renews, renew(mine, nil), controlstream.CodeNoLeader, "")
	u.refused(t, "a renewal with another signature", renews, renew(mine, proof(strange)), controlstream.CodeNoLeader, "")
	for who, was := range before {
		if is := d.view(t, who.id()); !is.CertificateNotAfter.Equal(was.CertificateNotAfter) || is.State != was.State {
			t.Errorf("the record of Node %s reads %+v, want what it was: %+v", who.name, is, was)
		}
	}

	// Reports: what it says of another Cluster's Node is dropped. Of its own it may
	// say that one is connected, and not which revocations the Node holds.
	held := last(d.tap.streamsOf(m.id()))
	made := fleet.NodeStatus{NodeID: m.id(), Cluster: lab.name, Connected: true, Draining: true, RevocationSeq: 99}
	u.says(t, made, nil)
	made.Cluster = c.name
	u.says(t, made, nil)
	d.clk.walk(5 * time.Second)
	if is, was := d.view(t, m.id()).Status, before[m].Status; is.Draining || is.Replica != was.Replica || is.ActiveDigest != was.ActiveDigest || is.RevocationSeq != was.RevocationSeq || is.Nack != nil {
		t.Errorf("the leader reads the Node of another Cluster as %+v, want what it was: %+v", is, was)
	}
	if s := last(d.tap.streamsOf(m.id())); s.number != held.number || !s.ended.IsZero() {
		t.Errorf("the stream of the Node of another Cluster ended with %q", s.status)
	}
	u.says(t, fleet.NodeStatus{NodeID: n.id(), Cluster: c.name, Connected: true, Ready: true, RevocationSeq: entry + 99}, map[string]any{
		"certificate": mine.Leaf.Raw, "ack": signs(t, strange, signed.RevocationAck{Nonce: make([]byte, 16), Sequence: entry + 99}),
	})
	if v := d.view(t, n.id()).Status; !v.Connected || v.Replica != u.id || v.RevocationSeq != entry {
		t.Errorf("the leader reads the Node of the relay's Cluster as %+v, want it connected there and at revocation %d, which the Node signed", v, entry)
	}
	// Two statuses, two heartbeats and two events of the other Cluster's Node.
	for kind, want := range map[string]float64{catalog.FeedDropReport: 6, catalog.FeedDropAck: 1, catalog.FeedDropRenew: 3, catalog.FeedDropEnroll: 3} {
		if got := dropped(kind) - had[kind]; got != want {
			t.Errorf("%s rose by %v of kind %s, want %v", catalog.ControlFeedDroppedTotal, got, kind, want)
		}
	}

	// Marks, certificates and content of its own Clusters alone.
	var marked struct {
		Marks []signed.Envelope `json:"marks"`
	}
	if p := u.ask(t, "revocation-marks", struct{}{}, &marked); p != nil {
		t.Errorf("the marks of its Clusters: %v", p)
	}
	for _, env := range marked.Marks {
		var mark signed.HighWaterMark
		if err := json.Unmarshal(env.Payload, &mark); err != nil || mark.Cluster != c.name {
			t.Errorf("the relay got the mark %s: %v", env.Payload, err)
		}
	}
	if len(marked.Marks) != 1 {
		t.Errorf("the relay got %d marks, want that of its Cluster", len(marked.Marks))
	}
	const unserved = "may not serve Cluster"
	u.refused(t, "a certificate of 8091 for another Cluster", "certificates", map[string]any{"server": csr, "clusters": []string{lab.name}}, join.CodeRefused, unserved)
	u.refused(t, "a certificate of 8091 for another Cluster too", "certificates", map[string]any{"server": csr, "clusters": []string{c.name, lab.name}}, join.CodeRefused, unserved)
	u.refused(t, "a certificate of 8090", "certificates", map[string]any{"api": csr}, join.CodeRefused, "neither 8090 nor 8093")
	for _, kind := range []string{"configApplied", "relay-join"} {
		u.refused(t, "a request of replicas alone", kind, struct{}{}, join.CodeRefused, "a regional relay sends no status of kind")
	}
	for digest, want := range map[string]error{own: nil, foreign: controlstore.ErrNotFound} {
		if err := u.fetch(t, digest); !errors.Is(err, want) {
			t.Errorf("the content of the Revision %s: %v, want %v", digest, err, want)
		}
	}

	// What is left: it enrolls a Node of its Cluster with a token that it sees.
	seen := filepath.Join(t.TempDir(), "token")
	c.mint(t, seen)
	key, csr := request(t)
	var issued struct {
		Chain [][]byte `json:"chain"`
	}
	const strangerID = "01JTAKEN000000000000000003"
	if p := u.ask(t, enrolls, map[string]any{"token": claim(t, seen), "nodeId": strangerID, "csr": csr, "source": "203.0.113.7:4711"}, &issued); p != nil {
		t.Fatalf("an Enrollment token of its Cluster: %v", p)
	}
	leaf, err := x509.ParseCertificate(issued.Chain[0])
	if err != nil {
		t.Fatal(err)
	}
	stranger := &tls.Certificate{Certificate: issued.Chain, PrivateKey: key, Leaf: leaf}
	if code := d.knock(t, n, stranger); code != "" {
		t.Errorf("a stream as the Node that the relay enrolled ended with %s", code)
	}

	// The way out: the relay is removed, the Nodes that came through it are revoked,
	// and another relay takes its place.
	d.staff.root.call(t, http.MethodDelete, "/api/v1/replicas/"+u.id, nil, nil)
	d.clk.until(t, "every replica to refuse the relay", 0, func() bool {
		return !slices.ContainsFunc(d.replicas, func(r *replica) bool {
			_, err := u.net.Ask(t.Context(), r.advertise(), controlstore.StatusRequest{Kind: "revocation-marks", Payload: json.RawMessage(`{}`)})
			return err == nil
		})
	})
	var through []string
	for _, e := range d.audited(t, audit.ActionNodeEnrolled) {
		if strings.HasSuffix(e.Source, " through regional relay "+u.id) {
			through = append(through, e.Actor.Name)
		}
	}
	slices.Sort(through)
	gone := n.id()
	if want := slices.Sorted(slices.Values([]string{gone, strangerID})); !slices.Equal(through, want) {
		t.Fatalf("the audit log names the Nodes %v as enrolled through the relay, want %v", through, want)
	}
	for _, id := range through {
		d.must(t, d.staff.sec, nil, append([]string{"node", "revoke", id}, d.staff.sec.as(t)...)...)
	}
	for _, certificate := range []*tls.Certificate{stranger, mine} {
		if code := d.knock(t, n, certificate); code != controlstream.CodeIdentity {
			t.Errorf("a stream with a certificate of a revoked Node ended with %q, want %s", code, controlstream.CodeIdentity)
		}
	}
	heir := d.newRelay(t, "heir", "", c.name)
	c.mint(t, n.tokenFile)
	n.pin(heir)
	n.start(t)
	d.clk.until(t, "the Node to enroll again through the next relay", 0, func() bool { return n.id() != gone && n.at(heir) })
	n.takes(t, c, "r2", heir)
	for _, r := range d.relays {
		if r != relay && !r.ready() {
			t.Errorf("relay %s is not ready after the removal of another one", r.name)
		}
	}
	c.stop(t)
	lab.stop(t)
}

// fetch has the next replica send the content of a Revision.
func (u *taker) fetch(t *testing.T, digest string) error {
	t.Helper()
	want, err := controlstore.ParseDigest(digest)
	if err != nil {
		t.Fatal(err)
	}
	return u.net.Fetch(context.WithoutCancel(t.Context()), peersAddress, want, func(_ controlstore.ObjectHeader, r io.Reader) error {
		b, err := io.ReadAll(r)
		if err == nil && controlstore.Sum(b) != want {
			err = fmt.Errorf("%d bytes of something else", len(b))
		}
		return err
	})
}
