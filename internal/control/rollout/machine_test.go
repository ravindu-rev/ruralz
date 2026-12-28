// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// start is when every scene begins, long after its streams became steady.
func start() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }

// scene is one Rollout and the reports of its Cluster's Nodes: steps apply
// what Step decides, as the engine commits it.
type scene struct {
	t  *testing.T
	in Input
	// states are the states the Rollout went through.
	states []fleet.RolloutState
	// delivered are the delivery changes, in order.
	delivered []Delivery
	last      Decision
}

// newScene returns a pending canary Rollout of Revision b over a, in a
// Cluster of n connected Nodes that all run a, half of whose count is
// known.
func newScene(t *testing.T, n int) *scene {
	t.Helper()
	s := &scene{t: t, in: Input{
		Now: start(), Steady: start().Add(-time.Hour), Epoch: 7, Next: 5,
		Rollout: fleet.Rollout{
			ID: "01ROLLOUT", Cluster: "prod-eu", Environment: "prod", Digest: digest("b"), Previous: digest("a"),
			State: fleet.RolloutPending, Strategy: v1alpha1.RolloutStrategyCanary, Spec: canarySpec(10), At: start(),
			Baseline: fleet.Baseline{Requests: 10000, ServerErrors: 50, From: fleet.BaselinePrevious},
		},
		Count: uint32(n), Known: uint32(n), Published: uint32(n), //nolint:gosec // G115: a few Nodes.
	}}
	for _, id := range names(n) {
		s.in.Nodes = append(s.in.Nodes, Node{NodeStatus: fleet.NodeStatus{
			NodeID: id, Cluster: "prod-eu", Connected: true, Ready: true, ConnectedAt: start().Add(-time.Hour), LastSeen: start(),
			ActiveDigest: digest("a"), Acked: fleet.AssignmentRef{Epoch: 7, Seq: 4, Digest: digest("a")},
			Delivery: fleet.DeliverySettled, Counters: map[string]fleet.Counters{},
		}})
	}
	s.states = []fleet.RolloutState{fleet.RolloutPending}
	return s
}

// step applies decisions until one changes nothing.
func (s *scene) step() Decision {
	s.t.Helper()
	for i := 0; ; i++ {
		if i > 20 {
			s.t.Fatal("the Rollout does not settle")
		}
		before := s.in.Rollout
		d := Step(s.in)
		s.last = d
		if d.Discard {
			if !Allowed(before.State, None) {
				s.t.Errorf("a %s Rollout was discarded", before.State)
			}
			s.states = append(s.states, None)
			return d
		}
		if d.Done() {
			return d
		}
		if d.Rollout.State != before.State {
			if !Allowed(before.State, d.Rollout.State) {
				s.t.Errorf("transition %s to %s is not in the state table", before.State, d.Rollout.State)
			}
			s.states = append(s.states, d.Rollout.State)
		}
		s.in.Rollout, s.in.Acks = d.Rollout, d.Acks
		if d.Plan != nil {
			o, err := d.Plan.Object()
			if err != nil {
				s.t.Fatalf("plan: %v", err)
			}
			s.in.Plan, s.in.Rollout.Plan = *d.Plan, o.Digest()
		}
		if d.Deliver != "" {
			s.delivered = append(s.delivered, d.Deliver)
		}
		if d.Deliver == DeliverFirst || d.Deliver == DeliverPrevious {
			s.in.Next++
			s.in.Quarantined = nil
		}
		for _, q := range d.Quarantine {
			if s.in.Quarantined == nil {
				s.in.Quarantined = map[string]fleet.Quarantine{}
			}
			if !q.Holds(s.in.Epoch, s.in.Rollout.Seq) {
				s.t.Errorf("quarantine %+v does not hold the assignment %d", q, s.in.Rollout.Seq)
			}
			s.in.Quarantined[q.NodeID] = q
		}
	}
}

// node returns a Node of the scene.
func (s *scene) node(id string) *Node {
	i := slices.IndexFunc(s.in.Nodes, func(n Node) bool { return n.NodeID == id })
	if i < 0 {
		s.t.Fatalf("no Node %s", id)
	}
	return &s.in.Nodes[i]
}

// batch returns the node.ids of a batch.
func (s *scene) batch(b int) []string {
	from, to := span(s.in.Plan, b)
	return s.in.Plan.Nodes[from:to]
}

// target is the assignment the Rollout delivers.
func (s *scene) target() fleet.AssignmentRef {
	return fleet.AssignmentRef{Epoch: s.in.Epoch, Seq: s.in.Rollout.Seq, Digest: s.in.Rollout.Digest}
}

// ack makes Nodes acknowledge the Rollout's assignment.
func (s *scene) ack(ids ...string) {
	for _, id := range ids {
		n := s.node(id)
		n.Owed, n.Acked, n.Delivery, n.Nack, n.Class = s.target(), s.target(), fleet.DeliverySettled, nil, ""
		n.ActiveDigest, n.LastSeen = s.in.Rollout.Digest, s.in.Now
	}
}

// serve sets what each Node counted for the Rollout.
func (s *scene) serve(c fleet.Counters, ids ...string) {
	for _, id := range ids {
		s.node(id).Counters = map[string]fleet.Counters{s.in.Rollout.ID: c}
	}
}

// refuse makes a Node answer the assignment with a NACK, after which its
// stream has it pending.
func (s *scene) refuse(id, code string, claimed bool, class NackClass) {
	n := s.node(id)
	n.Owed, n.Delivery = s.target(), fleet.DeliveryPending
	n.Nack = &fleet.NodeNack{Assignment: s.target(), Code: code, Deterministic: claimed, At: s.in.Now, Count: 1}
	n.Class = class
}

// pass moves time on, every connected Node still heard.
func (s *scene) pass(d time.Duration) Decision {
	s.t.Helper()
	s.in.Now = s.in.Now.Add(d)
	for i := range s.in.Nodes {
		if s.in.Nodes[i].Connected {
			s.in.Nodes[i].LastSeen = s.in.Now
		}
	}
	return s.step()
}

// reset makes Nodes start again without their data: they run nothing and
// acknowledged nothing.
func (s *scene) reset(ids ...string) {
	for _, id := range ids {
		n := s.node(id)
		n.ActiveDigest, n.LKGDigest, n.Acked, n.Counters = controlstore.Digest{}, controlstore.Digest{}, fleet.AssignmentRef{}, nil
	}
}

// healthy is what a healthy Node of a small batch counts.
func healthy() fleet.Counters { return fleet.Counters{Requests: 500, ServerErrors: 1} }

// canary dispatches the canary set, lets it acknowledge and serve, and
// opens its gate window.
func (s *scene) canary(c fleet.Counters) {
	s.t.Helper()
	s.step()
	s.ack(s.batch(0)...)
	s.serve(c, s.batch(0)...)
	s.step()
	s.is(fleet.RolloutCanary)
	if s.in.Rollout.WindowAt != s.in.Now {
		s.t.Fatalf("the canary window opened at %v, want now", s.in.Rollout.WindowAt)
	}
}

// is checks the Rollout's state.
func (s *scene) is(want fleet.RolloutState) {
	s.t.Helper()
	if s.in.Rollout.State != want {
		s.t.Fatalf("the Rollout is %s (%s %s; %s), want %s", s.in.Rollout.State, s.in.Rollout.Code, s.in.Rollout.Reason, s.last.Waiting, want)
	}
}

// reason checks what the Rollout says of itself.
func (s *scene) reason(code, text string) {
	s.t.Helper()
	if s.in.Rollout.Code != code || !strings.Contains(s.in.Rollout.Reason, text) {
		s.t.Errorf("the Rollout says %q %q, want %q with %q", s.in.Rollout.Code, s.in.Rollout.Reason, code, text)
	}
}

// outcome checks the last gate result.
func (s *scene) outcome(batch int, want fleet.GateOutcome) {
	s.t.Helper()
	g := s.in.Rollout.Gates
	if len(g) == 0 || g[len(g)-1].Batch != batch || g[len(g)-1].Outcome != want {
		s.t.Errorf("gates = %+v, want the last one of batch %d %s", g, batch, want)
	}
}

// TestTransitionsMatchTheDocument compares the state table with Figure 3 of
// the control-plane document.
func TestTransitionsMatchTheDocument(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "04-control-plane-and-gitops.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, figure, ok := strings.Cut(string(b), "stateDiagram-v2")
	if !ok {
		t.Fatal("the document has no state diagram")
	}
	figure, _, _ = strings.Cut(figure, "```")
	state := func(name string) fleet.RolloutState {
		switch name {
		case "RolledBack":
			return fleet.RolloutRolledBack
		case "[*]":
			return None
		}
		return fleet.RolloutState(name)
	}
	var want []Transition
	for _, m := range regexp.MustCompile(`(?m)^\s*(\S+) --> ([A-Za-z\[\]*]+)`).FindAllStringSubmatch(figure, -1) {
		tr := Transition{From: state(m[1]), To: state(m[2])}
		if tr.From.Terminal() {
			if tr.To != None {
				t.Errorf("the figure lets a terminal state go on: %v", tr)
			}
			continue
		}
		if !slices.Contains(want, tr) {
			want = append(want, tr)
		}
	}
	got := Transitions()
	for _, tr := range want {
		if !slices.Contains(got, tr) {
			t.Errorf("the state table lacks %q to %q of the figure", tr.From, tr.To)
		}
	}
	for _, tr := range got {
		if !slices.Contains(want, tr) {
			t.Errorf("the figure lacks %q to %q of the state table", tr.From, tr.To)
		}
	}
	if len(want) == 0 {
		t.Error("the figure has no transitions")
	}
}

func TestPendingRolloutWaits(t *testing.T) {
	tests := []struct {
		name string
		set  func(*scene)
		code string
		want string
	}{
		{"for its approval", func(s *scene) {
			s.in.Rollout.Held = &fleet.Held{Needs: 2, Approvals: []fleet.Approval{{User: "ana"}}}
		}, CodeHeld, "1 of 2 approvals"},
		{"for Nodes that may still be reconnecting", func(s *scene) {
			s.in.Steady, s.in.Missing = s.in.Now.Add(-time.Minute), 3
			for i := range 3 {
				s.in.Nodes[i].Connected = false
			}
		}, "", "3 enrolled Nodes are not connected"},
		{"for half of the Cluster's Node count", func(s *scene) {
			s.in.Count = 41
		}, "", "20 Nodes are connected, fewer than half of the 41"},
		{"for Nodes on the way to their first Revision", func(s *scene) {
			s.reset(names(11)...)
		}, "", "9 Nodes are connected beside 11 that acknowledged no Revision yet, fewer than half of the 20"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScene(t, 20)
			tt.set(s)
			d := s.step()
			s.is(fleet.RolloutPending)
			if d.Code != tt.code || !strings.Contains(d.Waiting, tt.want) || len(s.delivered) != 0 {
				t.Errorf("waits with %q %q and delivered %v, want %q with %q and nothing", d.Code, d.Waiting, s.delivered, tt.code, tt.want)
			}
		})
	}
}

// TestSkewedRolloutIsDiscarded discards a pending Rollout once a member serves
// a lower schema level than its Revision needs: it delivered nothing, and as
// long as it stands no other Revision reaches the Cluster.
func TestSkewedRolloutIsDiscarded(t *testing.T) {
	tests := []struct {
		name string
		set  func(*scene)
		want string
	}{
		{"a member", func(s *scene) {
			s.in.Levels = map[string]uint32{"ruralz/v1alpha1": 2}
			for i := range s.in.Nodes {
				s.in.Nodes[i].SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 2}
			}
			s.node("node-0004").SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 1}
		}, "1 Nodes serve a lower schema level of ruralz/v1alpha1 than the Revision needs, node-0004 the first"},
		{"a Node that nothing is served to", func(s *scene) {
			s.in.Levels = map[string]uint32{"ruralz/v1alpha1": 2}
			for i := range s.in.Nodes {
				s.in.Nodes[i].SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 2}
			}
			s.reset("node-0007")
			s.in.Unserved = map[string]bool{"node-0007": true}
			s.node("node-0007").SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 1}
		}, "node-0007 the first"},
		{"a member that knows the apiVersion the Bundle was written in", func(s *scene) {
			// A field of level 2 in ruralz/v1alpha1 is one of level 0 in
			// ruralz/v1beta1, which every Node here knows.
			s.in.Levels = map[string]uint32{"ruralz/v1alpha1": 2}
			for i := range s.in.Nodes {
				s.in.Nodes[i].SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 2, "ruralz/v1beta1": 0}
			}
			s.node("node-0004").SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 1, "ruralz/v1beta1": 0}
		}, "1 Nodes serve a lower schema level of ruralz/v1alpha1 than the Revision needs, node-0004 the first"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScene(t, 20)
			tt.set(s)
			d := s.step()
			if !d.Discard || d.Code != CodeSkew || !strings.Contains(d.Waiting, tt.want) || len(s.delivered) != 0 {
				t.Errorf("discarded %t for %q %q, and delivered %v; want it discarded for %s with %q and nothing", d.Discard, d.Code, d.Waiting, s.delivered, CodeSkew, tt.want)
			}
		})
	}
	t.Run("not while Nodes may still be reconnecting", func(t *testing.T) {
		s := newScene(t, 20)
		tests[0].set(s)
		s.in.Steady, s.in.Missing = s.in.Now, 3
		for i := range 3 {
			s.in.Nodes[i].Connected = false
		}
		if d := s.step(); d.Discard || d.Code != "" || d.Wake != s.in.Now.Add(ReconnectGrace) {
			t.Errorf("the step is %+v, want it to wait for the end of the grace", d)
		}
	})
}

func TestPendingRolloutDispatches(t *testing.T) {
	t.Run("the canary set first", func(t *testing.T) {
		s := newScene(t, 20)
		s.step()
		s.is(fleet.RolloutCanary)
		r := s.in.Rollout
		if r.Dispatched != 1 || r.Batches != 4 || r.Members != 20 || r.FirstSeq != 5 || r.Seq != 5 || r.StartedAt != start() || r.BatchAt != start() {
			t.Errorf("the Rollout is %+v", r)
		}
		if !slices.Equal(s.delivered, []Delivery{DeliverFirst}) || len(s.batch(0)) != 2 {
			t.Errorf("delivered %v to %d Nodes, want the first batch of 2", s.delivered, len(s.batch(0)))
		}
	})
	t.Run("every Node under all-at-once", func(t *testing.T) {
		s := newScene(t, 20)
		s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
		s.step()
		s.is(fleet.RolloutProgressing)
		if s.in.Rollout.Batches != 1 || len(s.batch(0)) != 20 {
			t.Errorf("the plan has %d batches, the first of %d Nodes", s.in.Rollout.Batches, len(s.batch(0)))
		}
	})
	t.Run("to Nodes that nothing is served to, as members", func(t *testing.T) {
		// They started again without their data, and a quarantine keeps what
		// their Cluster serves from them: nothing but this Rollout brings
		// them a Revision, so waiting for one would never end.
		s := newScene(t, 20)
		s.reset(names(15)...)
		s.in.Unserved = map[string]bool{}
		for _, id := range names(15) {
			s.in.Unserved[id] = true
		}
		s.step()
		s.is(fleet.RolloutCanary)
		if s.in.Rollout.Members != 20 || len(s.batch(0)) != 2 {
			t.Errorf("the plan has %d members and a canary set of %d, want 20 and 2", s.in.Rollout.Members, len(s.batch(0)))
		}
	})
	t.Run("to Nodes that do not know the apiVersion its Bundle was written in", func(t *testing.T) {
		// The content names no apiVersion, so a Node needs the level of the
		// hub's form only: Nodes that know ruralz/v1beta1 and Nodes that do
		// not run one Revision.
		s := newScene(t, 20)
		s.in.Levels = map[string]uint32{"ruralz/v1alpha1": 2}
		for i := range s.in.Nodes {
			s.in.Nodes[i].SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 2}
		}
		s.node("node-0004").SchemaLevels = map[string]uint32{"ruralz/v1alpha1": 2, "ruralz/v1beta1": 0}
		s.step()
		s.is(fleet.RolloutCanary)
		if s.in.Rollout.Members != 20 {
			t.Errorf("the plan has %d members, want all 20", s.in.Rollout.Members)
		}
	})
	t.Run("within the grace once the whole count is connected", func(t *testing.T) {
		s := newScene(t, 20)
		s.in.Steady, s.in.Missing = s.in.Now, 4 // four enrolled Nodes that left before the last Rollout
		s.step()
		s.is(fleet.RolloutCanary)
	})
	t.Run("once the grace passed", func(t *testing.T) {
		s := newScene(t, 20)
		s.in.Steady, s.in.Missing = s.in.Now, 3
		for i := range 3 {
			s.in.Nodes[i].Connected = false
		}
		if d := s.step(); d.Wake != s.in.Now.Add(ReconnectGrace) {
			t.Errorf("wakes at %v, want the end of the grace", d.Wake)
		}
		s.pass(ReconnectGrace)
		s.is(fleet.RolloutCanary)
		if s.in.Rollout.Members != 17 {
			t.Errorf("the plan has %d members, want the 17 connected ones", s.in.Rollout.Members)
		}
	})
	t.Run("with fewer Nodes once an operator resumed it", func(t *testing.T) {
		s := newScene(t, 20)
		s.in.Count = 100
		s.step()
		s.is(fleet.RolloutPending)
		r, err := Resume(s.in.Rollout, s.in.Now)
		if err != nil {
			t.Fatal(err)
		}
		s.in.Rollout = r
		s.step()
		s.is(fleet.RolloutCanary)
	})
	t.Run("once enough approvers released it", func(t *testing.T) {
		s := newScene(t, 20)
		s.in.Rollout.Held = &fleet.Held{Needs: 1, Approvals: []fleet.Approval{{User: "ana"}}}
		s.step()
		s.is(fleet.RolloutCanary)
	})
}

func TestEmptyPlan(t *testing.T) {
	t.Run("completes at once without a Node count", func(t *testing.T) {
		s := newScene(t, 0)
		s.step()
		if want := []fleet.RolloutState{fleet.RolloutPending, fleet.RolloutCanary, fleet.RolloutProgressing, fleet.RolloutComplete}; !slices.Equal(s.states, want) {
			t.Errorf("states = %v, want %v", s.states, want)
		}
		if want := []Delivery{DeliverFirst, DeliverAll}; !slices.Equal(s.delivered, want) {
			t.Errorf("delivered %v, want %v", s.delivered, want)
		}
	})
	t.Run("holds with one", func(t *testing.T) {
		s := newScene(t, 0)
		s.in.Count = 12
		s.step()
		s.is(fleet.RolloutPending)
	})
}

func TestTombstonedTargetIsDiscarded(t *testing.T) {
	s := newScene(t, 4)
	s.in.TargetTombstoned = true
	s.step()
	s.is(fleet.RolloutCanary) // a promotion's Revision is not a rollback target

	s = newScene(t, 4)
	s.in.TargetTombstoned = true
	s.in.Rollout.StartedBy, s.in.Rollout.Held = "omar", &fleet.Held{Needs: 1}
	if d := s.step(); !d.Discard || d.Code != CodeTombstoned {
		t.Errorf("a held revert to a tombstoned Revision gives %+v, want it discarded with %s", d, CodeTombstoned)
	}
}

func TestCanaryPassesThroughEveryBatch(t *testing.T) {
	s := newScene(t, 40)
	s.canary(healthy())
	if d := s.pass(15*time.Minute - time.Second); d.Wake != s.in.Rollout.WindowAt.Add(15*time.Minute) {
		t.Errorf("wakes at %v, want the end of the bake", d.Wake)
	}
	s.is(fleet.RolloutCanary)
	s.pass(time.Second)
	s.is(fleet.RolloutProgressing)
	s.outcome(0, fleet.GatePassed)
	for b := 1; b < 4; b++ {
		if s.in.Rollout.Dispatched != b+1 || s.in.Rollout.BatchAt != s.in.Now {
			t.Fatalf("batch %d: %d batches are dispatched, the last at %v", b, s.in.Rollout.Dispatched, s.in.Rollout.BatchAt)
		}
		ids := s.batch(b)
		s.ack(ids[1:]...)
		if d := s.step(); !strings.Contains(d.Waiting, "1 of the") {
			t.Errorf("batch %d waits with %q", b, d.Waiting)
		}
		s.ack(ids[0])
		s.serve(healthy(), ids...)
		s.step()
		if s.in.Rollout.WindowAt != s.in.Now {
			t.Fatalf("batch %d: the window opened at %v, want now", b, s.in.Rollout.WindowAt)
		}
		s.pass(45*time.Second - time.Millisecond)
		s.is(fleet.RolloutProgressing)
		s.pass(time.Millisecond)
		s.outcome(b, fleet.GatePassed)
	}
	s.is(fleet.RolloutComplete)
	if want := []Delivery{DeliverFirst, DeliverNext, DeliverNext, DeliverNext, DeliverAll}; !slices.Equal(s.delivered, want) {
		t.Errorf("delivered %v, want %v", s.delivered, want)
	}
	if s.in.Rollout.NodeCount != 40 || s.in.Acks.Acked.Len() != 40 {
		t.Errorf("completed with count %d and %d ACKs, want 40 and 40", s.in.Rollout.NodeCount, s.in.Acks.Acked.Len())
	}
	if d := Step(s.in); !d.Done() || d.Rollout.State != fleet.RolloutComplete {
		t.Errorf("a complete Rollout went on: %+v", d)
	}
}

func TestAllAtOnceNeedsNoWindow(t *testing.T) {
	s := newScene(t, 10)
	s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
	s.in.Published = 0
	s.step()
	s.ack(names(10)...)
	s.step()
	s.is(fleet.RolloutComplete)
	if s.in.Rollout.NodeCount != 10 || len(s.in.Rollout.Gates) != 0 {
		t.Errorf("completed with count %d and gates %v, want the count known before and none", s.in.Rollout.NodeCount, s.in.Rollout.Gates)
	}
}

// TestCompletesWithANodeCount notes the published count with a complete
// Rollout, or the one known before while it is withheld, and never the size
// of a plan, which late Nodes are not in.
func TestCompletesWithANodeCount(t *testing.T) {
	for _, tt := range []struct {
		name             string
		published, known uint32
		want             uint32
	}{
		{"the published one", 12, 9, 12},
		{"the one known before while it is withheld", 0, 9, 9},
		{"none in the first minutes of a Cluster", 0, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newScene(t, 10)
			s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
			s.in.Published, s.in.Known = tt.published, tt.known
			s.step()
			s.ack(names(10)...)
			s.step()
			s.is(fleet.RolloutComplete)
			if s.in.Rollout.NodeCount != tt.want {
				t.Errorf("a Rollout of 10 Nodes completed with the count %d, want %d", s.in.Rollout.NodeCount, tt.want)
			}
		})
	}
}

func TestCanaryGateFails(t *testing.T) {
	tests := []struct {
		name string
		set  func(*scene)
		code string
		want string
		gate bool
	}{
		{"on a NACK that reproduces", func(s *scene) { s.refuse(s.batch(0)[0], "RZ-CFG-005", true, NackReproduced) }, "RZ-CFG-005", "refused the Revision with RZ-CFG-005", false},
		{"on a 5xx ratio above the baseline", func(s *scene) { s.serve(fleet.Counters{Requests: 500, ServerErrors: 50}, s.batch(0)...) }, "", "5xx ratio of 10.00%", true},
		{"on a Node that stays unready", func(s *scene) {
			n := s.node(s.batch(0)[1])
			n.Ready, n.UnreadyAt = false, s.in.Now.Add(-time.Minute)
		}, "", "is not ready", true},
		{"on an external gate", func(s *scene) {
			s.in.Readings = []Reading{{Name: "latency", Value: "0.9", At: s.in.Now, Broken: "0.9"}}
		}, "", "the value 0.9 of external gate latency does not hold", true},
	}
	limit := 0.5
	gate := v1alpha1.RolloutGate{Name: "latency", Prometheus: v1alpha1.PrometheusQuery{Query: "p99"}, Threshold: v1alpha1.GateThreshold{Max: &limit}, Interval: v1alpha1.Duration(time.Minute)}
	for _, tt := range tests {
		for _, auto := range []bool{true, false} {
			name := tt.name + ", autoRollback"
			if !auto {
				name = tt.name + ", no autoRollback"
			}
			t.Run(name, func(t *testing.T) {
				s := newScene(t, 40)
				s.in.Rollout.Spec.AutoRollback = &auto
				s.in.Rollout.Spec.Gates = []v1alpha1.RolloutGate{gate}
				s.canary(healthy())
				tt.set(s)
				s.pass(time.Second)
				if tt.gate {
					s.outcome(0, fleet.GateFailed)
				} else if len(s.in.Rollout.Gates) != 0 {
					t.Errorf("gates = %+v, want none", s.in.Rollout.Gates)
				}
				s.reason(tt.code, tt.want)
				if !auto {
					s.is(fleet.RolloutPaused)
					if s.in.Rollout.PausedFrom != fleet.RolloutCanary || !slices.Equal(s.delivered, []Delivery{DeliverFirst}) {
						t.Errorf("paused from %s with %v delivered", s.in.Rollout.PausedFrom, s.delivered)
					}
					return
				}
				s.is(fleet.RolloutCanary)
				if v := s.in.Rollout.Revert; v == nil || v.Seq != 6 || v.By != "" || !slices.Equal(s.delivered, []Delivery{DeliverFirst, DeliverPrevious}) {
					t.Errorf("revert %+v with %v delivered, want the previous Revision at 6", v, s.delivered)
				}
			})
		}
	}
}

// TestBrieflyUnreadyNodeHoldsTheGate checks that a canary Node that is not
// ready only fails the gate after an ACK timeout, and holds it until then.
func TestBrieflyUnreadyNodeHoldsTheGate(t *testing.T) {
	s := newScene(t, 40)
	s.canary(healthy())
	n := s.node(s.batch(0)[0])
	s.pass(15*time.Minute - 10*time.Second)
	n.Ready, n.UnreadyAt = false, s.in.Now
	s.pass(30 * time.Second)
	s.is(fleet.RolloutCanary)
	if !strings.Contains(s.last.Waiting, "disconnected or not ready") {
		t.Errorf("waits with %q", s.last.Waiting)
	}
	n.Ready, n.UnreadyAt = true, time.Time{}
	s.pass(time.Second)
	s.is(fleet.RolloutProgressing)
}

func TestThinGates(t *testing.T) {
	t.Run("a thin canary pauses, and resumes into the next batch", func(t *testing.T) {
		s := newScene(t, 40)
		s.canary(fleet.Counters{Requests: 10})
		s.pass(15 * time.Minute)
		s.is(fleet.RolloutPaused)
		s.outcome(0, fleet.GateThin)
		s.reason("", "served 40 of the 200 requests")
		s.pass(time.Hour)
		s.is(fleet.RolloutPaused)
		r, err := Resume(s.in.Rollout, s.in.Now)
		if err != nil {
			t.Fatal(err)
		}
		s.in.Rollout, s.states = r, append(s.states, r.State)
		s.is(fleet.RolloutCanary)
		s.step()
		s.is(fleet.RolloutProgressing)
		s.outcome(0, fleet.GateWaived)
		if s.in.Rollout.Dispatched != 2 {
			t.Errorf("%d batches are dispatched, want 2", s.in.Rollout.Dispatched)
		}
	})
	t.Run("a thin batch passes with a warning", func(t *testing.T) {
		s := newScene(t, 40)
		s.canary(healthy())
		s.pass(15 * time.Minute)
		s.ack(s.batch(1)...)
		s.step()
		s.pass(45 * time.Second)
		s.is(fleet.RolloutProgressing)
		s.outcome(1, fleet.GateThin)
		if s.in.Rollout.Dispatched != 3 || !strings.Contains(s.in.Rollout.Gates[1].Reason, "served 0 of the 200") {
			t.Errorf("the Rollout is %+v", s.in.Rollout)
		}
	})
	t.Run("a canary whose Nodes all left pauses", func(t *testing.T) {
		s := newScene(t, 10)
		s.step()
		n := s.node(s.batch(0)[0])
		n.Connected, n.Draining = false, true
		s.step()
		s.is(fleet.RolloutPaused)
		s.outcome(0, fleet.GateThin)
		s.reason("", "no Node of it is left to count")
	})
	t.Run("a canary whose Nodes never took the Revision fails", func(t *testing.T) {
		s := newScene(t, 10)
		s.step()
		n := s.node(s.batch(0)[0])
		n.Owed, n.Delivery = s.target(), fleet.DeliveryLagging
		s.step()
		s.outcome(0, fleet.GateFailed)
		s.reason("", "the canary gate failed: no Node acknowledged the Revision")
		if s.in.Rollout.Revert == nil {
			t.Error("the Rollout does not revert")
		}
	})
}

// TestUnansweredAssignment takes a Node that loses its stream each time it
// is sent an assignment for lagging, once the assignment and its retries
// had their time, and one that only had to reconnect not.
func TestUnansweredAssignment(t *testing.T) {
	asked := start()
	ref := fleet.AssignmentRef{Epoch: 7, Seq: 5, Digest: digest("b")}
	tests := []struct {
		name string
		node Node
		want time.Time
	}{
		{"nothing sent", Node{}, time.Time{}},
		{"sent, on the same stream", Node{Asked: ref, AskedAt: asked}, asked.Add(4 * time.Minute)},
		{
			"back shortly before the end",
			Node{Asked: ref, AskedAt: asked, Returns: 1, NodeStatus: fleet.NodeStatus{ConnectedAt: asked.Add(230 * time.Second)}},
			asked.Add(290 * time.Second),
		},
		{
			"back for the third time",
			Node{Asked: ref, AskedAt: asked, Returns: 3, NodeStatus: fleet.NodeStatus{ConnectedAt: asked.Add(230 * time.Second)}},
			asked.Add(4 * time.Minute),
		},
		{
			"waiting for admission",
			Node{Asked: ref, AskedAt: asked, Returns: 3, NodeStatus: fleet.NodeStatus{Delivery: fleet.DeliveryPending}},
			time.Time{},
		},
		{
			"refused, so not sent again",
			Node{Asked: ref, AskedAt: asked, NodeStatus: fleet.NodeStatus{
				Delivery: fleet.DeliveryPending, Owed: ref, Nack: &fleet.NodeNack{Assignment: ref, Code: "RZ-CFG-028", Deterministic: true},
			}},
			asked.Add(4 * time.Minute),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if is, end := tt.node.unanswered(asked.Add(time.Second)); is || !end.Equal(tt.want) {
				t.Errorf("unanswered = %t until %v, want it from %v on", is, end, tt.want)
			}
			if tt.want.IsZero() {
				return
			}
			if is, _ := tt.node.unanswered(tt.want.Add(-time.Second)); is {
				t.Error("the assignment is unanswered before its time")
			}
			if is, _ := tt.node.unanswered(tt.want); !is {
				t.Error("the assignment is not unanswered at its end")
			}
		})
	}
	t.Run("quarantines the Node and wakes for it", func(t *testing.T) {
		s := newScene(t, 40)
		s.step()
		ids := s.batch(0)
		s.ack(ids[1:]...)
		n := s.node(ids[0])
		n.Connected, n.Asked, n.AskedAt, n.Returns = false, s.target(), s.in.Now, 3
		if d := s.step(); !d.Wake.Equal(s.in.Now.Add(4 * time.Minute)) {
			t.Errorf("the next step is due at %v", d.Wake)
		}
		for range 8 {
			s.pass(29 * time.Second)
			n.LastSeen = s.in.Now
		}
		if len(s.in.Quarantined) != 0 {
			t.Fatalf("quarantined %v before the time", s.in.Quarantined)
		}
		s.pass(8 * time.Second)
		if q := s.in.Quarantined[ids[0]]; q.Reason != fleet.QuarantineLagging || !strings.Contains(q.Detail, "lost its stream each time") {
			t.Errorf("the Node is quarantined as %+v", q)
		}
	})
	t.Run("holds an unchecked NACK for as long only", func(t *testing.T) {
		s := newScene(t, 40)
		s.step()
		ids := s.batch(0)
		s.ack(ids[1:]...)
		s.refuse(ids[0], "RZ-CFG-028", true, "")
		n := s.node(ids[0])
		n.Asked, n.AskedAt = s.target(), s.in.Now
		s.pass(4*time.Minute - time.Second)
		if len(s.in.Quarantined) != 0 || s.in.Rollout.Revert != nil {
			t.Fatalf("before the time the Rollout is %+v with %v quarantined", s.in.Rollout, s.in.Quarantined)
		}
		s.pass(time.Second)
		if q := s.in.Quarantined[ids[0]]; q.Reason != fleet.QuarantineNack || q.Detail != "it answered the assignment with RZ-CFG-028, which could not be checked against the Revision" {
			t.Errorf("the Node is quarantined as %+v", q)
		}
	})
}

// TestClippedText cuts what a Node or a store says at a character, and
// keeps it valid UTF-8.
func TestClippedText(t *testing.T) {
	tests := []struct {
		name, in string
		limit    int
		want     string
	}{
		{"short", "abc", 3, "abc"},
		{"long", "abcd", 3, "abc..."},
		{"at a character", "ab\u00e9d", 3, "ab..."},
		{"not UTF-8", "a\xffb", 10, "a\ufffdb"},
		{"nothing", "", 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cut8(tt.in, tt.limit); got != tt.want {
				t.Errorf("cut8(%q, %d) = %q, want %q", tt.in, tt.limit, got, tt.want)
			}
		})
	}
	if got := clip(strings.Repeat("x", 1000)); len(got) != maxDetail+3 {
		t.Errorf("clip keeps %d bytes", len(got))
	}
}

func TestLaggingThreshold(t *testing.T) {
	tests := []struct {
		name    string
		nodes   int
		lagging int
		fails   bool
	}{
		{"one Node of a small batch may lag", 10, 1, false},
		{"two may not", 10, 2, true},
		{"5% of a large batch may lag", 100, 5, false},
		{"one more may not", 100, 6, true},
		{"every Node of the Cluster may not", 1, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScene(t, tt.nodes)
			s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
			s.step()
			ids := s.batch(0)
			for _, id := range ids[:tt.lagging] {
				s.node(id).Owed, s.node(id).Delivery = s.target(), fleet.DeliveryLagging
			}
			s.ack(ids[tt.lagging:]...)
			s.step()
			if tt.fails {
				if s.in.Rollout.Revert == nil {
					t.Errorf("%d of %d lagging Nodes did not fail the batch: %s", tt.lagging, tt.nodes, s.in.Rollout.State)
				}
				return
			}
			s.is(fleet.RolloutComplete)
			if len(s.in.Quarantined) != tt.lagging {
				t.Errorf("%d Nodes are quarantined, want %d", len(s.in.Quarantined), tt.lagging)
			}
		})
	}
}

// TestRefusalsThatLag names the refusal of a Node that lags in the record of
// the Rollout its batch fails: the refusal depends on the Node, so only the
// threshold decides, and it still is what an operator has to look into.
func TestRefusalsThatLag(t *testing.T) {
	const code, detail = "RZ-CFG-026", "secret file db/password does not exist"
	refuse := func(s *scene, ids ...string) {
		for _, id := range ids {
			s.refuse(id, code, false, "")
			s.node(id).Nack.Detail, s.node(id).Delivery = detail, fleet.DeliveryLagging
		}
	}
	refused := func(id string) string { return "; Node " + id + " refused the Revision with " + code + ": " + detail }
	atOnce := func(t *testing.T, n int) *scene {
		s := newScene(t, n)
		s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
		s.step()
		return s
	}
	ends := func(t *testing.T, s *scene, code, reason string) {
		t.Helper()
		if s.reason(code, reason); s.in.Rollout.Revert == nil {
			t.Error("the Rollout does not revert")
		}
		want := fleet.ReasonNodeNack
		if code == "" {
			want = fleet.ReasonRolledBack
		}
		if got := s.in.Rollout.ProgrammedReason(""); got != want {
			t.Errorf("Programmed does not hold for %s, want %s", got, want)
		}
	}
	t.Run("the whole canary", func(t *testing.T) {
		s := newScene(t, 10)
		s.step()
		id := s.batch(0)[0]
		refuse(s, id)
		s.step()
		s.outcome(0, fleet.GateFailed)
		if want := "no Node acknowledged the Revision" + refused(id); s.in.Rollout.Gates[0].Reason != want {
			t.Errorf("the gate failed since %q, want %q", s.in.Rollout.Gates[0].Reason, want)
		}
		ends(t, s, code, "the canary gate failed: no Node acknowledged the Revision"+refused(id))
	})
	t.Run("the only Node", func(t *testing.T) {
		s := atOnce(t, 1)
		refuse(s, s.batch(0)[0])
		s.step()
		ends(t, s, code, "no Node acknowledged the Revision"+refused(s.batch(0)[0]))
	})
	t.Run("the first of more than may lag, among others", func(t *testing.T) {
		s := atOnce(t, 10)
		ids := s.batch(0)
		s.node(ids[0]).Owed, s.node(ids[0]).Delivery = s.target(), fleet.DeliveryLagging
		refuse(s, ids[4], ids[2])
		s.ack(ids[1], ids[3], ids[5], ids[6], ids[7], ids[8], ids[9])
		s.step()
		ends(t, s, code, "3 of the 10 Nodes of batch 1 lag"+refused(ids[2]))
	})
	t.Run("without autoRollback", func(t *testing.T) {
		s := newScene(t, 10)
		auto := false
		s.in.Rollout.Spec.AutoRollback = &auto
		s.step()
		id := s.batch(0)[0]
		refuse(s, id)
		s.step()
		s.is(fleet.RolloutPaused)
		s.reason(code, "no Node acknowledged the Revision"+refused(id))
		if got := s.in.Rollout.ProgrammedReason(""); got != fleet.ReasonNodeNack {
			t.Errorf("Programmed does not hold for %s, want %s", got, fleet.ReasonNodeNack)
		}
	})
	t.Run("not a refusal of an earlier assignment", func(t *testing.T) {
		s := atOnce(t, 1)
		id := s.batch(0)[0]
		refuse(s, id)
		s.node(id).Nack.Assignment = s.node(id).Acked
		s.step()
		ends(t, s, "", "no Node acknowledged the Revision")
		if r := s.in.Rollout.Reason; strings.Contains(r, "refused") {
			t.Errorf("the Rollout says %q", r)
		}
	})
}

func TestQuarantinesOfARollout(t *testing.T) {
	tests := []struct {
		name string
		set  func(s *scene, id string)
		want fleet.QuarantineReason
	}{
		{"an assignment and its retries timed out", func(s *scene, id string) {
			s.node(id).Owed, s.node(id).Delivery = s.target(), fleet.DeliveryLagging
		}, fleet.QuarantineLagging},
		{"the retries of a NACK ran out", func(s *scene, id string) {
			s.refuse(id, "RZ-CFG-028", false, "")
			s.node(id).Delivery = fleet.DeliveryLagging
		}, fleet.QuarantineNack},
		{"a NACK that does not reproduce", func(s *scene, id string) {
			s.refuse(id, "RZ-CFG-026", true, NackTransient)
		}, fleet.QuarantineNack},
		{"a Node that vanished", func(s *scene, id string) {
			n := s.node(id)
			n.Connected, n.LastSeen = false, s.in.Now.Add(-lostAfter)
		}, fleet.QuarantineLagging},
		{"a transient NACK is retried", func(s *scene, id string) { s.refuse(id, "RZ-CFG-028", false, "") }, ""},
		{"a claim still being checked", func(s *scene, id string) { s.refuse(id, "RZ-CFG-005", true, "") }, ""},
		{"a Node that waits for admission", func(s *scene, id string) {
			s.node(id).Owed, s.node(id).Delivery = s.target(), fleet.DeliveryPending
		}, ""},
		{"a Node gone for less than its retries take", func(s *scene, id string) {
			n := s.node(id)
			n.Connected, n.LastSeen = false, s.in.Now.Add(time.Second-lostAfter)
		}, ""},
		{"a Node that may be reconnecting after a leader change", func(s *scene, id string) {
			n := s.node(id)
			n.Connected, n.LastSeen, s.in.Steady = false, s.in.Now.Add(-time.Hour), s.in.Now.Add(time.Second-ReconnectGrace)
		}, ""},
		{"a Node that drained and left", func(s *scene, id string) {
			n := s.node(id)
			n.Connected, n.Draining, n.LastSeen = false, true, s.in.Now.Add(-time.Hour)
		}, ""},
		{"a revoked Node", func(s *scene, id string) {
			n := s.node(id)
			n.Connected, n.LastSeen, s.in.Revoked = false, s.in.Now.Add(-time.Hour), map[string]bool{id: true}
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScene(t, 40)
			s.step()
			id := s.batch(0)[0]
			tt.set(s, id)
			s.step()
			q, held := s.in.Quarantined[id]
			if held != (tt.want != "") || q.Reason != tt.want {
				t.Errorf("quarantine = %+v, want reason %q", q, tt.want)
			}
			if held && (q.Cluster != "prod-eu" || q.Epoch != 7 || q.Seq != 5 || q.Detail == "") {
				t.Errorf("quarantine = %+v", q)
			}
		})
	}
}

// TestOperatorQuarantineCountsTowardNothing checks that a Node an operator
// holds back neither lags nor keeps the batch waiting.
func TestOperatorQuarantineCountsTowardNothing(t *testing.T) {
	s := newScene(t, 40)
	s.step()
	ids := s.batch(0)
	s.in.Quarantined = map[string]fleet.Quarantine{}
	for _, id := range ids[:3] {
		s.in.Quarantined[id] = fleet.Quarantine{NodeID: id, Epoch: 7, Seq: 5, Reason: fleet.QuarantineOperator}
	}
	s.ack(ids[3])
	s.step()
	s.is(fleet.RolloutCanary)
	if s.in.Rollout.WindowAt.IsZero() {
		t.Error("the window did not open with the Node left acknowledged")
	}
}

// TestLateNodesNeverLag checks that a Node that is no member of the plan
// holds nothing back, but that its NACK still counts.
func TestLateNodesNeverLag(t *testing.T) {
	late := func(t *testing.T) *scene {
		s := newScene(t, 4)
		s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
		s.step()
		s.in.Nodes = append(s.in.Nodes, Node{NodeStatus: fleet.NodeStatus{NodeID: "node-late", Connected: true, LastSeen: s.in.Now, Ready: true}})
		return s
	}
	t.Run("lagging", func(t *testing.T) {
		s := late(t)
		n := s.node("node-late")
		n.Owed, n.Delivery = s.target(), fleet.DeliveryLagging
		s.ack(names(4)...)
		s.step()
		s.is(fleet.RolloutComplete)
		if len(s.in.Quarantined) != 0 {
			t.Errorf("quarantined %v", s.in.Quarantined)
		}
	})
	t.Run("a NACK that reproduces", func(t *testing.T) {
		s := late(t)
		s.refuse("node-late", "RZ-CFG-005", true, NackReproduced)
		s.step()
		if s.in.Rollout.Revert == nil || s.in.Rollout.Code != "RZ-CFG-005" {
			t.Errorf("the Rollout is %+v, want it reverting", s.in.Rollout)
		}
	})
	t.Run("a NACK that does not", func(t *testing.T) {
		s := late(t)
		s.refuse("node-late", "RZ-CFG-026", true, NackTransient)
		s.ack(names(4)...)
		s.step()
		s.is(fleet.RolloutComplete)
		if s.in.Quarantined["node-late"].Reason != fleet.QuarantineNack {
			t.Errorf("quarantined %v, want the late Node", s.in.Quarantined)
		}
	})
}

// TestAbsentMembers checks that a member that is not connected when its
// batch is dispatched counts toward nothing until it acknowledged.
func TestAbsentMembers(t *testing.T) {
	s := newScene(t, 40)
	s.canary(healthy())
	from, to := span(s.in.Plan, 1)
	ids := slices.Clone(s.in.Plan.Nodes[from:to])
	for _, id := range ids[:4] {
		s.node(id).Connected = false
	}
	s.pass(15 * time.Minute)
	if s.in.Rollout.Dispatched != 2 || s.in.Acks.Absent.Len() != 4 {
		t.Fatalf("%d batches are dispatched with %d absent, want 2 and 4", s.in.Rollout.Dispatched, s.in.Acks.Absent.Len())
	}
	s.pass(time.Hour)
	if len(s.in.Quarantined) != 0 {
		t.Errorf("absent members were quarantined: %v", s.in.Quarantined)
	}
	s.node(ids[0]).Connected = true
	s.ack(ids[0])
	s.ack(ids[4:]...)
	s.step()
	if s.in.Acks.Absent.Len() != 3 || s.in.Rollout.WindowAt.IsZero() {
		t.Errorf("%d members are absent and the window opened at %v", s.in.Acks.Absent.Len(), s.in.Rollout.WindowAt)
	}
}

// TestBatchWaitsForReconnectingNodes checks that a leader still waiting for
// Nodes to come back does not take a member of the next batch for absent.
func TestBatchWaitsForReconnectingNodes(t *testing.T) {
	s := newScene(t, 40)
	s.canary(healthy())
	s.pass(14 * time.Minute)
	s.in.Steady = s.in.Now
	from, _ := span(s.in.Plan, 1)
	id := s.in.Plan.Nodes[from]
	s.node(id).Connected = false
	s.pass(time.Minute)
	s.is(fleet.RolloutProgressing)
	if s.in.Rollout.Dispatched != 1 || !strings.Contains(s.last.Waiting, "may still be reconnecting") {
		t.Errorf("%d batches are dispatched, waiting with %q", s.in.Rollout.Dispatched, s.last.Waiting)
	}
	s.node(id).Connected = true
	s.pass(time.Second)
	if s.in.Rollout.Dispatched != 2 || s.in.Acks.Absent.Len() != 0 {
		t.Errorf("%d batches are dispatched with %d absent, want 2 and none", s.in.Rollout.Dispatched, s.in.Acks.Absent.Len())
	}
}

// TestNewLeaderKeepsTheTimers checks that a leader change leaves the gate
// window where it is, and that the leader judges nothing before the batch
// reported to it or one ACK timeout passed.
func TestNewLeaderKeepsTheTimers(t *testing.T) {
	s := newScene(t, 40)
	s.canary(healthy())
	opened := s.in.Rollout.WindowAt
	s.pass(15*time.Minute - time.Second)
	reported := s.in.Nodes
	s.in.Nodes, s.in.Steady = nil, s.in.Now
	s.in.Count = 0 // no share of a count holds the Rollout here
	s.pass(30 * time.Second)
	s.is(fleet.RolloutCanary)
	if !strings.Contains(s.last.Waiting, "4 Nodes of batch 1 have not reported yet") || s.last.Wake != s.in.Steady.Add(time.Minute) {
		t.Errorf("waits with %q until %v", s.last.Waiting, s.last.Wake)
	}
	s.in.Nodes = reported
	s.pass(time.Second)
	s.is(fleet.RolloutProgressing)
	if s.in.Rollout.Gates[0].At.Sub(opened) != 15*time.Minute+30*time.Second {
		t.Errorf("the gate decided %v after it opened, want the first report after the bake", s.in.Rollout.Gates[0].At.Sub(opened))
	}
}

func TestExternalGatesHoldTheWindow(t *testing.T) {
	limit := 0.5
	gated := func(t *testing.T) *scene {
		s := newScene(t, 40)
		s.in.Rollout.Spec.Gates = []v1alpha1.RolloutGate{{Name: "latency", Threshold: v1alpha1.GateThreshold{Max: &limit}, Interval: v1alpha1.Duration(3 * time.Minute)}}
		s.canary(healthy())
		return s
	}
	reading := func(s *scene, value, failure string) {
		s.in.Readings = []Reading{{Name: "latency", Value: value, Holds: failure == "", Error: failure, At: s.in.Now}}
	}
	t.Run("a value from before the end does not pass it", func(t *testing.T) {
		s := gated(t)
		s.pass(14 * time.Minute)
		reading(s, "0.1", "")
		s.pass(time.Minute)
		s.is(fleet.RolloutCanary)
		reading(s, "0.2", "")
		s.step()
		s.is(fleet.RolloutProgressing)
		if g := s.in.Rollout.Gates[0].External; len(g) != 1 || g[0].Value != "0.2" || !g[0].Holds {
			t.Errorf("the gate kept %+v", g)
		}
	})
	t.Run("no value pauses once the window stayed open for three intervals", func(t *testing.T) {
		s := gated(t)
		s.pass(15 * time.Minute)
		reading(s, "", "the store does not answer")
		s.step()
		s.is(fleet.RolloutCanary)
		s.pass(9*time.Minute - time.Second)
		s.is(fleet.RolloutCanary)
		s.pass(time.Second)
		s.is(fleet.RolloutPaused)
		s.outcome(0, fleet.GateNoValue)
		s.reason("", "external gate latency has no value: the store does not answer")
	})
}

func TestShortClusterHolds(t *testing.T) {
	s := newScene(t, 40)
	s.canary(healthy())
	leaving := slices.DeleteFunc(names(40), func(id string) bool { return slices.Contains(s.batch(0), id) })[:25]
	for _, id := range leaving {
		s.node(id).Connected = false
	}
	s.in.Steady = s.in.Now
	s.pass(time.Minute)
	s.is(fleet.RolloutCanary)
	s.pass(4 * time.Minute)
	s.is(fleet.RolloutPaused)
	s.reason("", "15 Nodes are connected, fewer than half of the 40")
	s.pass(time.Hour)
	s.is(fleet.RolloutPaused)
	if len(s.in.Quarantined) != 0 {
		t.Errorf("Nodes that all left together were quarantined: %v", s.in.Quarantined)
	}
	// Nine return, and three Nodes that enrolled meanwhile.
	for _, id := range leaving[:9] {
		s.node(id).Connected = true
	}
	for _, id := range []string{"node-9001", "node-9002", "node-9003"} {
		s.in.Nodes = append(s.in.Nodes, Node{NodeStatus: fleet.NodeStatus{NodeID: id, Connected: true, Ready: true, ActiveDigest: digest("a")}})
	}
	before := slices.Clone(s.batch(0))
	s.pass(time.Second)
	if want := []fleet.RolloutState{fleet.RolloutPending, fleet.RolloutCanary, fleet.RolloutPaused, fleet.RolloutCanary, fleet.RolloutProgressing}; !slices.Equal(s.states, want) {
		t.Errorf("states = %v, want %v", s.states, want)
	}
	if s.in.Rollout.Members != 27 || !slices.Equal(s.batch(0), before) || !slices.Contains(s.in.Plan.Nodes, "node-9002") {
		t.Errorf("the plan has %d members, want the canary and the 23 connected others", s.in.Rollout.Members)
	}
}

// TestNodesThatLeftTogetherReturn takes every Node away from a Rollout for
// an hour and has them return one after another: none counts as gone for
// having left with the others, whatever the Rollout did meanwhile, until
// the reconnect grace passed since half of them were back.
func TestNodesThatLeftTogetherReturn(t *testing.T) {
	sent := func(s *scene) {
		s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
		s.step()
		for i := range s.in.Nodes {
			s.in.Nodes[i].Asked, s.in.Nodes[i].AskedAt = s.target(), s.in.Now
		}
	}
	tests := []struct {
		name string
		// set dispatches a batch before the Nodes leave.
		set func(s *scene)
		// back lets a Node that returned do its part.
		back func(s *scene, id string)
		// held is the state while they are gone, and then the one with half
		// of them back.
		held, then fleet.RolloutState
		// fails is what the Rollout reverts for once the others are gone for
		// good, empty when it only quarantines them.
		fails string
	}{
		{
			name: "sent the Revision", set: sent, back: func(s *scene, id string) { s.ack(id) },
			held: fleet.RolloutPaused, then: fleet.RolloutProgressing, fails: "5 of the 10 Nodes of batch 1 lag",
		},
		{
			// The last one keeps the batch waiting.
			name: "acknowledged it, all but one", set: func(s *scene) {
				sent(s)
				s.ack(names(9)...)
			}, back: func(s *scene, id string) { s.ack(id) },
			held: fleet.RolloutPaused, then: fleet.RolloutProgressing, fails: "4 of the 10 Nodes of batch 1 lag",
		},
		{
			name: "in a pause of an operator", set: func(s *scene) {
				sent(s)
				r, err := Pause(s.in.Rollout, "omar", s.in.Now)
				if err != nil {
					s.t.Fatal(err)
				}
				s.in.Rollout = r
			}, back: func(s *scene, id string) { s.ack(id) },
			held: fleet.RolloutPaused, then: fleet.RolloutPaused,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newScene(t, 10)
			tt.set(s)
			for i := range s.in.Nodes {
				s.in.Nodes[i].Connected = false
			}
			s.step()
			s.is(tt.held)
			s.pass(time.Hour)
			s.is(tt.held)

			// The fifth of ten Nodes makes them enough again.
			for _, id := range names(5) {
				if s.in.Rollout.State != tt.held || !s.in.Rollout.Away {
					t.Fatalf("with fewer than half of the Nodes back the Rollout is %+v", s.in.Rollout)
				}
				s.node(id).Connected = true
				tt.back(s, id)
				s.pass(time.Minute)
			}
			s.is(tt.then)
			half := s.in.Now
			s.pass(ReconnectGrace - time.Second)
			s.is(tt.then)
			if len(s.in.Quarantined) != 0 || s.in.Rollout.Revert != nil {
				t.Fatalf("before the grace passed since %s the Rollout is %+v with %v quarantined", half, s.in.Rollout, s.in.Quarantined)
			}
			if !s.last.Wake.Equal(half.Add(ReconnectGrace)) {
				t.Errorf("the next step is due at %s, want %s", s.last.Wake, half.Add(ReconnectGrace))
			}
			rest := names(10)[5:]
			t.Run("in time", func(t *testing.T) {
				s := &scene{t: t, in: s.in, states: slices.Clone(s.states)}
				s.in.Nodes = slices.Clone(s.in.Nodes)
				for _, id := range rest {
					s.node(id).Connected = true
					tt.back(s, id)
				}
				s.pass(time.Hour)
				if len(s.in.Quarantined) != 0 || s.in.Rollout.Revert != nil {
					t.Errorf("the Rollout is %+v with %v quarantined", s.in.Rollout, s.in.Quarantined)
				}
				if tt.then == fleet.RolloutProgressing {
					s.is(fleet.RolloutComplete)
				}
			})
			t.Run("never", func(t *testing.T) {
				s := &scene{t: t, in: s.in, states: slices.Clone(s.states)}
				s.in.Nodes = slices.Clone(s.in.Nodes)
				s.pass(time.Second)
				if tt.fails != "" {
					if s.reason("", tt.fails); s.in.Rollout.Revert == nil {
						t.Errorf("once the grace passed the Rollout is %+v", s.in.Rollout)
					}
					return
				}
				s.is(tt.then)
				if held := slices.Sorted(maps.Keys(s.in.Quarantined)); !slices.Equal(held, rest) {
					t.Errorf("%v are quarantined, want %v", held, rest)
				}
			})
		})
	}
	t.Run("not while a Node keeps losing its stream", func(t *testing.T) {
		// One Node of two is gone for good, and the other loses its stream
		// each time it is sent the Revision, so the Cluster is short again
		// and again.
		s := newScene(t, 2)
		sent(s)
		crashes := s.node(names(2)[0])
		for i := range s.in.Nodes {
			s.in.Nodes[i].Connected = false
		}
		for i := 1; i <= 4; i++ {
			s.pass(time.Minute)
			crashes.Connected, crashes.ConnectedAt, crashes.Returns = true, s.in.Now, i
			s.step()
			if held := len(s.in.Quarantined) != 0; held != (i == 4) {
				t.Fatalf("after %d returns %v are quarantined", i, s.in.Quarantined)
			}
			crashes.Connected = false
			s.step()
		}
		if q := s.in.Quarantined[crashes.NodeID]; !strings.Contains(q.Detail, "lost its stream each time") {
			t.Errorf("the Node that crashes is quarantined as %+v", q)
		}
	})
	t.Run("not once an operator resumed the Rollout", func(t *testing.T) {
		s := newScene(t, 10)
		sent(s)
		for i := range s.in.Nodes {
			s.in.Nodes[i].Connected = false
		}
		s.pass(time.Hour)
		s.is(fleet.RolloutPaused)
		r, err := Resume(s.in.Rollout, s.in.Now)
		if err != nil {
			t.Fatal(err)
		}
		s.in.Rollout = r
		s.states = append(s.states, r.State)
		s.step()
		if s.reason("", "10 of the 10 Nodes of batch 1 lag"); s.in.Rollout.Revert == nil {
			t.Errorf("the Rollout is %+v, want the batch failed at once", s.in.Rollout)
		}
	})
}

func TestRevert(t *testing.T) {
	// failing returns a Rollout of n Nodes, all at once, that reverts after
	// every Node activated the Revision.
	failing := func(t *testing.T, n int) *scene {
		s := newScene(t, n)
		s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
		s.step()
		s.ack(names(n)[1:]...)
		s.refuse(names(n)[0], "RZ-CFG-005", true, NackReproduced)
		s.step()
		s.is(fleet.RolloutProgressing)
		if s.in.Rollout.Revert == nil || s.in.Rollout.Seq != 6 {
			t.Fatalf("the Rollout is %+v, want it reverting at 6", s.in.Rollout)
		}
		return s
	}
	returned := func(s *scene, ids ...string) {
		for _, id := range ids {
			n := s.node(id)
			n.ActiveDigest, n.Acked = digest("a"), fleet.AssignmentRef{Epoch: 7, Seq: 6, Digest: digest("a")}
			n.Owed, n.Delivery, n.Nack = n.Acked, fleet.DeliverySettled, nil
		}
	}
	t.Run("ends rolled-back once every Node returned", func(t *testing.T) {
		s := failing(t, 10)
		returned(s, names(10)[:9]...)
		s.step()
		s.is(fleet.RolloutProgressing)
		returned(s, names(10)[9])
		s.step()
		s.is(fleet.RolloutRolledBack)
		s.reason("RZ-CFG-005", "refused the Revision")
	})
	t.Run("quarantines a Node that stays after three ACK timeouts", func(t *testing.T) {
		s := failing(t, 10)
		returned(s, names(10)[:9]...)
		n := s.node(names(10)[9])
		n.Owed, n.Delivery = fleet.AssignmentRef{Epoch: 7, Seq: 6, Digest: digest("a")}, fleet.DeliverySent
		n.Asked, n.AskedAt = n.Owed, s.in.Now.Add(time.Minute)
		s.pass(4*time.Minute - time.Second)
		s.is(fleet.RolloutProgressing)
		s.pass(time.Second)
		s.is(fleet.RolloutRolledBack)
		if q := s.in.Quarantined[n.NodeID]; q.Reason != fleet.QuarantineUnreverted || q.Seq != 6 {
			t.Errorf("quarantine = %+v, want unreverted at 6", q)
		}
	})
	t.Run("fails when more than the threshold stay", func(t *testing.T) {
		s := failing(t, 10)
		returned(s, names(10)[:7]...)
		gone := s.node(names(10)[8])
		gone.Connected = false
		s.pass(3 * time.Minute)
		s.is(fleet.RolloutFailed)
		s.reason("RZ-CFG-005", "3 Nodes did not return to the previous Revision")
		if _, held := s.in.Quarantined[gone.NodeID]; held || len(s.in.Quarantined) != 2 {
			t.Errorf("quarantined %v, want the two connected Nodes: one that is gone receives the previous Revision once it returns", s.in.Quarantined)
		}
	})
	t.Run("quarantines a Node that refuses the previous Revision", func(t *testing.T) {
		s := failing(t, 10)
		returned(s, names(10)[:9]...)
		n := s.node(names(10)[9])
		n.Owed, n.Delivery = fleet.AssignmentRef{Epoch: 7, Seq: 6, Digest: digest("a")}, fleet.DeliveryPending
		n.Nack = &fleet.NodeNack{Assignment: n.Owed, Code: "RZ-CFG-040", Deterministic: true, Detail: "no such feature", At: s.in.Now, Count: 1}
		n.Asked, n.AskedAt = n.Owed, s.in.Now
		s.pass(3*time.Minute - time.Second)
		s.is(fleet.RolloutProgressing)
		s.pass(time.Second)
		s.is(fleet.RolloutRolledBack)
		want := "it did not return to the previous Revision, which it answered with RZ-CFG-040: no such feature"
		if q := s.in.Quarantined[n.NodeID]; q.Reason != fleet.QuarantineUnreverted || q.Detail != want {
			t.Errorf("quarantine = %+v, want unreverted for %q", q, want)
		}
	})
	t.Run("waits for a Node that is not admitted yet", func(t *testing.T) {
		s := failing(t, 10)
		returned(s, names(10)[:9]...)
		s.node(names(10)[9]).Delivery = fleet.DeliveryPending
		s.pass(time.Hour)
		s.is(fleet.RolloutProgressing)
	})
	t.Run("a Node that drained and left has nothing to return to", func(t *testing.T) {
		s := failing(t, 10)
		returned(s, names(10)[:9]...)
		n := s.node(names(10)[9])
		n.Connected, n.Draining = false, true
		s.step()
		s.is(fleet.RolloutRolledBack)
	})
	t.Run("a late Node that activated the Revision returns too", func(t *testing.T) {
		s := failing(t, 10)
		s.in.Nodes = append(s.in.Nodes, Node{NodeStatus: fleet.NodeStatus{NodeID: "node-late", Connected: true, ActiveDigest: digest("b"), LastSeen: s.in.Now}})
		returned(s, names(10)...)
		s.step()
		s.is(fleet.RolloutProgressing)
		returned(s, "node-late")
		s.step()
		s.is(fleet.RolloutRolledBack)
	})
	t.Run("a new leader waits for the Nodes it does not know yet", func(t *testing.T) {
		s := failing(t, 10)
		s.in.Nodes, s.in.Steady, s.in.Count = nil, s.in.Now, 0
		s.pass(5*time.Minute - time.Second)
		s.is(fleet.RolloutProgressing)
		s.pass(time.Second)
		s.is(fleet.RolloutFailed)
	})
	t.Run("the previous Revision stopped being a rollback target", func(t *testing.T) {
		s := newScene(t, 4)
		s.in.PreviousTombstoned = true
		s.canary(healthy())
		s.serve(fleet.Counters{Requests: 500, ServerErrors: 400}, s.batch(0)...)
		s.step()
		s.is(fleet.RolloutPaused)
		s.reason(CodeTombstoned, "holds a revoked API key hash")
		if s.in.Rollout.Revert != nil {
			t.Error("the Rollout reverts to it")
		}
	})
	t.Run("the previous Revision was tombstoned after the revert was decided", func(t *testing.T) {
		s := newScene(t, 4)
		s.canary(healthy())
		r, err := Rollback(s.in.Rollout, "omar", false, s.in.Now)
		if err != nil {
			t.Fatal(err)
		}
		s.in.Rollout, s.in.PreviousTombstoned = r, true
		s.step()
		s.is(fleet.RolloutPaused)
		s.reason(CodeTombstoned, "revoked API key hash")
	})
}

func TestFirstRolloutHasNothingToRevertTo(t *testing.T) {
	first := func(t *testing.T) *scene {
		s := newScene(t, 4)
		s.in.Rollout.Previous = digest("none")
		s.in.Rollout.Previous = [32]byte{}
		s.in.Rollout.Strategy, s.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
		s.step()
		return s
	}
	t.Run("no Node activated it", func(t *testing.T) {
		s := first(t)
		s.refuse("node-0000", "RZ-CFG-005", true, NackReproduced)
		s.step()
		s.is(fleet.RolloutRolledBack)
		if s.delivered[len(s.delivered)-1] != DeliverNone {
			t.Errorf("delivered %v, want the Revision withdrawn", s.delivered)
		}
	})
	t.Run("a Node activated it", func(t *testing.T) {
		s := first(t)
		s.ack("node-0001")
		s.refuse("node-0000", "RZ-CFG-005", true, NackReproduced)
		s.step()
		s.is(fleet.RolloutFailed)
		s.reason("RZ-CFG-005", "no previous Revision")
	})
}

// TestFirstRolloutUnderCanary: a canary protects nothing in a Cluster that
// serves nothing, so its first Rollout reaches every Node at once and no gate
// holds it. A Cluster that serves something keeps its canary: one with a
// previous Revision, and one whose Nodes run a Revision that completed no
// Rollout there.
func TestFirstRolloutUnderCanary(t *testing.T) {
	// first is a Cluster without a Revision under a canary with an external
	// gate, whose first runs Nodes run one that completed no Rollout.
	first := func(t *testing.T, runs int) *scene {
		s := newScene(t, 40)
		s.in.Rollout.Previous, s.in.Rollout.Baseline, s.in.Rollout.Spec = controlstore.Digest{}, fleet.Baseline{}, gated(15*time.Minute, time.Minute, "latency")
		s.in.Unserved = map[string]bool{}
		for i := range s.in.Nodes {
			n := &s.in.Nodes[i]
			if n.ActiveDigest, n.Acked = digest("x"), (fleet.AssignmentRef{}); i >= runs {
				n.ActiveDigest, s.in.Unserved[n.NodeID] = controlstore.Digest{}, true
			}
		}
		return s
	}
	t.Run("reaches every Node at once", func(t *testing.T) {
		s := first(t, 0)
		s.step()
		s.is(fleet.RolloutProgressing)
		if r := s.in.Rollout; r.Strategy != v1alpha1.RolloutStrategyAllAtOnce || r.Members != 40 || r.Batches != 1 || r.Dispatched != 1 {
			t.Errorf("the first Rollout is %+v, want one batch of every Node", r)
		}
		s.ack(names(40)...)
		s.step()
		s.is(fleet.RolloutComplete)
		if want := []fleet.RolloutState{fleet.RolloutPending, fleet.RolloutProgressing, fleet.RolloutComplete}; !slices.Equal(s.states, want) || len(s.in.Rollout.Gates) != 0 {
			t.Errorf("states = %v past the gates %+v, want %v and none", s.states, s.in.Rollout.Gates, want)
		}
	})
	t.Run("a Cluster with a previous Revision keeps its canary", func(t *testing.T) {
		s := first(t, 0)
		s.in.Rollout.Previous = digest("a")
		s.step()
		s.is(fleet.RolloutCanary)
		if r := s.in.Rollout; r.Strategy != v1alpha1.RolloutStrategyCanary || len(s.batch(0)) != 4 {
			t.Errorf("the canary set of %s has %d Nodes, want 4", r.Strategy, len(s.batch(0)))
		}
	})
	t.Run("a Node that runs a Revision keeps the canary", func(t *testing.T) {
		s := first(t, 1)
		s.step()
		s.is(fleet.RolloutCanary)
		if r := s.in.Rollout; r.Members != 40 || len(s.batch(0)) != 4 {
			t.Errorf("the canary set is %d of %d Nodes, want 4 of 40", len(s.batch(0)), r.Members)
		}
	})
	t.Run("a plan made again keeps the Nodes that acknowledged nothing", func(t *testing.T) {
		s := first(t, 1)
		s.canary(healthy())
		rest := slices.DeleteFunc(names(40), func(id string) bool { return slices.Contains(s.batch(0), id) })
		for _, id := range rest[:25] {
			s.node(id).Connected = false
		}
		s.in.Steady = s.in.Now
		s.pass(5 * time.Minute)
		s.is(fleet.RolloutPaused)
		s.reason("", "15 Nodes are connected, fewer than half of the 40")
		for _, id := range rest[:10] {
			s.node(id).Connected = true
		}
		s.step()
		s.is(fleet.RolloutCanary)
		if s.in.Rollout.Members != 25 {
			t.Errorf("the plan has %d members, want every connected Node", s.in.Rollout.Members)
		}
	})
}

func TestPausedRolloutDecidesNothing(t *testing.T) {
	s := newScene(t, 40)
	s.step()
	r, err := Pause(s.in.Rollout, "omar", s.in.Now)
	if err != nil {
		t.Fatal(err)
	}
	s.in.Rollout = r
	ids := s.batch(0)
	s.ack(ids[:2]...)
	s.refuse(ids[2], "RZ-CFG-005", true, NackReproduced)
	s.node(ids[2]).Asked, s.node(ids[2]).AskedAt = s.target(), s.in.Now
	s.node(ids[3]).Owed, s.node(ids[3]).Delivery = s.target(), fleet.DeliveryLagging
	s.pass(time.Hour)
	s.is(fleet.RolloutPaused)
	s.reason("", "paused by omar")
	if s.in.Acks.Acked.Len() != 2 || len(s.in.Quarantined) != 1 || s.in.Quarantined[ids[3]].Reason != fleet.QuarantineLagging {
		t.Errorf("%d ACKs and quarantines %v were recorded", s.in.Acks.Acked.Len(), s.in.Quarantined)
	}
	if r, err = Resume(s.in.Rollout, s.in.Now); err != nil {
		t.Fatal(err)
	}
	if r.Waived != 0 {
		t.Errorf("an operator's own pause waived %d gates", r.Waived)
	}
	s.in.Rollout = r
	s.step()
	if s.in.Rollout.Revert == nil {
		t.Error("the resumed Rollout ignores the NACK that reproduces")
	}
}

// TestResumedPastARefusal checks that the Nodes that refused the Revision
// stay behind when a Rollout without autoRollback is resumed, and that a
// NACK of another one pauses it again.
func TestResumedPastARefusal(t *testing.T) {
	s := newScene(t, 40)
	auto := false
	s.in.Rollout.Spec.AutoRollback = &auto
	s.step()
	ids := s.batch(0)
	s.ack(ids[2:]...)
	s.serve(healthy(), ids[2:]...)
	s.refuse(ids[0], "RZ-CFG-005", true, NackReproduced)
	s.step()
	s.is(fleet.RolloutPaused)
	// The answer of the second Node was still on its way.
	s.refuse(ids[1], "RZ-CFG-005", true, NackReproduced)
	s.step()
	s.is(fleet.RolloutPaused)
	for _, id := range ids[:2] {
		if s.in.Quarantined[id].Reason != fleet.QuarantineNack {
			t.Fatalf("quarantined %v, want both Nodes that refused", s.in.Quarantined)
		}
	}
	r, err := Resume(s.in.Rollout, s.in.Now)
	if err != nil {
		t.Fatal(err)
	}
	s.in.Rollout = r
	s.step()
	s.is(fleet.RolloutProgressing)
	s.refuse(s.batch(1)[0], "RZ-CFG-005", true, NackReproduced)
	s.step()
	s.is(fleet.RolloutPaused)
}

func TestOperatorTransitions(t *testing.T) {
	now := start()
	in := func(state fleet.RolloutState, set func(*fleet.Rollout)) fleet.Rollout {
		r := fleet.Rollout{ID: "01R", State: state, Previous: digest("a"), Dispatched: 2}
		if state == fleet.RolloutPaused {
			r.PausedFrom = fleet.RolloutProgressing
		}
		if set != nil {
			set(&r)
		}
		return r
	}
	reverting := func(r *fleet.Rollout) { r.Revert = &fleet.Revert{At: now} }
	pause := func(r fleet.Rollout) (fleet.Rollout, error) { return Pause(r, "omar", now) }
	resume := func(r fleet.Rollout) (fleet.Rollout, error) { return Resume(r, now) }
	rollback := func(r fleet.Rollout) (fleet.Rollout, error) { return Rollback(r, "omar", false, now) }
	tests := []struct {
		name string
		do   func(fleet.Rollout) (fleet.Rollout, error)
		from fleet.Rollout
		want fleet.RolloutState
		code string
	}{
		{"pause pending", pause, in(fleet.RolloutPending, nil), "", CodeTransition},
		{"pause canary", pause, in(fleet.RolloutCanary, nil), fleet.RolloutPaused, ""},
		{"pause progressing", pause, in(fleet.RolloutProgressing, nil), fleet.RolloutPaused, ""},
		{"pause paused", pause, in(fleet.RolloutPaused, nil), "", CodeTransition},
		{"pause a short Cluster's", pause, in(fleet.RolloutPaused, func(r *fleet.Rollout) { r.Short = true }), fleet.RolloutPaused, ""},
		{"pause complete", pause, in(fleet.RolloutComplete, nil), "", CodeTransition},
		{"pause reverting", pause, in(fleet.RolloutCanary, reverting), "", CodeTransition},
		{"resume pending", resume, in(fleet.RolloutPending, nil), fleet.RolloutPending, ""},
		{"resume pending twice", resume, in(fleet.RolloutPending, func(r *fleet.Rollout) { r.AnyMembers = true }), "", CodeTransition},
		{"resume held", resume, in(fleet.RolloutPending, func(r *fleet.Rollout) { r.Held = &fleet.Held{Needs: 1} }), "", CodeHeld},
		{"resume canary", resume, in(fleet.RolloutCanary, nil), "", CodeTransition},
		{"resume paused", resume, in(fleet.RolloutPaused, nil), fleet.RolloutProgressing, ""},
		{"resume paused during canary", resume, in(fleet.RolloutPaused, func(r *fleet.Rollout) { r.PausedFrom = fleet.RolloutCanary }), fleet.RolloutCanary, ""},
		{"resume reverting", resume, in(fleet.RolloutPaused, reverting), "", CodeTransition},
		{"resume rolled-back", resume, in(fleet.RolloutRolledBack, nil), "", CodeTransition},
		{"rollback pending", rollback, in(fleet.RolloutPending, nil), "", CodeTransition},
		{"rollback canary", rollback, in(fleet.RolloutCanary, nil), fleet.RolloutCanary, ""},
		{"rollback progressing", rollback, in(fleet.RolloutProgressing, nil), fleet.RolloutProgressing, ""},
		{"rollback paused", rollback, in(fleet.RolloutPaused, nil), fleet.RolloutPaused, ""},
		{"rollback reverting", rollback, in(fleet.RolloutPaused, reverting), fleet.RolloutPaused, ""},
		{"rollback complete", rollback, in(fleet.RolloutComplete, nil), "", CodeTransition},
		{"rollback failed", rollback, in(fleet.RolloutFailed, reverting), "", CodeTransition},
		{"rollback to a tombstoned Revision", func(r fleet.Rollout) (fleet.Rollout, error) { return Rollback(r, "omar", true, now) }, in(fleet.RolloutCanary, nil), "", CodeTombstoned},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.do(tt.from)
			if code := codeOf(err); code != tt.code {
				t.Fatalf("error %v, want code %q", err, tt.code)
			}
			if tt.code != "" {
				return
			}
			if got.State != tt.want {
				t.Errorf("state = %s, want %s", got.State, tt.want)
			}
			if got.State != tt.from.State && !Allowed(tt.from.State, got.State) {
				t.Errorf("transition %s to %s is not in the state table", tt.from.State, got.State)
			}
		})
	}
	t.Run("a failure's gates are left behind", func(t *testing.T) {
		r, err := Resume(in(fleet.RolloutPaused, func(r *fleet.Rollout) { r.Reason = "the canary gate is thin" }), now)
		if err != nil || r.Waived != 2 || r.Reason != "" || r.PausedFrom != "" {
			t.Errorf("Resume() = %+v, %v, want both batches waived", r, err)
		}
	})
	t.Run("a short Cluster goes on with the Nodes it has", func(t *testing.T) {
		r, err := Resume(in(fleet.RolloutPaused, func(r *fleet.Rollout) { r.Short = true }), now)
		if err != nil || r.Waived != 0 || !r.AnyMembers || r.Short {
			t.Errorf("Resume() = %+v, %v, want any members", r, err)
		}
	})
	t.Run("a rollback names its operator", func(t *testing.T) {
		r, err := rollback(in(fleet.RolloutPaused, nil))
		if err != nil || r.Revert == nil || r.Revert.By != "omar" || r.Revert.Seq != 0 {
			t.Errorf("Rollback() = %+v, %v", r, err)
		}
	})
}
