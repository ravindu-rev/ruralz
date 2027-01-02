// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// advance steps a Cluster's Rollout until nothing changes, committing each
// step in one proposal, and notes what it waits for.
func (t *Term) advance(ctx context.Context, cluster string) error {
	for range maxSteps {
		h := t.st.active(cluster)
		if h == nil {
			return nil
		}
		in, err := t.input(ctx, h)
		if err != nil {
			return err
		}
		d := Step(in)
		t.notes[h.rec.ID] = Note{Code: d.Code, Waiting: d.Waiting, External: values(in.Readings)}
		t.at(d.Wake)
		if d.Done() {
			return nil
		}
		if err := t.settle(ctx, h, in, d); err != nil {
			return err
		}
	}
	t.at(t.now.Add(passEvery))
	return nil
}

// values returns the readings as a gate's result keeps them.
func values(readings []Reading) []fleet.GateValue {
	var out []fleet.GateValue
	for _, r := range readings {
		out = append(out, r.result())
	}
	return out
}

// records gathers what is committed about a Rollout and its Nodes.
func (t *Term) records(ctx context.Context, h *held[fleet.Rollout]) (Input, error) {
	r := h.rec
	in := Input{
		Now: t.now, Steady: t.steady(r.Cluster), Rollout: r, Acks: Acks{Rollout: r.ID}, Epoch: t.st.epoch,
		Quarantined: map[string]fleet.Quarantine{}, Revoked: map[string]bool{},
	}
	if !r.Plan.IsZero() {
		p, err := t.plan(ctx, r.Plan)
		if err != nil {
			return Input{}, fmt.Errorf("rollout %s: %w", r.ID, err)
		}
		in.Plan = p
	}
	if a := t.st.acks.get(h.key); a != nil {
		in.Acks = a.rec
	}
	for _, n := range t.st.nodes.under(r.Cluster) {
		if t.st.refused(&n.rec) {
			in.Revoked[n.key] = true
		}
	}
	return in, nil
}

// input gathers what a step of a Rollout decides from.
func (t *Term) input(ctx context.Context, h *held[fleet.Rollout]) (Input, error) {
	r := h.rec
	in, err := t.records(ctx, h)
	if err != nil {
		return Input{}, err
	}
	in.Next = t.st.stream(r.Cluster).next
	in.PreviousTombstoned, in.TargetTombstoned = t.st.tombstoned(r.Environment, r.Previous), t.st.tombstoned(r.Environment, r.Digest)
	meta, ok, err := t.meta(r.Environment, r.Digest)
	switch {
	case err != nil:
		return Input{}, err
	case !ok:
		return Input{}, fmt.Errorf("rollout %s: Revision %s of Environment %s is not recorded", r.ID, r.Digest, r.Environment)
	}
	in.Levels = meta.Levels
	in.Nodes = t.classified(ctx, r)
	in.Missing = t.missing(r.Cluster, in.Nodes)
	if in.Unserved, err = t.unserved(ctx, r.Cluster, in.Nodes); err != nil {
		return Input{}, err
	}
	if r.Seq != 0 {
		for _, q := range t.st.quarantines.under(r.Cluster) {
			if q.rec.Holds(t.st.epoch, r.Seq) {
				in.Quarantined[q.rec.NodeID] = q.rec
			}
		}
	}
	if n := t.st.counts.get(r.Cluster); n != nil {
		in.Published = n.rec.Count
	}
	last := t.st.lastComplete(r.Cluster)
	if last != nil {
		in.Known = last.NodeCount
	}
	in.Count = heldAgainst(r, last, in.Published)
	in.Readings = t.readings(ctx, r)
	return in, nil
}

// heldAgainst returns the Node count the plan of r is held against: the one
// that last, the Cluster's last complete Rollout, ended with. In the first
// minutes of a Cluster it ended with none: then the size of the plan stands
// in, and before the plan the count published now. The plan of last does so
// too where it is larger, since the Nodes may have left after it, but never
// alone: a Node that joined once it was made is late and not in it.
func heldAgainst(r fleet.Rollout, last *fleet.Rollout, published uint32) uint32 {
	if last != nil && last.NodeCount != 0 {
		return last.NodeCount
	}
	count := published
	if r.Members != 0 {
		count = uint32(r.Members) //nolint:gosec // G115: a count of Nodes.
	}
	if last != nil {
		count = max(count, uint32(last.Members)) //nolint:gosec // G115: a count of Nodes.
	}
	return count
}

// unserved returns the Nodes of a Cluster that acknowledged no Revision and
// that none is served to now.
func (t *Term) unserved(ctx context.Context, cluster string, nodes []Node) (map[string]bool, error) {
	var owes func(string) owed
	var out map[string]bool
	for i := range nodes {
		n := &nodes[i]
		if acknowledged(n) {
			continue
		}
		if owes == nil {
			var err error
			if owes, err = t.owes(ctx, cluster); err != nil {
				return nil, fmt.Errorf("cluster %s: %w", cluster, err)
			}
			out = map[string]bool{}
		}
		if o := owes(n.NodeID); o.digest.IsZero() || t.isHeld(cluster, n.NodeID, o) {
			out[n.NodeID] = true
		}
	}
	return out, nil
}

// steady returns when the streams of a Cluster's Nodes were last disturbed, at
// the earliest when this term began.
func (t *Term) steady(cluster string) time.Time {
	if s := t.e.live.Steady(cluster); s.After(t.began) {
		return s
	}
	return t.began
}

// plan returns a plan by its digest, read from the content store once.
func (t *Term) plan(ctx context.Context, d controlstore.Digest) (fleet.Plan, error) {
	if p, ok := t.plans[d]; ok {
		return p, nil
	}
	o, err := t.e.o.Store.Content(ctx, d)
	if err != nil {
		return fleet.Plan{}, fmt.Errorf("read plan %s: %w", d, err)
	}
	p, err := fleet.ParsePlan(o)
	if err != nil {
		return fleet.Plan{}, err
	}
	t.plans[d] = p
	return p, nil
}

// heldMeta is a Revision's decoded metadata and the index it was read at.
type heldMeta struct {
	index uint64
	meta  fleet.RevisionMeta
}

// meta returns the builder's metadata of a recorded Revision; false when
// the Environment records none of that digest.
func (t *Term) meta(environment string, d controlstore.Digest) (fleet.RevisionMeta, bool, error) {
	var rec controlstore.RevisionRecord
	var ok bool
	if err := t.e.o.Store.View(func(v controlstore.View) { rec, ok = v.Revision(environment, d) }); err != nil || !ok {
		return fleet.RevisionMeta{}, false, err
	}
	key := fleet.Key(environment, d.String())
	if m, cached := t.metas[key]; cached && m.index == rec.Index {
		return m.meta, true, nil
	}
	m, err := fleet.MetaOf(rec)
	if err != nil {
		return fleet.RevisionMeta{}, false, err
	}
	t.metas[key] = heldMeta{index: rec.Index, meta: m}
	return m, true, nil
}

// settle commits what a step decided: the Rollout and its bitmaps, what the
// Nodes are served now with the assignments and the promotion that takes,
// the quarantines, and the audit entry of each change of state.
func (t *Term) settle(ctx context.Context, h *held[fleet.Rollout], in Input, d Decision) error {
	before, r, plan := h.rec, d.Rollout, in.Plan
	c := t.change()
	acks := uint64(0)
	if a := t.st.acks.get(h.key); a != nil {
		acks = a.index
	}
	if d.Discard {
		c.remove(fleet.BucketRollouts, h.key, h.index)
		if acks != 0 {
			c.remove(fleet.BucketRolloutAcks, h.key, acks)
		}
		c.audit(audit.ActionRolloutChanged, subject(before)+": discarded, "+d.Waiting, before.Digest)
		return c.commit(ctx)
	}
	if d.Plan != nil {
		o, err := d.Plan.Object()
		if err != nil {
			return err
		}
		c.content = append(c.content, o)
		r.Plan, plan = o.Digest(), *d.Plan
	}
	t.serve(ctx, c, before, r, d)
	if d.Changed || d.Plan != nil {
		c.rollout(h, r)
	}
	if d.AcksChanged {
		c.put(fleet.BucketRolloutAcks, h.key, d.Acks, acks)
	}
	for _, q := range d.Quarantine {
		t.quarantine(c, q, r.Digest)
	}
	if what := story(before, r, plan, d.Deliver); what != "" {
		if r.State == fleet.RolloutComplete {
			if why := t.departure(&r); why != "" {
				what += ", " + why
			}
		}
		c.audit(audit.ActionRolloutChanged, subject(r)+": "+what, r.Digest)
	}
	return c.commit(ctx)
}

// quarantine holds a Node back from what its Cluster is served, replacing
// a quarantine that a later assignment released.
func (t *Term) quarantine(c *change, q fleet.Quarantine, d controlstore.Digest) {
	key := fleet.Key(q.Cluster, q.NodeID)
	index := uint64(0)
	if old := t.st.quarantines.get(key); old != nil {
		index = old.index
	}
	c.put(fleet.BucketQuarantine, key, q, index)
	why := string(q.Reason)
	if q.Detail != "" {
		why += ", " + q.Detail
	}
	c.audit(audit.ActionNodeQuarantined, "Node "+q.NodeID+" of Cluster "+q.Cluster+": "+why, d)
}

// serve changes what the Cluster's Nodes are served as a step decided.
func (t *Term) serve(ctx context.Context, c *change, before, r fleet.Rollout, d Decision) {
	now := fleet.Delivery{Cluster: r.Cluster, Environment: r.Environment}
	old := t.st.delivery(r.Cluster)
	switch d.Deliver {
	case DeliverFirst:
		// What every Node had before stays the base of those whose batch
		// waits, unless it is of an Environment the Cluster left.
		if old != nil && old.Environment == r.Environment {
			now.Base = old.Target
			if !old.Plan.IsZero() {
				now.Base = old.Base
			}
		}
		now.Target, now.Rollout, now.Plan, now.Batches, now.Dispatched = r.Seq, r.ID, r.Plan, r.Batches, r.Dispatched
		c.assign(ctx, r.Cluster, r.Environment, r.Digest, r.ID, r.Seq)
	case DeliverAll:
		now.Target = r.Seq
		c.promote(ctx, r.Cluster, r.Digest)
	case DeliverPrevious:
		p := t.previous(r)
		now.Target = r.Seq
		c.assign(ctx, r.Cluster, p.environment, p.digest, p.rollout, r.Seq)
	case DeliverNone:
	case DeliverNext:
		now.Target, now.Base, now.Rollout, now.Plan, now.Batches, now.Dispatched = r.Seq, base(old), r.ID, r.Plan, r.Batches, r.Dispatched
	default:
		// A plan made again for the batches left replaces the one served.
		if d.Plan == nil || before.Dispatched == 0 {
			return
		}
		now.Target, now.Base, now.Rollout, now.Plan, now.Batches, now.Dispatched = r.Seq, base(old), r.ID, r.Plan, r.Batches, r.Dispatched
	}
	c.deliver(now)
}

// base returns the assignment a delivery keeps for the Nodes its plan
// holds back, zero without one.
func base(d *fleet.Delivery) uint64 {
	if d == nil {
		return 0
	}
	return d.Base
}

// subject names a Rollout in an audit entry.
func subject(r fleet.Rollout) string { return "rollout " + r.ID + " of Cluster " + r.Cluster }

// story says how a step changed a Rollout, for its audit entry; empty for a
// step that only recorded acknowledgments, quarantines or a gate window.
func story(before, r fleet.Rollout, plan fleet.Plan, deliver Delivery) string {
	var parts []string
	if before.State != r.State {
		parts = append(parts, string(before.State)+" to "+string(r.State))
	}
	if r.Dispatched > before.Dispatched {
		start, end := span(plan, r.Dispatched-1)
		parts = append(parts, fmt.Sprintf("batch %d of %d dispatched to %s", r.Dispatched, r.Batches, describeNodes(end-start)))
	}
	if before.Revert == nil && r.Revert != nil {
		parts = append(parts, "reverting")
	}
	if deliver == DeliverPrevious {
		parts = append(parts, "the previous Revision "+r.Previous.String()+" assigned to every Node")
	}
	if len(parts) == 0 {
		return ""
	}
	if r.Reason != "" && r.Reason != before.Reason {
		parts = append(parts, r.Reason)
	}
	return strings.Join(parts, ", ")
}
