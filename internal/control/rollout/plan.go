// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Members returns the node.ids a plan made now has as members
// (docs/architecture/04-control-plane-and-gitops.md "Rollout plan, batches
// and gates"): the connected Nodes that acknowledged any Revision, or
// every connected Node when none has. Every other Node is late, one that
// drains included, as it is leaving.
func Members(nodes []Node) []string {
	var acked, all []string
	for i := range nodes {
		n := &nodes[i]
		if !n.Connected || n.Draining {
			continue
		}
		all = append(all, n.NodeID)
		if !n.ActiveDigest.IsZero() || n.Acked.Seq != 0 {
			acked = append(acked, n.NodeID)
		}
	}
	if len(acked) > 0 {
		return acked
	}
	return all
}

// shares are the batches after the canary set, in percent of its rest.
func shares() []int { return []int{25, 25, 50} }

// NewPlan returns the plan of a Rollout for members: in the order of their
// stable hash, one batch under all-at-once, else the canary set, its
// percentage of the members rounded up, then 25%, 25% and 50% of the
// rest. A batch no member is left for is dropped, and a plan without
// members has one empty batch.
func NewPlan(r fleet.Rollout, members []string) fleet.Plan {
	p := fleet.Plan{Rollout: r.ID, Nodes: fleet.Order(r.ID, members)}
	n := len(p.Nodes)
	if r.Strategy != v1alpha1.RolloutStrategyCanary || n == 0 {
		p.Batches = []fleet.Batch{{End: n, Digest: r.Digest}}
		return p
	}
	percent := spec(r).CanaryPercent()
	canary := min(n, max(1, (n*percent+99)/100))
	p.Batches = append([]fleet.Batch{{End: canary, Digest: r.Digest}}, cut(r, canary, n, shares())...)
	return p
}

// Replan returns the plan of a dispatched Rollout for the members there
// are now: the batches dispatched keep their Nodes, and the members of the
// others are chosen again and cut in the shares those had, so Nodes that
// returned meet the gates left. Once every batch was dispatched the plan
// stands, as the final one takes in every late Node.
func Replan(r fleet.Rollout, old fleet.Plan, members []string) fleet.Plan {
	if r.Strategy != v1alpha1.RolloutStrategyCanary || r.Dispatched == 0 || r.Dispatched >= len(old.Batches) {
		return old
	}
	end := old.Batches[r.Dispatched-1].End
	kept := make(map[string]bool, end)
	for _, n := range old.Nodes[:end] {
		kept[n] = true
	}
	rest := slices.DeleteFunc(slices.Clone(members), func(n string) bool { return kept[n] })
	p := fleet.Plan{
		Rollout: r.ID,
		Nodes:   append(slices.Clone(old.Nodes[:end]), fleet.Order(r.ID, rest)...),
		Batches: slices.Clone(old.Batches[:r.Dispatched]),
	}
	p.Batches = append(p.Batches, cut(r, end, len(p.Nodes), shares()[r.Dispatched-1:])...)
	return p
}

// cut divides the members from start to end into batches of the given
// shares, each rounded up and the last taking what is left.
func cut(r fleet.Rollout, start, end int, parts []int) []fleet.Batch {
	var out []fleet.Batch
	total, rest := 0, end-start
	for _, s := range parts {
		total += s
	}
	at := start
	for i, s := range parts {
		size := min(end-at, (rest*s+total-1)/total)
		if i == len(parts)-1 {
			size = end - at
		}
		if size == 0 {
			continue
		}
		at += size
		out = append(out, fleet.Batch{End: at, Digest: r.Digest})
	}
	return out
}

// spec returns the Rollout settings a Rollout was recorded with, whose
// methods fill in the defaults.
func spec(r fleet.Rollout) fleet.Cluster {
	return fleet.Cluster{Name: r.Cluster, Spec: v1alpha1.ClusterSpec{Environment: r.Environment, Rollout: r.Spec}}
}

// span returns the positions of batch b of a plan, from start to end,
// exclusive.
func span(p fleet.Plan, b int) (start, end int) {
	if b > 0 {
		start = p.Batches[b-1].End
	}
	return start, p.Batches[b].End
}
