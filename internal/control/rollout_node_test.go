// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/delta"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// player is an enrolled Node that lives by itself: it holds a stream to a
// replica and opens another once that ends, runs every Revision it is
// delivered unless refuse holds it, and heartbeats what it counted of each
// Rollout.
type player struct {
	*gateway
	to *node
	// refuse returns the code the Node refuses a Revision with, empty for
	// one it runs, and failing whether it answers with a 5xx on it.
	refuse  func(controlstore.Digest) string
	failing func(controlstore.Digest) bool

	mu      sync.Mutex
	content []byte
	lkg     controlstore.Digest
	rollout string
	counts  map[string]*controlv1.RolloutCounters
	// ran are the Revisions the Node ran, in order.
	ran    []controlstore.Digest
	stream controlstream.ClientStream
	opened int
}

// live has the Node live until the test ends.
func (p *player) live() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if err := p.hold(ctx); err != nil && ctx.Err() == nil {
				p.t.Errorf("Node %s: %v", p.id, err)
				return
			}
			_ = p.h.clk.Sleep(ctx, time.Second)
		}
	}()
	p.t.Cleanup(func() { cancel(); <-done })
}

// hold opens a stream and serves it until it ends.
func (p *player) hold(ctx context.Context) error {
	version, err := p.set.Version.Nanos()
	if err != nil {
		return err
	}
	p.mu.Lock()
	hello := &controlv1.Hello{
		BinaryVersion: "0.2.0", SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 1}, AnchorSetVersion: controlstream.Timestamp(version),
		StoreEpoch: controlstream.Timestamp(p.fence.Epoch), AssignmentSeq: p.fence.Seq,
	}
	if !p.active.IsZero() {
		hello.ActiveDigest = p.active.String()
	}
	if !p.lkg.IsZero() {
		hello.LkgDigest = p.lkg.String()
	}
	p.mu.Unlock()
	s, err := p.client(p.to).Open(ctx, hello)
	if err != nil {
		return nil // The Node dials again.
	}
	p.mu.Lock()
	p.stream = s
	p.opened++
	p.mu.Unlock()
	beats, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); p.beats(beats, s) }()
	defer func() { stop(); s.Close(); <-done }()
	for {
		m, err := s.Receive()
		if err != nil {
			return nil // The Node dials again.
		}
		switch v := m.GetMessage().(type) {
		case *controlv1.StreamResponse_Snapshot:
			err = p.deliver(s, v.Snapshot.GetNonce(), v.Snapshot.GetAssignment(), v.Snapshot.GetPromotion(), func() ([]byte, error) { return v.Snapshot.GetChunk(), nil })
		case *controlv1.StreamResponse_Delta:
			err = p.deliver(s, v.Delta.GetNonce(), v.Delta.GetAssignment(), v.Delta.GetPromotion(), func() ([]byte, error) {
				ops := make([]delta.Op, len(v.Delta.GetOps()))
				for i, op := range v.Delta.GetOps() {
					ops[i] = delta.Op{Kind: op.GetKind(), Name: op.GetName(), Replace: op.GetReplace()}
				}
				p.mu.Lock()
				defer p.mu.Unlock()
				if v.Delta.GetBaseDigest() != p.active.String() {
					return nil, fmt.Errorf("a Delta from %s to a Node that runs %s", v.Delta.GetBaseDigest(), p.active)
				}
				return delta.Apply(p.content, ops)
			})
		case *controlv1.StreamResponse_HeartbeatReply:
			err = p.promote(v.HeartbeatReply.GetPromotion())
		case *controlv1.StreamResponse_RevocationUpdate:
			err = p.revoke(ctx, s, v.RevocationUpdate)
		}
		if err != nil {
			return err
		}
	}
}

// unseal opens a signed object with the keys of the Node's anchor set.
func (p *player) unseal(o *controlv1.Signed, into any) error {
	online, err := p.set.Keys()
	if err != nil {
		return err
	}
	env, err := controlstream.Envelope(o)
	if err != nil {
		return err
	}
	return signed.Open(env, online, into)
}

// deliver takes an assignment: it answers with an Ack and runs it, or with
// a Nack and goes on with what it runs.
func (p *player) deliver(s controlstream.ClientStream, nonce []byte, assignment, promotion *controlv1.Signed, content func() ([]byte, error)) error {
	var a signed.Assignment
	if err := p.unseal(assignment, &a); err != nil {
		return err
	}
	data, err := content()
	if err != nil {
		return err
	}
	d := controlstore.Object{Kind: controlstore.KindRevision, Format: canonical.Format, Data: data}.Digest()
	epoch, err := a.StoreEpoch.Nanos()
	if err != nil {
		return err
	}
	if d.String() != a.Digest {
		return fmt.Errorf("the content of %s hashes to %s", a.Digest, d)
	}
	next := controlstore.Fence{Epoch: epoch, Seq: a.AssignmentSeq}
	p.mu.Lock()
	if p.fence.Epoch == next.Epoch && next.Seq < p.fence.Seq {
		p.mu.Unlock()
		return fmt.Errorf("assignment %d after %d", next.Seq, p.fence.Seq)
	}
	answer := &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{
		Nonce: nonce, Digest: a.Digest, StoreEpoch: controlstream.Timestamp(epoch), AssignmentSeq: a.AssignmentSeq,
	}}}
	if code := p.refuse(d); code != "" {
		answer = &controlv1.StreamRequest{Message: &controlv1.StreamRequest_Nack{Nack: &controlv1.Nack{
			Nonce: nonce, Digest: a.Digest, Code: code, Class: controlv1.NackClass_NACK_CLASS_DETERMINISTIC, Detail: "refused by the test",
		}}}
	} else {
		if d != p.active {
			p.ran = append(p.ran, d)
		}
		p.active, p.fence, p.content, p.rollout = d, next, slices.Clone(data), a.RolloutID
		if p.rollout != "" && p.counts[p.rollout] == nil {
			p.counts[p.rollout] = &controlv1.RolloutCounters{}
		}
	}
	p.mu.Unlock()
	if promotion != nil {
		if err := p.promote(promotion); err != nil {
			return err
		}
	}
	_ = s.Send(answer)
	return nil
}

// promote takes a promotion.
func (p *player) promote(o *controlv1.Signed) error {
	if o == nil {
		return nil
	}
	var v signed.Promotion
	if err := p.unseal(o, &v); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if v.PromotedDigest == p.active.String() {
		p.lkg = p.active
	}
	return nil
}

// revoke acknowledges a RevocationUpdate.
func (p *player) revoke(ctx context.Context, s controlstream.ClientStream, u *controlv1.RevocationUpdate) error {
	var mark signed.HighWaterMark
	if err := p.unseal(u.GetHighWaterMark(), &mark); err != nil {
		return err
	}
	env, err := signed.Sign(ctx, signed.KeySigner{Key: p.key}, signed.RevocationAck{Nonce: u.GetNonce(), Sequence: mark.Sequence})
	if err != nil {
		return err
	}
	_ = s.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Ack{Ack: &controlv1.Ack{Nonce: u.GetNonce(), Signature: controlstream.Signed(env)}}})
	return nil
}

// beats heartbeats every 15 s, a hundred requests further each time.
func (p *player) beats(ctx context.Context, s controlstream.ClientStream) {
	for {
		p.mu.Lock()
		h := &controlv1.Heartbeat{SchemaLevels: map[string]uint32{"ruralz/v1alpha1": 1}, Ready: true, RolloutCounters: map[string]*controlv1.RolloutCounters{}}
		if !p.active.IsZero() {
			h.ActiveDigest = p.active.String()
		}
		if !p.lkg.IsZero() {
			h.LkgDigest = p.lkg.String()
		}
		if c := p.counts[p.rollout]; c != nil {
			c.Requests += 100
			if p.failing(p.active) {
				c.ServerErrors += 50
			}
			h.RolloutCounters[p.rollout] = &controlv1.RolloutCounters{Requests: c.GetRequests(), ServerErrors: c.GetServerErrors()}
		}
		p.mu.Unlock()
		if s.Send(&controlv1.StreamRequest{Message: &controlv1.StreamRequest_Heartbeat{Heartbeat: h}}) != nil {
			return
		}
		if p.h.clk.Sleep(ctx, controlstream.HeartbeatInterval) != nil {
			return
		}
	}
}

// runs returns the Revision the Node runs, its Last-Known-Good, every one
// it ran and how many streams it opened.
func (p *player) runs() (active, lkg controlstore.Digest, ran []controlstore.Digest, opened int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active, p.lkg, slices.Clone(p.ran), p.opened
}

// drop loses the Node's stream.
func (p *player) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stream != nil {
		p.stream.Close()
	}
}

// playShop enrolls Nodes of the Cluster shop that live until the test ends.
func (h *harness) playShop(t *testing.T, n *node, token func() string, nodes int, refuse func(node string, d controlstore.Digest) string, failing func(controlstore.Digest) bool) []*player {
	t.Helper()
	out := make([]*player, nodes)
	for i := range out {
		p := &player{gateway: h.enrolled(t, n, token()), to: n, counts: map[string]*controlv1.RolloutCounters{}, failing: failing}
		p.refuse = func(d controlstore.Digest) string { return refuse(p.id, d) }
		p.live()
		out[i] = p
	}
	waitFor(t, "the Nodes to connect", func() bool {
		h.clk.Advance(500 * time.Millisecond)
		return len(n.r.live.Nodes(shop)) == nodes
	})
	return out
}

// shopRevision returns a Revision whose only Upstream has a port.
func shopRevision(port int) controlstore.Object {
	return controlstore.Object{Kind: controlstore.KindRevision, Format: canonical.Format, Data: fmt.Appendf(nil,
		`{"format":"%s","resources":[{"apiVersion":"ruralz/v1alpha1","kind":"Upstream","metadata":{"name":"cart"},"spec":{"endpoints":[{"address":"cart:%d"}]}}]}`, canonical.Format, port)}
}

// buildShop records a Revision of the Environment of shop with its build,
// which the leader promotes, and returns its digest.
func (n *node) buildShop(port int) controlstore.Digest {
	n.h.t.Helper()
	o := shopRevision(port)
	d, now := o.Digest(), n.h.clk.Now().UTC()
	id, err := ulid.New(now, rand.Reader)
	if err != nil {
		n.h.t.Fatal(err)
	}
	source := fleet.Source{Kind: fleet.SourceGit, Name: "https://git.example/config", Ref: strconv.Itoa(port), Time: now}
	meta, err := json.Marshal(fleet.RevisionMeta{Source: source, Levels: map[string]uint32{"ruralz/v1alpha1": 1}})
	if err != nil {
		n.h.t.Fatal(err)
	}
	n.propose([]controlstore.Object{o},
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: production, Digest: d, Meta: meta}},
		n.record(fleet.BucketBuilds, fleet.Key(production, id.String()), fleet.Build{ID: id.String(), Environment: production, Source: source, Digest: d, At: now}),
	)
	return d
}

// rolloutOf returns the Rollout of a Revision to shop.
func (n *node) rolloutOf(d controlstore.Digest) fleet.Rollout {
	n.h.t.Helper()
	var rs []fleet.Rollout
	var err error
	if viewErr := n.r.store.View(func(v controlstore.View) { rs, err = fleet.Rollouts(v, shop) }); viewErr != nil || err != nil {
		n.h.t.Fatal(viewErr, err)
	}
	if i := slices.IndexFunc(rs, func(r fleet.Rollout) bool { return r.Digest == d }); i >= 0 {
		return rs[i]
	}
	return fleet.Rollout{}
}

// TestRolloutsReachNodes: a build rolls out over the Control Stream to a
// Cluster of living Nodes. The first one reaches them all at once. After it,
// one outside the canary set gets nothing before its batch, however often it
// reconnects; every Node then runs the Revision and keeps it as its
// Last-Known-Good. A canary that answers with errors goes back to the
// previous Revision before another Node runs the new one, and a Node that
// refuses a Revision whose NACK does not reproduce is quarantined alone.
func TestRolloutsReachNodes(t *testing.T) {
	h := newHarness(t)
	n := h.trustedServe("")
	b := h.bootstrap(t, n)
	canary, percent, bake := v1alpha1.RolloutStrategyCanary, int32(25), v1alpha1.Duration(time.Minute)
	n.propose(nil,
		n.record(fleet.BucketEnvironments, production, fleet.Environment{Name: production}),
		n.record(fleet.BucketClusters, shop, fleet.Cluster{Name: shop, Spec: v1alpha1.ClusterSpec{
			Environment: production, Rollout: &v1alpha1.ClusterRollout{Strategy: &canary, Canary: &v1alpha1.Canary{Percent: &percent, Bake: &bake}},
		}}),
	)
	const failingPort, refusedPort = 82, 83
	var failing, refused atomic.Pointer[controlstore.Digest]
	var refusing atomic.Pointer[string]
	is := func(p *atomic.Pointer[controlstore.Digest], d controlstore.Digest) bool {
		v := p.Load()
		return v != nil && *v == d
	}
	nodes := h.playShop(t, n, func() string { return b.c.mint(bearer(b.adminToken)) }, 4, func(id string, d controlstore.Digest) string {
		if one := refusing.Load(); one != nil && *one == id && is(&refused, d) {
			return "RZ-CFG-036"
		}
		return ""
	}, func(d controlstore.Digest) bool { return is(&failing, d) })
	// until lets time pass until the Rollout of a Revision satisfies cond.
	until := func(what string, d controlstore.Digest, cond func(fleet.Rollout) bool) fleet.Rollout {
		t.Helper()
		var r fleet.Rollout
		defer func() {
			if !t.Failed() {
				return
			}
			t.Logf("%s: the Rollout is %+v", what, r)
			for _, p := range nodes {
				st, _ := n.r.live.Node(p.id)
				active, lkg, ran, opened := p.runs()
				t.Logf("Node %s runs %s, keeps %s, ran %v over %d streams: %+v", p.id, active, lkg, ran, opened, st)
			}
		}()
		waitFor(t, what, func() bool {
			h.clk.Advance(time.Second)
			r = n.rolloutOf(d)
			return cond(r)
		})
		return r
	}
	ended := func(r fleet.Rollout) bool { return r.State.Terminal() || r.State == fleet.RolloutPaused }
	running := func(d controlstore.Digest) []*player {
		return slices.DeleteFunc(slices.Clone(nodes), func(p *player) bool { active, _, _, _ := p.runs(); return active != d })
	}
	// complete waits until every Node keeps a Revision as its
	// Last-Known-Good, once its Rollout completed.
	complete := func(d controlstore.Digest) fleet.Rollout {
		t.Helper()
		r := until("the Rollout to end", d, ended)
		if r.State != fleet.RolloutComplete {
			t.Fatalf("the Rollout is %s: %s", r.State, r.Reason)
		}
		until("every Node to keep it", d, func(fleet.Rollout) bool {
			return !slices.ContainsFunc(nodes, func(p *player) bool { _, lkg, _, _ := p.runs(); return lkg != d })
		})
		return r
	}

	first := n.buildShop(80)
	if r := complete(first); r.Batches != 1 || r.Members != len(nodes) || r.Strategy != v1alpha1.RolloutStrategyAllAtOnce || len(r.Gates) != 0 {
		t.Errorf("the first Rollout is %+v, want one batch of every Node, which served nothing before", r)
	}
	second := n.buildShop(81)
	until("the canary Node to run the Revision", second, func(r fleet.Rollout) bool { return r.State == fleet.RolloutCanary && len(running(second)) == 1 })
	canaryNode := running(second)[0]
	for _, p := range nodes {
		for range 2 {
			if p == canaryNode {
				break
			}
			_, _, _, before := p.runs()
			p.drop()
			until("the Node to come back", second, func(fleet.Rollout) bool { _, _, _, now := p.runs(); return now > before })
		}
	}
	if r := n.rolloutOf(second); r.State != fleet.RolloutCanary || len(running(second)) != 1 {
		t.Errorf("after the reconnects the Rollout is %s and %d Nodes run its Revision, want the canary Node alone", r.State, len(running(second)))
	}
	complete(second)
	for _, p := range nodes {
		if _, _, ran, _ := p.runs(); !slices.Equal(ran, []controlstore.Digest{first, second}) {
			t.Errorf("Node %s ran %v, want each Revision once", p.id, ran)
		}
	}

	third := shopRevision(failingPort).Digest()
	failing.Store(&third)
	n.buildShop(failingPort)
	if r := until("the failing Rollout to end", third, ended); r.State != fleet.RolloutRolledBack || len(running(second)) != len(nodes) {
		t.Errorf("the failing Rollout is %s (%s), and %d Nodes run the previous Revision", r.State, r.Reason, len(running(second)))
	}
	if tried := slices.DeleteFunc(slices.Clone(nodes), func(p *player) bool { _, _, ran, _ := p.runs(); return !slices.Contains(ran, third) }); len(tried) != 1 {
		t.Errorf("%d Nodes ran the failing Revision, want the canary Node alone", len(tried))
	}

	// The canary Node takes the fourth Revision, and one of the others refuses
	// it: a Rollout's order depends on its ID, so the test picks that Node once
	// it knows the canary.
	fourth := shopRevision(refusedPort).Digest()
	refused.Store(&fourth)
	n.buildShop(refusedPort)
	until("the canary Node to run the fourth Revision", fourth, func(r fleet.Rollout) bool {
		return r.State == fleet.RolloutCanary && len(running(fourth)) == 1
	})
	one := nodes[0]
	if one == running(fourth)[0] {
		one = nodes[1]
	}
	refusing.Store(&one.id)
	if r := until("the refused Rollout to end", fourth, ended); r.State != fleet.RolloutComplete || len(running(fourth)) != len(nodes)-1 {
		t.Errorf("the Rollout one Node refuses is %s (%s), and %d Nodes run it", r.State, r.Reason, len(running(fourth)))
	}
	var q fleet.Quarantine
	var held bool
	if err := n.r.store.View(func(v controlstore.View) {
		q, _, held, _ = fleet.Get[fleet.Quarantine](v, fleet.BucketQuarantine, fleet.Key(shop, one.id))
	}); err != nil || !held || q.Reason != fleet.QuarantineNack {
		t.Errorf("the Node that refused it has the quarantine %+v (%v), %v", q, held, err)
	}
}
