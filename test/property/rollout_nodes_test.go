// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// rolloutEnv is the deployment of one history: the Control Store on the real
// state machine, the custody of its keys, the Rollout engine of the replica
// that leads, the Clusters of an Environment with their Nodes and the
// replicas that serve their streams, and what lies outside, the registry and
// the metrics store. Everything runs on the caller's goroutine and time
// moves only in tick, so a history is a pure function of its input.
type rolloutEnv struct {
	t     testing.TB
	setup rolloutSetup
	// rng decides what a history leaves to chance.
	rng     *rand.Rand
	entropy *rand.ChaCha8
	clk     *clocktest.Fake
	store   *rolloutStore
	// custody is the leader's custody of the online keys, and admin that of
	// the replica an admin's own requests reach.
	custody, admin *keys.Custodian
	root           *ecdsa.PrivateKey
	set            signed.AnchorSet
	outside        *rolloutOutside
	live           *rolloutLive
	engine         *rollout.Engine
	term           *rollout.Term
	// leaders counts the replicas that led, the last since led.
	leaders int
	led     time.Time
	watch   *rolloutWatch
	// acting is the operator's action under way.
	acting rolloutAct

	// clusters are the names of the Clusters, and specs what
	// Cluster.spec.rollout of each says now.
	clusters []string
	specs    map[string]rolloutSpec
	nodes    []*rolloutNode
	byID     map[string]*rolloutNode
	named    map[string]int
	served   map[string]*rolloutServing
	plans    map[controlstore.Digest]fleet.Plan
	// contents are the changes built so far, each with its kind.
	contents []rolloutContent
	builds   int
	// admission is how long the replicas take to admit a stream at most.
	admission time.Duration
	// log tells the history so far, for a failure.
	log []string
}

// rolloutContent is what one change of the repository makes.
type rolloutContent struct {
	text string
	kind rolloutKind
}

// rolloutSetup says how a history's Environment and Clusters are defined.
type rolloutSetup uint8

// Setups, combined with or; the zero setup is one Cluster under canary, with
// autoRollback and no approval.
const (
	// setupAllAtOnce is strategy: all-at-once.
	setupAllAtOnce rolloutSetup = 1 << iota
	// setupPauses is autoRollback: false.
	setupPauses
	// setupApproval is promotion.requireApproval, with promotion.from an
	// Environment of one Cluster that takes every change first.
	setupApproval
	// setupGated adds an external gate.
	setupGated
	// setupTwo gives the Environment a second Cluster.
	setupTwo
	// setupHalf is canary.percent: 50 instead of 10.
	setupHalf
	// setupLong is canary.bake: 15m instead of 1m.
	setupLong
	// setupServed starts the history once a first Rollout completed.
	setupServed
)

// has reports whether the setup includes o.
func (s rolloutSetup) has(o rolloutSetup) bool { return s&o != 0 }

// spec returns what the setup says of Cluster.spec.rollout.
func (s rolloutSetup) spec() rolloutSpec {
	spec := rolloutSpec{canary: !s.has(setupAllAtOnce), percent: 10, bake: time.Minute, pauses: s.has(setupPauses), gated: s.has(setupGated)}
	if s.has(setupHalf) {
		spec.percent = 50
	}
	if s.has(setupLong) {
		spec.bake = 15 * time.Minute
	}
	return spec
}

// The Environments and Clusters of a history. The staging Environment and
// its Cluster exist only for setupApproval.
const (
	envProd, envStaging                = "prod", "staging"
	clusterEU, clusterUS, clusterStage = "eu", "us", "lab"
)

// rolloutKind is what happens to a Node that is served a Revision.
type rolloutKind int

// Revision kinds.
const (
	// kindSound serves as it should.
	kindSound rolloutKind = iota
	// kindBroken fails its compile on every Node, and on Ruralz Control.
	kindBroken
	// kindErring serves one request in ten with a 5xx.
	kindErring
	// kindUnready keeps a Node that runs it from being ready.
	kindUnready
	// kindAhead needs a schema level the Nodes do not serve before they are
	// upgraded.
	kindAhead
	// kindGuarded differs from every other with security impact.
	kindGuarded
	// kindQuiet serves no request.
	kindQuiet
	// kindAgain is the content of an earlier change again.
	kindAgain
)

// rolloutMood is what a Node does with a Revision it is sent, whatever the
// Revision is.
type rolloutMood int

// Moods.
const (
	// moodSound activates it.
	moodSound rolloutMood = iota
	// moodSilent never answers.
	moodSilent
	// moodClaims answers with a NACK it calls deterministic and that does
	// not reproduce.
	moodClaims
	// moodLocal answers with a transient NACK each time.
	moodLocal
	// moodFlaky does so twice and then activates it.
	moodFlaky
	// moodSlow activates it 90 s after it was first sent, past the ACK
	// timeout.
	moodSlow
	// moodGone loses its stream instead of answering, and dials again after
	// 30 s.
	moodGone
	// moodLate activates it in time, but only just.
	moodLate
)

// newRolloutEnv returns the deployment of a history, whose Clusters have
// nodes Nodes each. close ends what the metrics store runs.
func newRolloutEnv(t testing.TB, seed uint64, nodes int, setup rolloutSetup) *rolloutEnv {
	t.Helper()
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], seed)
	clk := clocktest.New(epoch())
	e := &rolloutEnv{
		t: t, setup: setup, rng: newRand(seed), entropy: rand.NewChaCha8(key), clk: clk,
		outside: &rolloutOutside{kinds: map[controlstore.Digest]rolloutKind{}},
		live:    &rolloutLive{nodes: map[string]fleet.NodeStatus{}, steady: epoch().Add(-time.Hour), changed: make(chan struct{})},
		specs:   map[string]rolloutSpec{}, byID: map[string]*rolloutNode{}, named: map[string]int{},
		served: map[string]*rolloutServing{}, plans: map[controlstore.Digest]fleet.Plan{},
	}
	e.store = &rolloutStore{Store: controlstoretest.New(clk), env: e, left: -1}
	if setup.has(setupGated) {
		e.outside.metrics = httptest.NewServer(http.HandlerFunc(e.outside.answer))
	}
	e.trust()
	e.define()
	e.watch = newRolloutWatch(e, readRolloutTable(t))
	e.elect()
	for _, c := range e.clusters {
		n := nodes
		if c == clusterStage {
			n = 1
		}
		e.join(c, n)
	}
	if setup.has(setupServed) {
		e.note("a first change completes")
		e.build(kindSound, true)
		e.until("the first change completed", time.Hour, func() string {
			e.decide()
			for _, c := range e.clusters {
				if e.watch.complete[c].ID == "" {
					return "Cluster " + c + " has no complete Rollout"
				}
			}
			return ""
		})
	}
	return e
}

// close ends the metrics store.
func (e *rolloutEnv) close() {
	if e.outside.metrics != nil {
		e.outside.metrics.Close()
	}
}

// must ends the history when a part of the simulation failed.
func (e *rolloutEnv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatalf("the simulation: %v\n%s", err, e.story())
	}
}

// now returns the time.
func (e *rolloutEnv) now() time.Time { return e.clk.Now().UTC() }

// note adds a line to the history's story.
func (e *rolloutEnv) note(format string, args ...any) {
	e.log = append(e.log, e.now().Format("15:04:05 ")+fmt.Sprintf(format, args...))
}

// story returns the end of the history so far and what it left behind.
func (e *rolloutEnv) story() string {
	const lines = 120
	log := e.log
	var b strings.Builder
	if cut := len(log) - lines; cut > 0 {
		fmt.Fprintf(&b, "... %d lines before\n", cut)
		log = log[cut:]
	}
	for _, l := range log {
		b.WriteString(l + "\n")
	}
	fmt.Fprintf(&b, "%s now\n", e.now().Format("15:04:05"))
	for _, n := range e.nodes {
		st := &n.status
		fmt.Fprintf(&b, "  %s up %v draining %v ready %v runs %s, acknowledged %d, is owed %d %s", n.id, n.up, st.Draining, st.Ready,
			shortDigest(st.ActiveDigest), st.Acked.Seq, st.Owed.Seq, st.Delivery)
		if st.Nack != nil {
			fmt.Fprintf(&b, ", refused %d with %s %d times", st.Nack.Assignment.Seq, st.Nack.Code, st.Nack.Count)
		}
		if q, held := e.serving(n.cluster).quarantines[n.id]; held {
			fmt.Fprintf(&b, ", quarantined up to %d: %s %s", q.Seq, q.Reason, q.Detail)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// trust gives the deployment its trust root and online key.
func (e *rolloutEnv) trust() {
	e.t.Helper()
	kek, err := keys.NewKEK([]byte(strings.Repeat("k", keys.KEKSize)))
	e.must(err)
	e.custody, err = keys.New(keys.Options{Store: e.store, KEK: kek, Clock: e.clk})
	e.must(err)
	e.admin, err = keys.New(keys.Options{Store: e.store.Store, KEK: kek, Clock: e.clk})
	e.must(err)
	e.root, err = ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	e.must(err)
	e.must(e.admin.PinRoot(e.t.Context(), &e.root.PublicKey, nil))
	first, err := e.admin.EnsureOnlineKey(e.t.Context(), nil)
	e.must(err)
	e.anchor(true, first)
}

// anchor has the root sign an anchor set that lists online keys, opening a
// new storeEpoch or not, and Ruralz Control accept it.
func (e *rolloutEnv) anchor(opens bool, online ...signed.OnlineKey) {
	e.t.Helper()
	version := signed.Time{Time: e.now()}
	if !version.After(e.set.Version.Time) {
		version = signed.Time{Time: e.set.Version.Add(time.Nanosecond)}
	}
	set := signed.AnchorSet{Version: version, StoreEpoch: e.set.StoreEpoch, OnlineKeys: online, ServerCAFingerprint: "sha256:" + strings.Repeat("ab", 32)}
	if opens {
		set.StoreEpoch = version
	}
	env, err := signed.Sign(e.t.Context(), signed.KeySigner{Key: e.root}, set)
	e.must(err)
	e.set, err = e.admin.AcceptAnchorSet(e.t.Context(), env, nil)
	e.must(err)
}

// define records the Environments and Clusters of the setup.
func (e *rolloutEnv) define() {
	e.t.Helper()
	prod := fleet.Environment{Name: envProd, At: e.now()}
	e.clusters = []string{clusterEU}
	if e.setup.has(setupTwo) {
		e.clusters = append(e.clusters, clusterUS)
	}
	for _, c := range e.clusters {
		e.specs[c] = e.setup.spec()
	}
	if e.setup.has(setupApproval) {
		approved := true
		prod.Spec.Promotion = &v1alpha1.Promotion{From: envStaging, RequireApproval: &approved}
		e.put(fleet.BucketEnvironments, envStaging, fleet.Environment{Name: envStaging, At: e.now()})
		e.clusters = append(e.clusters, clusterStage)
		e.specs[clusterStage] = rolloutSpec{}
	}
	e.put(fleet.BucketEnvironments, envProd, prod)
	for _, c := range e.clusters {
		e.redefine(c)
	}
}

// environment returns the Environment of a Cluster.
func (e *rolloutEnv) environment(cluster string) string {
	if cluster == clusterStage {
		return envStaging
	}
	return envProd
}

// redefine records a Cluster with what specs says of its Rollouts.
func (e *rolloutEnv) redefine(cluster string) {
	e.t.Helper()
	e.put(fleet.BucketClusters, cluster, fleet.Cluster{
		Name: cluster, At: e.now(),
		Spec: v1alpha1.ClusterSpec{Environment: e.environment(cluster), Rollout: e.specs[cluster].rollout()},
	})
}

// propose commits what another part of Ruralz Control writes.
func (e *rolloutEnv) propose(content []controlstore.Object, ops ...controlstore.Op) {
	e.t.Helper()
	_, err := e.store.Store.Propose(e.t.Context(), controlstore.Proposal{Content: content, Ops: ops})
	e.must(err)
}

// put writes a record of another part.
func (e *rolloutEnv) put(bucket, key string, rec any) {
	e.t.Helper()
	op, err := fleet.Put(bucket, key, rec, controlstore.Cond{})
	e.must(err)
	e.propose(nil, op)
}

// view reads committed state.
func (e *rolloutEnv) view(fn func(controlstore.View)) {
	e.t.Helper()
	e.must(e.store.View(fn))
}

// build records the Revisions of the repository's next change as the builder
// does, each signed, with the build that names it.
func (e *rolloutEnv) build(kind rolloutKind, verified bool) {
	e.t.Helper()
	next := rolloutContent{text: fmt.Sprintf("change %d", len(e.contents)+1), kind: kind}
	if kind == kindAgain {
		next.kind = kindSound
		if len(e.contents) > 0 {
			next = pick(e.rng, e.contents)
		}
	}
	e.contents = append(e.contents, next)
	source := fleet.Source{
		Kind: fleet.SourceGit, Name: "https://git.example/config", Ref: fmt.Sprintf("%040x", len(e.contents)), Time: e.now(),
		Authors: []fleet.Author{{User: userAuthor, Name: "Alice", Verified: verified}},
	}
	environments := []string{envProd}
	if e.setup.has(setupApproval) {
		environments = append(environments, envStaging)
	}
	for _, env := range environments {
		o := revisionOf(env, next.text)
		d := o.Digest()
		meta := fleet.RevisionMeta{Source: source, Levels: levelsOf(1)}
		if env == envProd {
			e.outside.kinds[d] = next.kind
			if next.kind == kindAhead {
				meta.Levels = levelsOf(2)
			}
		}
		raw, err := json.Marshal(meta)
		e.must(err)
		ops := []controlstore.Op{controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: env, Digest: d, Meta: raw}}}
		if op := e.sign(env, d); op != nil {
			ops = append(ops, op)
		}
		e.builds++
		id := fmt.Sprintf("%026d", e.builds)
		op, err := fleet.Put(fleet.BucketBuilds, fleet.Key(env, id), fleet.Build{ID: id, Environment: env, Source: source, Digest: d, At: e.now()}, controlstore.Cond{})
		e.must(err)
		e.propose([]controlstore.Object{o}, append(ops, op)...)
	}
}

// revisionOf returns the canonical content of a change rendered for an
// Environment.
func revisionOf(env, text string) controlstore.Object {
	return controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: []byte(env + ": " + text)}
}

// sign returns the op that signs a Revision's record, nil for one that is
// signed.
func (e *rolloutEnv) sign(env string, d controlstore.Digest) controlstore.Op {
	e.t.Helper()
	key, known := fleet.Key(env, d.String()), false
	e.view(func(v controlstore.View) { _, known = v.Record(fleet.BucketRevisionSignatures, key) })
	if known {
		return nil
	}
	signer, err := e.admin.Signer()
	e.must(err)
	id, err := signed.KeyID(signer.Public())
	e.must(err)
	sig, err := signed.Sign(e.t.Context(), signer, signed.Revision{Digest: d.String(), Environment: env, KeyID: id, Time: signed.Time{Time: e.now()}})
	e.must(err)
	op, err := fleet.Put(fleet.BucketRevisionSignatures, key, sig, controlstore.Cond{})
	e.must(err)
	return op
}

// levelsOf returns the schema levels of what serves or needs level n.
func levelsOf(n uint32) map[string]uint32 { return map[string]uint32{"ruralz/v1alpha1": n} }

// elect makes another replica the leader, which hears of every Node anew.
func (e *rolloutEnv) elect() {
	e.t.Helper()
	if e.term != nil {
		e.term.End()
		e.disturb()
		for _, n := range e.nodes {
			n.heard = false
			delete(e.live.nodes, n.id)
		}
	}
	e.leaders++
	e.led = e.now()
	e.store.left, e.store.dead = -1, false
	engine, err := rollout.New(rollout.Options{
		Store: e.store, Keys: e.custody, Live: e.live, Compiler: e.outside, Prometheus: e.outside.settings,
		Replica: fmt.Sprintf("cp-%d", e.leaders), Clock: e.clk, Entropy: e.entropy,
	})
	e.must(err)
	e.engine, e.term = engine, engine.Begin()
	e.note("%d. leader", e.leaders)
}

// disturb notes that a replica that holds streams was lost.
func (e *rolloutEnv) disturb() { e.live.steady = e.now() }

// tick moves time by d: the replicas and the Nodes do their part, then the
// leader works.
func (e *rolloutEnv) tick(d time.Duration) {
	e.t.Helper()
	e.idle(d)
	e.pass()
}

// idle moves time by d with a leader that does nothing.
func (e *rolloutEnv) idle(d time.Duration) {
	e.t.Helper()
	e.clk.Advance(d)
	for _, n := range e.nodes {
		n.serve()
		if n.heard {
			e.live.nodes[n.id] = n.status
		}
	}
}

// pass runs one pass of the leader. One that dies in it gives way to the
// next.
func (e *rolloutEnv) pass() {
	e.t.Helper()
	e.term.Pass(e.t.Context())
	if e.store.dead {
		e.note("the leader is lost")
		e.elect()
	}
}

// Ticks of a history: as often as a leader sweeps, and in a longer wait as
// often as a Node sends its heartbeat.
const (
	shortTick = 5 * time.Second
	longTick  = controlstream.HeartbeatInterval
)

// wait lets time pass.
func (e *rolloutEnv) wait(d time.Duration) {
	e.t.Helper()
	for d > 0 {
		step := shortTick
		if d > 2*time.Minute {
			step = longTick
		}
		e.tick(step)
		d -= step
	}
}

// until lets time pass until pending says nothing is, and fails after limit
// with what it still says.
func (e *rolloutEnv) until(what string, limit time.Duration, pending func() string) {
	e.t.Helper()
	for end := e.now().Add(limit); ; e.tick(longTick) {
		why := pending()
		if why == "" {
			return
		}
		if e.now().After(end) {
			e.watch.fail("%s later it is not so that %s: %s", limit, what, why)
		}
	}
}

// plan returns a plan by its digest, the zero one for none.
func (e *rolloutEnv) plan(d controlstore.Digest) fleet.Plan {
	e.t.Helper()
	if d.IsZero() {
		return fleet.Plan{}
	}
	if p, ok := e.plans[d]; ok {
		return p
	}
	o, err := e.store.Content(e.t.Context(), d)
	e.must(err)
	p, err := fleet.ParsePlan(o)
	e.must(err)
	e.plans[d] = p
	return p
}

// node returns a Node by its node.id.
func (e *rolloutEnv) node(id string) *rolloutNode { return e.byID[id] }

// tombstoned reports whether a Revision holds a revoked API key hash.
func (e *rolloutEnv) tombstoned(env string, d controlstore.Digest) bool {
	e.t.Helper()
	is := false
	e.view(func(v controlstore.View) { is = fleet.Tombstoned(v, env, d) })
	return is
}

// counted returns the Node count Ruralz Control publishes for a Cluster,
// zero while it publishes none.
func (e *rolloutEnv) counted(cluster string) uint32 {
	e.t.Helper()
	var n fleet.NodeCount
	e.view(func(v controlstore.View) {
		var err error
		n, _, _, err = fleet.Get[fleet.NodeCount](v, fleet.BucketNodeCounts, cluster)
		e.must(err)
	})
	return n.Count
}

// clusterOf returns the Cluster of a Node, which its node.id starts with.
func (e *rolloutEnv) clusterOf(node string) string {
	cluster, _, _ := strings.Cut(node, "-")
	return cluster
}

// rolloutServing is what committed state says a Cluster's Nodes are served,
// as every replica derives it.
type rolloutServing struct {
	index uint64
	// known reports a delivery of the current storeEpoch, and forgotten one
	// of an earlier one, whose assignments the leader has yet to sign again.
	known, forgotten bool

	delivery    fleet.Delivery
	plan        *fleet.PlanIndex
	assignments map[uint64]controlstore.Assignment
	quarantines map[string]fleet.Quarantine
	// orders are the re-deliveries ordered, each by its modify index, and
	// ordered when.
	orders  map[string]uint64
	ordered map[string]time.Time
	// promoted is the promoted digest, zero for none in this storeEpoch.
	promoted controlstore.Digest
	epoch    uint64
	anchor   uint64
}

// serving reads what a Cluster is served, once per committed entry.
func (e *rolloutEnv) serving(cluster string) *rolloutServing {
	e.t.Helper()
	s := e.served[cluster]
	e.view(func(v controlstore.View) {
		if s != nil && s.index == v.Index() {
			return
		}
		s = &rolloutServing{
			index: v.Index(), epoch: v.Epoch(), assignments: map[uint64]controlstore.Assignment{},
			quarantines: map[string]fleet.Quarantine{}, orders: map[string]uint64{}, ordered: map[string]time.Time{},
		}
		var err error
		var at uint64
		s.delivery, at, s.known, err = fleet.DeliveryOf(v, cluster)
		e.must(err)
		s.forgotten = at != 0 && !s.known
		for _, a := range v.Assignments(cluster) {
			s.assignments[a.Fence.Seq] = a
		}
		quarantines, err := fleet.List[fleet.Quarantine](v, fleet.BucketQuarantine, fleet.Under(cluster))
		e.must(err)
		for _, q := range quarantines {
			s.quarantines[q.NodeID] = q
		}
		v.Records(fleet.BucketRedeliveries, fleet.Under(cluster), func(r controlstore.Record) bool {
			var order fleet.Redelivery
			err = errors.Join(err, json.Unmarshal(r.Value, &order))
			s.orders[order.NodeID], s.ordered[order.NodeID] = r.ModifyIndex, order.At
			return true
		})
		e.must(err)
		if p, ok := v.Promotion(cluster); ok {
			s.promoted = p.PromotedDigest
		}
		if a, ok := v.AnchorSet(); ok {
			s.anchor = a.Version
		}
	})
	if s != e.served[cluster] {
		if s.known && !s.delivery.Plan.IsZero() {
			s.plan = e.plan(s.delivery.Plan).Index()
		}
		e.served[cluster] = s
	}
	return s
}

// assigned returns the assignment committed state serves a Node, whether a
// quarantine holds it back or not; false for none.
func (s *rolloutServing) assigned(node string) (controlstore.Assignment, bool) {
	if !s.known {
		return controlstore.Assignment{}, false
	}
	a, ok := s.assignments[s.delivery.Served(s.plan, node)]
	return a, ok
}

// holds reports whether a quarantine keeps what a Node is served from it.
func (s *rolloutServing) holds(node string) bool {
	q, ok := s.quarantines[node]
	a, served := s.assigned(node)
	return ok && served && q.Holds(s.epoch, a.Fence.Seq)
}

// records reads the committed records the watch compares.
func (e *rolloutEnv) records() *rolloutRecords {
	e.t.Helper()
	out := &rolloutRecords{
		rollouts: map[string]fleet.Rollout{}, raw: map[string]string{}, promotions: map[string]fleet.Promotion{},
		promoted: map[string]controlstore.Digest{}, served: map[string]servedTo{}, held: map[string]bool{},
	}
	var nodes []fleet.Node
	e.view(func(v controlstore.View) {
		var failed error
		v.Records(fleet.BucketRollouts, "", func(rec controlstore.Record) bool {
			var r fleet.Rollout
			failed = errors.Join(failed, json.Unmarshal(rec.Value, &r))
			out.rollouts[r.ID], out.raw[r.ID] = r, string(rec.Value)
			return true
		})
		e.must(failed)
		promotions, err := fleet.List[fleet.Promotion](v, fleet.BucketPromotions, "")
		e.must(err)
		for _, p := range promotions {
			out.promotions[p.ID] = p
		}
		nodes, err = fleet.List[fleet.Node](v, fleet.BucketNodes, "")
		e.must(err)
	})
	before := &rolloutRecords{}
	if e.watch != nil {
		before = e.watch.last
	}
	for _, c := range e.clusters {
		// A new storeEpoch forgets what was promoted until the leader signed
		// it again, which changes nothing of it.
		if out.promoted[c] = e.serving(c).promoted; out.promoted[c].IsZero() {
			out.promoted[c] = before.promoted[c]
		}
	}
	for _, n := range nodes {
		s := e.serving(n.Cluster)
		a, ok := s.assigned(n.ID)
		was, had := before.served[n.ID]
		switch {
		case ok:
			out.served[n.ID] = servedTo{digest: a.Digest, rollout: a.RolloutID}
		case !s.forgotten:
			out.served[n.ID] = servedTo{}
		case had:
			// The same goes for the assignments, and what a Node that joined
			// since is served stays unknown until then.
			out.served[n.ID] = was
		}
		out.held[n.ID] = s.holds(n.ID)
	}
	return out
}

// rolloutNode is one Node and its stream: what the replica that holds it
// sends, by the rules of docs/architecture/04-control-plane-and-gitops.md
// "Control Stream", what the Node makes of it, and the status the replica
// reports to the leader.
type rolloutNode struct {
	env         *rolloutEnv
	id, cluster string
	status      fleet.NodeStatus
	mood        rolloutMood
	// up reports an open stream; back is when the Node dials again, zero for
	// never, and left when its last stream ended.
	up         bool
	back, left time.Time
	// heard reports whether the leader heard of the Node since it was
	// elected.
	heard, revoked bool
	// beat is when its next heartbeat is due, and counted up to when its
	// counters count.
	beat, counted time.Time

	// accepted is the assignment the Node acknowledged last, which its Hello
	// names, and acked every Rollout whose Revision it acknowledged.
	accepted fleet.AssignmentRef
	acked    map[string]bool
	// counts is the Rollout its counters are of.
	counts string

	// want is the assignment the Node is owed, of the Rollout wantOf, and
	// msg the message that waits for its answer.
	want   fleet.AssignmentRef
	wantOf string
	msg    *rolloutMessage
	// order is the re-delivery the stream acted on, redo reports that the
	// assignment goes out whatever the Node acknowledged, and ordered when
	// that was asked for, zero without an order.
	order   uint64
	redo    bool
	ordered time.Time
	// admitted is when the replica has room for the stream's configuration,
	// and retry when a message that a transient NACK answered goes out again.
	admitted, retry time.Time
	// first is when the owed assignment was first sent, timeouts how many
	// messages nobody answered in time, and nacks how many it refused.
	first           time.Time
	timeouts, nacks int
	// refused reports a deterministic NACK, after which nothing is sent
	// again, exhausted that every retry timed out, and lagging that the Node
	// lags.
	refused, exhausted, lagging bool
}

// rolloutMessage is one configuration message: when it was sent and when the
// Node answers it, zero for never.
type rolloutMessage struct {
	ref          fleet.AssignmentRef
	rollout      string
	forced       bool
	ordered      time.Time
	sent, answer time.Time
}

// join enrolls n Nodes in a Cluster and connects them.
func (e *rolloutEnv) join(cluster string, n int) {
	e.t.Helper()
	var ops []controlstore.Op
	var joined []*rolloutNode
	for range n {
		e.named[cluster]++
		node := &rolloutNode{env: e, id: fmt.Sprintf("%s-%03d", cluster, e.named[cluster]), cluster: cluster, acked: map[string]bool{}}
		node.status = fleet.NodeStatus{
			NodeID: node.id, Cluster: cluster, BinaryVersion: "0.2.0", SchemaLevels: levelsOf(1), Ready: true, Delivery: fleet.DeliverySettled,
		}
		op, err := fleet.Put(fleet.BucketNodes, node.id, fleet.Node{
			ID: node.id, Cluster: cluster, Environment: e.environment(cluster), EnrolledAt: e.now(), NotAfter: e.now().Add(365 * 24 * time.Hour),
		}, controlstore.Cond{})
		e.must(err)
		ops, joined = append(ops, op), append(joined, node)
		e.byID[node.id] = node
	}
	if n == 0 {
		return
	}
	e.propose(nil, ops...)
	e.nodes = append(e.nodes, joined...)
	for i, node := range joined {
		node.connect()
		node.beat = node.beat.Add(time.Duration(i%3) * shortTick)
	}
}

// revoke refuses a Node's identity, which closes its stream.
func (n *rolloutNode) revoke() {
	e := n.env
	e.put(fleet.BucketNodes, n.id, fleet.Node{
		ID: n.id, Cluster: n.cluster, Environment: e.environment(n.cluster), EnrolledAt: epoch(), NotAfter: e.now().Add(365 * 24 * time.Hour), RevokedAt: e.now(),
	})
	n.revoked = true
	n.drop(time.Time{})
}

// connect opens the Node's stream. Its Hello names the last assignment the
// Node acknowledged. A redial within three heartbeats is no new connection.
func (n *rolloutNode) connect() {
	st, now := &n.status, n.env.now()
	if st.ConnectedAt.IsZero() || now.Sub(n.left) >= controlstream.MissedHeartbeats*controlstream.HeartbeatInterval {
		st.ConnectedAt = now
	}
	n.up, n.back, n.heard = true, time.Time{}, true
	st.Connected, st.Draining, st.LastSeen, st.Acked, st.Nack = true, false, now, n.accepted, nil
	st.RehashFailures, st.RehashFailedAt = 0, time.Time{}
	n.beat, n.counted, n.admitted = now, now, now
	if n.env.admission > 0 {
		n.admitted = now.Add(time.Duration(n.env.rng.Int64N(int64(n.env.admission))))
	}
	n.want, n.msg, n.order, n.redo, n.ordered = fleet.AssignmentRef{}, nil, 0, false, time.Time{}
	n.restart()
}

// drop ends the Node's stream until back, for good with the zero time.
func (n *rolloutNode) drop(back time.Time) {
	if n.up {
		n.left = n.env.now()
	}
	n.up, n.back, n.msg, n.status.Connected = false, back, nil, false
}

// wipe is a Node that starts again without its data: it runs nothing and
// acknowledged nothing.
func (n *rolloutNode) wipe() {
	st := &n.status
	n.accepted, n.counts = fleet.AssignmentRef{}, ""
	st.Acked, st.ActiveDigest, st.LKGDigest, st.Counters, st.Ready = fleet.AssignmentRef{}, controlstore.Digest{}, controlstore.Digest{}, nil, true
}

// restart starts the delivery of the owed assignment over.
func (n *rolloutNode) restart() {
	n.first, n.retry = time.Time{}, time.Time{}
	n.timeouts, n.nacks = 0, 0
	n.refused, n.exhausted, n.lagging = false, false, false
}

// serve does what the replica and the Node do up to now.
func (n *rolloutNode) serve() {
	now := n.env.now()
	if !n.up {
		if n.back.IsZero() || now.Before(n.back) {
			return
		}
		n.connect()
	}
	s := n.env.serving(n.cluster)
	if !now.Before(n.beat) {
		n.heartbeat(s, now)
	}
	n.owe(s)
	n.deliver(now)
	if !n.up {
		return
	}
	st := &n.status
	if st.Delivery, st.Owed = n.state(), n.want; st.Nack != nil && st.Nack.Assignment != n.want && n.want != (fleet.AssignmentRef{}) {
		st.Nack = nil
	}
}

// owe derives what the Node is owed from committed state.
func (n *rolloutNode) owe(s *rolloutServing) {
	var want fleet.AssignmentRef
	of := ""
	if a, ok := s.assigned(n.id); ok && !s.holds(n.id) {
		want, of = fleet.AssignmentRef{Epoch: a.Fence.Epoch, Seq: a.Fence.Seq, Digest: a.Digest}, a.RolloutID
	}
	if want != n.want {
		n.want, n.wantOf = want, of
		n.restart()
	}
	if order := s.orders[n.id]; order != 0 && order != n.order {
		n.order, n.redo, n.ordered = order, true, s.ordered[n.id]
		n.restart()
	}
}

// settled reports whether nothing is left to deliver.
func (n *rolloutNode) settled() bool {
	return n.want == fleet.AssignmentRef{} || n.accepted == n.want && !n.redo
}

// state returns how far the owed assignment got, as the replica reports it.
func (n *rolloutNode) state() fleet.DeliveryState {
	switch {
	case n.settled():
		return fleet.DeliverySettled
	case n.lagging:
		return fleet.DeliveryLagging
	case n.msg != nil && n.msg.ref == n.want:
		return fleet.DeliverySent
	default:
		return fleet.DeliveryPending
	}
}

// deliver sends the owed assignment and has the Node answer, one message at
// a time: a message without an answer in the ACK timeout is sent again up to
// AckRetries times.
func (n *rolloutNode) deliver(now time.Time) {
	for n.up {
		if m := n.msg; m != nil {
			switch {
			case !m.answer.IsZero() && !now.Before(m.answer):
				n.reply(m, now)
				continue
			case now.Before(m.sent.Add(controlstream.AckTimeout)):
				return
			}
			n.msg = nil
			n.again(m)
			if m.ref == n.want {
				if n.timeouts++; n.timeouts > controlstream.AckRetries {
					n.exhausted, n.lagging = true, true
				}
			}
		}
		if n.settled() || n.refused || n.exhausted || now.Before(n.retry) || now.Before(n.admitted) {
			return
		}
		n.send(now)
	}
}

// send sends the owed assignment.
func (n *rolloutNode) send(now time.Time) {
	if n.first.IsZero() {
		n.first = now
	}
	n.msg = &rolloutMessage{ref: n.want, rollout: n.wantOf, forced: n.redo, ordered: n.ordered, sent: now}
	n.redo, n.ordered = false, time.Time{}
	switch n.mood {
	case moodSilent:
	case moodSlow:
		if at := n.first.Add(controlstream.AckTimeout * 3 / 2); at.Before(now.Add(controlstream.AckTimeout)) {
			n.msg.answer = at
		}
	case moodLate:
		n.msg.answer = now.Add(controlstream.AckTimeout - shortTick)
	default:
		// At once, or by the next time anybody looks.
		n.msg.answer = now.Add(time.Duration(n.env.rng.IntN(2)) * shortTick)
	}
}

// again keeps the order for a Snapshot that a message did not carry out.
func (n *rolloutNode) again(m *rolloutMessage) {
	if !m.forced {
		return
	}
	if n.redo = true; n.ordered.IsZero() {
		n.ordered = m.ordered
	}
}

// refuses returns the code the Node answers a Revision with, empty when it
// activates it, and whether it says that this reproduces. A Node that runs
// the Revision has nothing to compile.
func (n *rolloutNode) refuses(m *rolloutMessage) (code string, deterministic bool) {
	kind := n.env.outside.kinds[m.ref.Digest]
	switch {
	case m.ref.Digest == n.status.ActiveDigest:
		return "", false
	case kind == kindBroken:
		return codeBroken, true
	case kind == kindAhead && n.status.SchemaLevels["ruralz/v1alpha1"] < 2:
		return "RZ-CFG-040", true
	case n.mood == moodClaims:
		return "RZ-CFG-009", true
	case n.mood == moodLocal:
		return "RZ-CFG-026", false
	case n.mood == moodFlaky && n.nacks < 2:
		return "RZ-CFG-028", false
	default:
		return "", false
	}
}

// codeBroken is what a kindBroken Revision fails with.
const codeBroken = "RZ-CFG-045"

// reply is the Node's answer to a message.
func (n *rolloutNode) reply(m *rolloutMessage, now time.Time) {
	st := &n.status
	switch n.mood {
	case moodSilent:
		m.answer = time.Time{}
		return
	case moodGone:
		n.drop(now.Add(controlstream.AckTimeout / 2))
		return
	default:
	}
	n.msg, n.heard, st.LastSeen = nil, true, now
	if code, deterministic := n.refuses(m); code != "" {
		n.again(m)
		if m.ref != n.want {
			return
		}
		if n.nacks++; deterministic {
			n.refused = true
		} else {
			n.retry = now.Add(min(controlstream.RedialCap, controlstream.RedialBase<<n.nacks))
			n.lagging = n.lagging || now.Sub(n.first) >= (1+controlstream.AckRetries)*controlstream.AckTimeout
		}
		count := 1
		if st.Nack != nil && st.Nack.Assignment == m.ref {
			count += st.Nack.Count
		}
		st.Nack = &fleet.NodeNack{Assignment: m.ref, Code: code, Deterministic: deterministic, Detail: "simulated", At: now, Count: count}
		return
	}
	if st.ActiveDigest != m.ref.Digest || n.counts != m.rollout {
		n.counts, st.Counters, n.counted = m.rollout, map[string]fleet.Counters{m.rollout: {}}, now
	}
	n.accepted, n.acked[m.rollout] = m.ref, true
	st.Acked, st.ActiveDigest, st.Nack = m.ref, m.ref.Digest, nil
	if !m.ordered.IsZero() {
		st.RedeliveredAt = m.ordered
	}
	st.Ready = n.env.outside.kinds[m.ref.Digest] != kindUnready
	if m.ref == n.want {
		n.restart()
	}
}

// heartbeat sends what the Node counted, and takes the promoted digest and
// the anchor set of the reply.
func (n *rolloutNode) heartbeat(s *rolloutServing, now time.Time) {
	st := &n.status
	for !now.Before(n.beat) {
		n.beat = n.beat.Add(controlstream.HeartbeatInterval)
	}
	n.heard, st.LastSeen = true, now
	if kind := n.env.outside.kinds[st.ActiveDigest]; n.counts != "" && kind != kindQuiet {
		const rps = 10
		c := st.Counters[n.counts]
		served := rps * uint64(now.Sub(n.counted)/time.Second) //nolint:gosec // G115: simulated time never runs back.
		c.Requests += served
		if kind == kindErring {
			c.ServerErrors += served / 10
		}
		st.Counters = map[string]fleet.Counters{n.counts: c}
	}
	n.counted = now
	st.AnchorSetVersion = s.anchor
	if !st.ActiveDigest.IsZero() && s.promoted == st.ActiveDigest {
		st.LKGDigest = st.ActiveDigest
	}
}

// rolloutLive is what the leader hears of the Nodes. It has no lock, as a
// history runs on one goroutine.
type rolloutLive struct {
	nodes   map[string]fleet.NodeStatus
	steady  time.Time
	changed chan struct{}
}

// Node implements fleet.Live.
func (l *rolloutLive) Node(id string) (fleet.NodeStatus, bool) {
	s, ok := l.nodes[id]
	return s, ok
}

// Nodes implements fleet.Live.
func (l *rolloutLive) Nodes(cluster string) []fleet.NodeStatus {
	var out []fleet.NodeStatus
	for _, s := range l.nodes {
		if cluster == "" || s.Cluster == cluster {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b fleet.NodeStatus) int { return strings.Compare(a.NodeID, b.NodeID) })
	return out
}

// Steady implements fleet.Live.
func (l *rolloutLive) Steady(string) time.Time { return l.steady }

// Changed implements fleet.Live. A history runs every pass itself, so
// nothing waits for the channel.
func (l *rolloutLive) Changed() <-chan struct{} { return l.changed }

// rolloutStore is the Control Store as the leader sees it: the watch sees
// every commit, and the leader may be lost at one.
type rolloutStore struct {
	*controlstoretest.Store
	env *rolloutEnv
	// left counts the commits the leader still makes, below zero without an
	// end. At zero it is lost, with after once that commit took effect.
	left        int
	after, dead bool
}

// Propose commits a proposal of the leader.
func (s *rolloutStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	lost := controlstore.Errorf(controlstore.ErrNoLeader, "the leader was lost")
	if s.dead {
		return controlstore.Result{}, lost
	}
	if last := s.left == 0; last {
		s.dead = true
		if !s.after {
			return controlstore.Result{}, lost
		}
	}
	s.left = max(s.left-1, -1)
	if s.env.watch != nil {
		s.env.watch.before() //nolint:contextcheck // the watch is the test's, not the proposal's.
	}
	res, err := s.Store.Propose(ctx, p)
	switch {
	case err == nil:
		if s.env.watch != nil {
			s.env.watch.commit() //nolint:contextcheck // as above.
		}
	case !errors.Is(err, controlstore.ErrRejected) && controlstore.CodeOf(err) == "":
		s.env.watch.fail("the leader made an invalid proposal: %v", err) //nolint:contextcheck // as above.
	}
	if s.dead {
		return controlstore.Result{}, lost
	}
	return res, err
}

// rolloutOutside is what a deployment needs of others: the registry whose
// artifacts a compile takes, and the metrics store of the external gates.
type rolloutOutside struct {
	kinds map[controlstore.Digest]rolloutKind
	// silent reports a registry that does not answer.
	silent bool
	// metrics is the metrics store, nil without external gates, and value
	// what it answers.
	metrics *httptest.Server
	value   gateAnswer
}

// gateAnswer is what the metrics store answers a query with.
type gateAnswer int

// Answers.
const (
	// gateHolds is a value within the threshold, and gateFails one beyond.
	gateHolds gateAnswer = iota
	gateFails
	// gateEmpty, gateNaN and gateBroken are no value: an empty result, NaN,
	// and an error of the store.
	gateEmpty
	gateNaN
	gateBroken
)

// settings returns the metrics.prometheus settings.
func (o *rolloutOutside) settings() rollout.Prometheus {
	if o.metrics == nil {
		return rollout.Prometheus{}
	}
	return rollout.Prometheus{URL: o.metrics.URL}
}

// answer is the metrics store.
func (o *rolloutOutside) answer(w http.ResponseWriter, _ *http.Request) {
	value := `{"value":[1,"0.001"]}`
	switch o.value {
	case gateHolds:
	case gateFails:
		value = `{"value":[1,"0.5"]}`
	case gateEmpty:
		value = ""
	case gateNaN:
		value = `{"value":[1,"NaN"]}`
	case gateBroken:
		http.Error(w, "the store is broken", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, value)
}

// Codes implements rollout.Compiler: what compiling a Revision as a Node
// does fails with.
func (o *rolloutOutside) Codes(_ context.Context, d controlstore.Digest, _ []byte) ([]string, error) {
	switch {
	case o.silent:
		return nil, errors.New("the registry does not answer")
	case o.kinds[d] == kindBroken:
		return []string{codeBroken}, nil
	default:
		return nil, nil
	}
}

// Compare implements rollout.Compiler: what replacing a Revision by another
// changes.
func (o *rolloutOutside) Compare(_ context.Context, _, to rollout.Content) (rollout.Impact, error) {
	if o.kinds[to.Digest] == kindGuarded {
		return rollout.Impact{Classes: schemaidx.ImpactSecurity}, nil
	}
	return rollout.Impact{Classes: schemaidx.ImpactRouting}, nil
}
