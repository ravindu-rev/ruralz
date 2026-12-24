// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"fmt"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// digest returns a stable test digest of a name.
func digest(name string) controlstore.Digest { return controlstore.Sum([]byte("revision " + name)) }

// names returns n node.ids.
func names(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("node-%04d", i)
	}
	return out
}

// canarySpec returns Rollout settings with a canary of percent.
func canarySpec(percent int32) *v1alpha1.ClusterRollout {
	s := v1alpha1.RolloutStrategyCanary
	return &v1alpha1.ClusterRollout{Strategy: &s, Canary: &v1alpha1.Canary{Percent: &percent}}
}

// sizes returns the sizes of a plan's batches.
func sizes(p fleet.Plan) []int {
	out := make([]int, len(p.Batches))
	for i := range p.Batches {
		start, end := span(p, i)
		out[i] = end - start
	}
	return out
}

func TestMembers(t *testing.T) {
	node := func(id string, connected, draining, acked bool) Node {
		n := Node{NodeStatus: fleet.NodeStatus{NodeID: id, Connected: connected, Draining: draining}}
		if acked {
			n.ActiveDigest = digest("a")
		}
		return n
	}
	booted := node("n-acked", true, false, false)
	booted.Acked = fleet.AssignmentRef{Epoch: 1, Seq: 2}
	tests := []struct {
		name     string
		nodes    []Node
		unserved map[string]bool
		want     []string
	}{
		{"no Node", nil, nil, nil},
		{"none acknowledged a Revision", []Node{node("a", true, false, false), node("b", true, false, false)}, nil, []string{"a", "b"}},
		{"only those that acknowledged one", []Node{node("a", true, false, true), node("b", true, false, false), booted}, nil, []string{"a", "n-acked"}},
		{"a disconnected Node is late", []Node{node("a", false, false, true), node("b", true, false, true)}, nil, []string{"b"}},
		{"a draining Node is late", []Node{node("a", true, true, true), node("b", true, false, true)}, nil, []string{"b"}},
		{"a disconnected Node that acknowledged does not make the others late", []Node{node("a", false, false, true), node("b", true, false, false)}, nil, []string{"b"}},
		{
			"a Node that nothing is served to is not late",
			[]Node{node("a", true, false, true), node("b", true, false, false), node("c", true, false, false)},
			map[string]bool{"b": true},
			[]string{"a", "b"},
		},
		{
			"unless it is disconnected or drains",
			[]Node{node("a", true, false, true), node("b", false, false, false), node("c", true, true, false)},
			map[string]bool{"b": true, "c": true},
			[]string{"a"},
		},
		{
			"nor does it make those late that none is while none acknowledged",
			[]Node{node("a", true, false, false), node("b", true, false, false)},
			map[string]bool{"a": true},
			[]string{"a", "b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Members(tt.nodes, tt.unserved); !slices.Equal(got, tt.want) {
				t.Errorf("Members() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestRemaining: the members a dispatched Rollout has now are not those a
// plan made now would have, since its own acknowledgments, of the canary set
// alone at first, tell the members from the late Nodes no more.
func TestRemaining(t *testing.T) {
	ref := fleet.AssignmentRef{Epoch: 7, Seq: 5, Digest: digest("b")}
	node := func(id string, acked bool) Node {
		n := Node{NodeStatus: fleet.NodeStatus{NodeID: id, Connected: true}}
		if acked {
			n.Acked, n.ActiveDigest = ref, ref.Digest
		}
		return n
	}
	gone, draining := node("c", true), node("d", true)
	gone.Connected, draining.Draining = false, true
	nodes := []Node{node("a", true), node("b", false), gone, draining, node("e", false), node("f", true)}
	plan := fleet.Plan{Nodes: []string{"a", "b", "c", "d"}, Batches: []fleet.Batch{{End: 1}, {End: 4}}}
	tests := []struct {
		name     string
		plan     fleet.Plan
		unserved map[string]bool
		want     []string
	}{
		{"its plan's Nodes stay members before they acknowledged", plan, nil, []string{"a", "b", "f"}},
		{"a Node that neither is planned nor acknowledged is late", fleet.Plan{}, nil, []string{"a", "f"}},
		{"one that nothing is served to, as in a Cluster's first Rollout, is a member", plan, map[string]bool{"e": true}, []string{"a", "b", "e", "f"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Remaining(tt.plan, nodes, tt.unserved); !slices.Equal(got, tt.want) {
				t.Errorf("Remaining() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewPlan(t *testing.T) {
	tests := []struct {
		name     string
		strategy v1alpha1.RolloutStrategy
		percent  int32
		members  int
		want     []int
	}{
		{"all at once is one batch", v1alpha1.RolloutStrategyAllAtOnce, 10, 40, []int{40}},
		{"no member leaves one empty batch", v1alpha1.RolloutStrategyCanary, 10, 0, []int{0}},
		{"one member is the canary", v1alpha1.RolloutStrategyCanary, 10, 1, []int{1}},
		{"at least one canary Node", v1alpha1.RolloutStrategyCanary, 0, 4, []int{1, 1, 1, 1}},
		{"the canary rounds up", v1alpha1.RolloutStrategyCanary, 10, 21, []int{3, 5, 5, 8}},
		{"25, 25 and 50 percent of the rest", v1alpha1.RolloutStrategyCanary, 10, 1000, []int{100, 225, 225, 450}},
		{"the canary may be every member", v1alpha1.RolloutStrategyCanary, 100, 7, []int{7}},
		{"empty batches are dropped", v1alpha1.RolloutStrategyCanary, 10, 2, []int{1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fleet.Rollout{ID: "01R", Cluster: "c", Digest: digest("b"), Strategy: tt.strategy, Spec: canarySpec(tt.percent)}
			p := NewPlan(r, names(tt.members))
			if got := sizes(p); !slices.Equal(got, tt.want) {
				t.Errorf("batches = %v, want %v", got, tt.want)
			}
			if !slices.Equal(p.Nodes, fleet.Order(r.ID, names(tt.members))) {
				t.Error("the members are not in the order of their stable hash")
			}
			for i, b := range p.Batches {
				if b.Digest != r.Digest {
					t.Errorf("batch %d delivers %s, want the Rollout's Revision", i, b.Digest)
				}
			}
			if _, err := p.Object(); err != nil {
				t.Errorf("the plan has no content object: %v", err)
			}
		})
	}
}

func TestReplan(t *testing.T) {
	r := fleet.Rollout{ID: "01R", Cluster: "c", Digest: digest("b"), Strategy: v1alpha1.RolloutStrategyCanary, Spec: canarySpec(10), Dispatched: 2}
	old := NewPlan(r, names(100))
	if got := sizes(old); !slices.Equal(got, []int{10, 23, 23, 44}) {
		t.Fatalf("batches = %v", got)
	}
	t.Run("the dispatched batches stay and the rest is cut again", func(t *testing.T) {
		p := Replan(r, old, names(130))
		if got := sizes(p); !slices.Equal(got, []int{10, 23, 33, 64}) {
			t.Errorf("batches = %v, want 10, 23, then a third and two thirds of the 97 left", got)
		}
		if !slices.Equal(p.Nodes[:33], old.Nodes[:33]) {
			t.Error("a dispatched batch changed its Nodes")
		}
		sorted := slices.Sorted(slices.Values(p.Nodes))
		if !slices.Equal(sorted, names(130)) {
			t.Error("the plan does not hold every member once")
		}
	})
	t.Run("a dispatched Node that left stays in its batch", func(t *testing.T) {
		p := Replan(r, old, nil)
		if got := sizes(p); !slices.Equal(got, []int{10, 23}) {
			t.Errorf("batches = %v, want the dispatched ones", got)
		}
	})
	t.Run("the same members give the same plan", func(t *testing.T) {
		p := Replan(r, old, names(100))
		if !slices.Equal(p.Nodes, old.Nodes) || !slices.Equal(p.Batches, old.Batches) {
			t.Error("the plan changed")
		}
	})
	t.Run("a plan dispatched in full stands", func(t *testing.T) {
		small := fleet.Rollout{ID: "01R", Digest: digest("b"), Strategy: v1alpha1.RolloutStrategyCanary, Spec: canarySpec(10), Dispatched: 2}
		p := NewPlan(small, names(2))
		if got := Replan(small, p, names(9)); !slices.Equal(got.Nodes, p.Nodes) {
			t.Error("Nodes the final batch took in were planned again")
		}
	})
	t.Run("one batch for all stands", func(t *testing.T) {
		all := fleet.Rollout{ID: "01R", Digest: digest("b"), Strategy: v1alpha1.RolloutStrategyAllAtOnce, Dispatched: 1}
		p := NewPlan(all, names(3))
		if got := Replan(all, p, names(5)); !slices.Equal(got.Nodes, p.Nodes) {
			t.Error("the plan changed")
		}
	})
}

func TestBitmap(t *testing.T) {
	var b Bitmap
	for _, i := range []int{0, 7, 8, 1023} {
		b.Set(i)
	}
	if b.Len() != 4 || !b.Has(0) || !b.Has(7) || !b.Has(8) || !b.Has(1023) || b.Has(1) || b.Has(5000) {
		t.Errorf("bitmap %v does not hold 0, 7, 8 and 1023 alone", b)
	}
	b.Clear(8)
	b.Clear(5000)
	if b.Has(8) || b.Len() != 3 {
		t.Errorf("bitmap %v still holds 8", b)
	}
	a := Acks{Acked: b}
	c := a.Clone()
	c.Acked.Set(1)
	if a.Acked.Has(1) {
		t.Error("a clone shares its bitmap")
	}
}
