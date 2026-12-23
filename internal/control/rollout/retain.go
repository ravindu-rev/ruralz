// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"maps"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// How much history the leader keeps, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Rollout states").
const (
	// RolloutsKept is how many Rollouts of a Cluster stay, beside those of
	// its rollback targets and the one a promotion delivered last.
	RolloutsKept = 50
	// PromotionsKept is how many promotions of an Environment, or of
	// definitions, stay, beside the last complete one and those that did not
	// end.
	PromotionsKept = 100
	// maxMetas bounds the decoded Revision metadata a term holds.
	maxMetas = 1000
)

// retain deletes the records past their retention, oldest first: Rollouts
// with their bitmaps, and promotions. It is no change of state, so it leaves
// no audit entry.
func (t *Term) retain(ctx context.Context) error {
	if t.st.recovery.Hold != nil {
		return nil
	}
	c := t.change()
	for _, cluster := range t.st.rollouts.parents() {
		t.retainRollouts(c, cluster)
	}
	for _, env := range t.st.promotions.parents() {
		t.retainPromotions(c, env)
	}
	return c.commit(ctx)
}

// retainRollouts deletes the Rollouts of a Cluster past RolloutsKept,
// except those the engine still reads: the newest complete one of each
// rollback target, which a revert names, and the last one of a promotion,
// which Git divergence compares with.
func (t *Term) retainRollouts(c *change, cluster string) {
	all := t.st.rolloutsOf(cluster)
	if len(all) <= RolloutsKept {
		return
	}
	targets := map[controlstore.Digest]bool{}
	promoted := false
	for i, h := range all {
		r := &h.rec
		if r.State == fleet.RolloutComplete {
			named := len(targets) < fleet.TargetsKept && !targets[r.Digest]
			if named {
				targets[r.Digest] = true
			}
			last := !promoted && r.Promotion != ""
			promoted = promoted || last
			if named || last {
				continue
			}
		}
		if i < RolloutsKept || !r.State.Terminal() || len(c.ops) >= maxRecords {
			continue
		}
		c.remove(fleet.BucketRollouts, h.key, h.index)
		if a := t.st.acks.get(h.key); a != nil {
			c.remove(fleet.BucketRolloutAcks, h.key, a.index)
		}
	}
}

// retainPromotions deletes the promotions of an Environment past
// PromotionsKept, except the last complete one, which a Cluster the
// Environment gains runs.
func (t *Term) retainPromotions(c *change, env string) {
	all := t.st.promotions.under(env)
	complete := false
	for i := len(all) - 1; i >= 0; i-- {
		p := all[i]
		last := !complete && p.rec.State == fleet.PromotionComplete
		complete = complete || last
		if last || len(all)-i <= PromotionsKept || !p.rec.State.Terminal() || len(c.ops) >= maxRecords {
			continue
		}
		c.remove(fleet.BucketPromotions, p.key, p.index)
	}
}

// forget drops what the term remembers of Rollouts that ended and of
// Clusters that are gone.
func (t *Term) forget() {
	plans := map[controlstore.Digest]bool{}
	digests := map[controlstore.Digest]bool{}
	active := map[string]bool{}
	known := map[string]bool{}
	for _, c := range t.st.known() {
		known[c] = true
		if d := t.st.delivery(c); d != nil {
			plans[d.Plan] = true
		}
		if a := t.st.active(c); a != nil {
			plans[a.rec.Plan], digests[a.rec.Digest], active[a.rec.ID] = true, true, true
		}
	}
	maps.DeleteFunc(t.plans, func(d controlstore.Digest, _ fleet.Plan) bool { return !plans[d] })
	maps.DeleteFunc(t.verdicts, func(d controlstore.Digest, _ *verdict) bool { return !digests[d] })
	maps.DeleteFunc(t.probes, func(id string, _ *probe) bool { return !active[id] })
	maps.DeleteFunc(t.traffic, func(c string, _ *traffic) bool { return !known[c] })
	maps.DeleteFunc(t.rising, func(c string, _ rise) bool { return !known[c] })
	if len(t.metas) > maxMetas {
		clear(t.metas)
	}
	if len(t.logged) > maxMetas {
		clear(t.logged)
	}
}
