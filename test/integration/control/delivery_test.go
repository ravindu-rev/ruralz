// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"net/http"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/config/revision"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestDelivery takes the Nodes of one deployment through what they are sent
// and what they answer
// (docs/architecture/04-control-plane-and-gitops.md "Control Stream").
func TestDelivery(t *testing.T) {
	s := newSite(t)
	d := s.bringUp(t, "shop", "", binding{directory: "bundles/first", environment: "first"})
	t.Run("the first Revision", func(t *testing.T) { firstRevision(t, d) })
	s.commit(t, map[string]string{"bundle/ruralz.yaml": s.bundle()}, "Add the Bundle")
	t.Run("a Delta of what changed", func(t *testing.T) { deltaOfChanges(t, d) })
	t.Run("a Snapshot over an unknown base", func(t *testing.T) { unknownBase(t, d) })
	t.Run("a Delta that does not patch", func(t *testing.T) { spoiledDelta(t, d) })
	t.Run("a signature made while away", func(t *testing.T) { signedWhileAway(t, d) })
}

// firstRevision: a Node that enrolls before its Environment has a Revision
// is not ready; it takes the first one as a Snapshot, acknowledges it,
// serves its Route and is ready, and the reply to a Heartbeat after the
// Rollout completed names the digest it keeps as its Last-Known-Good.
func firstRevision(t *testing.T, d *deployment) {
	c := d.newCluster("first", "")
	path, definition := c.definition()
	d.commit(t, map[string]string{path: definition}, "Define the first Cluster")
	d.announce(t)
	d.clk.until(t, "the Cluster to be defined", 0, func() bool {
		return d.staff.ops.try(t, http.MethodGet, "/api/v1/clusters/first", nil, nil) == nil
	})
	n := c.newNode(t)
	n.start(t)
	d.clk.until(t, "the Node to enroll and to open its stream", 0, func() bool { return n.id() != "" && len(d.tap.streamsOf(n.id())) > 0 })
	if n.ready() {
		t.Error("a Node without a Revision is ready")
	}
	digest := c.publish(t, "Add the first Bundle", map[string]string{"bundles/first/ruralz.yaml": d.bundle()})
	d.clk.until(t, "the Node to serve the Revision", 0, func() bool { return n.ready() && serve(c.nodes, "r0") })
	c.reaches(t, digest, "complete")
	d.clk.until(t, "the promoted digest to be the Last-Known-Good", 0, func() bool { return n.lastKnownGood() == digest })

	sent := d.tap.since(0, of(n.id(), isRevision))
	if len(sent) != 1 || sent[0].down.GetSnapshot() == nil {
		t.Fatalf("the Node was sent %v, want one Snapshot", sent)
	}
	answers := d.tap.since(0, of(n.id(), isAnswer))
	if len(answers) != 1 || !bytes.Equal(answers[0].up.GetAck().GetNonce(), sent[0].down.GetSnapshot().GetNonce()) {
		t.Errorf("the Node answered %v, want an Ack of the Snapshot", answers)
	}
	promotes := func(m message) bool { return m.down.GetHeartbeatReply().GetPromotion() != nil }
	if len(d.tap.since(0, of(n.id(), promotes))) == 0 {
		t.Error("no HeartbeatReply carried the promotion")
	}
	if got := n.metrics().Sum(catalog.ConfigRevisionInfo, promtext.L("revision", revisionLabel(t, digest), "role", "active")); got != 1 {
		t.Errorf("%s of the Revision = %v, want 1", catalog.ConfigRevisionInfo, got)
	}
	if got := d.leader(t).metrics().Sum(catalog.ControlRolloutsTotal, promtext.L("cluster", c.name, "state", "complete")); got != 1 {
		t.Errorf("%s = %v complete Rollouts, want 1", catalog.ControlRolloutsTotal, got)
	}
	c.stop(t)
}

// revisionLabel returns what the metrics of a Node call a Revision.
func revisionLabel(t *testing.T, digest string) string {
	t.Helper()
	d, err := revision.Parse(digest)
	if err != nil {
		t.Fatal(err)
	}
	return d.Short()
}

// deltaOfChanges: the next commit reaches a Node as one Delta of the
// resources it changed, on the Revision the Node runs.
func deltaOfChanges(t *testing.T, d *deployment) {
	c := d.newCluster("delta", "")
	base := c.release(t, "r1")
	n := c.start(t, 1)[0]
	mark := d.tap.mark()
	digest := c.release(t, "r2")
	c.reaches(t, digest, "complete")
	if !serve(c.nodes, "r2") {
		t.Error("the Node does not serve the Revision whose Rollout completed")
	}
	sent := d.tap.since(mark, of(n.id(), isRevision))
	if len(sent) != 1 || sent[0].down.GetDelta() == nil {
		t.Fatalf("the Node was sent %v, want one Delta", sent)
	}
	delta := sent[0].down.GetDelta()
	if delta.GetBaseDigest() != base {
		t.Errorf("the Delta patches %s, want %s, which the Node runs", delta.GetBaseDigest(), base)
	}
	if ops := delta.GetOps(); len(ops) != 1 || ops[0].GetKind() != "Policy" || ops[0].GetName() != "release" || len(ops[0].GetReplace()) == 0 {
		t.Errorf("the Delta changes %v, want the Policy release alone", ops)
	}
	c.stop(t)
}

// unknownBase: a Node that runs a Revision the deployment has no content
// of, as after a restore of an older backup, is sent a Snapshot. What the
// Node says it runs is changed on its way.
func unknownBase(t *testing.T, d *deployment) {
	c := d.newCluster("unknown", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	n.leave()
	digest := c.release(t, "r2")
	mark := d.tap.mark()
	other := revision.Sum([]byte("a Revision of another time")).String()
	d.tap.inject(func(m message) ([]proto.Message, bool) {
		if m.node != id || !isHello(m) && !isHeartbeat(m) || len(d.tap.since(mark, of(id, isRevision))) > 0 {
			return nil, false
		}
		up := proto.CloneOf(m.up)
		if h := up.GetHello(); h != nil {
			h.ActiveDigest = other
		} else {
			up.GetHeartbeat().ActiveDigest = other
		}
		return []proto.Message{up}, true
	})
	defer d.tap.inject(nil)
	n.back(d)
	d.clk.until(t, "the Node to serve the next release", 0, func() bool { return serve(c.nodes, "r2") })
	c.reaches(t, digest, "complete")
	sent := d.tap.since(mark, of(id, isRevision))
	if len(sent) == 0 || sent[0].down.GetSnapshot() == nil {
		t.Errorf("the Node was sent %v, want a Snapshot", sent)
	}
	c.stop(t)
}

// spoiledDelta: a Delta that does not patch to the digest it assigns is
// refused with RZ-CFG-027 while the Node goes on with what it runs, and the
// Snapshot that follows is acknowledged.
func spoiledDelta(t *testing.T, d *deployment) {
	c := d.newCluster("spoiled", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	var spoiled atomic.Bool
	mark := d.tap.mark()
	d.tap.inject(func(m message) ([]proto.Message, bool) {
		if m.node != id || len(m.down.GetDelta().GetOps()) == 0 || spoiled.Swap(true) {
			return nil, false
		}
		down := proto.CloneOf(m.down)
		op := down.GetDelta().GetOps()[0]
		op.Change = &controlv1.DeltaOp_Replace{Replace: bytes.Replace(op.GetReplace(), []byte("r2"), []byte("r3"), 1)}
		return []proto.Message{down}, true
	})
	defer d.tap.inject(nil)
	digest := c.release(t, "r2")
	c.reaches(t, digest, "complete")
	if !serve(c.nodes, "r2") {
		t.Error("the Node does not serve the Revision whose Rollout completed")
	}
	sent := d.tap.since(mark, of(id, isRevision))
	if len(sent) != 2 || sent[0].down.GetDelta() == nil || sent[1].down.GetSnapshot() == nil {
		t.Fatalf("the Node was sent %v, want a Delta and then a Snapshot", sent)
	}
	answers := d.tap.since(mark, of(id, isAnswer))
	if len(answers) != 2 || !bytes.Equal(answers[1].up.GetAck().GetNonce(), sent[1].down.GetSnapshot().GetNonce()) {
		t.Fatalf("the Node answered %v, want a Nack and then an Ack of the Snapshot", answers)
	}
	if nack := answers[0].up.GetNack(); nack.GetCode() != "RZ-CFG-027" || nack.GetClass() != controlv1.NackClass_NACK_CLASS_TRANSIENT ||
		!bytes.Equal(nack.GetNonce(), sent[0].down.GetDelta().GetNonce()) || nack.GetDigest() != digest {
		t.Errorf("the Node refused the Delta with %v, want a transient RZ-CFG-027 of %s", nack, digest)
	}
	if got := d.leader(t).metrics().Sum(catalog.ControlNacksTotal, promtext.L("cluster", c.name, "kind", "transient", "code", "RZ-CFG-027")); got != 1 {
		t.Errorf("%s = %v transient RZ-CFG-027, want 1", catalog.ControlNacksTotal, got)
	}
	c.stop(t)
}

// signedWhileAway: an online key rotation goes on while a Node is away,
// once the reconnect grace passed, and the Node, back again, is sent what
// it missed: the anchor set that lists the new key, and a Delta without
// ops whose assignment the new key signed, which it acknowledges without
// activating anything.
func signedWhileAway(t *testing.T, d *deployment) {
	c := d.newCluster("away", "")
	digest := c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	d.clk.until(t, "the Last-Known-Good", 0, func() bool { return n.lastKnownGood() == digest })
	activations := n.metrics().Sum(catalog.ConfigActivationsTotal, nil)
	old := d.trust(t).ActiveKeyID
	if v := d.view(t, id); v.Status.ActiveSigningKeyID != old {
		t.Fatalf("the Node runs what %s signed, want %s", v.Status.ActiveSigningKeyID, old)
	}

	n.leave()
	d.staff.root.call(t, http.MethodPost, "/api/v1/trust/rotate", nil, nil)
	d.anchor(t)
	d.clk.until(t, "the new key to sign", 0, func() bool { return d.trust(t).ActiveKeyID != old })
	signing := d.trust(t).ActiveKeyID
	if !n.degraded("detached") || n.metrics().Sum(catalog.NodeDetachedSeconds, nil) <= 0 || !n.ready() || !serve(c.nodes, "r1") {
		t.Error("a Node cut off from Ruralz Control does not say so, or does not go on serving")
	}

	mark := d.tap.mark()
	n.back(d)
	d.clk.until(t, "the Node to hold what the new key signed", 0, func() bool {
		v := d.view(t, id)
		return v.Status.ActiveSigningKeyID == signing && v.Status.LKGSigningKeyID == signing
	})
	sent := d.tap.since(mark, of(id, func(m message) bool { return isRevision(m) || isTrust(m) }))
	if len(sent) != 2 || !isTrust(sent[0]) || sent[1].down.GetDelta() == nil {
		t.Fatalf("the Node was sent %v, want a TrustUpdate and then a Delta", sent)
	}
	if delta := sent[1].down.GetDelta(); len(delta.GetOps()) != 0 || delta.GetBaseDigest() != digest {
		t.Errorf("the Delta patches %s with %v, want %s with nothing", delta.GetBaseDigest(), delta.GetOps(), digest)
	}
	if got := n.metrics().Sum(catalog.ConfigActivationsTotal, nil); got != activations {
		t.Errorf("%s went from %v to %v for a new signature", catalog.ConfigActivationsTotal, activations, got)
	}
	d.clk.until(t, "the old key to retire", 0, func() bool {
		for _, k := range d.trust(t).OnlineKeys {
			if k.KeyID == old {
				return k.State == "retired"
			}
		}
		return true
	})
	c.stop(t)
}
