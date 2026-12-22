// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestTrust takes the trust of a deployment whose root is offline through
// its changes, which reach the Nodes over the streams they hold and cost
// none of their clients a request
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification").
func TestTrust(t *testing.T) {
	s := newSite(t)
	d := s.bringUp(t, "trust", "")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": s.bundle()}, "Add the Bundle")
	c := d.newCluster("trust", "")
	c.release(t, "r1")
	c.start(t, 2)
	t.Run("a newer anchor set", func(t *testing.T) { newerAnchorSet(t, c) })
	t.Run("a rotated online key", func(t *testing.T) { rotatedKey(t, c) })
	t.Run("a key the newest anchor set leaves out", func(t *testing.T) { keyLeftOut(t, c) })
	t.Run("a new trust root", func(t *testing.T) { nextRoot(t, c) })
	t.Run("a stolen online key", func(t *testing.T) { stolenKey(t, c) })
}

// anchored waits until every Node of the Cluster reports the anchor set the
// deployment accepted.
func (c *cluster) anchored(t *testing.T) {
	t.Helper()
	version := c.d.trust(t).AnchorSet.Version
	c.d.clk.until(t, "the Nodes of "+c.name+" to hold the accepted anchor set", 0, func() bool {
		return !slices.ContainsFunc(c.nodes, func(n *node) bool { return !c.d.view(t, n.id()).Status.AnchorSetVersion.Equal(version) })
	})
}

// undisturbed watches the Nodes of the Cluster from now on, and returns what
// checks that each held on to its stream, activated nothing and answered
// every request with 200.
func (c *cluster) undisturbed(t *testing.T) func() {
	t.Helper()
	streams := func() []int {
		out := make([]int, 0, len(c.nodes))
		for _, n := range c.nodes {
			out = append(out, last(c.d.tap.streamsOf(n.id())).number)
		}
		return out
	}
	activations := func() float64 {
		c.d.clk.fresh()
		sum := 0.0
		for _, n := range c.nodes {
			sum += n.metrics().Sum(catalog.ConfigActivationsTotal, nil)
		}
		return sum
	}
	held, activated, l := streams(), activations(), c.d.load(t, 2, c.nodes...)
	return func() {
		t.Helper()
		l.stop()
		if now := streams(); !slices.Equal(now, held) {
			t.Errorf("the Nodes hold the streams %v, want %v as before", now, held)
		}
		if now := activations(); now != activated {
			t.Errorf("%s went from %v to %v", catalog.ConfigActivationsTotal, activated, now)
		}
		for _, n := range c.nodes {
			if bad := l.refused(n); bad != 0 {
				t.Errorf("Node %s failed %d requests: %v", n.name, bad, l.of(n))
			}
		}
	}
}

// configured returns the messages about trust and Revisions that a Node was
// sent since a mark.
func (n *node) configured(mark int) []message {
	return n.s.tap.since(mark, of(n.id(), func(m message) bool { return isTrust(m) || isRevision(m) }))
}

// assignmentOf returns the signed assignment a message carries, or nil.
func assignmentOf(down *controlv1.StreamResponse) *controlv1.Signed {
	if d := down.GetDelta(); d != nil {
		return d.GetAssignment()
	}
	return down.GetSnapshot().GetAssignment()
}

// newerAnchorSet: an anchor set the deployment accepts goes to every
// connected Node in one TrustUpdate, which the Node acknowledges, and
// nothing else does.
func newerAnchorSet(t *testing.T, c *cluster) {
	check, mark := c.undisturbed(t), c.d.tap.mark()
	c.d.anchor(t)
	c.anchored(t)
	c.d.clk.walk(30 * time.Second)
	for _, n := range c.nodes {
		sent := n.configured(mark)
		if len(sent) != 1 || !isTrust(sent[0]) {
			t.Errorf("Node %s was sent %v, want one TrustUpdate", n.name, sent)
			continue
		}
		acknowledges := func(m message) bool {
			return bytes.Equal(m.up.GetAck().GetNonce(), sent[0].down.GetTrustUpdate().GetNonce())
		}
		if got := c.d.tap.since(mark, of(n.id(), acknowledges)); len(got) != 1 {
			t.Errorf("Node %s acknowledged the anchor set with %v, want one Ack", n.name, got)
		}
	}
	check()
}

// rotatedKey: once the Nodes hold the anchor set that adds the next online
// key, it signs what they run, which reaches them as a Delta without ops,
// and the key before it retires.
func rotatedKey(t *testing.T, c *cluster) {
	d := c.d
	old := d.trust(t).ActiveKeyID
	check, mark := c.undisturbed(t), d.tap.mark()
	d.staff.root.call(t, http.MethodPost, "/api/v1/trust/rotate", nil, nil)
	d.anchor(t)
	d.retires(t, old)
	c.resigned(t, mark, d.trust(t).ActiveKeyID)
	check()
}

// resigned checks that each Node was sent what it runs with the signature of
// a key, in Deltas without ops, and before them the newest anchor set, which
// a Node that enrolled since the mark has from its Enrollment.
func (c *cluster) resigned(t *testing.T, mark int, key string) {
	t.Helper()
	for _, n := range c.nodes {
		all := n.configured(mark)
		deltas, hellos := all, of(n.id(), isHello)
		if enrolled := len(c.d.tap.since(mark, hellos)) == len(c.d.tap.since(0, hellos)); !enrolled {
			if len(all) == 0 || !isTrust(all[0]) {
				t.Errorf("Node %s was sent %v, want a TrustUpdate first", n.name, all)
				continue
			}
			deltas = all[1:]
		}
		if len(deltas) == 0 || slices.ContainsFunc(deltas, func(m message) bool { return !isDelta(m) || len(m.down.GetDelta().GetOps()) != 0 }) {
			t.Errorf("Node %s was sent %v, want Deltas without ops after its anchor set", n.name, all)
		} else if got := assignmentOf(last(deltas).down).GetKeyId(); got != key {
			t.Errorf("the last assignment of Node %s is signed by %s, want %s", n.name, got, key)
		}
	}
}

// keyLeftOut: what decides whose assignments a Node takes is the newest
// anchor set. An assignment signed by a key of it is taken; once a newer
// set leaves the key out, the Node refuses the next one with RZ-CFG-033 and
// goes on with what it runs. The Rollout completes without that Node, which
// is quarantined until an operator has the Revision delivered again.
func keyLeftOut(t *testing.T, c *cluster) {
	d, n, other := c.d, c.nodes[0], c.nodes[1]
	id := n.id()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	online, err := signed.NewOnlineKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	d.tap.inject(func(m message) ([]proto.Message, bool) {
		if m.node != id || assignmentOf(m.down) == nil {
			return nil, false
		}
		var a signed.Assignment
		if json.Unmarshal(assignmentOf(m.down).GetPayload(), &a) != nil {
			return nil, false
		}
		env, err := signed.Sign(context.WithoutCancel(t.Context()), signed.KeySigner{Key: key}, a)
		if err != nil {
			return nil, false
		}
		down := proto.CloneOf(m.down)
		if x := down.GetDelta(); x != nil {
			x.Assignment = controlstream.Signed(env)
		} else {
			down.GetSnapshot().Assignment = controlstream.Signed(env)
		}
		return []proto.Message{down}, true
	})
	defer d.tap.inject(nil)
	d.anchor(t, func(set *signed.UnsignedAnchorSet) { set.OnlineKeys = append(set.OnlineKeys, online) })
	c.anchored(t)
	c.reaches(t, c.release(t, "r2"), "complete")
	if !serve(c.nodes, "r2") {
		t.Error("a Node refuses what a key of its newest anchor set signed")
	}

	d.anchor(t)
	c.anchored(t)
	mark := d.tap.mark()
	digest := c.release(t, "r3")
	c.reaches(t, digest, "complete")
	answers := d.tap.since(mark, of(id, isAnswer))
	if len(answers) != 1 || !isNack(answers[0]) {
		t.Fatalf("the Node answered %v, want one Nack", answers)
	}
	if nack := answers[0].up.GetNack(); nack.GetCode() != "RZ-CFG-033" || nack.GetClass() != controlv1.NackClass_NACK_CLASS_DETERMINISTIC || nack.GetDigest() != digest {
		t.Errorf("the Node refused %v, want a deterministic RZ-CFG-033 of %s", nack, digest)
	}
	if !serve([]*node{n}, "r2") || !n.ready() || !serve([]*node{other}, "r3") {
		t.Error("the Node that refused does not serve the Revision before, or the other one not the next")
	}
	quarantined := func(want float64) bool {
		return d.leader(t).metrics().Sum(catalog.ControlQuarantinedNodes, promtext.L("cluster", c.name)) == want && (d.view(t, id).State == "quarantined") == (want == 1)
	}
	d.clk.until(t, "the Node to be quarantined", 10*time.Second, func() bool { return quarantined(1) })
	if got := d.leader(t).metrics().Sum(catalog.ControlNacksTotal, promtext.L("cluster", c.name, "kind", "deterministic", "code", "RZ-CFG-033")); got != 1 {
		t.Errorf("%s = %v deterministic RZ-CFG-033, want 1", catalog.ControlNacksTotal, got)
	}

	d.tap.inject(nil)
	d.staff.ops.call(t, http.MethodPost, "/api/v1/drift", map[string]string{"nodeId": id, "action": "redeliver"}, nil)
	d.clk.until(t, "the Node to serve what its Cluster does", 0, func() bool { return serve(c.nodes, "r3") })
	d.clk.until(t, "the Node to leave quarantine", 10*time.Second, func() bool { return quarantined(0) })
}

// nextRoot: a root link that the trust root signs hands over to the next
// root. From then on Ruralz Control and the Nodes take anchor sets from the
// next root alone, a Node that starts again still does, and a new one
// enrolls under it.
func nextRoot(t *testing.T, c *cluster) {
	d := c.d
	check := c.undisturbed(t)
	next := newTrustRoot(d.owner)
	block, _ := pem.Decode(readFile(t, next.public))
	link, err := json.Marshal(signed.UnsignedRootLink{RootKey: block.Bytes})
	if err != nil {
		t.Fatal(err)
	}
	d.staff.sec.call(t, http.MethodPost, "/api/v1/trust/root-links", readFile(t, d.rootSigns(t, link)), nil)
	stale := readFile(t, d.rootSigns(t, d.trust(t).NextAnchorSet))
	if p := d.staff.sec.try(t, http.MethodPost, "/api/v1/trust/anchor-sets", stale, nil); p == nil || p.Code != "RZ-CP-024" {
		t.Errorf("an anchor set of the root before: %v, want RZ-CP-024", p)
	}
	d.root = next
	d.anchor(t)
	c.anchored(t)
	check()

	n := c.nodes[0]
	id := n.id()
	n.stop(t)
	n.start(t)
	d.clk.until(t, "the Node that started again to be attached", 0, func() bool { return n.ready() && !n.degraded("detached") })
	c.start(t, 1)
	c.reaches(t, c.release(t, "r4"), "complete")
	if !serve(c.nodes, "r4") || n.id() != id {
		t.Error("a Node does not serve what is delivered under the next root, or enrolled again for it")
	}
}

// stolenKey: an anchor set without the online key in use opens a storeEpoch
// and says since when that key is compromised. The next key signs at once
// what the Nodes run. A Node that holds the set and nothing yet that the
// next key signed does not boot what it accepted from the stolen one, and
// is not ready until Ruralz Control delivers.
func stolenKey(t *testing.T, c *cluster) {
	d, n := c.d, c.nodes[1]
	id, before := n.id(), d.trust(t)
	mark := d.tap.mark()
	others := *c
	others.nodes = []*node{c.nodes[0], c.nodes[2]}
	check := others.undisturbed(t)
	d.tap.inject(func(m message) ([]proto.Message, bool) { return nil, m.node == id && isRevision(m) })
	defer d.tap.inject(nil)
	d.staff.root.call(t, http.MethodPost, "/api/v1/trust/rotate", nil, nil)
	d.anchor(t, func(set *signed.UnsignedAnchorSet) {
		since := signed.Time{Time: epoch()}
		set.StoreEpoch, set.CompromisedSince = nil, &since
		set.OnlineKeys = slices.DeleteFunc(set.OnlineKeys, func(k signed.OnlineKey) bool { return k.KeyID == before.ActiveKeyID })
	})
	c.anchored(t)
	after := d.trust(t)
	if after.ActiveKeyID == before.ActiveKeyID || !after.StoreEpoch.After(before.StoreEpoch) {
		t.Errorf("%s signs in the storeEpoch %s, want another key than %s in one after %s", after.ActiveKeyID, after.StoreEpoch, before.ActiveKeyID, before.StoreEpoch)
	}
	d.clk.until(t, "the other Nodes to hold what the next key signed", 0, func() bool {
		return !slices.ContainsFunc(others.nodes, func(n *node) bool {
			v := d.view(t, n.id()).Status
			return v.ActiveSigningKeyID != after.ActiveKeyID || v.LKGSigningKeyID != after.ActiveKeyID || !v.Acked.StoreEpoch.Equal(after.StoreEpoch)
		})
	})
	others.resigned(t, mark, after.ActiveKeyID)
	check()

	if !n.ready() || !serve([]*node{n}, "r4") {
		t.Error("a Node stopped serving what it runs when its key was found stolen")
	}
	n.leave()
	n.stop(t)
	n.start(t)
	d.clk.holds(t, "the Node to refuse to boot what the stolen key signed", time.Minute, func() bool { return !n.ready() })
	d.tap.inject(nil)
	n.back(d)
	d.clk.until(t, "the Node to serve what is delivered", 0, func() bool { return n.ready() && serve([]*node{n}, "r4") })
	d.retires(t, before.ActiveKeyID)
}
