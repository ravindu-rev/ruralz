// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// prod is the Cluster and env the Environment most tests use, and
	// issuer an identity provider.
	prod   = "prod-eu"
	env    = "prod"
	issuer = "https://idp.example"
	// canonicalFormat is the format of a Revision's content.
	canonicalFormat = "ruralz.canonical.v1"
)

// t0 is when the tests begin.
func t0() time.Time { return time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC) }

// operator is who adds entries in the tests.
func operator() access.Who {
	return access.Who{Actor: audit.Actor{Kind: "user", Name: "sec"}, Role: access.RoleSecurityAdmin, Source: "192.0.2.7"}
}

// logBuffer collects log lines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

// Write implements io.Writer.
func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// count returns how many lines hold every one of some texts.
func (l *logBuffer) count(texts ...string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for line := range strings.Lines(l.b.String()) {
		if !slices.ContainsFunc(texts, func(t string) bool { return !strings.Contains(line, t) }) {
			n++
		}
	}
	return n
}

// holdsAll is the sequence of a Node that acknowledged every entry.
const holdsAll = math.MaxUint64

// liveNodes is what the tests' Nodes report.
type liveNodes struct {
	mu     sync.Mutex
	nodes  map[string]fleet.NodeStatus
	steady time.Time
}

var _ fleet.Live = (*liveNodes)(nil)

// Node implements fleet.Live.
func (l *liveNodes) Node(id string) (fleet.NodeStatus, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, ok := l.nodes[id]
	return n, ok
}

// Nodes implements fleet.Live.
func (l *liveNodes) Nodes(cluster string) []fleet.NodeStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []fleet.NodeStatus
	for _, n := range l.nodes {
		if cluster == "" || n.Cluster == cluster {
			out = append(out, n)
		}
	}
	slices.SortFunc(out, func(a, b fleet.NodeStatus) int { return strings.Compare(a.NodeID, b.NodeID) })
	return out
}

// Steady implements fleet.Live.
func (l *liveNodes) Steady(string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.steady
}

// Changed implements fleet.Live; the feeds do not wait on it.
func (l *liveNodes) Changed() <-chan struct{} { return nil }

// report sets what a Node reports.
func (l *liveNodes) report(n fleet.NodeStatus) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n.Cluster == "" {
		n.Cluster = prod
	}
	l.nodes[n.NodeID] = n
}

// setSteady sets when the replicas last changed.
func (l *liveNodes) setSteady(t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steady = t
}

// onlineKey is an online key of the tests' anchor set.
type onlineKey struct {
	key *ecdsa.PrivateKey
	id  string
}

// newKey returns an online key.
func newKey(t testing.TB) onlineKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := signed.KeyID(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return onlineKey{key: k, id: id}
}

// public returns the anchor set's keys with those online keys.
func public(ks ...onlineKey) map[string]*ecdsa.PublicKey {
	out := map[string]*ecdsa.PublicKey{}
	for _, k := range ks {
		out[k.id] = &k.key.PublicKey
	}
	return out
}

// newCA returns a self-signed CA certificate with a common name, and its
// key.
func newCA(t testing.TB, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	k := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: t0().Add(-time.Hour), NotAfter: t0().Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.key.PublicKey, k.key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, k.key
}

// control is Ruralz Control with one replica, whose feeds the tests drive
// step by step.
type control struct {
	t     testing.TB
	clk   *clocktest.Fake
	store *controlstoretest.Store
	live  *liveNodes
	log   *logBuffer
	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey

	mu     sync.Mutex
	active onlineKey
	sealed error // why no key signs, nil when one does

	*Service
	keep *keeper
}

// newControl returns a leader whose anchor set is a day old, with the
// Cluster prod of the Environment env.
func newControl(t testing.TB) *control {
	t.Helper()
	c := &control{t: t, clk: clocktest.New(t0()), live: &liveNodes{nodes: map[string]fleet.NodeStatus{}, steady: t0()}, log: &logBuffer{}, active: newKey(t)}
	c.ca, c.caKey = newCA(t, "Ruralz Control node CA")
	c.store = controlstoretest.New(c.clk)
	c.openEpoch(t0().Add(-24 * time.Hour))
	c.addCluster(prod, env)
	c.Service = c.replica(c.store)
	c.term()
	return c
}

// replica returns the feeds of a replica that reads and writes store.
func (c *control) replica(store Store) *Service {
	c.t.Helper()
	s, err := New(Options{
		Store: store, ServerID: "control-1", Signer: c.signerOf, NodeCA: func() (*x509.Certificate, error) { return c.ca, nil },
		Live: func() fleet.Live { return c.live }, Clock: c.clk, Logger: slog.New(slog.NewTextHandler(c.log, nil)),
	})
	if err != nil {
		c.t.Fatal(err)
	}
	return s
}

// term begins a leader's term.
func (c *control) term() { c.keep = newKeeper(c.Service) }

// signerOf returns the active online key's signer.
func (c *control) signerOf() (signed.Signer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed != nil {
		return nil, c.sealed
	}
	return signed.KeySigner{Key: c.active.key}, nil
}

// activate makes another online key the active one.
func (c *control) activate(k onlineKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = k
}

// seal takes the online key away, or gives it back for nil.
func (c *control) seal(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sealed = err
}

// commit proposes ops.
func (c *control) commit(ops ...controlstore.Op) {
	c.t.Helper()
	if _, err := c.store.Propose(context.Background(), controlstore.Proposal{Ops: ops}); err != nil {
		c.t.Fatal(err)
	}
}

// put writes a record.
func (c *control) put(bucket, key string, rec any) {
	c.t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	if err != nil {
		c.t.Fatal(err)
	}
	c.commit(op)
}

// openEpoch accepts an anchor set that opens a storeEpoch at a time.
func (c *control) openEpoch(at time.Time) {
	c.t.Helper()
	v := nanos(at)
	c.commit(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: v, Epoch: v, Signed: []byte("{}")}})
}

// addCluster defines a Cluster.
func (c *control) addCluster(name, environment string) {
	c.t.Helper()
	c.put(fleet.BucketClusters, name, fleet.Cluster{Name: name, Spec: v1alpha1.ClusterSpec{Environment: environment}, At: t0()})
}

// work does the leader's work until nothing more is due.
func (c *control) work() {
	c.t.Helper()
	for range 200 {
		if !c.keep.step(context.Background()) {
			return
		}
	}
	c.t.Fatal("the leader's work does not end")
}

// pass advances the clock and lets the leader work.
func (c *control) pass(d time.Duration) {
	c.t.Helper()
	c.clk.Advance(d)
	c.work()
}

// revoke adds an entry and returns it.
func (c *control) revoke(cluster string, i revocation.Item) Entry {
	c.t.Helper()
	e, created, err := c.Create(context.Background(), operator(), cluster, itemJSON(c.t, i), "leaked")
	if err != nil || !created {
		c.t.Fatalf("Create(%s) = %+v, %v, %v, want a new entry", nameOf(i), e, created, err)
	}
	return e
}

// itemJSON encodes an item as a request does.
func itemJSON(t testing.TB, i revocation.Item) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// audits returns the targets of the audit entries of an action, with their
// result when it is a failure.
func (c *control) audits(action string) []string {
	c.t.Helper()
	var out []string
	if err := c.store.View(func(v controlstore.View) {
		for _, a := range v.AuditEntries() {
			var e audit.Entry
			if err := json.Unmarshal(a.Data, &e); err != nil {
				c.t.Fatal(err)
			}
			if e.Action != action {
				continue
			}
			line := e.Actor.Kind + " " + e.Actor.Name + ": " + e.Target
			if e.Result != audit.ResultSuccess {
				line += " (" + e.Result + ")"
			}
			out = append(out, line)
		}
	}); err != nil {
		c.t.Fatal(err)
	}
	return out
}

// records returns the entry records of a Cluster, of every generation, as
// "generation/sequence type".
func (c *control) records(cluster string) []string {
	c.t.Helper()
	var out []string
	if err := c.store.View(func(v controlstore.View) {
		v.Records(bucketEntries, cluster+"/", func(r controlstore.Record) bool {
			_, i, _, content, err := openRecord(r.Value)
			if err != nil {
				c.t.Fatal(err)
			}
			generation, _, _ := strings.Cut(strings.TrimPrefix(r.Key, cluster+"/"), "/")
			out = append(out, fmt.Sprintf("%s/%d %s", generation, content.Sequence, i.Type))
			return true
		})
	}); err != nil {
		c.t.Fatal(err)
	}
	return out
}

// headOf returns the committed head of the feed of Cluster prod.
func (c *control) headOf() headRecord {
	c.t.Helper()
	var h headRecord
	if err := c.store.View(func(v controlstore.View) {
		var ok bool
		var err error
		if h, _, ok, err = fleet.Get[headRecord](v, bucketFeeds, prod); err != nil || !ok {
			c.t.Fatalf("the head of %s = %v, %v", prod, ok, err)
		}
	}); err != nil {
		c.t.Fatal(err)
	}
	return h
}

// shape describes the entries of the copy of Cluster prod as "sequence
// type", sequences counted from the feed's base, and a run as
// "sequence-through collected".
func (c *control) shape() string {
	c.t.Helper()
	f := (*c.feeds.Load())[prod]
	if f == nil || f.err != nil {
		c.t.Fatalf("no feed of %s: %+v", prod, f)
	}
	var parts []string
	for i := range f.recs {
		r := &f.recs[i]
		at := fmt.Sprint(rel(r.seq))
		if r.through != r.seq {
			at += "-" + fmt.Sprint(rel(r.through))
		}
		parts = append(parts, at+" "+string(r.typ))
	}
	return strings.Join(parts, ", ")
}

// base is the last sequence of the filler that begins a feed in the tests'
// first storeEpoch.
func base() uint64 { return sequenceBase(nanos(t0().Add(-24 * time.Hour))) }

// nanos returns a time as the Control Store orders storeEpochs.
func nanos(at time.Time) uint64 { return uint64(at.UnixNano()) }

// rel returns a sequence counted from base, and one before base as it is,
// negated.
func rel(seq uint64) int64 {
	if seq < base() {
		return -int64(seq) //nolint:gosec // G115: the test's few entries.
	}
	return int64(seq - base()) //nolint:gosec // G115: as above.
}

// newer adds an item type of a later version to a feed, as a newer leader
// would.
func (c *control) newer(cluster string) {
	c.t.Helper()
	if err := c.update(context.Background(), cluster, func(ctx context.Context, d *draft) error {
		d.head.Sequence++
		d.moved = true
		seq := d.head.Sequence
		env, err := signed.Sign(ctx, d.signer, d.content(seq, json.RawMessage(`{"type":"passkey","credential":"abc"}`)))
		if err != nil {
			return err
		}
		return d.put(seq, entryRecord{Entry: env, Reason: "leaked", At: d.at, By: operator().Actor})
	}); err != nil {
		c.t.Fatal(err)
	}
}

// revision records a Revision of an Environment whose one Consumer holds
// some API keys and users, and returns its digest.
func (c *control) revision(environment, name string, apiKeys, users []string) controlstore.Digest {
	c.t.Helper()
	keys, basic := []map[string]string{}, []map[string]string{}
	for _, k := range apiKeys {
		keys = append(keys, map[string]string{"name": k, "hash": hashOf(k)})
	}
	for _, u := range users {
		basic = append(basic, map[string]string{"username": u, "passwordHash": "$argon2id$..."}) //nolint:gosec // G101: no hash.
	}
	b, err := json.Marshal(map[string]any{
		"format": canonicalFormat,
		"resources": []any{
			map[string]any{"kind": "Gateway", "metadata": map[string]any{"name": name}, "spec": map[string]any{}},
			map[string]any{"kind": "Consumer", "metadata": map[string]any{"name": "acme"}, "spec": map[string]any{"credentials": map[string]any{"apiKeys": keys, "basic": basic}}},
		},
	})
	if err != nil {
		c.t.Fatal(err)
	}
	o := controlstore.Object{Kind: controlstore.KindRevision, Format: canonicalFormat, Data: b}
	rec := controlstore.RevisionRecord{Environment: environment, Digest: o.Digest()}
	if _, err := c.store.Propose(context.Background(), controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{controlstore.RecordRevision{Revision: rec}}}); err != nil {
		c.t.Fatal(err)
	}
	return o.Digest()
}

// rollouts numbers the Rollouts of the tests.
var rollouts struct {
	mu sync.Mutex
	n  int
}

// rollout records a complete Rollout of a Revision to a Cluster.
func (c *control) rollout(cluster string, d, previous controlstore.Digest) {
	c.t.Helper()
	rollouts.mu.Lock()
	rollouts.n++
	id := fmt.Sprintf("r-%06d", rollouts.n)
	rollouts.mu.Unlock()
	c.setRollout(id, cluster, d, fleet.RolloutComplete, previous)
}

// setRollout writes a Rollout.
func (c *control) setRollout(id, cluster string, d controlstore.Digest, state fleet.RolloutState, previous controlstore.Digest) {
	c.t.Helper()
	c.put(fleet.BucketRollouts, fleet.Key(cluster, id), fleet.Rollout{ID: id, Cluster: cluster, Environment: env, Digest: d, Previous: previous, State: state, At: c.clk.Now()})
}

// readRevisions reads the credentials of the recorded Revisions.
func (c *control) readRevisions() {
	c.t.Helper()
	c.readHoldings(context.Background())
}

// hashOf returns the digest a Consumer names an API key by.
func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// jwt returns a jwt item that expires after d.
func jwt(jti string, d time.Duration) revocation.Item {
	return revocation.Item{Type: revocation.TypeJWT, Issuer: issuer, JTI: jti, Exp: t0().Add(d)}
}

// kid returns a key item.
func kid(id string) revocation.Item {
	return revocation.Item{Type: revocation.TypeKey, Issuer: issuer, KID: id}
}

// apiKey returns the item of an API key.
func apiKey(key string) revocation.Item {
	return revocation.Item{Type: revocation.TypeAPIKey, Hash: hashOf(key)}
}

// user returns a basic item.
func user(name string) revocation.Item {
	return revocation.Item{Type: revocation.TypeBasic, Username: name}
}

// node is a Node of a Cluster: its real revocation list, which takes what a
// Control Stream would bring from a replica.
type node struct {
	*revocation.Feed
	t       testing.TB
	c       *control
	from    *Service
	cluster string
	keys    map[string]*ecdsa.PublicKey
	dir     *nodedir.Dir
	lock    *nodedir.Lock
	status  *nodeStatus
}

// nodeStatus records the degraded reasons a Node reports.
type nodeStatus struct {
	mu sync.Mutex
	on map[catalog.Reason]bool
}

var _ emit.NodeStatus = (*nodeStatus)(nil)

// SetDegraded implements emit.NodeStatus.
func (s *nodeStatus) SetDegraded(r catalog.Reason, _ string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on[r] = on
}

// SetCleartextHops implements emit.NodeStatus; a list has none.
func (*nodeStatus) SetCleartextHops(catalog.Hop, int) {}

// degraded reports whether the Node reports revocation_sequence_gap.
func (n *node) degraded() bool {
	n.status.mu.Lock()
	defer n.status.mu.Unlock()
	return n.status.on[catalog.ReasonRevocationSequenceGap]
}

// newNode returns a Node that trusts the active online key and holds
// nothing yet.
func (c *control) newNode(cluster string) *node {
	c.t.Helper()
	dir, err := nodedir.Open(filepath.Join(c.t.TempDir(), "data"))
	if err != nil {
		c.t.Fatal(err)
	}
	lock, err := dir.TryLock()
	if errors.Is(err, errors.ErrUnsupported) {
		c.t.Skipf("flock unsupported: %v", err)
	}
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = lock.Release() })
	n := &node{t: c.t, c: c, from: c.Service, cluster: cluster, keys: public(c.active), dir: dir, lock: lock}
	n.start()
	return n
}

// start opens the list on the Node's data directory, as the process does
// when it begins.
func (n *node) start() {
	n.status = &nodeStatus{on: map[catalog.Reason]bool{}}
	n.Feed = revocation.Open(context.Background(), revocation.Options{
		Dir: n.dir, Lock: func() *nodedir.Lock { return n.lock }, Cluster: n.cluster, Keys: n.keys, Clock: n.c.clk, Status: n.status,
	})
}

// pull brings the Node what it lacks, and fails the test when the Node does
// not take it.
func (n *node) pull() {
	n.t.Helper()
	entries, mark, ok := n.from.Since(n.cluster, n.Sequence())
	if !ok {
		n.t.Fatalf("Since(%s, %d) has no mark", n.cluster, n.Sequence())
	}
	if err := n.Apply(entries, mark, n.keys); err != nil {
		n.t.Fatalf("Apply(%d entries) = %v", len(entries), err)
	}
	if head := n.from.headSequence(n.cluster); n.Sequence() != head {
		n.t.Fatalf("the Node holds the feed up to sequence %d, want %d", rel(n.Sequence()), rel(head))
	}
}

// headSequence returns the last sequence of the copy of a feed.
func (s *Service) headSequence(cluster string) uint64 {
	if f := (*s.feeds.Load())[cluster]; f != nil {
		return f.head.Sequence
	}
	return 0
}

// refuses reports whether the Node refuses a credential.
func (n *node) refuses(i revocation.Item) bool {
	n.t.Helper()
	switch i.Type {
	case revocation.TypeJWT:
		return n.RevokedJWT(i.Issuer, "", i.JTI, i.Subject, n.c.clk.Now())
	case revocation.TypeSubject:
		return n.RevokedJWT(i.Issuer, "", "", i.Subject, i.CutOff.Add(-time.Second))
	case revocation.TypeKey:
		return n.RevokedKey(i.Issuer, i.KID)
	case revocation.TypeAPIKey:
		raw, err := hex.DecodeString(strings.TrimPrefix(i.Hash, "sha256:"))
		if err != nil {
			n.t.Fatal(err)
		}
		return n.RevokedAPIKey([32]byte(raw))
	case revocation.TypeBasic:
		return n.RevokedBasic(i.Username)
	case revocation.TypeCertificate:
		serial, ok := new(big.Int).SetString(i.Serial, 16)
		if !ok {
			n.t.Fatalf("serial %q", i.Serial)
		}
		return n.RevokedCert(n.c.ca.RawSubject, serial)
	default:
		n.t.Fatalf("no credential of type %s", i.Type)
		return false
	}
}

// code returns the RZ code of an error, or its text without one.
func code(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, access.ErrNotFound) {
		return "not found"
	}
	if c, ok := errcode.CodeOf(err); ok {
		return c
	}
	if c := controlstore.CodeOf(err); c != "" {
		return c
	}
	return err.Error()
}

// errSealed is the failure of a leader without a usable online key.
func errSealed() error { return errcode.Errorf(keys.CodeKeyUnavailable, "the vault is sealed") }

// storeWithoutEpoch returns a Control Store that accepted no anchor set yet.
func storeWithoutEpoch(c *control) *controlstoretest.Store { return controlstoretest.New(c.clk) }

// eventually waits until cond holds, for goroutines of the test, never for
// a time on the clock.
func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(time.Millisecond):
		}
	}
}
