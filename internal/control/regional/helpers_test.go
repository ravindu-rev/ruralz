// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
	"github.com/ravindu-rev/ruralz/internal/controlstore/peernet"
)

// The replicas and the relays of these tests. relayEU serves the Cluster eu,
// whose Environment is prod, and relayUS the Cluster us, whose is qa.
const (
	homeA   = "127.0.0.1:1"
	homeB   = "127.0.0.1:2"
	homeC   = "127.0.0.1:3"
	relayEU = controlstore.ServerID("relay-eu")
	relayUS = controlstore.ServerID("relay-us")
)

// bound is the staleness bound of the replicas of these tests.
const bound = time.Second

// bubble runs fn with a clock that goes on once everything in the test waits.
func bubble(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, fn)
}

// pass has d pass, and everything that is due by then happen.
func pass(d time.Duration) {
	<-time.NewTimer(d).C
	synctest.Wait()
}

// region is a deployment of these tests: what its replicas have committed, and
// where they listen.
type region struct {
	t   *testing.T
	pki *peertest.PKI
	// Store is the state, which every replica has.
	*controlstoretest.Store

	mu sync.Mutex
	// homes are the replicas to which an address leads, and turns how many
	// connections it led to them: the next one in turn gets the next.
	homes map[string][]*home
	turns map[string]int
}

// newRegion returns a deployment without a replica, with the Clusters eu and us
// and a relay for each.
func newRegion(t *testing.T) *region {
	t.Helper()
	r := &region{
		t: t, pki: peertest.NewPKI(t), homes: map[string][]*home{}, turns: map[string]int{},
		Store: controlstoretest.New(clock.Real(), controlstore.ClusterOf(ClusterOf)),
	}
	r.commit(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 5, Epoch: 5, Signed: []byte("anchors")}})
	r.cluster("eu", "prod")
	r.cluster("us", "qa")
	r.join(relayEU, "eu")
	r.join(relayUS, "us")
	return r
}

// commit commits one entry of ops, with the objects that it references.
func (r *region) commit(ops ...controlstore.Op) {
	r.t.Helper()
	r.store(nil, ops...)
}

// store commits one entry of ops with objects.
func (r *region) store(objects []controlstore.Object, ops ...controlstore.Op) {
	r.t.Helper()
	if _, err := r.Propose(r.t.Context(), controlstore.Proposal{Content: objects, Ops: ops}); err != nil {
		r.t.Fatalf("commit: %v", err)
	}
}

// revoke removes a replica for good, after it left the members.
func (r *region) revoke(id controlstore.ServerID) {
	r.t.Helper()
	if err := r.CommitOwn(controlstore.RevokePeer{ServerID: id}); err != nil {
		r.t.Fatalf("revoke %s: %v", id, err)
	}
}

// put commits a record.
func (r *region) put(bucket, key string, rec any) {
	r.t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		r.t.Fatal(err)
	}
	r.commit(op)
}

// cluster defines a Cluster of an Environment.
func (r *region) cluster(name, env string) {
	r.t.Helper()
	c := fleet.Cluster{Name: name}
	c.Spec.Environment = env
	r.put(fleet.BucketClusters, name, c)
}

// join puts a relay on record.
func (r *region) join(id controlstore.ServerID, clusters ...string) {
	r.t.Helper()
	op, err := controlstore.Relay{ServerID: id, Address: string(id) + ":8091", Clusters: clusters}.Record()
	if err != nil {
		r.t.Fatal(err)
	}
	r.commit(op)
}

// allow has the relay relayEU, which is on record, serve other Clusters.
func (r *region) allow(clusters ...string) {
	r.t.Helper()
	var relay controlstore.Relay
	var index uint64
	_ = r.View(func(v controlstore.View) {
		relay, _ = v.Relay(relayEU)
		index = modified(v, controlstore.BucketRelays, string(relayEU))
	})
	relay.Clusters = clusters
	op, err := relay.Change(index)
	if err != nil {
		r.t.Fatal(err)
	}
	r.commit(op)
}

// object returns an object of a kind with data.
func object(kind controlstore.Kind, data string) controlstore.Object {
	return controlstore.Object{Kind: kind, Format: "test/1", Data: []byte(data)}
}

// revision records a Revision of an Environment, whose content is named after
// name, and returns it.
func (r *region) revision(env, name string) controlstore.RevisionRecord {
	r.t.Helper()
	form, source := object(controlstore.KindRevision, "form of "+name), object(controlstore.KindSource, "source of "+name)
	diff, pinned := object(controlstore.KindDiff, "diff of "+name), object(controlstore.KindPinned, "file of "+name)
	rec := controlstore.RevisionRecord{
		Environment: env, Digest: form.Digest(), Source: source.Digest(), Diff: diff.Digest(), Pinned: []controlstore.Digest{pinned.Digest()},
	}
	r.store([]controlstore.Object{form, source, diff, pinned}, controlstore.RecordRevision{Revision: rec})
	return rec
}

// assign assigns a Revision to a Cluster at a sequence.
func (r *region) assign(cluster string, rev controlstore.RevisionRecord, seq uint64) controlstore.Assignment {
	r.t.Helper()
	a := controlstore.Assignment{
		Cluster: cluster, Environment: rev.Environment, Digest: rev.Digest, RolloutID: "rollout", Signed: []byte("signed"),
		Fence: controlstore.Fence{Epoch: 5, Seq: seq},
	}
	r.commit(controlstore.Assign{Assignment: a})
	_ = r.View(func(v controlstore.View) { a, _ = v.Assignment(cluster, seq) })
	return a
}

// home is one replica, with a Hub behind its 8092.
type home struct {
	*region
	id  controlstore.ServerID
	hub *Hub
	net *peernet.Net
	ln  *peertest.Listener

	mu sync.Mutex
	// heard is when the replica heard from a leader last, zero while it leads.
	heard time.Time
	// leader answers what relays ask of the leader, nil for one that accepts.
	leader func(from controlstore.ServerID, req controlstore.StatusRequest) controlstore.StatusResponse
	// lacks is an object that the replica does not have.
	lacks controlstore.Digest
	// asked are the requests of relays, and sent all that left the replica for
	// one.
	asked []controlstore.RelayedRequest
	sent  []byte
}

// open starts a replica at address, whose server ID ends in the address's port.
// Its certificate names another host, where the replicas find each other.
func (r *region) open(address string) *home {
	r.t.Helper()
	h := &home{region: r, id: controlstore.ServerID("cp-" + address[strings.LastIndexByte(address, ':')+1:]), ln: peertest.Listen()}
	h.hub = NewHub(HubConfig{Store: h, Logger: slog.New(slog.DiscardHandler)})
	handlers := map[controlstore.Class]controlstore.Handler{}
	for _, class := range Classes() {
		handlers[class] = func(ctx context.Context, pc *controlstore.PeerConn) {
			pc.Conn = &recorder{Conn: pc.Conn, h: h}
			h.hub.Serve(ctx, pc)
		}
	}
	h.net = peernet.New(peernet.Config{
		Listener: h.ln, TLS: r.pki.Source(r.pki.ReplicaAt(r.t, h.id, string(h.id)+".peers.home.internal")),
		Clock: clock.Real(), PeerClock: clock.Real(), Logger: slog.New(slog.DiscardHandler),
		Authorize: func(p controlstore.PeerIdentity, _ string) error {
			var refused error
			_ = r.View(func(v controlstore.View) { refused = v.RefusesPeer(p) })
			return refused
		},
		Changed: r.Changed, Handlers: peernet.Handlers{controlstore.RoleRelay: handlers},
	})
	h.net.Start()
	r.lead(address, h)
	r.t.Cleanup(h.net.Close)
	return h
}

// lead has an address lead to replicas, to the next one with each connection.
func (r *region) lead(address string, homes ...*home) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.homes[address] = homes
}

// dial connects to the replica at an address.
func (r *region) dial(ctx context.Context, _, address string) (net.Conn, error) {
	r.mu.Lock()
	homes, turn := r.homes[address], r.turns[address]
	r.turns[address]++
	r.mu.Unlock()
	if len(homes) == 0 {
		return nil, fmt.Errorf("nobody listens on %s", address)
	}
	return homes[turn%len(homes)].ln.Dial(ctx)
}

// recorder keeps what a replica sends to relays.
type recorder struct {
	net.Conn
	h *home
}

// Write keeps p and sends it.
func (c *recorder) Write(p []byte) (int, error) {
	c.h.mu.Lock()
	c.h.sent = append(c.h.sent, p...)
	c.h.mu.Unlock()
	return c.Conn.Write(p)
}

// StaleAfter is the bound of these tests.
func (h *home) StaleAfter() time.Duration { return bound }

// Freshness follows hear.
func (h *home) Freshness() (controlstore.Freshness, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.heard.IsZero() {
		return controlstore.Fresh, 0
	}
	age := time.Since(h.heard)
	return controlstore.FreshnessOf(false, age, bound), age
}

// lose has the replica hear from no leader any more.
func (h *home) lose() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.heard = time.Now()
}

// lack has the replica lack an object.
func (h *home) lack(d controlstore.Digest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lacks = d
}

// Content returns an object, unless the replica lacks it.
func (h *home) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	h.mu.Lock()
	lacks := h.lacks == d
	h.mu.Unlock()
	if lacks {
		return controlstore.Object{}, fmt.Errorf("%w: content %s", controlstore.ErrNotFound, d)
	}
	return h.region.Content(ctx, d)
}

// answer sets what the leader answers relays.
func (h *home) answer(leader func(controlstore.ServerID, controlstore.StatusRequest) controlstore.StatusResponse) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.leader = leader
}

// SendStatus passes a request on to the leader of this test.
func (h *home) SendStatus(_ context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
	if kind != controlstore.StatusRelayed {
		return nil, fmt.Errorf("a status request of kind %q", kind)
	}
	var r controlstore.RelayedRequest
	if err := json.Unmarshal(payload, &r); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.asked = append(h.asked, r)
	leader := h.leader
	h.mu.Unlock()
	if leader == nil {
		return nil, nil
	}
	resp := leader(r.Relay, r.Request)
	if resp.Code == noLeader {
		return nil, controlstore.NotLeader("")
	}
	return resp.Answer()
}

// noLeader is what a leader of these tests answers that is not there.
const noLeader = "no leader"

// reports returns the status reports of relays that reached the leader.
func (h *home) reports() []controlstore.ReplicaStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []controlstore.ReplicaStatus
	for _, r := range h.asked {
		if r.Request.Replica != nil {
			out = append(out, *r.Request.Replica)
		}
	}
	return out
}

// outlet returns everything that the replica sent to relays.
func (h *home) outlet() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.sent)
}

// logbook keeps the lines of a log.
type logbook struct {
	mu   sync.Mutex
	text strings.Builder
}

// Write keeps a line.
func (l *logbook) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

// lines returns the lines that hold every one of the words.
func (l *logbook) lines(words ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for line := range strings.Lines(l.text.String()) {
		if !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(line, w) }) {
			out = append(out, line)
		}
	}
	return out
}

// relay is a relay of these tests.
type relay struct {
	*Store
	dir  string
	logs logbook

	mu       sync.Mutex
	settings feed.Settings
	halts    []*controlstore.HaltError
}

// set changes the settings.
func (r *relay) set(s feed.Settings) {
	r.mu.Lock()
	r.settings = s
	r.mu.Unlock()
	r.Restart()
}

// halted returns the reasons for which the relay halted.
func (r *relay) halted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, h := range r.halts {
		out = append(out, h.Reason)
	}
	return out
}

// relay starts the relay id, which asks the replicas at peers, in the directory
// dir, a new one for "". change, when set, changes its configuration.
func (r *region) relay(id controlstore.ServerID, dir string, change func(*StoreConfig), peers ...string) *relay {
	r.t.Helper()
	if dir == "" {
		dir = r.t.TempDir()
	}
	out := &relay{dir: dir, settings: feed.Settings{Peers: peers}}
	cfg := StoreConfig{
		ServerID: id, BinaryVersion: controlstoretest.StoreVersion().String(), Dir: dir, TLS: r.pki.Source(r.pki.Relay(r.t, id)), Dial: r.dial,
		Logger: slog.New(slog.NewTextHandler(&out.logs, nil)),
		Settings: func() feed.Settings {
			out.mu.Lock()
			defer out.mu.Unlock()
			return out.settings
		},
		OnHalt: func(h *controlstore.HaltError) {
			out.mu.Lock()
			defer out.mu.Unlock()
			out.halts = append(out.halts, h)
		},
		// The replicas are asked in the order of their addresses.
		Random: func() float64 { return 1 - 1e-9 },
	}
	if change != nil {
		change(&cfg)
	}
	var err error
	if out.Store, err = OpenStore(cfg); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = out.Shutdown(context.Background()) })
	synctest.Wait()
	return out
}

// loads waits until the relay has a state.
func (r *region) loads(rel *relay) {
	r.t.Helper()
	select {
	case <-rel.Ready():
	case <-time.NewTimer(time.Minute).C:
		r.t.Fatalf("the relay has no state after a minute: %s", rel.Waiting())
	}
	synctest.Wait()
}

// record returns the value of a record of a relay, "" for none.
func (r *relay) record(bucket, key string) string {
	var out string
	_ = r.View(func(v controlstore.View) {
		rec, _ := v.Record(bucket, key)
		out = string(rec.Value)
	})
	return out
}

// held lets so many bytes through that replicas send, and holds back the rest.
type held struct {
	*region
	after int

	mu  sync.Mutex
	got int
}

// dial connects to a replica.
func (h *held) dial(ctx context.Context, network, address string) (net.Conn, error) {
	c, err := h.region.dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return &heldConn{Conn: c, h: h, over: make(chan struct{})}, nil
}

// passed returns how many bytes got through.
func (h *held) passed() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.got
}

// heldConn is a connection of a held.
type heldConn struct {
	net.Conn
	h    *held
	once sync.Once
	over chan struct{}
}

// Read waits for the end of the connection once enough got through.
func (c *heldConn) Read(p []byte) (int, error) {
	c.h.mu.Lock()
	full := c.h.got >= c.h.after
	c.h.mu.Unlock()
	if full {
		<-c.over
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(p)
	c.h.mu.Lock()
	c.h.got += n
	c.h.mu.Unlock()
	return n, err
}

// Close ends the connection.
func (c *heldConn) Close() error {
	c.once.Do(func() { close(c.over) })
	return c.Conn.Close()
}

// isNotFound reports whether err says that something is not there.
func isNotFound(err error) bool { return errors.Is(err, controlstore.ErrNotFound) }

// sight returns what the relay id sees now.
func (r *region) sight(id controlstore.ServerID, named ...string) *sight {
	r.t.Helper()
	var out feed.Sight
	var err error
	_ = r.View(func(v controlstore.View) { out, err = Look(v, id, named, nil) })
	if err != nil {
		r.t.Fatal(err)
	}
	return out.(*sight)
}
