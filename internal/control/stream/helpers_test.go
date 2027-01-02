// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/capin"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/control/regional"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate/aggregatetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Cluster and Environment of the tests' Nodes.
const (
	prod  = "prod"
	other = "other"
	live  = "live"
)

// waitBound bounds every wait for another goroutine.
const waitBound = 30 * time.Second

// testStart is when every test starts.
func testStart() time.Time { return time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC) }

// waitFor polls cond until it holds or waitBound passes.
func waitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitBound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		pause := time.NewTimer(time.Millisecond)
		<-pause.C
	}
}

// newKey returns a P-256 key.
func newKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// must returns v, or fails the test with err.
func must[T any](v T, err error) func(t testing.TB) T {
	return func(t testing.TB) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// code returns an error's RZ code.
func code(err error) string {
	c, _ := errcode.CodeOf(err)
	return c
}

// limits are enrollment limits a test changes.
type limits struct {
	mu         sync.Mutex
	cap, quota int
}

func (l *limits) set(nodes, quota int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cap, l.quota = nodes, quota
}

// NodeCap returns the cap of every Cluster.
func (l *limits) NodeCap(string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cap
}

// MintingQuota returns the quota of every Cluster.
func (l *limits) MintingQuota(string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.quota
}

// deployment is a Ruralz Control deployment: replicas with a Control Store
// each, to all of which the leader's entries apply in order.
type deployment struct {
	t      testing.TB
	clk    *clocktest.Fake
	limits *limits
	root   *ecdsa.PrivateKey
	kek    *keys.KEK

	mu       sync.Mutex
	replicas []*replica
	leader   *replica
	stopLead func()
	// epoch is the storeEpoch, sequences the last assignmentSeq of each
	// Cluster and promotions its last promotionSeq.
	epoch                 uint64
	sequences, promotions map[string]uint64
}

// replica is one replica: its Control Store, its Control Stream service and
// the 8091 server in front of it. A regional relay is one too, whose store is a
// mirror and whose keys are nil.
type replica struct {
	d     *deployment
	id    controlstore.ServerID
	store *replicaStore
	keys  *keys.Custodian
	ca    *pki.Authority
	meter *aggregate.Registry
	// reads is the meter's clock: a collection follows the last one only
	// after a while, which must not pass for the replica.
	reads *clocktest.Fake
	s     *Service
	logs  *logBuffer
	// addr is the 8091 address, and names what its certificate says: a Cluster of a
	// regional relay, "" for a replica.
	addr, names string
	// stop stops the service and its server.
	stop func()
}

// replicaStore is a replica's Control Store as the raft store behaves.
type replicaStore struct {
	*controlstoretest.Store
	d  *deployment
	id controlstore.ServerID
	// mirror is the state of a regional relay, nil on a replica. Store holds the
	// relay's content then.
	mirror *controlstore.Mirror

	mu        sync.Mutex
	freshness controlstore.Freshness
	// lagging holds the entries back that the replica has not applied, and
	// cut fails its status forwarding.
	lagging, cut bool
	held         []controlstore.Proposal
	// delayed holds up the status-forwarding requests of a kind on their
	// way until its channel closes, and waiting counts those held up.
	delayed map[string]chan struct{}
	waiting int
	// sent counts the status-forwarding requests by kind, answered those
	// that were answered or failed, and read the reads of each content.
	sent, answered map[string]int
	read           map[controlstore.Digest]int
	// said is what the leader answers to a kind of request in the place of
	// its service, as one of another release does.
	said map[string]string
	// stalled holds up the reads of a content until its channel closes.
	stalled map[controlstore.Digest]chan struct{}
	// before runs before each View when it is set, and between before the next
	// proposal, once.
	before, between atomic.Pointer[func()]
}

// View reads the replica's state.
func (s *replicaStore) View(fn func(controlstore.View)) error {
	if before := s.before.Load(); before != nil {
		(*before)()
	}
	if s.mirror != nil {
		s.mirror.View(fn)
		return nil
	}
	return s.Store.View(fn)
}

// Changed returns a channel closed once the state changes.
func (s *replicaStore) Changed() <-chan struct{} {
	if s.mirror != nil {
		return s.mirror.Changed()
	}
	return s.Store.Changed()
}

// peer returns who the replica is to the leader.
func (s *replicaStore) peer() controlstore.PeerIdentity {
	if s.mirror != nil {
		return controlstore.PeerIdentity{Role: controlstore.RoleRelay, ServerID: s.id}
	}
	return controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: s.id}
}

// Content reads content.
func (s *replicaStore) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	s.mu.Lock()
	s.read[d]++
	stalled := s.stalled[d]
	s.mu.Unlock()
	if stalled != nil {
		select {
		case <-stalled:
		case <-ctx.Done():
			return controlstore.Object{}, ctx.Err()
		}
	}
	return s.Store.Content(ctx, d)
}

// stall holds up the reads of a content until it is released.
func (s *replicaStore) stall(d controlstore.Digest) (release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := make(chan struct{})
	s.stalled = map[controlstore.Digest]chan struct{}{d: c}
	return func() { close(c) }
}

// reads returns how often the replica read a content.
func (s *replicaStore) reads(d controlstore.Digest) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read[d]
}

// ServerID returns the replica's ID.
func (s *replicaStore) ServerID() controlstore.ServerID { return s.id }

// Freshness returns what the test set.
func (s *replicaStore) Freshness() (controlstore.Freshness, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.freshness, 0
}

// setFreshness makes the replica fresh or stale.
func (s *replicaStore) setFreshness(f controlstore.Freshness) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.freshness = f
}

// setCut makes the replica's status forwarding fail, or work again.
func (s *replicaStore) setCut(cut bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cut = cut
}

// leaderSays has the leader answer each request of a kind from this replica
// with the JSON document answer.
func (s *replicaStore) leaderSays(kind, answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.said = map[string]string{kind: answer}
}

// delay holds up the replica's requests of a kind on their way to the
// leader, as a slow network does, until it is released. held reports
// whether one is under way.
func (s *replicaStore) delay(kind string) (held func() bool, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := make(chan struct{})
	s.delayed = map[string]chan struct{}{kind: c}
	held = func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.waiting > 0
	}
	return held, func() { close(c) }
}

// arrive returns once a request of a kind reached the leader.
func (s *replicaStore) arrive(ctx context.Context, kind string) error {
	s.mu.Lock()
	c := s.delayed[kind]
	if c == nil {
		s.mu.Unlock()
		return nil
	}
	s.waiting++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.waiting--
	}()
	select {
	case <-c:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// requests returns how many requests of a kind the replica sent, the one
// under way included: what it asks for may be done before its answer is
// back, and a test that then checks that no other follows must not take it
// for one.
func (s *replicaStore) requests(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent[kind]
}

// answers returns how many requests of a kind the replica had answered or
// failed.
func (s *replicaStore) answers(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.answered[kind]
}

// MayServe applies the fencing rule as the raft store does.
func (s *replicaStore) MayServe(a controlstore.Assignment, nodeHasActive bool) bool {
	var accepted, latest bool
	_ = s.View(func(v controlstore.View) {
		accepted = v.Accepted(a)
		la, ok := v.LatestAssignment(a.Cluster)
		latest = ok && la.Fence == a.Fence
	})
	f, _ := s.Freshness()
	return accepted && s.HasContent(a.Digest) && controlstore.MayServeAssignment(f, latest, nodeHasActive)
}

// Propose commits a proposal on every replica; only the leader may.
func (s *replicaStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if between := s.between.Swap(nil); between != nil {
		(*between)()
	}
	s.d.mu.Lock()
	defer s.d.mu.Unlock()
	if s.d.leader == nil || s.d.leader.id != s.id {
		return controlstore.Result{}, controlstore.NotLeader("")
	}
	return s.d.apply(ctx, s, p)
}

// maxFrame is what a status-forwarding frame of 8092 holds, its envelope
// apart.
const maxFrame = 63 << 10

// SendStatus asks the leader's service.
func (s *replicaStore) SendStatus(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	cut, said := s.cut, s.said[kind]
	s.sent[kind]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.answered[kind]++
	}()
	if len(payload) > maxFrame {
		return nil, fmt.Errorf("a %s of %d bytes does not fit a frame", kind, len(payload))
	}
	if err := s.arrive(ctx, kind); err != nil {
		return nil, err
	}
	s.d.mu.Lock()
	leader := s.d.leader
	s.d.mu.Unlock()
	if cut || leader == nil {
		return nil, controlstore.NotLeader("")
	}
	if said != "" {
		return json.RawMessage(said), nil
	}
	raw, err := leader.s.Status()[kind].Answer(ctx, s.peer(), payload)
	if err == nil && len(raw) > maxFrame {
		return nil, fmt.Errorf("an answer to %s of %d bytes does not fit a frame", kind, len(raw))
	}
	return raw, err
}

// apply applies an entry to every replica that does not lag, and feeds the
// regional relays; d.mu is held.
func (d *deployment) apply(ctx context.Context, from *replicaStore, p controlstore.Proposal) (controlstore.Result, error) {
	var res controlstore.Result
	var err error
	defer func() {
		for _, r := range d.replicas {
			r.feed()
		}
	}()
	for _, r := range d.replicas {
		if r.store.mirror != nil {
			continue
		}
		r.store.mu.Lock()
		if r.store.lagging {
			r.store.held = append(r.store.held, p)
			r.store.mu.Unlock()
			continue
		}
		r.store.mu.Unlock()
		got, gotErr := r.store.Store.Propose(ctx, p)
		if r.store == from {
			res, err = got, gotErr
		}
	}
	return res, err
}

// feed gives a regional relay the state of its Clusters as the first replica has
// it, as the relay feed does. One that lags or is not on record keeps what it has. It
// runs wherever an entry commits, which may be a goroutine of the service, so it ends
// no test, and the fuzz targets, which have no relay, commit entries too.
func (r *replica) feed() {
	r.store.mu.Lock()
	lagging := r.store.lagging
	r.store.mu.Unlock()
	if r.store.mirror == nil || lagging {
		return
	}
	var items []controlstore.Item
	var at controlstore.Position
	var failed error
	_ = r.d.replicas[0].store.Store.View(func(v controlstore.View) {
		if _, ok := v.Relay(r.id); !ok {
			return
		}
		sight, err := regional.Look(v, r.id, nil, nil)
		if err != nil {
			failed = err
			return
		}
		at, items = v.Position(), append(items, controlstore.Item{Scope: sight.Clusters()})
		sight.Whole(v, func(it controlstore.Item) {
			it, ok, err := sight.Pass(it, "")
			if ok {
				items = append(items, it)
			}
			failed = cmp.Or(failed, err)
		})
	})
	if failed == nil && items != nil {
		_, failed = r.store.mirror.Load(at, items, false)
	}
	if failed != nil {
		r.d.t.Errorf("feed relay %s: %v", r.id, failed)
	}
}

// pass lets whole report intervals pass as they do: every replica reports
// in each, and the Nodes of the links beat.
func (d *deployment) pass(intervals int, links ...*link) {
	d.t.Helper()
	for range intervals {
		before := make([]int, len(d.replicas))
		for i, r := range d.replicas {
			before[i] = r.store.answers(kindReport)
		}
		d.clk.Advance(reportInterval)
		for i, r := range d.replicas {
			waitFor(d.t, "a report", func() bool { return r.store.answers(kindReport) > before[i] })
		}
		for _, l := range links {
			l.sync()
		}
	}
}

// lag holds the entries that commit from now on back from the replica.
func (r *replica) lag() {
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	r.store.lagging = true
}

// catchUp applies the entries the replica lacks.
func (r *replica) catchUp() {
	r.d.mu.Lock()
	defer r.d.mu.Unlock()
	r.store.mu.Lock()
	held := r.store.held
	r.store.lagging, r.store.held = false, nil
	r.store.mu.Unlock()
	for _, p := range held {
		_, _ = r.store.Store.Propose(context.Background(), p)
	}
	r.feed()
}

// commit commits ops as one entry, whoever leads.
func (d *deployment) commit(ops ...controlstore.Op) {
	d.t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	from := d.replicas[0].store
	if d.leader != nil {
		from = d.leader.store
	}
	if _, err := d.apply(context.Background(), from, controlstore.Proposal{Ops: ops}); err != nil {
		d.t.Fatalf("commit: %v", err)
	}
}

// put commits a record.
func (d *deployment) put(bucket, key string, rec any) {
	d.t.Helper()
	d.commit(must(fleet.Put(bucket, key, rec, controlstore.Cond{}))(d.t))
}

// remove deletes a record.
func (d *deployment) remove(bucket, key string) {
	d.t.Helper()
	d.commit(controlstore.Delete{Bucket: bucket, Key: key})
}

// options adjust a deployment.
type options struct {
	replicas int
	// relays has the Clusters of each regional relay, which follow the replicas in
	// deployment.replicas.
	relays [][]string
	// relayAccounts verifies service account tokens on the relays, nil as accounts
	// does.
	relayAccounts Accounts
	// revocations are the replicas' feeds, one shared by all.
	revocations fleet.Revocations
	// accounts verifies service account tokens, nil none.
	accounts  Accounts
	onRetired func(signed.Envelope)
	// kept returns the retirement record a replica starts with, nil for
	// none.
	kept func(r *replica) *signed.Envelope
	// tracer records the spans of the RPCs, nil none.
	tracer Tracer
	// bare leaves out the trust root, the anchor set and the Clusters.
	bare bool
	// version is the Control Store version, empty for one that has everything.
	version string
}

// store returns the Control Store of a replica.
func (o options) store(t testing.TB, clk *clocktest.Fake) *controlstoretest.Store {
	t.Helper()
	if o.version == "" {
		return controlstoretest.New(clk)
	}
	return controlstoretest.NewAt(clk, must(controlstore.ParseVersion(o.version))(t))
}

// deploy starts a deployment whose first replica leads.
func deploy(t testing.TB, o options) *deployment {
	t.Helper()
	kek := make([]byte, keys.KEKSize)
	if _, err := rand.Read(kek); err != nil {
		t.Fatal(err)
	}
	d := &deployment{
		t: t, clk: clocktest.New(testStart()), limits: &limits{cap: 100, quota: 100}, root: newKey(t), kek: must(keys.NewKEK(kek))(t),
		sequences: map[string]uint64{}, promotions: map[string]uint64{},
	}
	for i := range max(o.replicas, 1) {
		r := &replica{d: d, id: controlstore.ServerID(fmt.Sprintf("01JREPLICA%016d", i)), logs: &logBuffer{}}
		r.store = &replicaStore{Store: o.store(t, d.clk), d: d, id: r.id, freshness: controlstore.Fresh, sent: map[string]int{}, answered: map[string]int{}, read: map[controlstore.Digest]int{}}
		r.keys = must(keys.New(keys.Options{Store: r.store, KEK: d.kek, Clock: d.clk}))(t)
		r.ca = pki.New(r.store, r.keys, d.clk, string(r.id))
		d.replicas = append(d.replicas, r)
	}
	d.leader = d.replicas[0]
	first := d.replicas[0]
	if err := first.ca.Bootstrap(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !o.bare {
		if err := first.keys.PinRoot(t.Context(), &d.root.PublicKey, nil); err != nil {
			t.Fatal(err)
		}
		d.anchor(d.root, testStart().Add(-time.Hour), testStart().Add(-time.Hour))
		d.define(prod)
		d.define(other)
	}
	for i, clusters := range o.relays {
		d.relay(i, clusters)
	}
	d.leader = nil
	for _, r := range d.replicas {
		r.start(o)
	}
	// Run reads when it began, then arms the first timers: once they stand, the
	// clock may move.
	ctx, cancel := context.WithTimeout(context.Background(), waitBound)
	defer cancel()
	if err := d.clk.BlockUntilAllDue(ctx, testStart().Add(tickInterval), len(d.replicas)); err != nil {
		t.Fatalf("a replica does not run: %v", err)
	}
	d.lead(first)
	t.Cleanup(func() {
		d.lead(nil)
		for _, r := range d.replicas {
			r.stop()
			if t.Failed() {
				t.Logf("%s knows %+v and logged:\n%s", r.id, r.s.local.list(""), r.logs.text())
			}
		}
	})
	return d
}

// anchor accepts an anchor set root signs, of a version and storeEpoch, with
// the leader's online key.
func (d *deployment) anchor(root *ecdsa.PrivateKey, version, epoch time.Time) signed.AnchorSet {
	d.t.Helper()
	t, r := d.t, d.replicas[0]
	online := must(r.keys.EnsureOnlineKey(t.Context(), nil))(t)
	ca := must(r.ca.CA(pki.KindServer))(t)
	set := signed.AnchorSet{
		Version: signed.Time{Time: version}, StoreEpoch: signed.Time{Time: epoch}, OnlineKeys: []signed.OnlineKey{online},
		ServerCAFingerprint: pki.Fingerprint(ca),
	}
	env := must(signed.Sign(t.Context(), signed.KeySigner{Key: root}, set))(t)
	if _, err := r.keys.AcceptAnchorSet(t.Context(), env, nil); err != nil {
		t.Fatal(err)
	}
	if opened := must(set.StoreEpoch.Nanos())(t); opened != d.epoch {
		// Every sequence starts again in a new epoch.
		d.epoch = opened
		clear(d.sequences)
		clear(d.promotions)
	}
	return set
}

// rotateRoot has the trust root sign the link to a new one, which it
// returns.
func (d *deployment) rotateRoot() *ecdsa.PrivateKey {
	d.t.Helper()
	next := newKey(d.t)
	link := must(signed.Sign(context.Background(), signed.KeySigner{Key: d.root}, signed.RootLink{
		Version: signed.Time{Time: d.clk.Now()}, PreviousKeyID: must(signed.KeyID(&d.root.PublicKey))(d.t),
		RootKey: must(signed.PublicKeyDER(&next.PublicKey))(d.t),
	}))(d.t)
	if err := d.replicas[0].keys.AcceptRootLink(context.Background(), link, nil); err != nil {
		d.t.Fatal(err)
	}
	return next
}

// define defines a Cluster of the Environment live.
func (d *deployment) define(cluster string) {
	d.t.Helper()
	d.put(fleet.BucketClusters, cluster, fleet.Cluster{Name: cluster, Spec: v1alpha1.ClusterSpec{Environment: live}, At: d.clk.Now()})
}

// lead makes a replica lead, nil for none, and waits until it does.
func (d *deployment) lead(r *replica) {
	d.t.Helper()
	d.mu.Lock()
	old, stop := d.leader, d.stopLead
	d.leader, d.stopLead = nil, nil
	d.mu.Unlock()
	if stop != nil {
		stop()
		if err := old.meter.Unlead(catalog.ControlLeaderFamilies()...); err != nil {
			d.t.Fatal(err)
		}
	}
	if r == nil {
		return
	}
	if err := r.meter.Lead(catalog.ControlLeaderFamilies()...); err != nil {
		d.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	d.mu.Lock()
	d.leader = r
	d.stopLead = func() { cancel(); <-done }
	d.mu.Unlock()
	go func() {
		defer close(done)
		r.s.Lead(ctx)
	}()
	waitFor(d.t, "a leader", func() bool { return r.s.term.Load() != nil })
}

// relay adds the regional relay i of some Clusters to the deployment.
func (d *deployment) relay(i int, clusters []string) {
	d.t.Helper()
	r := &replica{d: d, id: controlstore.ServerID(fmt.Sprintf("01JRE1AY%018d", i)), logs: &logBuffer{}}
	r.store = &replicaStore{
		Store: controlstoretest.New(d.clk), d: d, id: r.id, mirror: controlstore.NewMirror(controlstore.Known{}), freshness: controlstore.Fresh,
		sent: map[string]int{}, answered: map[string]int{}, read: map[controlstore.Digest]int{},
	}
	r.ca = pki.New(r.store, nil, d.clk, string(r.id))
	d.replicas = append(d.replicas, r)
	d.enlist(r, clusters...)
}

// enlist puts a regional relay on record for some Clusters, whether it is or not.
func (d *deployment) enlist(r *replica, clusters ...string) {
	d.t.Helper()
	d.put(controlstore.BucketRelays, string(r.id), controlstore.Relay{ServerID: r.id, Address: "relay.example:8091", Clusters: clusters, JoinedAt: d.clk.Now()})
}

// dismiss takes a regional relay off the record.
func (d *deployment) dismiss(r *replica) {
	d.t.Helper()
	d.remove(controlstore.BucketRelays, string(r.id))
}

// certified returns an 8091 certificate of the replica for a CSR.
func (r *replica) certified(csr []byte) []byte {
	r.d.t.Helper()
	if r.store.mirror == nil {
		return must(r.ca.IssueServer(csr, "127.0.0.1"))(r.d.t)
	}
	var clusters []string
	r.d.view(func(v controlstore.View) {
		rec, _ := v.Relay(r.id)
		clusters = rec.Clusters
	})
	r.names = clusters[0]
	return must(r.d.replicas[0].ca.IssueRelayServer(csr, string(r.id), "127.0.0.1", clusters))(r.d.t)
}

// start starts the replica's service and its 8091 server.
func (r *replica) start(o options) {
	t, d := r.d.t, r.d
	t.Helper()
	codes := []string{}
	for _, c := range errcode.All() {
		codes = append(codes, c.ID)
	}
	r.reads = clocktest.New(d.clk.Now())
	r.meter = must(aggregate.New(aggregate.Options{
		Clock: r.reads, Stripes: 1, Codes: codes, Families: catalog.ControlFamilies(), LeaderOnly: catalog.ControlLeaderFamilies(),
	}))(t)
	so := Options{
		Store: r.store, CA: r.ca, Limits: func() Limits { return d.limits }, Clock: d.clk,
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), Meter: r.meter,
		Tracer: o.tracer, Revocations: o.revocations, Accounts: o.accounts, OnRetired: o.onRetired, Rand: func() float64 { return 1 },
		Relay: r.store.mirror != nil,
	}
	if so.Relay && o.relayAccounts != nil {
		so.Accounts = o.relayAccounts
	}
	r.s = must(New(so))(t)
	if o.kept != nil {
		if record := o.kept(r); record != nil {
			r.s.Retire(*record)
		}
	}
	key := newKey(t)
	csr := must(x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key))(t)
	leaf := r.certified(csr)
	ca := must(r.ca.CA(pki.KindServer))(t)
	mux := http.NewServeMux()
	mux.Handle(r.s.Handler())
	protos := new(http.Protocols)
	protos.SetHTTP2(true)
	srv := &http.Server{
		Handler: controlstream.RequireUnexpired(d.clk.Now, mux), Protocols: protos, HTTP2: controlstream.HTTP2(), ReadHeaderTimeout: 10 * time.Second,
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelDebug),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, NextProtos: []string{tlsconf.ProtoH2}, Certificates: []tls.Certificate{{Certificate: [][]byte{leaf, ca.Raw}, PrivateKey: key}},
			ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: must(r.ca.Pool(pki.KindNode))(t), Time: d.clk.Now,
		},
	}
	ln := must(new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0"))(t)
	r.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = srv.ServeTLS(ln, "", "") })
	wg.Go(func() { r.s.Run(ctx) })
	r.stop = sync.OnceFunc(func() {
		_ = srv.Close()
		cancel()
		wg.Wait()
	})
}

// revision records a Revision of the resources, signed, and returns its
// digest.
func (d *deployment) revision(resources ...string) controlstore.Digest {
	d.t.Helper()
	o := controlstore.Object{
		Kind: controlstore.KindRevision, Format: canonical.Format,
		Data: []byte(`{"format":"` + canonical.Format + `","resources":[` + strings.Join(resources, ",") + `]}`),
	}
	for _, r := range d.replicas {
		if err := r.store.PutContent(context.Background(), o); err != nil {
			d.t.Fatal(err)
		}
	}
	d.commit(controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: live, Digest: o.Digest(), RecordedAt: d.clk.Now()}})
	d.sign(o.Digest())
	return o.Digest()
}

// sign signs a recorded Revision with the active online key.
func (d *deployment) sign(digest controlstore.Digest) {
	d.t.Helper()
	signer := must(d.replicas[0].keys.Signer())(d.t)
	id := must(signed.KeyID(signer.Public()))(d.t)
	env := must(signed.Sign(context.Background(), signer, signed.Revision{Digest: digest.String(), Environment: live, KeyID: id, Time: signed.Time{Time: d.clk.Now()}}))(d.t)
	d.put(fleet.BucketRevisionSignatures, fleet.Key(live, digest.String()), env)
}

// upstream returns the canonical form of an Upstream whose endpoint names
// its version and pads it to size bytes.
func upstream(name, version string, size int) string {
	return `{"kind":"Upstream","metadata":{"name":"` + name + `"},"spec":{"endpoints":[{"address":"` + version + strings.Repeat("x", size) + `:80"}]}}`
}

// assign accepts the next assignment of a Revision to a Cluster and returns
// its reference; it delivers nothing yet.
func (d *deployment) assign(cluster string, digest controlstore.Digest, rollout string) fleet.AssignmentRef {
	d.t.Helper()
	d.sequences[cluster]++
	seq := d.sequences[cluster]
	env := must(signed.Sign(context.Background(), must(d.replicas[0].keys.Signer())(d.t), signed.Assignment{
		Cluster: cluster, Environment: live, Digest: digest.String(), RolloutID: rollout, StoreEpoch: signed.TimeOf(d.epoch), AssignmentSeq: seq,
	}))(d.t)
	d.commit(controlstore.Assign{Assignment: controlstore.Assignment{
		Cluster: cluster, Environment: live, Digest: digest, RolloutID: rollout, Fence: controlstore.Fence{Epoch: d.epoch, Seq: seq},
		Signed: must(json.Marshal(env))(d.t),
	}})
	return fleet.AssignmentRef{Epoch: d.epoch, Seq: seq, Digest: digest}
}

// deliver assigns a Revision to every Node of a Cluster at once.
func (d *deployment) deliver(cluster string, digest controlstore.Digest) fleet.AssignmentRef {
	d.t.Helper()
	ref := d.assign(cluster, digest, "")
	d.serve(fleet.Delivery{Cluster: cluster, Target: ref.Seq})
	return ref
}

// serve commits a Cluster's delivery.
func (d *deployment) serve(v fleet.Delivery) {
	d.t.Helper()
	v.Environment, v.Epoch = live, d.epoch
	d.put(fleet.BucketDeliveries, v.Cluster, v)
}

// promote promotes a Revision in a Cluster.
func (d *deployment) promote(cluster string, digest controlstore.Digest) {
	d.t.Helper()
	d.promotions[cluster]++
	seq := d.promotions[cluster]
	env := must(signed.Sign(context.Background(), must(d.replicas[0].keys.Signer())(d.t), signed.Promotion{
		Cluster: cluster, PromotedDigest: digest.String(), StoreEpoch: signed.TimeOf(d.epoch), PromotionSeq: seq,
	}))(d.t)
	d.commit(controlstore.Promote{Promotion: controlstore.Promotion{
		Cluster: cluster, PromotedDigest: digest, Fence: controlstore.Fence{Epoch: d.epoch, Seq: seq}, Signed: must(json.Marshal(env))(d.t),
	}})
}

// rootChain returns the trust root's chain of a view.
func (r *replica) rootChain(v controlstore.View) (signed.RootChain, bool, error) {
	return keys.RootChainOf(v)
}

// view runs fn on the first replica's Control Store.
func (d *deployment) view(fn func(controlstore.View)) { _ = d.replicas[0].store.View(fn) }

// audits returns the committed audit entries of an action.
func (d *deployment) audits(action string) []audit.Entry {
	d.t.Helper()
	var out []audit.Entry
	d.view(func(v controlstore.View) {
		for _, e := range v.AuditEntries() {
			var a audit.Entry
			if err := json.Unmarshal(e.Data, &a); err != nil {
				d.t.Fatal(err)
			}
			if a.Action == action {
				out = append(out, a)
			}
		}
	})
	return out
}

// gathered waits until the leader gathered as many kinds of events for the
// audit log, and lets the time pass after which it records them.
func (d *deployment) gathered(kinds int) {
	d.t.Helper()
	waitFor(d.t, "the leader to hear of the events", func() bool {
		a := d.leader.s.term.Load().audits
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.order) == kinds
	})
	d.clk.Advance(auditInterval + tickInterval)
}

// record returns a Node's record.
func (d *deployment) record(id string) fleet.Node {
	d.t.Helper()
	var n fleet.Node
	var err error
	d.view(func(v controlstore.View) { n, _, _, err = fleet.Get[fleet.Node](v, fleet.BucketNodes, id) })
	if err != nil {
		d.t.Fatal(err)
	}
	return n
}

// changed returns the index at which a Node's record changed last.
func (d *deployment) changed(n *scripted) uint64 {
	d.t.Helper()
	var index uint64
	d.view(func(v controlstore.View) { index = modified(v, fleet.BucketNodes, n.id.NodeID) })
	return index
}

// series returns the value of one series of a replica, and whether it is
// exported; labels are its values in catalog order.
func (r *replica) series(name string, labels ...string) (float64, bool) {
	r.d.t.Helper()
	// A collection within the reuse window repeats the last one.
	r.reads.Advance(aggregate.ReuseWindow)
	v, ok, err := aggregatetest.Value(context.Background(), r.meter, name, labels...)
	if err != nil {
		r.d.t.Fatal(err)
	}
	return v, ok
}

// value returns the value of a series that must be exported.
func (r *replica) value(name string, labels ...string) float64 {
	r.d.t.Helper()
	v, ok := r.series(name, labels...)
	if !ok {
		r.d.t.Fatalf("%s%v is not exported", name, labels)
	}
	return v
}

// counts waits until a counter of a replica reaches want, and fails once it
// is above: what counts often follows what the test waited for before.
func (r *replica) counts(want float64, name string, labels ...string) {
	r.d.t.Helper()
	waitFor(r.d.t, fmt.Sprintf("%s%v to reach %v", name, labels, want), func() bool {
		v, _ := r.series(name, labels...)
		return v >= want
	})
	if got := r.value(name, labels...); got != want {
		r.d.t.Errorf("%s%v = %v, want %v", name, labels, got, want)
	}
}

// logBuffer holds a replica's process log.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

// Write appends a record.
func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// text returns the log.
func (l *logBuffer) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// count returns how many records hold a text.
func (l *logBuffer) count(text string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.b.String(), text)
}

// newNodeID returns a node.id.
func newNodeID(t testing.TB) string {
	t.Helper()
	return must(ulid.New(testStart(), rand.Reader))(t).String()
}

// client returns a transport client of a replica; cert is nil for a Node
// without a certificate. It takes the certificate of any regional relay, as a Node
// of a release before regional relays does, so that the relay itself answers.
func (r *replica) client(cert *tls.Certificate) *controlstream.Client {
	t := r.d.t
	t.Helper()
	ca := must(r.ca.CA(pki.KindServer))(t)
	o := controlstream.ClientOptions{
		Address: r.addr, ServerCAs: func() []string { return []string{capin.Fingerprint(ca.Raw)} }, Cluster: func() string { return r.names }, Clock: r.d.clk,
	}
	if cert != nil {
		o.Certificate = func() (*tls.Certificate, error) { return cert, nil }
	}
	return must(controlstream.NewClient(o))(t)
}
