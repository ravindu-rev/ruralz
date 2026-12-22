// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// shown checks that what an operator is shown of a Rollout counts every
// batch as the machine does.
func (w *walk) shown() {
	w.t.Helper()
	frozen := snapshot(w.in)
	p := progress(w.in)
	if !reflect.DeepEqual(frozen, snapshot(w.in)) {
		w.t.Fatal("progress changed its input")
	}
	if len(p.Batches) != len(w.in.Plan.Batches) {
		w.t.Fatalf("%d of %d batches are shown", len(p.Batches), len(w.in.Plan.Batches))
	}
	if w.in.Rollout.Revert != nil || w.in.Rollout.State.Terminal() {
		return
	}
	m := newMachine(&w.in)
	for b := range w.in.Rollout.Dispatched {
		s, got := m.share(b), p.Batches[b]
		if b > 0 {
			s.acked, s.lagging = s.acked-len(s.overdue), s.lagging+len(s.overdue)
		}
		if got.Acked != s.acked || got.Waiting != s.waiting || got.Lagging != s.lagging || got.Nodes != s.size || !got.Dispatched {
			w.t.Errorf("batch %d is shown as %+v, the machine counts %+v", b, got, s)
		}
	}
}

// member returns what is shown of a Node.
func (s *scene) member(id string) Member {
	s.t.Helper()
	ms := progress(s.in).Members
	i := slices.IndexFunc(ms, func(m Member) bool { return m.NodeID == id })
	if i < 0 {
		s.t.Fatalf("Node %s is not shown among %d", id, len(ms))
	}
	return ms[i]
}

// TestMembersOfARollout shows where a Node stands: what it answered, since
// when, and whether it counts as lagging.
func TestMembersOfARollout(t *testing.T) {
	const minute = time.Minute
	// Every case starts with the canary set of 4 Nodes dispatched, of a
	// Cluster of 40, and changes what is known of its first Node.
	hold := func(s *scene, id string, reason fleet.QuarantineReason) {
		s.in.Quarantined = map[string]fleet.Quarantine{id: {
			NodeID: id, Cluster: "prod-eu", Epoch: s.in.Epoch, Seq: s.in.Rollout.Seq, Reason: reason, Detail: "because", At: s.in.Now,
		}}
	}
	tests := []struct {
		name string
		set  func(s *scene, n *Node)
		want Member
	}{
		{
			name: "it is sent the assignment",
			set: func(s *scene, n *Node) {
				n.Delivery, n.Owed, n.Asked, n.AskedAt = fleet.DeliverySent, s.target(), s.target(), s.in.Now.Add(-minute)
			},
			want: Member{State: MemberWaiting, At: start().Add(-minute)},
		},
		{
			name: "its assignment waits",
			set:  func(s *scene, n *Node) { n.Delivery, n.Owed = fleet.DeliveryPending, s.target() },
			want: Member{State: MemberWaiting, Detail: "the assignment waits to be sent"},
		},
		{
			name: "it left before it answered",
			set:  func(s *scene, n *Node) { n.Connected, n.LastSeen = false, s.in.Now.Add(-minute) },
			want: Member{State: MemberWaiting, Detail: "it is not connected", At: start().Add(-minute)},
		},
		{
			name: "it acknowledged",
			set: func(s *scene, n *Node) {
				s.ack(n.NodeID)
				s.in.Acks.Acked.Set(0)
				n.AckedAt = s.in.Now.Add(-time.Second)
			},
			want: Member{State: MemberAck, At: start().Add(-time.Second)},
		},
		{
			name: "it acknowledged to the leader before",
			set:  func(s *scene, n *Node) { s.in.Acks.Acked.Set(0); n.ActiveDigest = digest("b") },
			want: Member{State: MemberAck},
		},
		{
			name: "it acknowledged and is not ready",
			set: func(s *scene, n *Node) {
				s.ack(n.NodeID)
				s.in.Acks.Acked.Set(0)
				n.Ready, n.UnreadyAt = false, s.in.Now.Add(-minute)
			},
			want: Member{State: MemberAck},
		},
		{
			name: "it acknowledged and is gone",
			set: func(s *scene, n *Node) {
				s.ack(n.NodeID)
				s.in.Acks.Acked.Set(0)
				n.Connected, n.LastSeen = false, s.in.Now.Add(-lostAfter)
			},
			want: Member{State: MemberLagging, Lagging: true, Detail: "it acknowledged the Revision and is gone since", At: start().Add(-lostAfter)},
		},
		{
			name: "it refused the Revision for now",
			set:  func(s *scene, n *Node) { s.refuse(n.NodeID, "RZ-CFG-028", false, ""); n.Nack.Detail = "no registry" },
			want: Member{State: MemberNack, Code: "RZ-CFG-028", Detail: "no registry", At: start()},
		},
		{
			name: "it refused another Revision",
			set: func(s *scene, n *Node) {
				s.refuse(n.NodeID, "RZ-CFG-028", false, "")
				n.Nack.Assignment.Digest = digest("a")
			},
			want: Member{State: MemberWaiting, Detail: "the assignment waits to be sent"},
		},
		{
			name: "it lags",
			set:  func(s *scene, n *Node) { hold(s, n.NodeID, fleet.QuarantineLagging) },
			want: Member{State: MemberQuarantined, Lagging: true, Quarantine: fleet.QuarantineLagging, Detail: "because", At: start()},
		},
		{
			name: "its NACK does not reproduce",
			set: func(s *scene, n *Node) {
				s.refuse(n.NodeID, "RZ-CFG-005", true, NackTransient)
				hold(s, n.NodeID, fleet.QuarantineNack)
			},
			want: Member{State: MemberQuarantined, Lagging: true, Quarantine: fleet.QuarantineNack, Code: "RZ-CFG-005", Detail: "because", At: start()},
		},
		{
			name: "an operator holds it back",
			set:  func(s *scene, n *Node) { hold(s, n.NodeID, fleet.QuarantineOperator) },
			want: Member{State: MemberQuarantined, Quarantine: fleet.QuarantineOperator, Detail: "because", At: start()},
		},
		{
			name: "it was not connected at the dispatch",
			set:  func(s *scene, n *Node) { s.in.Acks.Absent.Set(0); n.Connected = false },
			want: Member{State: MemberAbsent, Detail: "it was not connected when its batch was dispatched"},
		},
		{
			name: "it came late and refused the Revision",
			set:  func(s *scene, n *Node) { s.in.Acks.Absent.Set(0); s.refuse(n.NodeID, "RZ-CFG-028", false, "") },
			want: Member{State: MemberNack, Code: "RZ-CFG-028", At: start()},
		},
		{
			name: "it drained and left",
			set:  func(_ *scene, n *Node) { n.Connected, n.Draining = false, true },
			want: Member{State: MemberAbsent, Detail: "it drained and left"},
		},
		{
			name: "it is revoked",
			set:  func(s *scene, n *Node) { n.Connected = false; s.in.Revoked = map[string]bool{n.NodeID: true} },
			want: Member{State: MemberAbsent, Detail: "its identity is refused"},
		},
		{
			name: "the Rollout reverts and it has the Revision",
			set: func(s *scene, n *Node) {
				s.ack(n.NodeID)
				s.in.Acks.Acked.Set(0)
				s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now, Seq: 9, DeliveredAt: s.in.Now}
			},
			want: Member{State: MemberWaiting},
		},
		{
			name: "the Rollout reverts and it never took the Revision",
			set:  func(s *scene, _ *Node) { s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now} },
			want: Member{State: MemberReturned},
		},
		{
			name: "it returned",
			set: func(s *scene, n *Node) {
				s.in.Acks.Acked.Set(0)
				s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now, Seq: 9, DeliveredAt: s.in.Now}
				n.Acked = fleet.AssignmentRef{Epoch: 7, Seq: 9, Digest: digest("a")}
			},
			want: Member{State: MemberReturned},
		},
		{
			name: "it lagged before the Rollout reverted",
			set: func(s *scene, n *Node) {
				hold(s, n.NodeID, fleet.QuarantineLagging)
				s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now}
			},
			want: Member{State: MemberQuarantined, Quarantine: fleet.QuarantineLagging, Detail: "because", At: start()},
		},
		{
			name: "it does not return",
			set: func(s *scene, n *Node) {
				s.ack(n.NodeID)
				s.in.Acks.Acked.Set(0)
				s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now, Seq: 9, DeliveredAt: s.in.Now}
				hold(s, n.NodeID, fleet.QuarantineUnreverted)
			},
			want: Member{State: MemberQuarantined, Lagging: true, Quarantine: fleet.QuarantineUnreverted, Detail: "because", At: start()},
		},
		{
			name: "the Rollout reverts and it drained and left",
			set: func(s *scene, n *Node) {
				s.ack(n.NodeID)
				s.in.Acks.Acked.Set(0)
				n.Connected, n.Draining = false, true
				s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now, Seq: 9, DeliveredAt: s.in.Now}
			},
			want: Member{State: MemberAbsent, Detail: "it drained and left"},
		},
		{
			name: "the Rollout failed and it never returned",
			set: func(s *scene, n *Node) {
				s.in.Acks.Acked.Set(0)
				n.Connected = false
				s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now, Seq: 9, DeliveredAt: s.in.Now}
				s.in.Rollout.State = fleet.RolloutFailed
			},
			want: Member{State: MemberLagging, Lagging: true, Detail: "it did not return from the Revision"},
		},
		{
			name: "the Rollout rolled back",
			set: func(s *scene, _ *Node) {
				s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now, Seq: 9, DeliveredAt: s.in.Now}
				s.in.Rollout.State = fleet.RolloutRolledBack
			},
			want: Member{State: MemberReturned},
		},
		{
			name: "the Rollout completed with it, which left since",
			set: func(s *scene, n *Node) {
				s.in.Acks.Acked.Set(0)
				n.Connected, n.LastSeen = false, s.in.Now.Add(-lostAfter)
				s.in.Rollout.State = fleet.RolloutComplete
			},
			want: Member{State: MemberAck},
		},
		{
			name: "the Rollout completed without it",
			set:  func(s *scene, _ *Node) { s.in.Rollout.State = fleet.RolloutComplete },
			want: Member{State: MemberAbsent},
		},
		{
			name: "the Rollout completed and it lagged",
			set: func(s *scene, n *Node) {
				hold(s, n.NodeID, fleet.QuarantineLagging)
				s.in.Rollout.State = fleet.RolloutComplete
			},
			want: Member{State: MemberQuarantined, Lagging: true, Quarantine: fleet.QuarantineLagging, Detail: "because", At: start()},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScene(t, 40)
			s.step()
			id := s.batch(0)[0]
			n := s.node(id)
			tt.set(s, n)
			want := tt.want
			want.NodeID, want.Connected, want.Ready, want.ActiveDigest = id, n.Connected, n.Ready, n.ActiveDigest.String()
			if got := s.member(id); got != want {
				t.Errorf("the Node is shown as\n%+v, want\n%+v", got, want)
			}
		})
	}
}

// TestLaterBatchesAndLateNodes shows a Node of a batch that waits as
// queued, one of a later batch that is not ready for long as lagging, and
// one outside the plan as late, whatever became of it.
func TestLaterBatchesAndLateNodes(t *testing.T) {
	s := newScene(t, 40)
	s.canary(healthy())
	if got := s.member(s.batch(1)[0]); got.State != MemberQueued || got.Batch != 1 || got.Lagging || got.ActiveDigest != digest("a").String() {
		t.Errorf("a Node of the next batch is shown as %+v", got)
	}
	s.in.Nodes = append(s.in.Nodes, Node{NodeStatus: fleet.NodeStatus{NodeID: "late", Cluster: "prod-eu", Connected: true, Ready: true, LastSeen: s.in.Now}})
	if got := s.member("late"); !got.Late || got.State != MemberQueued {
		t.Errorf("a late Node is shown as %+v before the final batch", got)
	}
	s.pass(window(s.in.Rollout, 0))
	if s.in.Rollout.Dispatched != 2 {
		t.Fatalf("%d batches are dispatched", s.in.Rollout.Dispatched)
	}
	s.ack(s.batch(1)...)
	s.step()
	slow := s.node(s.batch(1)[0])
	slow.Ready, slow.UnreadyAt = false, s.in.Now.Add(-controlstream.AckTimeout)
	if got := s.member(slow.NodeID); got.State != MemberLagging || !got.Lagging || got.Detail != "it acknowledged the Revision and is not ready since" || got.At != slow.UnreadyAt {
		t.Errorf("a Node that is not ready is shown as %+v", got)
	}
	if b := progress(s.in).Batches; b[1].Lagging != 1 || b[1].Acked != len(s.batch(1))-1 || b[0].Acked != 4 || b[2].Dispatched {
		t.Errorf("the batches are shown as %+v", b)
	}
	slow.Ready, slow.UnreadyAt = true, time.Time{}
	for s.in.Rollout.Dispatched < s.in.Rollout.Batches {
		s.ack(s.batch(s.in.Rollout.Dispatched - 1)...)
		s.pass(time.Minute)
	}
	late := s.node("late")
	for _, tt := range []struct {
		name string
		set  func()
		want Member
	}{
		{"is sent the Revision", func() {
			late.Delivery, late.Owed, late.Asked, late.AskedAt = fleet.DeliverySent, s.target(), s.target(), s.in.Now
		}, Member{State: MemberWaiting, At: s.in.Now}},
		{"refuses it", func() { s.refuse("late", "RZ-CFG-028", false, "") }, Member{State: MemberNack, Code: "RZ-CFG-028", At: s.in.Now}},
		{"is quarantined", func() {
			s.in.Quarantined = map[string]fleet.Quarantine{"late": {NodeID: "late", Reason: fleet.QuarantineNack, Detail: "because", At: s.in.Now}}
		}, Member{State: MemberQuarantined, Quarantine: fleet.QuarantineNack, Code: "RZ-CFG-028", Detail: "because", At: s.in.Now}},
		{"acknowledges it", func() { s.in.Quarantined = nil; s.ack("late"); late.AckedAt = s.in.Now }, Member{State: MemberAck, At: s.in.Now}},
		{"has to return", func() { s.in.Rollout.Revert = &fleet.Revert{At: s.in.Now, Seq: 9, DeliveredAt: s.in.Now} }, Member{State: MemberWaiting}},
	} {
		tt.set()
		want := tt.want
		want.NodeID, want.Late, want.Connected, want.Ready = "late", true, late.Connected, late.Ready
		if !late.ActiveDigest.IsZero() {
			want.ActiveDigest = late.ActiveDigest.String()
		}
		if got := s.member("late"); got != want {
			t.Errorf("a late Node that %s is shown as\n%+v, want\n%+v", tt.name, got, want)
		}
	}
	late.Connected, late.ActiveDigest = false, digest("a")
	if ms := progress(s.in).Members; slices.ContainsFunc(ms, func(m Member) bool { return m.Late }) {
		t.Error("a late Node that left without the Revision is shown")
	}
	s.in.Rollout.State = fleet.RolloutRolledBack
	late.Connected = true
	if ms := progress(s.in).Members; len(ms) != 40 {
		t.Errorf("a Rollout that ended shows %d Nodes, want those of its plan", len(ms))
	}
}

// TestGateWindowIsShown shows what the Nodes of a batch served so far and
// when its gate window ends.
func TestGateWindowIsShown(t *testing.T) {
	s := newScene(t, 40)
	if p := progress(s.in); len(p.Batches) != 0 || len(p.Members) != 0 || p.Rollout.ID != s.in.Rollout.ID {
		t.Errorf("a pending Rollout shows %+v", p)
	}
	s.step()
	if b := progress(s.in).Batches[0]; b.Waiting != 4 || !b.GateEndsAt.IsZero() {
		t.Errorf("the canary set is shown as %+v before it acknowledged", b)
	}
	s.ack(s.batch(0)...)
	s.serve(healthy(), s.batch(0)...)
	s.step()
	want := Batch{
		Nodes: 4, Dispatched: true, Acked: 4, Counters: fleet.Counters{Requests: 2000, ServerErrors: 4},
		GateEndsAt: s.in.Now.Add(window(s.in.Rollout, 0)),
	}
	if b := progress(s.in).Batches; b[0] != want || b[1].Dispatched || b[1].GateEndsAt != (time.Time{}) {
		t.Errorf("the batches are shown as %+v, want the first %+v", b, want)
	}
	s.pass(window(s.in.Rollout, 0))
	if b := progress(s.in).Batches; !b[0].GateEndsAt.IsZero() || !b[1].Dispatched {
		t.Errorf("the batches are shown as %+v once the gate passed", b)
	}
}

// TestProgressOfARollout reads a Rollout on the leader from its start to
// its end, and writes nothing.
func TestProgressOfARollout(t *testing.T) {
	w, a := servedWorld(t, 40, baked(10, time.Minute))
	b := w.build("prod", commit("b"), "content b")
	for _, n := range w.of("eu") {
		n.on[b] = fault{nack: "RZ-CFG-028"}
	}
	w.until("canary", time.Minute, w.is("eu", b, fleet.RolloutCanary))
	w.pass(15 * time.Second)
	id := w.last("eu").ID
	read := func() Progress {
		t.Helper()
		commits := w.store.commits
		p, err := w.e.Progress(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if w.store.commits != commits {
			t.Error("reading a Rollout wrote to the Control Store")
		}
		return p
	}
	in := func(p Progress, state MemberState) int {
		n := 0
		for _, m := range p.Members {
			if m.State == state {
				n++
			}
		}
		return n
	}
	p := read()
	if in(p, MemberNack) != 4 || in(p, MemberQueued) != 36 || p.Batches[0].Waiting != 4 || p.Waiting != "4 of the 4 Nodes of batch 1 have not acknowledged the Revision" {
		t.Errorf("refused, the Rollout shows %d NACKs, %d queued, %+v and waits for %q", in(p, MemberNack), in(p, MemberQueued), p.Batches[0], p.Waiting)
	}
	if m := p.Members[0]; m.Code != "RZ-CFG-028" || m.At.IsZero() || !m.Connected || m.ActiveDigest != a.String() {
		t.Errorf("a Node that refused the Revision is shown as %+v", m)
	}

	for _, n := range w.of("eu") {
		delete(n.on, b)
	}
	w.until("acknowledged", 5*time.Minute, func() bool { return !w.last("eu").WindowAt.IsZero() })
	w.pass(controlstream.HeartbeatInterval)
	p = read()
	if in(p, MemberAck) != 4 || p.Batches[0].GateEndsAt.IsZero() || !strings.HasPrefix(p.Waiting, "the gate of batch 1 runs until ") {
		t.Errorf("acknowledged, the Rollout shows %d ACKs, %+v and waits for %q", in(p, MemberAck), p.Batches[0], p.Waiting)
	}
	if m := p.Members[0]; m.At.IsZero() || w.now().Sub(m.At) > time.Minute {
		t.Errorf("the Node acknowledged at %v, now %v", m.At, w.now())
	}

	// A new leader knows who acknowledged, not when.
	w.elect()
	w.tick()
	p = read()
	if in(p, MemberAck) != 4 || !p.Members[0].At.IsZero() {
		t.Errorf("a new leader shows %d ACKs, the first at %v", in(p, MemberAck), p.Members[0].At)
	}

	w.until("complete", 20*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	p = read()
	if in(p, MemberAck) != 40 || p.Waiting != "" || p.Rollout.State != fleet.RolloutComplete || len(p.Batches) != 4 || p.Batches[3].Acked != p.Batches[3].Nodes {
		t.Errorf("complete, the Rollout shows %d ACKs, waits for %q and has %+v", in(p, MemberAck), p.Waiting, p.Batches)
	}

	// What happens to a Node later changes nothing of it.
	w.pass(time.Minute)
	if err := w.e.QuarantineNode(t.Context(), w.of("eu")[3].status.NodeID, "", operator("omar")); err != nil {
		t.Fatal(err)
	}
	if p = read(); in(p, MemberAck) != 40 {
		t.Errorf("after a later quarantine the Rollout shows %d ACKs", in(p, MemberAck))
	}
}

// TestRolloutThatEndedShowsItsQuarantines keeps the Nodes that failed a
// Rollout in what it shows, for as long as they are quarantined.
func TestRolloutThatEndedShowsItsQuarantines(t *testing.T) {
	w, _ := servedWorld(t, 40, baked(10, time.Minute))
	b := w.build("prod", commit("b"), "content b")
	n := w.of("eu")[0]
	n.on[b] = fault{nack: "RZ-CFG-005", claims: true}
	w.until("complete", 30*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	p, err := w.e.Progress(t.Context(), w.last("eu").ID)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(p.Members, func(m Member) bool { return m.State == MemberQuarantined })
	if i < 0 || p.Members[i].NodeID != n.status.NodeID || !p.Members[i].Lagging || p.Members[i].Quarantine != fleet.QuarantineNack {
		t.Fatalf("the quarantined Node is at %d of %+v", i, p.Members)
	}
	if got := p.Batches[p.Members[i].Batch]; got.Lagging != 1 || got.Acked != got.Nodes-1 {
		t.Errorf("its batch is shown as %+v", got)
	}
}

// TestImpacts says what an approver decides about: what a revert changes in
// its Cluster, and what a promotion changes in each Cluster of its
// Environment, compiled once.
func TestImpacts(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", after("", true))
	w.cluster("eu", "prod", nil)
	w.cluster("us", "prod", nil)
	w.join("eu", 3)
	w.join("us", 3)
	approve := func(want controlstore.Digest) string {
		t.Helper()
		w.until("awaiting approval", time.Minute, w.moved("prod", fleet.PromotionAwaitingApproval))
		p := w.newest("prod")
		if p.Digest != want {
			t.Fatalf("the promotion is of %s, want %s", p.Digest, want)
		}
		if _, err := w.e.ApprovePromotion(t.Context(), p.ID, p.Digest, operator("anna")); err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	impacts := func(id string) []ClusterImpact {
		t.Helper()
		got, err := w.e.PromotionImpact(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	a := w.build("prod", commit("a"), "content a")
	w.compiler.impacts[a] = Impact{Classes: schemaidx.ImpactRouting}
	first := approve(a)
	want := []ClusterImpact{{Cluster: "eu", Impact: w.compiler.impacts[a]}, {Cluster: "us", Impact: w.compiler.impacts[a]}}
	if got := impacts(first); !slices.Equal(got, want) {
		t.Errorf("the first promotion changes %+v, want %+v", got, want)
	}
	w.until("complete", 10*time.Minute, w.moved("prod", fleet.PromotionComplete))

	b := w.build("prod", commit("b"), "content b")
	w.compiler.impacts[b] = Impact{Classes: schemaidx.ImpactSecurity, CapabilityGrant: true}
	w.until("awaiting approval", time.Minute, func() bool { return w.newest("prod").Digest == b })
	second := w.newest("prod").ID
	want = []ClusterImpact{{Cluster: "eu", From: a, Impact: w.compiler.impacts[b]}, {Cluster: "us", From: a, Impact: w.compiler.impacts[b]}}
	calls := w.compiler.calls
	for range 3 {
		if got := impacts(second); !slices.Equal(got, want) {
			t.Errorf("the promotion changes %+v, want %+v", got, want)
		}
	}
	if n := w.compiler.calls - calls; n != 1 {
		t.Errorf("one diff was compiled %d times", n)
	}

	// While it runs and after it ended it is shown with what it replaced.
	approve(b)
	w.until("complete in the first Cluster", 10*time.Minute, w.is("eu", b, fleet.RolloutComplete))
	if got := impacts(second); !slices.Equal(got, want) {
		t.Errorf("half way the promotion changes %+v, want %+v", got, want)
	}
	w.until("complete", 10*time.Minute, w.moved("prod", fleet.PromotionComplete))
	w.pass(5 * time.Second)
	c := w.build("prod", commit("c"), "content c")
	approve(c)
	w.until("complete", 10*time.Minute, w.is("us", c, fleet.RolloutComplete))
	if got := impacts(second); !slices.Equal(got, want) {
		t.Errorf("a promotion of before changes %+v, want %+v", got, want)
	}

	// A revert is compared with what its Cluster runs.
	w.compiler.impacts[a] = Impact{Classes: schemaidx.ImpactTraffic}
	r, err := w.e.StartRollout(t.Context(), "eu", a, operator("omar"))
	if codeOf(err) != CodeHeld {
		t.Fatalf("StartRollout of an older target = %v", err)
	}
	calls = w.compiler.calls
	if got, err := w.e.RolloutImpact(t.Context(), r.ID); err != nil || got != w.compiler.impacts[a] || w.compiler.calls != calls {
		t.Errorf("RolloutImpact = %+v, %v after %d compilations, want %+v", got, err, w.compiler.calls-calls, w.compiler.impacts[a])
	}
}

// TestImpactOfDefinitions has none: the changes say what they relax.
func TestImpactOfDefinitions(t *testing.T) {
	w := newWorld(t)
	w.environment("prod", nil)
	w.cluster("eu", "prod", nil)
	id := strings.Repeat("0", 26)
	w.put(fleet.BucketPromotions, id, fleet.Promotion{
		ID: id, Kind: fleet.PromotionDefinitions, Source: commit("a"), State: fleet.PromotionAwaitingApproval, Needs: 1, At: w.now(),
		Changes: []fleet.DefinitionChange{{Kind: v1alpha1.KindEnvironment, Name: "prod", Environment: &v1alpha1.EnvironmentSpec{}, Relaxes: []string{"spec.promotion.requireApproval"}}},
	})
	w.elect()
	if got, err := w.e.PromotionImpact(t.Context(), id); err != nil || got != nil {
		t.Errorf("PromotionImpact of definitions = %+v, %v", got, err)
	}
}

// TestComparisonsAreBounded forgets the diffs of long ago, and none that
// failed is remembered.
func TestComparisonsAreBounded(t *testing.T) {
	w, a := servedWorld(t, 3, nil)
	w.compiler.broken = true
	if _, err := w.e.compare(t.Context(), a, a); err == nil {
		t.Error("compare hides that the compiler failed")
	}
	w.compiler.broken = false
	for i := range maxImpacts + 10 {
		w.e.compared.known[replacement{to: digest(fmt.Sprint(i))}] = Impact{}
		if _, err := w.e.compare(t.Context(), a, a); err != nil {
			t.Fatal(err)
		}
		delete(w.e.compared.known, replacement{from: a, to: a})
	}
	if n := len(w.e.compared.known); n > maxImpacts {
		t.Errorf("%d diffs are remembered, want at most %d", n, maxImpacts)
	}
	// One comparison runs at a time, and who waits for it may give up.
	w.e.compared.turn <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := w.e.compare(ctx, a, a); !errors.Is(err, context.Canceled) {
		t.Errorf("compare without a turn = %v", err)
	}
	<-w.e.compared.turn
}

// TestReadsOfWhatIsNotThere answer with not found, and a replica that does
// not lead with RZ-CP-004.
func TestReadsOfWhatIsNotThere(t *testing.T) {
	w, _ := servedWorld(t, 3, nil)
	reads := map[string]func() error{
		"Progress":        func() error { _, err := w.e.Progress(t.Context(), "none"); return err },
		"RolloutImpact":   func() error { _, err := w.e.RolloutImpact(t.Context(), "none"); return err },
		"PromotionImpact": func() error { _, err := w.e.PromotionImpact(t.Context(), "none"); return err },
	}
	for name, read := range reads {
		if err := read(); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("%s of none = %v", name, err)
		}
	}
	w.term.End()
	for name, read := range reads {
		if err := read(); codeOf(err) != "RZ-CP-004" {
			t.Errorf("%s without leading = %v", name, err)
		}
	}
}
