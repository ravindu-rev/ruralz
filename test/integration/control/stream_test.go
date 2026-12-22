// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"bytes"
	"crypto/tls"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/enrolltoken"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
)

// TestStreams takes one deployment through what happens to the streams of
// its Nodes: how they begin and end, who holds one, and what is left of
// them when a replica goes
// (docs/architecture/04-control-plane-and-gitops.md "Admission on 8091",
// "Delivery and acknowledgment" and "The Node's side").
func TestStreams(t *testing.T) {
	s := newSite(t)
	d := s.bringUp(t, "streams", "")
	s.commit(t, map[string]string{"bundle/ruralz.yaml": s.bundle()}, "Add the Bundle")
	t.Run("from Hello to the Drain", func(t *testing.T) { helloToDrain(t, d) })
	t.Run("a copied identity", func(t *testing.T) { copiedIdentity(t, d) })
	t.Run("a stale nonce", func(t *testing.T) { staleNonce(t, d) })
	t.Run("a replica that drains", func(t *testing.T) { drainedReplica(t, d) })
	t.Run("the replica that holds an Ack dies", func(t *testing.T) { lostAck(t, d) })
	t.Run("an assignment of a deposed leader", func(t *testing.T) { deposedLeader(t, d) })
}

// taken is how a stream ends that a newer one of its node.id replaced: the
// gRPC status AlreadyExists with the code.
const taken = "6 RZ-CP-002"

// knock opens a stream with a certificate, an empty one for none, on a ready
// replica, as Node n does, and returns the RZ code it ends with, "" when the
// replica admits it.
func (d *deployment) knock(t *testing.T, n *node, certificate *tls.Certificate) string {
	t.Helper()
	token, err := enrolltoken.Parse(strings.TrimSpace(string(readFile(t, n.tokenFile))))
	if err != nil {
		t.Fatal(err)
	}
	ready := d.streams()
	d.turn++
	client, err := controlstream.NewClient(controlstream.ClientOptions{
		Address: ready[d.turn%len(ready)], ServerCAs: func() []string { return []string{token.ServerCA} },
		Certificate: func() (*tls.Certificate, error) { return certificate, nil }, Clock: d.clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.clk.run(t, "a stream as Node "+n.name, func() {
		var st controlstream.ClientStream
		if st, err = client.Open(t.Context(), &controlv1.Hello{BinaryVersion: "0.2.0"}); err == nil {
			_, err = st.Receive()
			st.Close()
		}
	})
	code, coded := errcode.CodeOf(err)
	if err != nil && !coded {
		t.Fatalf("a stream as Node %s: %v", n.name, err)
	}
	return code
}

// helloToDrain: a stream begins with a Hello and a Heartbeat, which gets
// its reply although nothing is there to deliver; one without a client
// certificate gets RZ-CP-003 as an answer and not a TLS failure; and it
// ends, without an error, once the Node said in a last Heartbeat that it
// drains and closed its half.
func helloToDrain(t *testing.T, d *deployment) {
	c := d.newCluster("greeting", "")
	digest := c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	d.clk.until(t, "the Last-Known-Good", 0, func() bool { return n.lastKnownGood() == digest })
	n.leave()
	d.clk.until(t, "the Node to be detached", 0, func() bool { return n.degraded("detached") })
	mark := d.tap.mark()
	n.back(d)
	d.clk.until(t, "a reply on a new stream", 0, func() bool { return len(d.tap.since(mark, of(id, isReply))) > 0 })
	got := d.tap.since(mark, of(id, func(m message) bool { return !isRevocation(m) && !isAck(m) }))
	if len(got) < 3 || !isHello(got[0]) || !isHeartbeat(got[1]) || !isReply(got[2]) || got[2].at.Sub(got[1].at) >= controlstream.HeartbeatInterval {
		t.Errorf("the stream began with %v, want a Hello, a Heartbeat and its reply at once", got)
	} else if h := got[0].up.GetHello(); h.GetActiveDigest() != digest || h.GetLkgDigest() != digest || h.GetAssignmentSeq() == 0 {
		t.Errorf("the Hello says %v, want the Revision and the assignment the Node has", h)
	}

	if code := d.knock(t, n, &tls.Certificate{}); code != controlstream.CodeIdentity {
		t.Errorf("a stream without a certificate ended with %q, want %s", code, controlstream.CodeIdentity)
	}

	n.stop(t)
	d.clk.until(t, "the stream to end", 0, func() bool { return !last(d.tap.streamsOf(id)).ended.IsZero() })
	beats, end := d.tap.since(mark, of(id, isHeartbeat)), last(d.tap.streamsOf(id))
	if said := last(beats); !said.up.GetHeartbeat().GetDraining() || end.status != "0" || end.ended.Sub(said.at) > time.Second {
		t.Errorf("the stream ended with status %q %s after %s, want 0 within 1s of a Heartbeat that drains", end.status, end.ended.Sub(said.at), said)
	}
}

// copiedIdentity: of two Nodes on copies of one data directory, the newest
// stream wins: the older one ends with RZ-CP-002, at once on the same
// replica and within a report of the replicas to the leader on another.
// Once their streams ended each other three times, a newer one is refused
// while the one held lives; both Nodes go on serving throughout.
func copiedIdentity(t *testing.T, d *deployment) {
	c := d.newCluster("copied", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	n.stop(t)
	twin := c.newNode(t)
	if err := os.CopyFS(twin.dir, os.DirFS(n.dir)); err != nil {
		t.Fatal(err)
	}
	here, there := d.replicas[0], d.replicas[1]

	n.pin(here)
	n.start(t)
	d.clk.until(t, "the Node to serve again", 0, func() bool { return n.ready() && last(d.tap.streamsOf(id)).ended.IsZero() })
	held := len(d.tap.streamsOf(id)) - 1
	n.pin()
	twin.pin(here)
	twin.start(t)
	d.clk.until(t, "the newer stream on the same replica to end the older one", 0, func() bool { return !d.tap.streamsOf(id)[held].ended.IsZero() })
	s := d.tap.streamsOf(id)
	if older, newer := s[held], s[held+1]; older.replica != newer.replica || !strings.HasPrefix(older.status, taken) || older.ended.Sub(newer.began) > time.Second {
		t.Errorf("the older stream on %s ended with %q %s after the newer one on %s began, want %s at once",
			older.replica, older.status, older.ended.Sub(newer.began), newer.replica, taken)
	}

	twin.pin()
	n.pin(there)
	d.clk.until(t, "the newer stream on another replica to end the older one", 0, func() bool { return !d.tap.streamsOf(id)[held+1].ended.IsZero() })
	s = d.tap.streamsOf(id)
	if older, newer := s[held+1], s[held+2]; older.replica == newer.replica || !strings.HasPrefix(older.status, taken) || older.ended.Sub(newer.began) > 6*time.Second {
		t.Errorf("the older stream on %s ended with %q %s after the newer one on %s began, want %s within a report",
			older.replica, older.status, older.ended.Sub(newer.began), newer.replica, taken)
	}

	twin.pin(here)
	var holder stream
	d.clk.until(t, "a newer stream to be refused while the one held lives", 0, func() bool {
		s := d.tap.streamsOf(id)
		newest := last(s)
		for _, older := range s[held+2 : len(s)-1] {
			if older.ended.IsZero() && strings.HasPrefix(newest.status, taken) {
				holder = older
				return true
			}
		}
		return false
	})
	d.clk.holds(t, "the stream held to live, and both Nodes to serve", time.Minute, func() bool {
		for _, s := range d.tap.streamsOf(id) {
			if s.number == holder.number && !s.ended.IsZero() {
				return false
			}
		}
		return serve(c.nodes, "r1")
	})
	if v := d.view(t, id); !v.Status.Connected || v.Status.Replica == "" {
		t.Errorf("the Node reads %+v while one of the two holds its stream, want connected", v.Status)
	}
	c.stop(t)
}

// staleNonce: an Ack with the nonce of an earlier message changes nothing,
// although it names the assignment of the last one: the Node owes its
// answer, and the assignment goes out again after the ACK timeout, which
// the Node, running it, acknowledges without activating anything.
func staleNonce(t *testing.T, d *deployment) {
	const ackTimeout = 60 * time.Second
	c := d.newCluster("stale", "")
	first := c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	d.clk.until(t, "the Last-Known-Good", 0, func() bool { return n.lastKnownGood() == first })
	old := d.tap.since(0, of(id, isAnswer))[0].up.GetAck().GetNonce()
	activations := n.metrics().Sum(catalog.ConfigActivationsTotal, promtext.L("result", "activated"))
	var changed atomic.Bool
	mark := d.tap.mark()
	d.tap.inject(func(m message) ([]proto.Message, bool) {
		if m.node != id || !isAnswer(m) || changed.Swap(true) {
			return nil, false
		}
		up := proto.CloneOf(m.up)
		up.GetAck().Nonce = old
		return []proto.Message{up}, true
	})
	defer d.tap.inject(nil)
	second := c.release(t, "r2")
	d.clk.until(t, "the Node to serve the next release", 0, func() bool { return changed.Load() && serve(c.nodes, "r2") })
	d.clk.until(t, "the leader to know what the Node was sent", 0, func() bool { return d.view(t, id).Status.Owed.Digest == second })
	d.clk.holds(t, "the Rollout to wait for the Node's answer", 45*time.Second, func() bool {
		v := d.view(t, id)
		return c.rollouts(t)[0].State == "progressing" && v.Status.Acked.Digest == first && v.Status.Owed.Digest == second
	})
	c.reaches(t, second, "complete")
	sent := d.tap.since(mark, of(id, isRevision))
	if len(sent) != 2 || sent[1].at.Sub(sent[0].at) < ackTimeout {
		t.Errorf("the Node was sent %v, want its assignment again %s later", sent, ackTimeout)
	}
	if got := n.metrics().Sum(catalog.ConfigActivationsTotal, promtext.L("result", "activated")); got != activations+1 {
		t.Errorf("%s went from %v to %v, want one more", catalog.ConfigActivationsTotal, activations, got)
	}
	c.stop(t)
}

// drainedReplica: a replica that stops, the leader, first sends its Nodes
// elsewhere with a Reconnect; each is back on another replica within twice
// the time it named, and no request through a Node fails meanwhile.
func drainedReplica(t *testing.T, d *deployment) {
	c := d.newCluster("drained", "")
	c.release(t, "r1")
	leaving := d.leader(t)
	for range 3 {
		n := c.newNode(t)
		if len(c.nodes) < 3 {
			n.pin(leaving)
		}
		n.start(t)
	}
	d.clk.until(t, "the Nodes to be ready", 0, func() bool { return ready(c.nodes) })
	l := d.load(t, 2, c.nodes...)
	defer l.stop()
	d.clk.walk(controlstream.HeartbeatInterval)
	for _, n := range c.nodes {
		n.back(d)
	}
	mark := d.tap.mark()
	leaving.stop(t)
	next := d.leader(t)
	for _, n := range c.nodes {
		d.clk.until(t, "Node "+n.name+" to hold a stream", 0, func() bool { return last(d.tap.streamsOf(n.id())).ended.IsZero() })
	}
	for _, n := range c.nodes[:2] {
		told := d.tap.since(mark, of(n.id(), isReconnect))
		if len(told) != 1 || told[0].replica != leaving.name || told[0].down.GetReconnect().GetReason() != controlv1.ReconnectReason_RECONNECT_REASON_DRAIN {
			t.Errorf("Node %s was told %v, want one Reconnect for the drain of %s", n.name, told, leaving.name)
			continue
		}
		wait, back := told[0].down.GetReconnect().GetRetryAfter().AsDuration(), last(d.tap.streamsOf(n.id()))
		if took := back.began.Sub(told[0].at); back.replica == leaving.name || wait < time.Second || took < wait || took > 2*wait+maxStep {
			t.Errorf("Node %s was on %s %s after the Reconnect, want another replica between %s and twice that", n.name, back.replica, took, wait)
		}
	}
	d.clk.walk(controlstream.HeartbeatInterval)
	l.stop()
	for _, n := range c.nodes {
		if bad := l.refused(n); bad != 0 || l.of(n)[http.StatusOK] == 0 || !n.ready() {
			t.Errorf("Node %s answered %v while the replica drained, want 200 alone", n.name, l.of(n))
		}
	}

	leaving.start(t)
	d.clk.until(t, "the replica to be back", 0, leaving.ready)
	digest := c.release(t, "r2")
	c.reaches(t, digest, "complete")
	if !serve(c.nodes, "r2") {
		t.Errorf("the Nodes do not serve the release %s led", next.name)
	}
	c.stop(t)
}

// lostAck: a Node whose Ack reached a replica that died before the leader
// heard of it is acknowledged all the same: its next Hello names the
// assignment it runs, so the Rollout completes with one delivery and one
// activation. So it is when that replica was the leader, whose Rollout the
// next one goes on with.
func lostAck(t *testing.T, d *deployment) {
	c := d.newCluster("lost", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	id := n.id()
	activated := func() float64 {
		return n.metrics().Sum(catalog.ConfigActivationsTotal, promtext.L("result", "activated"))
	}
	for _, tt := range []struct {
		name, release string
		pick          func(*testing.T) *replica
	}{
		{"a follower", "r2", d.follower},
		{"the leader", "r3", d.leader},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dying := tt.pick(t)
			n.moveTo(t, dying)
			n.back(d)
			before, activations := c.rollouts(t), activated()
			mark := d.tap.mark()
			var cut atomic.Bool
			d.tap.inject(func(m message) ([]proto.Message, bool) {
				if m.node == id && isAck(m) && isAnswer(m) && !cut.Swap(true) {
					// The Ack is in: from here on the replica reaches nobody.
					dying.link.sever()
				}
				return nil, false
			})
			defer d.tap.inject(nil)
			digest := c.release(t, tt.release)
			d.clk.until(t, "the Node to answer "+dying.name, 0, cut.Load)
			dying.kill()
			leader := d.leader(t)
			r := c.reaches(t, digest, "complete")
			sent := d.tap.since(mark, of(id, isRevision))
			if len(sent) != 1 || sent[0].replica != dying.name {
				t.Errorf("the Node was sent %v, want its assignment once, by %s", sent, dying.name)
			}
			if got := activated(); got != activations+1 {
				t.Errorf("%s went from %v to %v, want one more", catalog.ConfigActivationsTotal, activations, got)
			}
			if after := c.rollouts(t); len(after) != len(before)+1 || after[1].ID != before[0].ID || after[0].ID != r.ID {
				t.Errorf("the Cluster has %d Rollouts under %s and had %d", len(after), leader.name, len(before))
			}
			if !serve(c.nodes, tt.release) {
				t.Error("the Node does not serve the Revision whose Rollout completed")
			}
			dying.start(t)
			d.clk.until(t, dying.name+" to be back", 0, dying.ready)
		})
	}
	c.stop(t)
}

// deposedLeader: what a leader signed before another one took over is below
// what the Node accepted since. A Node that is sent it again refuses it by
// its sequence alone, with RZ-CFG-033 and as transient, since a replica that
// is behind may send it, and nothing changes for it anywhere.
func deposedLeader(t *testing.T, d *deployment) {
	c := d.newCluster("deposed", "")
	c.release(t, "r1")
	n := c.start(t, 1)[0]
	earlier := d.tap.since(0, of(n.id(), isSnapshot))[0]
	deposed := d.leader(t)
	deposed.stop(t)
	next := d.leader(t)
	digest := c.release(t, "r2")
	c.reaches(t, digest, "complete")
	d.refuses(t, n, earlier, controlv1.NackClass_NACK_CLASS_TRANSIENT)
	d.clk.holds(t, "the Node to go on with what the next leader signed", 30*time.Second, func() bool {
		v := d.view(t, n.id())
		return serve(c.nodes, "r2") && v.Status.Acked.Digest == digest && v.Status.Nack == nil && v.State != "quarantined"
	})
	if got := next.metrics().Sum(catalog.ControlNacksTotal, promtext.L("cluster", c.name)); got != 0 {
		t.Errorf("%s = %v for a message %s never sent, want 0", catalog.ControlNacksTotal, got, next.name)
	}
	deposed.start(t)
	d.clk.until(t, deposed.name+" to be back", 0, deposed.ready)
	c.stop(t)
}

// refuses replays a message of before to a Node and checks that the Node
// refuses its assignment: with a transient Nack one that is over, by its
// sequence, and with a deterministic one what no key it trusts signed.
func (d *deployment) refuses(t *testing.T, n *node, earlier message, class controlv1.NackClass) {
	t.Helper()
	answer := d.replay(t, n, earlier)
	if nack := answer.up.GetNack(); nack.GetCode() != "RZ-CFG-033" || nack.GetClass() != class {
		t.Errorf("Node %s answered %v with %v, want RZ-CFG-033 as %v", n.name, earlier, answer, class)
	}
}

// replay has a Snapshot or Delta of before follow the next HeartbeatReply of
// a Node, under a nonce of its own, and returns what the Node answered, the
// zero message when it ended its stream instead.
func (d *deployment) replay(t *testing.T, n *node, earlier message) message {
	t.Helper()
	nonce, err := controlstream.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	again := proto.CloneOf(earlier.down)
	if s := again.GetSnapshot(); s != nil {
		s.Nonce = nonce
	} else {
		again.GetDelta().Nonce = nonce
	}
	id, mark := n.id(), d.tap.mark()
	var on atomic.Int64 // the stream it was sent on, once it was
	on.Store(-1)
	d.tap.inject(func(m message) ([]proto.Message, bool) {
		if m.node != id || !isReply(m) || !on.CompareAndSwap(-1, int64(m.stream)) {
			return nil, false
		}
		return []proto.Message{m.down, again}, true
	})
	defer d.tap.inject(nil)
	var answers []message
	d.clk.until(t, "Node "+n.name+" to answer "+earlier.String(), 0, func() bool {
		answers = d.tap.since(mark, of(id, func(m message) bool {
			return bytes.Equal(m.up.GetAck().GetNonce(), nonce) || bytes.Equal(m.up.GetNack().GetNonce(), nonce)
		}))
		return len(answers) > 0 || slices.ContainsFunc(d.tap.streamsOf(id), func(s stream) bool {
			return int64(s.number) == on.Load() && !s.ended.IsZero()
		})
	})
	if len(answers) == 0 {
		return message{}
	}
	return answers[0]
}
