// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// naming names a change in an audit entry or a reason.
func naming(s fleet.Source) string {
	what := "commit "
	switch s.Kind {
	case fleet.SourcePush:
		what = "pushed Bundle "
	case fleet.SourceCRD:
		what = "object set "
	case fleet.SourceGit:
	}
	return what + s.Ref + " of " + s.Origin()
}

// promoting returns every Environment a promotion may move in, sorted.
func (t *Term) promoting() []string {
	names := map[string]bool{}
	for k := range t.st.environments.recs {
		names[k] = true
	}
	for _, e := range t.st.promotions.parents() {
		names[e] = true
	}
	delete(names, "")
	return slices.Sorted(maps.Keys(names))
}

// promote moves an Environment's promotions on until nothing changes
// (docs/architecture/04-control-plane-and-gitops.md "GitOps model" and
// "Multi-cluster and multi-region sync").
func (t *Term) promote(ctx context.Context, env string) error {
	for range maxSteps {
		moved, err := t.move(ctx, env)
		if err != nil || !moved {
			return err
		}
	}
	t.at(t.now.Add(passEvery))
	return nil
}

// move takes the one next step of an Environment's promotions and reports
// whether there was one: it records the change to promote, moves the
// running promotion to its next Cluster, starts the one queued, and else
// brings what the Environment runs to a Cluster it gained.
func (t *Term) move(ctx context.Context, env string) (bool, error) {
	h := t.st.environments.get(env)
	if h == nil {
		return t.abandon(ctx, env)
	}
	def := h.rec
	if queued, err := t.queue(ctx, def); queued || err != nil {
		return queued, err
	}
	if t.st.recovery.Hold != nil {
		return false, nil
	}
	var running, open *held[fleet.Promotion]
	for _, p := range t.st.promotions.under(env) {
		switch p.rec.State {
		case fleet.PromotionRunning:
			running = p
		case fleet.PromotionAwaitingApproval, fleet.PromotionQueued:
			open = p
		case fleet.PromotionComplete, fleet.PromotionStopped, fleet.PromotionRejected, fleet.PromotionReplaced:
		}
	}
	switch {
	case running != nil:
		return t.carry(ctx, def, running, open)
	case open != nil && t.everywhere(env, open.rec.Digest):
		return true, t.settlePromotion(ctx, open, fleet.PromotionComplete, "every Cluster serves its Revision already")
	case open != nil:
		if started, err := t.commence(ctx, def, open); started || err != nil {
			return started, err
		}
	}
	return t.welcome(ctx, def)
}

// abandon ends the promotions of an Environment whose definition was
// deleted: nothing says anymore which Clusters it has.
func (t *Term) abandon(ctx context.Context, env string) (bool, error) {
	for _, p := range t.st.promotions.under(env) {
		if p.rec.State.Terminal() {
			continue
		}
		state := fleet.PromotionReplaced
		if p.rec.State == fleet.PromotionRunning {
			state = fleet.PromotionStopped
		}
		return true, t.settlePromotion(ctx, p, state, "Environment "+env+" is not defined anymore")
	}
	return false, nil
}

// gatesOf returns an Environment with the promotion gates a change meets:
// those in force, except for the commit that relaxed them, which promotes
// under the ones before it.
func (t *Term) gatesOf(def fleet.Environment, s fleet.Source) fleet.Environment {
	for _, c := range t.approved(s) {
		if c.Kind == v1alpha1.KindEnvironment && c.Name == def.Name && c.Before != nil {
			def.Spec = *c.Before
		}
	}
	return def
}

// settingsOf returns a Cluster with the Rollout settings a change meets:
// those in force, except for the commit that loosened an external gate,
// which rolls out under the ones before it.
func (t *Term) settingsOf(cluster fleet.Cluster, s fleet.Source) fleet.Cluster {
	for _, c := range t.approved(s) {
		if c.Kind == v1alpha1.KindCluster && c.Name == cluster.Name && c.BeforeCluster != nil {
			cluster.Spec.Rollout = c.BeforeCluster.Rollout
		}
	}
	return cluster
}

// approved returns the definition changes of a commit that were held for an
// approval and got it.
func (t *Term) approved(s fleet.Source) []fleet.DefinitionChange {
	var out []fleet.DefinitionChange
	for _, h := range t.st.promotions.under("") {
		if h.rec.Kind == fleet.PromotionDefinitions && h.rec.State == fleet.PromotionComplete && h.rec.Source.Change() == s.Change() {
			out = append(out, h.rec.Changes...)
		}
	}
	return out
}

// promoted returns an Environment's last complete promotion of a Revision,
// nil for none.
func (t *Term) promoted(env string) *fleet.Promotion {
	for _, h := range slices.Backward(t.st.promotions.under(env)) {
		if h.rec.Kind == fleet.PromotionRevision && h.rec.State == fleet.PromotionComplete {
			return &h.rec
		}
	}
	return nil
}

// candidate returns the build an Environment should promote: its newest
// successful one, or, with promotion.from, the one of the change that
// Environment completed last; nil without one. A change whose build failed
// here, or whose Revision was deleted since, is not replaced by an older
// one.
func (t *Term) candidate(def fleet.Environment) (*fleet.Build, error) {
	for _, h := range slices.Backward(t.st.builds.under(def.Name)) {
		b := &h.rec
		if !b.Succeeded() {
			continue
		}
		if from := t.gatesOf(def, b.Source).From(); from != "" {
			if done := t.promoted(from); done == nil || done.Source.Change() != b.Source.Change() {
				continue
			}
		}
		if _, recorded, err := t.meta(def.Name, b.Digest); err != nil || !recorded {
			return nil, err
		}
		return b, nil
	}
	return nil, nil
}

// covered reports whether a build has its promotion: the Environment's
// newest one, or one recorded since the build. A build of a change
// promoted long ago, as after a branch was set back to it, has none and
// promotes again.
func covered(promotions []*held[fleet.Promotion], b *fleet.Build) bool {
	newest := true
	for _, h := range slices.Backward(promotions) {
		p := &h.rec
		if p.Kind != fleet.PromotionRevision {
			continue
		}
		if p.Source.Change() == b.Source.Change() && p.Digest == b.Digest && (newest || !p.At.Before(b.At)) {
			return true
		}
		newest = false
	}
	return false
}

// queue records the promotion of the build an Environment should promote,
// once, replacing an older one that did not start. A Revision that every
// Cluster serves already completes at once, and needs no approval.
func (t *Term) queue(ctx context.Context, def fleet.Environment) (bool, error) {
	records := t.st.promotions.under(def.Name)
	b, err := t.candidate(def)
	if err != nil || b == nil || covered(records, b) {
		return false, err
	}
	id, err := t.id(t.newestPromotion())
	if err != nil {
		return false, err
	}
	p := fleet.Promotion{
		ID: id, Kind: fleet.PromotionRevision, Environment: def.Name, Source: b.Source, Digest: b.Digest,
		State: fleet.PromotionQueued, At: t.now, UpdatedAt: t.now,
	}
	switch {
	case t.st.recovery.Hold == nil && t.everywhere(def.Name, b.Digest):
		p.State, p.Reason = fleet.PromotionComplete, "every Cluster serves its Revision already"
	case t.gatesOf(def, b.Source).RequiresApproval():
		p.State, p.Needs = fleet.PromotionAwaitingApproval, b.Source.ApprovalsNeeded()
	}
	c := t.change()
	for _, old := range records {
		if old.rec.State == fleet.PromotionAwaitingApproval || old.rec.State == fleet.PromotionQueued {
			c.promotion(old, fleet.PromotionReplaced, "replaced by promotion "+id)
		}
	}
	c.put(fleet.BucketPromotions, id, p, 0)
	c.audit(audit.ActionRolloutChanged, promotionSubject(p)+": "+string(p.State)+", "+naming(p.Source), p.Digest)
	return true, c.commit(ctx)
}

// newestPromotion returns the ID of the newest promotion record, empty for
// none.
func (t *Term) newestPromotion() string {
	newest := ""
	for id := range t.st.promotions.recs {
		newest = max(newest, id)
	}
	return newest
}

// promotionSubject names a promotion in an audit entry.
func promotionSubject(p fleet.Promotion) string {
	if p.Kind == fleet.PromotionDefinitions {
		return "promotion " + p.ID + " of definitions"
	}
	return "promotion " + p.ID + " to Environment " + p.Environment
}

// promotion moves a promotion record to a state, audited.
func (c *change) promotion(h *held[fleet.Promotion], state fleet.PromotionState, why string) {
	p := h.rec
	was := p.State
	p.State, p.Reason, p.UpdatedAt = state, why, c.t.now
	if state == fleet.PromotionRunning {
		p.StartedAt = c.t.now
	}
	c.put(fleet.BucketPromotions, h.key, p, h.index)
	what := promotionSubject(p) + ": " + string(was) + " to " + string(state)
	if why != "" {
		what += ", " + why
	}
	c.audit(audit.ActionRolloutChanged, what, p.Digest)
}

// settlePromotion commits the move of a promotion record to a state.
func (t *Term) settlePromotion(ctx context.Context, h *held[fleet.Promotion], state fleet.PromotionState, why string) error {
	c := t.change()
	c.promotion(h, state, why)
	return c.commit(ctx)
}

// explain records why a promotion waits, once until the reason changes.
func (t *Term) explain(ctx context.Context, h *held[fleet.Promotion], why string) (bool, error) {
	if h.rec.Reason == why {
		return false, nil
	}
	p := h.rec
	p.Reason, p.UpdatedAt = why, t.now
	c := t.change()
	c.put(fleet.BucketPromotions, h.key, p, h.index)
	return true, c.commit(ctx)
}

// settledOn reports whether a Cluster serves a Revision completely: its
// last complete Rollout delivered it and no other is under way.
func (t *Term) settledOn(cluster, env string, d controlstore.Digest) bool {
	last := t.st.lastComplete(cluster)
	return last != nil && last.Environment == env && last.Digest == d && t.st.active(cluster) == nil
}

// everywhere reports whether every Cluster of an Environment, which has at
// least one, serves a Revision completely.
func (t *Term) everywhere(env string, d controlstore.Digest) bool {
	clusters := t.st.clusters.under(env)
	return len(clusters) > 0 && !slices.ContainsFunc(clusters, func(c *held[fleet.Cluster]) bool { return !t.settledOn(c.key, env, d) })
}

// commence starts the queued promotion once it has every approval its
// Environment asks for and its change completed promotion.from, both as
// defined now: a gate added while it waited holds it too.
func (t *Term) commence(ctx context.Context, def fleet.Environment, h *held[fleet.Promotion]) (bool, error) {
	p := h.rec
	gates := t.gatesOf(def, p.Source)
	if gates.RequiresApproval() && p.Needs < p.Source.ApprovalsNeeded() {
		p.Needs = p.Source.ApprovalsNeeded()
	}
	if p.State == fleet.PromotionQueued && !p.Approved() {
		c := t.change()
		raised := *h
		raised.rec = p
		c.promotion(&raised, fleet.PromotionAwaitingApproval, "")
		return true, c.commit(ctx)
	}
	if p.State != fleet.PromotionQueued {
		return false, nil
	}
	if from := gates.From(); from != "" && !t.completedIn(from, p.Source) {
		return t.explain(ctx, h, CodeGate+": "+naming(p.Source)+" is not complete in every Cluster of Environment "+from)
	}
	if len(t.st.clusters.under(def.Name)) == 0 {
		return t.explain(ctx, h, "Environment "+def.Name+" has no Cluster")
	}
	return true, t.settlePromotion(ctx, h, fleet.PromotionRunning, "")
}

// completedIn reports whether a change completed a promotion to an
// Environment.
func (t *Term) completedIn(env string, s fleet.Source) bool {
	return slices.ContainsFunc(t.st.promotions.under(env), func(h *held[fleet.Promotion]) bool {
		return h.rec.Kind == fleet.PromotionRevision && h.rec.State == fleet.PromotionComplete && h.rec.Source.Change() == s.Change()
	})
}

// carry moves the running promotion to the next Cluster of its Environment,
// in lexical order, each after the one before completed. A Rollout that
// ended rolled back or failed stops it, leaving the Environment mixed.
func (t *Term) carry(ctx context.Context, def fleet.Environment, h, newer *held[fleet.Promotion]) (bool, error) {
	p := h.rec
	for _, cl := range t.st.clusters.under(def.Name) {
		name := cl.key
		if t.took(name, p) {
			continue
		}
		if a := t.st.active(name); a != nil {
			if a.rec.Promotion == p.ID {
				return t.explain(ctx, h, "")
			}
			return t.explain(ctx, h, CodeActive+": Cluster "+name+" has the active Rollout "+a.rec.ID)
		}
		if r := t.ended(name, p); r != nil {
			return true, t.settlePromotion(ctx, h, fleet.PromotionStopped, fmt.Sprintf("rollout %s of Cluster %s is %s: %s", r.ID, name, r.State, r.Reason))
		}
		why, code, err := t.blocked(ctx, cl.rec, p.Digest)
		if err != nil {
			return false, err
		}
		_, recorded, err := t.meta(def.Name, p.Digest)
		if err != nil {
			return false, err
		}
		switch {
		case !recorded:
			// Waiting brings it back no more than a retry would.
			return true, t.settlePromotion(ctx, h, fleet.PromotionStopped, why)
		case code == CodeSkew && newer != nil && newer.rec.State == fleet.PromotionQueued:
			return true, t.settlePromotion(ctx, h, fleet.PromotionStopped, why+"; a newer change promotes instead")
		case why != "":
			return t.explain(ctx, h, why)
		}
		return true, t.launch(ctx, cl.rec, p)
	}
	return true, t.settlePromotion(ctx, h, fleet.PromotionComplete, "")
}

// took reports whether a Cluster has a promotion's Revision: a Rollout of
// the promotion completed there, whatever an operator started since, or the
// Cluster serves the Revision already.
func (t *Term) took(cluster string, p fleet.Promotion) bool {
	return t.settledOn(cluster, p.Environment, p.Digest) || slices.ContainsFunc(t.st.rollouts.under(cluster), func(h *held[fleet.Rollout]) bool {
		return h.rec.Promotion == p.ID && h.rec.State == fleet.RolloutComplete
	})
}

// ended returns the Rollout of a promotion that ended rolled back or failed
// in a Cluster since the promotion started, or was last retried; nil for
// none.
func (t *Term) ended(cluster string, p fleet.Promotion) *fleet.Rollout {
	for _, h := range t.st.rolloutsOf(cluster) {
		r := &h.rec
		if r.Promotion == p.ID && !r.At.Before(p.StartedAt) && (r.State == fleet.RolloutRolledBack || r.State == fleet.RolloutFailed) {
			return r
		}
	}
	return nil
}

// blocked returns why no Rollout of a Revision starts in a Cluster yet, and
// the code of the reason; empty when one may. The text names no Node, so it
// stays the same while the Nodes upgrade.
func (t *Term) blocked(ctx context.Context, cluster fleet.Cluster, d controlstore.Digest) (why, code string, err error) {
	meta, ok, err := t.meta(cluster.Spec.Environment, d)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "Revision " + d.String() + " of Environment " + cluster.Spec.Environment + " is not recorded anymore", "", nil
	}
	if t.undecided(cluster.Name) {
		t.at(t.steady(cluster.Name).Add(ReconnectGrace))
		return "Cluster " + cluster.Name + ": its Nodes have not all reported what they run", "", nil
	}
	nodes := t.nodesOf(cluster.Name)
	unserved, err := t.unserved(ctx, cluster.Name, nodes)
	if err != nil {
		return "", "", err
	}
	if Skew(meta.Levels, nodes, Members(nodes, unserved)) != "" {
		return CodeSkew + ": Nodes of Cluster " + cluster.Name + " serve a lower schema level than the Revision needs", CodeSkew, nil
	}
	raises, err := t.raises(cluster.Name, meta.Levels)
	if err != nil {
		return "", "", err
	}
	if raises && t.reconnecting(cluster.Name) {
		t.at(t.steady(cluster.Name).Add(ReconnectGrace))
		return "Cluster " + cluster.Name + ": its Nodes have not all reported which schema levels they serve", "", nil
	}
	return "", "", nil
}

// raises reports whether a Revision that needs levels needs more than the
// one that completed last in a Cluster, which its Nodes serve.
func (t *Term) raises(cluster string, levels map[string]uint32) (bool, error) {
	var served map[string]uint32
	if last := t.st.lastComplete(cluster); last != nil {
		meta, _, err := t.meta(last.Environment, last.Digest)
		if err != nil {
			return false, err
		}
		served = meta.Levels
	}
	return behind(levels, served) != "", nil
}

// welcome brings what an Environment runs to a Cluster it gained since its
// last promotion completed, as part of that promotion: once, one Cluster at
// a time.
func (t *Term) welcome(ctx context.Context, def fleet.Environment) (bool, error) {
	p := t.promoted(def.Name)
	if p == nil {
		return false, nil
	}
	clusters := t.st.clusters.under(def.Name)
	for _, cl := range clusters {
		if a := t.st.active(cl.key); a != nil && a.rec.Promotion == p.ID {
			return false, nil
		}
	}
	for _, cl := range clusters {
		last := t.st.lastComplete(cl.key)
		had := slices.ContainsFunc(t.st.rollouts.under(cl.key), func(h *held[fleet.Rollout]) bool { return h.rec.Promotion == p.ID })
		if had || t.st.active(cl.key) != nil || (last != nil && last.Environment == def.Name) {
			continue
		}
		why, _, err := t.blocked(ctx, cl.rec, p.Digest)
		if err != nil {
			return false, err
		}
		if why == "" {
			return true, t.launch(ctx, cl.rec, *p)
		}
	}
	return false, nil
}

// launch records the pending Rollout of a promotion in a Cluster.
func (t *Term) launch(ctx context.Context, cluster fleet.Cluster, p fleet.Promotion) error {
	r, err := t.newRollout(t.settingsOf(cluster, p.Source), p.Digest, p.Source)
	if err != nil {
		return err
	}
	r.Promotion = p.ID
	c := t.change()
	c.start(r, "of promotion "+p.ID)
	return c.commit(ctx)
}

// newRollout returns the pending Rollout of a Revision in a Cluster, with
// the settings of the Cluster's definition as they are now and the baseline
// its gates compare with.
func (t *Term) newRollout(cluster fleet.Cluster, d controlstore.Digest, s fleet.Source) (fleet.Rollout, error) {
	id, err := t.id(t.newestRollout(cluster.Name))
	if err != nil {
		return fleet.Rollout{}, err
	}
	r := fleet.Rollout{
		ID: id, Cluster: cluster.Name, Environment: cluster.Spec.Environment, Digest: d, Source: s, State: fleet.RolloutPending,
		Strategy: cluster.Strategy(), Spec: cluster.Spec.Rollout, At: t.now, UpdatedAt: t.now,
	}
	last := t.st.lastComplete(cluster.Name)
	if last != nil && last.Environment != r.Environment {
		// The Revision of an Environment the Cluster left is none to
		// return to.
		last = nil
	}
	if last != nil {
		r.Previous = last.Digest
	}
	r.Baseline = t.baseline(cluster.Name, last)
	return r, nil
}

// start records a new Rollout, audited, and has its Cluster looked at again
// in the pass under way.
func (c *change) start(r fleet.Rollout, what string) {
	c.put(fleet.BucketRollouts, fleet.Key(r.Cluster, r.ID), r, 0)
	c.audit(audit.ActionRolloutChanged, subject(r)+": "+string(r.State)+", "+what+", "+naming(r.Source), r.Digest)
	c.t.touched = append(c.t.touched, r.Cluster)
}

// supersede replaces a definitions promotion that awaits its approval once
// the same source made a newer one, which holds what is still to change.
func (t *Term) supersede(ctx context.Context) error {
	seen := map[string]string{}
	c := t.change()
	for _, h := range slices.Backward(t.st.promotions.under("")) {
		if h.rec.Kind != fleet.PromotionDefinitions {
			continue
		}
		by := string(h.rec.Source.Kind) + " " + h.rec.Source.Name
		newer, found := seen[by]
		if !found {
			seen[by] = h.key
			continue
		}
		if !h.rec.State.Terminal() {
			c.promotion(h, fleet.PromotionReplaced, "replaced by promotion "+newer)
		}
	}
	return c.commit(ctx)
}
