// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// walk drives a scene with random reports, disconnections, leader changes
// and operator actions, and checks after every step what must always hold.
type walk struct {
	*scene
	rng *rand.Rand
	// stuck Nodes never return to the previous Revision.
	stuck map[string]bool
}

// chance reports true n times out of 100.
func (w *walk) chance(n int) bool { return w.rng.IntN(100) < n }

// served returns the assignment a Node is owed as the stream servers derive
// it: the previous Revision while it reverts, the Rollout's for a member of
// a dispatched batch, and for a late Node with the final batch.
func (w *walk) served(id string) (fleet.AssignmentRef, bool) {
	r := w.in.Rollout
	if r.Revert != nil {
		ref := fleet.AssignmentRef{Epoch: w.in.Epoch, Seq: r.Revert.Seq, Digest: r.Previous}
		return ref, r.Revert.Seq != 0
	}
	if r.Dispatched == 0 {
		return fleet.AssignmentRef{}, false
	}
	at := slices.Index(w.in.Plan.Nodes, id)
	if at >= w.in.Plan.Batches[r.Dispatched-1].End || (at < 0 && r.Dispatched < r.Batches) {
		return fleet.AssignmentRef{}, false
	}
	return w.target(), true
}

// report moves one Node on.
func (w *walk) report(n *Node, trouble int) {
	switch {
	case !n.Connected:
		if w.chance(40) {
			n.Connected, n.ConnectedAt, n.LastSeen = true, w.in.Now, w.in.Now
		}
		return
	case w.chance(trouble):
		n.Connected = false
		return
	}
	n.LastSeen = w.in.Now
	if n.Ready = !w.chance(trouble); n.Ready {
		n.UnreadyAt = time.Time{}
	} else if n.UnreadyAt.IsZero() {
		n.UnreadyAt = w.in.Now
	}
	if owed, ok := w.served(n.NodeID); ok {
		w.answer(n, owed, trouble)
	}
	if n.ActiveDigest == w.in.Rollout.Digest {
		c := n.Counters[w.in.Rollout.ID]
		c.Requests += uint64(w.rng.IntN(300)) //nolint:gosec // G115: small.
		if w.chance(trouble) {
			c.ServerErrors += c.Requests / 10
		}
		n.Counters = map[string]fleet.Counters{w.in.Rollout.ID: c}
	}
}

// answer makes a Node acknowledge what it is owed, refuse it or lag.
func (w *walk) answer(n *Node, owed fleet.AssignmentRef, trouble int) {
	if q, held := w.in.Quarantined[n.NodeID]; held && q.Holds(owed.Epoch, owed.Seq) {
		return
	}
	n.Owed = owed
	switch {
	case n.Acked == owed || (w.stuck[n.NodeID] && w.in.Rollout.Revert != nil):
		return
	case w.chance(trouble) && n.Nack == nil:
		n.Nack = &fleet.NodeNack{Assignment: owed, Code: "RZ-CFG-005", Deterministic: w.chance(50), At: w.in.Now, Count: 1}
		n.Delivery, n.Class = fleet.DeliveryPending, ""
		if n.Asked != owed {
			n.Asked, n.AskedAt, n.Returns = owed, w.in.Now, 0
		}
	case n.Nack != nil && n.Nack.Assignment == owed && n.Class == "":
		if n.Class = NackTransient; w.chance(30) {
			n.Class = NackReproduced
		}
	case n.Delivery == fleet.DeliverySent && w.chance(trouble):
		n.Delivery = fleet.DeliveryLagging
	case w.chance(70):
		n.Acked, n.ActiveDigest, n.Delivery, n.Nack, n.Class = owed, owed.Digest, fleet.DeliverySettled, nil, ""
	default:
		n.Delivery = fleet.DeliverySent
		if n.Asked != owed {
			n.Asked, n.AskedAt, n.Returns = owed, w.in.Now, 0
		}
	}
}

// operate runs a random operator action, which either is refused or makes
// a transition of the state table.
func (w *walk) operate() {
	r := w.in.Rollout
	var next fleet.Rollout
	var err error
	switch w.rng.IntN(4) {
	case 0:
		next, err = Pause(r, "omar", w.in.Now)
	case 1:
		next, err = Rollback(r, "omar", false, w.in.Now)
	default:
		next, err = Resume(r, w.in.Now)
	}
	if err != nil {
		if codeOf(err) == "" {
			w.t.Errorf("an operator's action was refused without a code: %v", err)
		}
		return
	}
	if next.State != r.State && !Allowed(r.State, next.State) {
		w.t.Errorf("an operator moved the Rollout from %s to %s", r.State, next.State)
	}
	w.in.Rollout = next
}

// check checks what holds of a Rollout after every step.
func (w *walk) check(before fleet.Rollout) {
	w.t.Helper()
	r := w.in.Rollout
	if r.Dispatched < before.Dispatched || r.Dispatched > r.Batches {
		w.t.Errorf("%d of %d batches are dispatched after %d", r.Dispatched, r.Batches, before.Dispatched)
	}
	if r.Seq < before.Seq {
		w.t.Errorf("the assignmentSeq fell from %d to %d", before.Seq, r.Seq)
	}
	if r.Dispatched > 0 && (r.StartedAt.IsZero() || r.BatchAt.Before(r.StartedAt)) {
		w.t.Errorf("the timers are %v and %v", r.StartedAt, r.BatchAt)
	}
	if r.State == fleet.RolloutPaused && r.PausedFrom != fleet.RolloutCanary && r.PausedFrom != fleet.RolloutProgressing {
		w.t.Errorf("paused from %q", r.PausedFrom)
	}
	for i, id := range w.in.Plan.Nodes {
		if w.in.Acks.Acked.Has(i) && i >= w.in.Plan.Batches[max(r.Dispatched, 1)-1].End {
			w.t.Errorf("Node %s acknowledged a batch that was not dispatched", id)
		}
	}
	w.shown()
	switch r.State {
	case fleet.RolloutComplete:
		w.complete(r)
	case fleet.RolloutRolledBack:
		w.rolledBack(r)
	default:
	}
}

// complete checks a complete Rollout: every Node of the plan acknowledged
// but those the document leaves out.
func (w *walk) complete(r fleet.Rollout) {
	if r.Revert != nil || r.Dispatched != r.Batches {
		w.t.Errorf("complete with %d of %d batches and revert %v", r.Dispatched, r.Batches, r.Revert)
	}
	for i, id := range w.in.Plan.Nodes {
		if _, held := w.in.Quarantined[id]; !held && !w.in.Acks.Acked.Has(i) && !w.in.Acks.Absent.Has(i) {
			w.t.Errorf("complete without Node %s", id)
		}
	}
}

// rolledBack checks a Rollout that ended rolled-back: no Node left runs its
// Revision, but for the few the threshold allows.
func (w *walk) rolledBack(r fleet.Rollout) {
	left := 0
	for _, n := range w.in.Nodes {
		if _, held := w.in.Quarantined[n.NodeID]; n.Connected && !held && n.ActiveDigest == r.Digest {
			left++
		}
	}
	if left > 0 {
		w.t.Errorf("rolled back with %d connected Nodes on the Revision", left)
	}
}

// TestRandomWalks drives Rollouts through random reports and operator
// actions: every state change is one of Figure 3, Step is a pure function,
// and once the trouble ends the Rollout ends, or waits for an operator.
func TestRandomWalks(t *testing.T) {
	ended := map[fleet.RolloutState]int{}
	for seed := range uint64(150) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // G404: deterministic test data
			w := &walk{scene: newScene(t, 1+rng.IntN(60)), rng: rng, stuck: map[string]bool{}}
			if rng.IntN(4) == 0 {
				for _, n := range w.in.Nodes {
					w.stuck[n.NodeID] = rng.IntN(3) == 0
				}
			}
			if rng.IntN(3) == 0 {
				w.in.Rollout.Strategy, w.in.Rollout.Spec = v1alpha1.RolloutStrategyAllAtOnce, nil
			}
			auto := rng.IntN(4) != 0
			if w.in.Rollout.Spec != nil {
				w.in.Rollout.Spec.AutoRollback = &auto
			}
			trouble := rng.IntN(12)
			for i := 0; i < 600 && !w.in.Rollout.State.Terminal(); i++ {
				if i == 200 {
					trouble = 0
				}
				w.in.Now = w.in.Now.Add(time.Duration(1+rng.IntN(20)) * time.Second)
				if trouble > 0 && w.chance(2) {
					w.in.Steady = w.in.Now // a leader change
				}
				for k := range w.in.Nodes {
					w.report(&w.in.Nodes[k], trouble)
				}
				if trouble > 0 && w.chance(3) {
					w.operate()
				}
				before := w.in.Rollout
				if i%10 == 0 {
					w.pure()
				}
				w.step()
				w.check(before)
				if w.in.Rollout.State == fleet.RolloutPaused && trouble == 0 {
					break // it waits for an operator
				}
			}
			switch s := w.in.Rollout.State; s {
			case fleet.RolloutPending, fleet.RolloutCanary, fleet.RolloutProgressing:
				t.Errorf("the Rollout is still %s after the trouble ended: %s", s, w.last.Waiting)
			default:
				ended[s]++
			}
		})
	}
	for _, s := range []fleet.RolloutState{fleet.RolloutComplete, fleet.RolloutRolledBack, fleet.RolloutFailed, fleet.RolloutPaused} {
		if ended[s] == 0 {
			t.Errorf("no walk ended %s: %v", s, ended)
		}
	}
}

// pure checks that Step gives one answer for one input, which it leaves
// alone.
func (w *walk) pure() {
	w.t.Helper()
	frozen := snapshot(w.in)
	if a, b := Step(w.in), Step(w.in); !reflect.DeepEqual(a, b) {
		w.t.Fatalf("two steps from one input differ:\n%+v\n%+v", a, b)
	}
	if !reflect.DeepEqual(frozen, snapshot(w.in)) {
		w.t.Fatal("Step changed its input")
	}
}

// snapshot copies what Step must leave alone.
func snapshot(in Input) Input {
	in.Acks = in.Acks.Clone()
	in.Nodes = slices.Clone(in.Nodes)
	in.Rollout.Gates = slices.Clone(in.Rollout.Gates)
	if in.Rollout.Revert != nil {
		v := *in.Rollout.Revert
		in.Rollout.Revert = &v
	}
	in.Plan.Nodes, in.Plan.Batches = slices.Clone(in.Plan.Nodes), slices.Clone(in.Plan.Batches)
	return in
}
