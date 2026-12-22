// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// align signs again what a Cluster's Nodes are served, at the next
// sequences, once another online key signs or a new storeEpoch forgot every
// assignment (docs/architecture/04-control-plane-and-gitops.md "Revision
// signing and verification"): the same Revisions, so a Node that runs one
// receives an empty Delta. After a restore, and for a Cluster without any
// Rollout, it adopts what the Nodes run instead.
func (t *Term) align(ctx context.Context, cluster string) error {
	if t.st.epoch == 0 {
		return nil
	}
	d := t.st.delivery(cluster)
	a := t.st.active(cluster)
	last := t.st.lastComplete(cluster)
	switch {
	case d != nil:
		if !t.outdated(cluster, *d) {
			return nil
		}
	case a != nil && a.rec.Dispatched > 0:
		// Confirming the restore hold delivers nothing of a Rollout an
		// operator paused in it: resuming it does, or rolling it back.
		if t.st.restored() && a.rec.State == fleet.RolloutPaused && a.rec.Revert == nil {
			return nil
		}
		if a.rec.Revert != nil && a.rec.Revert.Seq == 0 {
			return nil
		}
	case t.st.restored() || (last == nil && len(t.st.rollouts.under(cluster)) == 0):
		done, err := t.adopt(ctx, cluster, last)
		if done || err != nil {
			return err
		}
	}
	if last == nil && (a == nil || a.rec.Dispatched == 0) {
		return nil
	}
	if t.unsigned != nil {
		return t.unsigned
	}
	return t.resign(ctx, cluster, d, a, last)
}

// outdated reports whether an assignment a delivery serves, or the
// promoted digest beside it, carries another key's signature than the
// online key's.
func (t *Term) outdated(cluster string, d fleet.Delivery) bool {
	if t.unsigned != nil {
		return false
	}
	st := t.st.stream(cluster)
	for _, seq := range []uint64{d.Target, d.Base} {
		if a, ok := st.assignments[seq]; ok && a.key != t.key {
			return true
		}
	}
	return !st.promoted.digest.IsZero() && st.promoted.key != t.key
}

// served is one assignment to sign again.
type served struct {
	digest               controlstore.Digest
	rollout, environment string
}

// serving returns what a Cluster's Nodes are served: the target and, while
// a plan holds some Nodes back, their base. In the current storeEpoch the
// delivery d names both; after a new one the Rollouts say.
func (t *Term) serving(cluster string, d *fleet.Delivery, a *held[fleet.Rollout], last *fleet.Rollout) (target, base *served) {
	if d != nil {
		st := t.st.stream(cluster)
		of := func(seq uint64) *served {
			if as, ok := st.assignments[seq]; ok {
				return &served{digest: as.digest, rollout: as.rollout, environment: as.environment}
			}
			return nil
		}
		return of(d.Target), of(d.Base)
	}
	var settled *served
	if last != nil {
		settled = &served{digest: last.Digest, rollout: last.ID, environment: last.Environment}
	}
	switch {
	case a == nil || a.rec.Dispatched == 0:
		return settled, nil
	case a.rec.Revert != nil:
		return t.previous(a.rec), nil
	default:
		if settled != nil && settled.environment != a.rec.Environment {
			settled = nil
		}
		return &served{digest: a.rec.Digest, rollout: a.rec.ID, environment: a.rec.Environment}, settled
	}
}

// previous returns what a revert of r delivers: its previous Revision under
// the ID of the Rollout that completed it, whose counters its Nodes go on
// with.
func (t *Term) previous(r fleet.Rollout) *served {
	out := &served{digest: r.Previous, rollout: r.ID, environment: r.Environment}
	for _, h := range t.st.rolloutsOf(r.Cluster) {
		if h.rec.State == fleet.RolloutComplete && h.rec.Digest == r.Previous && h.rec.Environment == r.Environment {
			out.rollout = h.rec.ID
			break
		}
	}
	return out
}

// resign signs what a Cluster is served again, at its next sequences: the
// base before the target, so the target stays the latest assignment.
func (t *Term) resign(ctx context.Context, cluster string, d *fleet.Delivery, a *held[fleet.Rollout], last *fleet.Rollout) error {
	target, base := t.serving(cluster, d, a, last)
	if target == nil {
		return nil
	}
	c := t.change()
	seq := t.st.stream(cluster).next
	next := fleet.Delivery{Cluster: cluster, Environment: target.environment}
	if base != nil {
		c.assign(ctx, cluster, base.environment, base.digest, base.rollout, seq)
		next.Base = seq
		seq++
	}
	c.assign(ctx, cluster, target.environment, target.digest, target.rollout, seq)
	next.Target = seq
	if a != nil && a.rec.Dispatched > 0 {
		r := a.rec
		r.Seq = seq
		if r.Revert == nil {
			next.Rollout, next.Plan, next.Batches, next.Dispatched = r.ID, r.Plan, r.Batches, r.Dispatched
			if d == nil {
				r.FirstSeq = seq
			}
		} else {
			v := *r.Revert
			v.Seq = seq
			r.Revert = &v
		}
		c.rollout(a, r)
	}
	c.deliver(next)
	if last != nil {
		c.promote(ctx, cluster, last.Digest)
	}
	why := "in the new storeEpoch"
	if d != nil {
		why = "by the new online key"
	}
	c.audit(audit.ActionRolloutChanged, fmt.Sprintf("Cluster %s: its assignments signed again %s, no Revision changed", cluster, why), target.digest)
	return c.commit(ctx)
}

// mostRun returns the Revision most connected Nodes of a Cluster run and
// how many do, the zero digest when none runs any. Of two that as many run,
// prefer wins, else the lower digest.
func mostRun(nodes []Node, prefer controlstore.Digest) (controlstore.Digest, int) {
	counts := map[controlstore.Digest]int{}
	for i := range nodes {
		if n := &nodes[i]; n.Connected && !n.ActiveDigest.IsZero() {
			counts[n.ActiveDigest]++
		}
	}
	var most controlstore.Digest
	nodesOn := 0
	for d, n := range counts {
		if n > nodesOn || (n == nodesOn && most != prefer && (d == prefer || bytes.Compare(d[:], most[:]) < 0)) {
			most, nodesOn = d, n
		}
	}
	return most, nodesOn
}

// adopt makes a Cluster serve on the Revision its Nodes run, where
// committed state cannot say which that is: after a restore, whose backup
// may be older than the last Rollout, and for a Cluster without a Rollout,
// as in a rebuild from Git. It reports whether nothing is left to sign
// again.
//
// When most Nodes run the Cluster's last complete Revision, that one is
// signed again. Another recorded one completed a Rollout that was lost:
// that Rollout is recorded again as complete, so no Node's active digest
// changes. One that is not recorded can be served to no Node, so each keeps
// what it runs until the Revision is built or another Rollout starts.
func (t *Term) adopt(ctx context.Context, cluster string, last *fleet.Rollout) (bool, error) {
	if t.undecided(cluster) {
		t.at(t.steady().Add(ReconnectGrace))
		return true, nil
	}
	var known controlstore.Digest
	if last != nil {
		known = last.Digest
	}
	run, on := mostRun(t.nodesOf(cluster), known)
	if on == 0 || run == known {
		return last == nil, nil
	}
	def := t.st.clusters.get(cluster)
	if def == nil {
		return true, nil
	}
	env := def.rec.Spec.Environment
	meta, ok, err := t.meta(env, run)
	if err != nil || !ok {
		return true, err
	}
	if t.unsigned != nil {
		return true, t.unsigned
	}
	id, err := t.id(t.newestRollout(cluster))
	if err != nil {
		return true, err
	}
	seq := t.st.stream(cluster).next
	r := fleet.Rollout{
		ID: id, Cluster: cluster, Environment: env, Digest: run, Previous: known, Source: meta.Source,
		State: fleet.RolloutComplete, Strategy: def.rec.Strategy(), Spec: def.rec.Spec.Rollout, At: t.now, UpdatedAt: t.now,
		Seq: seq, FirstSeq: seq, NodeCount: uint32(on), //nolint:gosec // G115: a count of Nodes.
		Reason: "adopted: its Nodes ran it already",
	}
	c := t.change()
	c.put(fleet.BucketRollouts, fleet.Key(cluster, id), r, 0)
	c.assign(ctx, cluster, env, r.Digest, id, seq)
	c.deliver(fleet.Delivery{Cluster: cluster, Environment: env, Target: seq})
	c.promote(ctx, cluster, r.Digest)
	if a := t.st.active(cluster); a != nil {
		// A pending Rollout of before the restore returns to what the
		// Cluster runs now.
		p := a.rec
		p.Previous = r.Digest
		c.rollout(a, p)
	}
	c.audit(audit.ActionRolloutChanged, fmt.Sprintf("rollout %s of Cluster %s: adopted as complete, %s ran its Revision already",
		id, cluster, describeNodes(on)), r.Digest)
	return true, c.commit(ctx)
}

// undecided reports a Cluster adopt has yet to decide for, as a Node of it
// may still be reconnecting: until then no Rollout starts there.
func (t *Term) undecided(cluster string) bool {
	if a := t.st.active(cluster); t.st.delivery(cluster) != nil || (a != nil && a.rec.Dispatched > 0) {
		return false
	}
	if !t.st.restored() && len(t.st.rollouts.under(cluster)) > 0 {
		return false
	}
	return t.now.Before(t.steady().Add(ReconnectGrace)) && t.missing(cluster, t.nodesOf(cluster)) > 0
}

// newestRollout returns the ID of a Cluster's newest Rollout, empty for
// none.
func (t *Term) newestRollout(cluster string) string {
	all := t.st.rollouts.under(cluster)
	if len(all) == 0 {
		return ""
	}
	return all[len(all)-1].rec.ID
}

// missing returns how many enrolled Nodes of a Cluster are not connected
// and did not drain first: those that may still be reconnecting.
func (t *Term) missing(cluster string, nodes []Node) int {
	here := make(map[string]bool, len(nodes))
	for i := range nodes {
		if nodes[i].Connected || nodes[i].Draining {
			here[nodes[i].NodeID] = true
		}
	}
	ids := t.st.enrolled(cluster, t.now)
	return len(slices.DeleteFunc(ids, func(id string) bool { return here[id] }))
}
