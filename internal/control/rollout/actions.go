// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Operator is who asks for an action: the user, whose API token's requests
// count as the user's own, and what audit entries name.
type Operator struct {
	User string
	Who  access.Who
}

// maxText bounds what an operator's reason adds to a record and its audit
// entry, in bytes.
const maxText = 1024

// StartRollout starts a Rollout of a Revision that was complete in the
// Cluster before, what ruralz rollout start asks for
// (docs/architecture/04-control-plane-and-gitops.md "Rolling back in three
// steps"). It skips promotion.from and approval but follows
// Cluster.spec.rollout. One to an older target than the Revision the
// Cluster's last Rollout replaced, or whose diff has security impact,
// grants a Capability or cannot be told, is recorded held: it returns the
// Rollout and RZ-CP-006.
//
// Refusals: access.ErrNotFound for an unknown Cluster, RZ-CP-016 for a
// Revision of another Environment, RZ-CP-017 for one that is not among the
// Cluster's last fleet.TargetsKept complete ones, RZ-CP-008 when the
// Cluster serves it already, a restore hold is in force or its Nodes have
// not all reported to a new leader, RZ-CP-023 for a tombstoned one,
// RZ-CP-009 while another Rollout is active, and RZ-CFG-024 while a Node
// serves a lower schema level than it needs.
func (e *Engine) StartRollout(ctx context.Context, cluster string, d controlstore.Digest, by Operator) (fleet.Rollout, error) {
	impacts := map[controlstore.Digest]Impact{}
	for range maxTries {
		var out fleet.Rollout
		var from controlstore.Digest
		err := e.act(ctx, func(ctx context.Context, t *Term) error {
			var err error
			out, from, err = t.revertTo(ctx, cluster, d, by, impacts)
			return err
		})
		if err != nil || from.IsZero() {
			return out, err
		}
		// Comparing compiles both Revisions, which the engine's passes do
		// not wait for.
		impact, err := e.compare(ctx, from, d)
		if err != nil {
			return fleet.Rollout{}, err
		}
		impacts[from] = impact
	}
	return fleet.Rollout{}, errcode.Errorf(CodeTransition, "the Revision of Cluster %s changed while the Rollout was checked", cluster)
}

// revertTo records the Rollout of a revert, unless the Revision it replaces
// is one impacts lacks, which it then returns for the caller to compare.
func (t *Term) revertTo(ctx context.Context, cluster string, d controlstore.Digest, by Operator, impacts map[controlstore.Digest]Impact) (fleet.Rollout, controlstore.Digest, error) {
	var none controlstore.Digest
	def := t.st.clusters.get(cluster)
	if def == nil {
		return fleet.Rollout{}, none, fmt.Errorf("%w: Cluster %s", access.ErrNotFound, cluster)
	}
	if err := t.held(); err != nil {
		return fleet.Rollout{}, none, err
	}
	env := def.rec.Spec.Environment
	meta, recorded, err := t.meta(env, d)
	if err != nil {
		return fleet.Rollout{}, none, err
	}
	targets := t.st.targets(cluster, env)
	at := slices.Index(targets, d)
	switch {
	case !recorded && t.elsewhere(env, d):
		return fleet.Rollout{}, none, errcode.Errorf(CodeEnvironment, "Revision %s is of another Environment than %s, the one of Cluster %s", d, env, cluster)
	case !recorded || at < 0:
		return fleet.Rollout{}, none, errcode.Errorf(CodeNeverComplete, "Revision %s is not among the last %d complete in Cluster %s", d, fleet.TargetsKept, cluster)
	}
	a := t.st.active(cluster)
	switch {
	case a == nil && at == 0 && t.settledOn(cluster, env, d):
		return fleet.Rollout{}, none, errcode.Errorf(CodeTransition, "Cluster %s serves Revision %s already", cluster, d)
	case t.st.tombstoned(env, d):
		return fleet.Rollout{}, none, errcode.Errorf(CodeTombstoned, "Revision %s holds a revoked API key hash", d)
	case a != nil:
		return fleet.Rollout{}, none, errcode.Errorf(CodeActive, "Cluster %s has the active Rollout %s", cluster, a.rec.ID)
	}
	if why, code, err := t.blocked(ctx, def.rec, d); err != nil {
		return fleet.Rollout{}, none, err
	} else if why != "" {
		if code == "" {
			code = CodeTransition
		}
		return fleet.Rollout{}, none, errcode.Errorf(code, "%s", strings.TrimPrefix(why, code+": "))
	}
	impact, compared := impacts[targets[0]]
	if !compared {
		return fleet.Rollout{}, targets[0], nil
	}
	r, err := t.newRollout(def.rec, d, meta.Source)
	if err != nil {
		return fleet.Rollout{}, none, err
	}
	r.StartedBy = by.User
	r.Held = holding(at, impact)
	c := t.changeBy(by.Who)
	what := "revert started by " + by.User
	if r.Held != nil {
		what += ", held for " + reasons(r.Held)
	}
	c.start(r, what)
	if err := c.commit(ctx); err != nil {
		return fleet.Rollout{}, none, err
	}
	if r.Held != nil {
		return r, none, errcode.Errorf(CodeHeld, "rollout %s waits for another approver to approve it: %s", r.ID, reasons(r.Held))
	}
	return r, none, nil
}

// holding returns the approval a revert waits for, nil for none: its target
// is the one at index at of the Cluster's rollback targets, the Revision
// served first and the one that replaced second, and impact what the
// revert changes.
func holding(at int, impact Impact) *fleet.Held {
	h := &fleet.Held{Needs: 1}
	if at > 1 {
		h.Reasons = append(h.Reasons, fleet.HeldOlderTarget)
	}
	if impact.Security() {
		h.Reasons = append(h.Reasons, fleet.HeldSecurityImpact)
	}
	if impact.CapabilityGrant {
		h.Reasons = append(h.Reasons, fleet.HeldCapabilityGrant)
	}
	if impact.Unknown {
		h.Reasons = append(h.Reasons, fleet.HeldUnknownImpact)
	}
	if len(h.Reasons) == 0 {
		return nil
	}
	return h
}

// reasons names why a revert is held.
func reasons(h *fleet.Held) string {
	out := make([]string, len(h.Reasons))
	for i, r := range h.Reasons {
		switch r {
		case fleet.HeldOlderTarget:
			out[i] = "an older target than the Revision replaced last"
		case fleet.HeldSecurityImpact:
			out[i] = "a diff of security impact"
		case fleet.HeldCapabilityGrant:
			out[i] = "a Capability grant"
		case fleet.HeldUnknownImpact:
			out[i] = "a diff that cannot be told, as a Revision fails today's validation"
		default:
			out[i] = string(r)
		}
	}
	return strings.Join(out, ", ")
}

// elsewhere reports whether another Environment records a Revision.
func (t *Term) elsewhere(env string, d controlstore.Digest) bool {
	found := false
	if err := t.e.o.Store.View(func(v controlstore.View) {
		for _, other := range v.Environments() {
			if other == env {
				continue
			}
			if _, ok := v.Revision(other, d); ok {
				found = true
				return
			}
		}
	}); err != nil {
		return false
	}
	return found
}

// held refuses what delivers something while a restore hold is in force
// (docs/operations/04-high-availability-and-disaster-recovery.md).
func (t *Term) held() error {
	if t.st.recovery.Hold == nil {
		return nil
	}
	return errcode.Errorf(CodeTransition, "a restore hold is in force: nothing is delivered until an admin confirms it")
}

// find returns a Rollout by its ID, or access.ErrNotFound.
func (t *Term) find(id string) (*held[fleet.Rollout], error) {
	for _, h := range t.st.rollouts.recs {
		if h.rec.ID == id {
			return h, nil
		}
	}
	return nil, fmt.Errorf("%w: rollout %s", access.ErrNotFound, id)
}

// PauseRollout pauses a Rollout, which a restore hold allows: what it
// delivered stays, and nothing more is until it is resumed or rolled back.
func (e *Engine) PauseRollout(ctx context.Context, id string, by Operator) (fleet.Rollout, error) {
	return e.operate(ctx, id, by, func(t *Term, r fleet.Rollout) (fleet.Rollout, error) { return Pause(r, by.User, t.now) })
}

// ResumeRollout continues a paused Rollout, or lets one that waits for its
// Cluster's Nodes go on with those connected.
func (e *Engine) ResumeRollout(ctx context.Context, id string, by Operator) (fleet.Rollout, error) {
	return e.operate(ctx, id, by, func(t *Term, r fleet.Rollout) (fleet.Rollout, error) {
		if err := t.held(); err != nil {
			return r, err
		}
		return Resume(r, t.now)
	})
}

// RollbackRollout delivers the previous Revision of a Rollout under way
// again.
func (e *Engine) RollbackRollout(ctx context.Context, id string, by Operator) (fleet.Rollout, error) {
	return e.operate(ctx, id, by, func(t *Term, r fleet.Rollout) (fleet.Rollout, error) {
		if err := t.held(); err != nil {
			return r, err
		}
		return Rollback(r, by.User, t.st.tombstoned(r.Environment, r.Previous), t.now)
	})
}

// operate commits the change an operator makes to a Rollout; none commits
// nothing.
func (e *Engine) operate(ctx context.Context, id string, by Operator, fn func(*Term, fleet.Rollout) (fleet.Rollout, error)) (fleet.Rollout, error) {
	var out fleet.Rollout
	err := e.act(ctx, func(ctx context.Context, t *Term) error {
		h, err := t.find(id)
		if err != nil {
			return err
		}
		next, err := fn(t, h.rec)
		if err != nil {
			return err
		}
		out = next
		what := operated(h.rec, next, by.User)
		if what == "" {
			return nil
		}
		c := t.changeBy(by.Who)
		c.rollout(h, next)
		c.audit(audit.ActionRolloutChanged, subject(next)+": "+what, next.Digest)
		return c.commit(ctx)
	})
	return out, err
}

// operated says what an operator changed in a Rollout, empty for nothing.
func operated(before, after fleet.Rollout, user string) string {
	switch {
	case before.State != after.State:
		return string(before.State) + " to " + string(after.State) + " by " + user
	case before.Revert == nil && after.Revert != nil:
		return "reverting, rolled back by " + user
	case before.AnyMembers != after.AnyMembers:
		return "resumed by " + user + " with the Nodes connected now"
	case before.Short != after.Short:
		return "paused by " + user
	default:
		return ""
	}
}

// ApproveRollout approves a held revert, which every approval it needs
// releases. d is the Revision the approver was shown. Neither the operator
// who started the revert nor an author of its Revision's change may
// approve it (RZ-CP-007), which is audited; a second approval of the same
// approver counts once.
func (e *Engine) ApproveRollout(ctx context.Context, id string, d controlstore.Digest, by Operator) (fleet.Rollout, error) {
	var out fleet.Rollout
	err := e.act(ctx, func(ctx context.Context, t *Term) error {
		h, err := t.find(id)
		if err != nil {
			return err
		}
		r := h.rec
		switch {
		case r.State != fleet.RolloutPending || r.Held.Released():
			return errcode.Errorf(CodeTransition, "rollout %s is %s and awaits no approval", id, r.State)
		case r.Digest != d:
			return errcode.Errorf(CodeTransition, "rollout %s delivers Revision %s, not %s", id, r.Digest, d)
		case by.User == "" || by.User == r.StartedBy || t.st.authored(r.Source, by.User):
			return t.deny(ctx, by, subject(r)+": approval refused", r.Digest, "you started this Rollout or authored its change")
		}
		held := *r.Held
		held.Approvals = slices.Clone(held.Approvals)
		out = r
		if approvedBy(held.Approvals, by.User) {
			return nil
		}
		held.Approvals = append(held.Approvals, fleet.Approval{User: by.User, At: t.now})
		r.Held, r.UpdatedAt = &held, t.now
		c := t.changeBy(by.Who)
		c.rollout(h, r)
		c.audit(audit.ActionRolloutChanged, fmt.Sprintf("%s: approved by %s, %d of %d", subject(r), by.User, len(held.Approvals), held.Needs), r.Digest)
		out = r
		return c.commit(ctx)
	})
	return out, err
}

// authored reports whether a user is an author of the change s is of. A
// pushed source tree is one change in every Environment, so whoever pushed
// it to another one, which only that build says, pushed this one too.
func (s *committed) authored(src fleet.Source, user string) bool {
	if src.Authored(user) {
		return true
	}
	if src.Kind != fleet.SourcePush {
		return false
	}
	for _, h := range s.builds.recs {
		if h.rec.Source.Change() == src.Change() && h.rec.Source.Authored(user) {
			return true
		}
	}
	return false
}

// approvedBy reports whether a user approved already.
func approvedBy(approvals []fleet.Approval, user string) bool {
	return slices.ContainsFunc(approvals, func(a fleet.Approval) bool { return a.User == user })
}

// deny refuses an operator's action for separation of duties, audited as a
// failure.
func (t *Term) deny(ctx context.Context, by Operator, what string, d controlstore.Digest, why string) error {
	c := t.changeBy(by.Who)
	c.entry(audit.ActionRolloutChanged, what+", "+why, audit.ResultFailure, d)
	if err := c.commit(ctx); err != nil {
		return err
	}
	return errcode.Errorf(access.CodeDenied, "%s", why)
}

// RejectRollout discards a revert that dispatched nothing yet, held or not.
func (e *Engine) RejectRollout(ctx context.Context, id string, d controlstore.Digest, reason string, by Operator) error {
	return e.act(ctx, func(ctx context.Context, t *Term) error {
		h, err := t.find(id)
		if err != nil {
			return err
		}
		r := h.rec
		switch {
		case r.State != fleet.RolloutPending || r.StartedBy == "":
			return errcode.Errorf(CodeTransition, "rollout %s is no pending revert", id)
		case r.Digest != d:
			return errcode.Errorf(CodeTransition, "rollout %s delivers Revision %s, not %s", id, r.Digest, d)
		}
		c := t.changeBy(by.Who)
		c.remove(fleet.BucketRollouts, h.key, h.index)
		if a := t.st.acks.get(h.key); a != nil {
			c.remove(fleet.BucketRolloutAcks, h.key, a.index)
		}
		c.audit(audit.ActionRolloutChanged, subject(r)+": rejected by "+by.User+because(reason), r.Digest)
		return c.commit(ctx)
	})
}

// because adds an operator's reason to an audit entry's text.
func because(reason string) string {
	if reason == "" {
		return ""
	}
	return ", " + cut8(reason, maxText)
}

// lookup returns a promotion by its ID, or access.ErrNotFound.
func (t *Term) lookup(id string) (*held[fleet.Promotion], error) {
	h := t.st.promotions.get(id)
	if h == nil {
		return nil, fmt.Errorf("%w: promotion %s", access.ErrNotFound, id)
	}
	return h, nil
}

// shown refuses an action on another Revision than the one an operator was
// shown; a promotion of definitions delivers none.
func shown(p fleet.Promotion, d controlstore.Digest) error {
	if p.Digest != d {
		return errcode.Errorf(CodeTransition, "promotion %s delivers Revision %s, not %s", p.ID, p.Digest, d)
	}
	return nil
}

// ApprovePromotion approves a promotion that awaits it, once for every
// Cluster of its Environment. d is the Revision the approver was shown,
// zero for definitions. Neither an author of the change nor the operator who
// retried the promotion may approve it (RZ-CP-007), which is audited; a
// second approval of the same approver counts once.
// The last approval a promotion of definitions needs applies them.
func (e *Engine) ApprovePromotion(ctx context.Context, id string, d controlstore.Digest, by Operator) (fleet.Promotion, error) {
	var out fleet.Promotion
	err := e.act(ctx, func(ctx context.Context, t *Term) error {
		h, err := t.lookup(id)
		if err != nil {
			return err
		}
		p := h.rec
		if p.State != fleet.PromotionAwaitingApproval {
			return errcode.Errorf(CodeTransition, "promotion %s is %s, not awaiting approval", id, p.State)
		}
		if err := shown(p, d); err != nil {
			return err
		}
		if by.User == "" || by.User == p.RequestedBy || t.st.authored(p.Source, by.User) {
			return t.deny(ctx, by, promotionSubject(p)+": approval refused", p.Digest, "you retried this promotion or authored its change")
		}
		out = p
		if approvedBy(p.Approvals, by.User) {
			return nil
		}
		// Whoever recorded it, a change without a verified author never
		// passes with one approval.
		p.Needs = max(p.Needs, p.Source.ApprovalsNeeded())
		p.Approvals = append(slices.Clone(p.Approvals), fleet.Approval{User: by.User, At: t.now})
		p.UpdatedAt = t.now
		c := t.changeBy(by.Who)
		what := fmt.Sprintf("%s: approved by %s, %d of %d", promotionSubject(p), by.User, len(p.Approvals), p.Needs)
		if p.Approved() {
			p.State, p.Reason = fleet.PromotionQueued, ""
			if p.Kind == fleet.PromotionDefinitions {
				if p, err = c.define(p); err != nil {
					return err
				}
			}
		}
		c.put(fleet.BucketPromotions, h.key, p, h.index)
		c.audit(audit.ActionRolloutChanged, what, p.Digest)
		out = p
		return c.commit(ctx)
	})
	return out, err
}

// define applies the definition changes of an approved promotion, each
// audited, and returns it complete. It keeps the Environments as they were,
// and the Clusters whose external gates it loosens: the commit that relaxed a
// gate meets the one before.
func (c *change) define(p fleet.Promotion) (fleet.Promotion, error) {
	t := c.t
	p.Changes = slices.Clone(p.Changes)
	for i := range p.Changes {
		d := &p.Changes[i]
		if old := t.st.environments.get(d.Name); d.Kind == v1alpha1.KindEnvironment && old != nil {
			before := old.rec.Spec
			d.Before = &before
		}
		if old := t.st.clusters.get(d.Name); d.Kind == v1alpha1.KindCluster && d.Cluster != nil && old != nil {
			if before := old.rec.Spec; len(fleet.Loosened(before, *d.Cluster)) > 0 {
				d.BeforeCluster = &before
			}
		}
	}
	ops, err := fleet.DefinitionOps(p.Changes, p.Source, t.now)
	if err != nil {
		return p, errcode.Wrap(access.CodeInvalid, err)
	}
	c.ops = append(c.ops, ops...)
	for _, d := range p.Changes {
		what := string(d.Kind) + " " + d.Name + ": applied"
		if d.Environment == nil && d.Cluster == nil {
			what = string(d.Kind) + " " + d.Name + ": deleted"
		}
		if len(d.Relaxes) > 0 {
			what += ", relaxing " + strings.Join(d.Relaxes, ", ")
		}
		c.audit(audit.ActionDefinitionChanged, what+", "+naming(p.Source)+", promotion "+p.ID)
	}
	p.State, p.Reason = fleet.PromotionComplete, ""
	return p, nil
}

// RejectPromotion rejects a promotion that did not start. d is the Revision
// the operator was shown, zero for definitions.
func (e *Engine) RejectPromotion(ctx context.Context, id string, d controlstore.Digest, reason string, by Operator) (fleet.Promotion, error) {
	return e.repromote(ctx, id, by, func(_ *Term, p fleet.Promotion) (fleet.Promotion, string, error) {
		if p.State != fleet.PromotionAwaitingApproval && p.State != fleet.PromotionQueued {
			return p, "", errcode.Errorf(CodeTransition, "promotion %s is %s: only one that did not start is rejected", id, p.State)
		}
		if err := shown(p, d); err != nil {
			return p, "", err
		}
		p.State, p.Reason = fleet.PromotionRejected, "rejected by "+by.User+because(reason)
		return p, p.Reason, nil
	})
}

// RetryPromotion runs a stopped promotion again from the Clusters that lack
// its Revision, with new approvals where its Environment requires them. One
// that a newer change followed is not retried (RZ-CP-008).
func (e *Engine) RetryPromotion(ctx context.Context, id string, by Operator) (fleet.Promotion, error) {
	return e.repromote(ctx, id, by, func(t *Term, p fleet.Promotion) (fleet.Promotion, string, error) {
		if p.State != fleet.PromotionStopped {
			return p, "", errcode.Errorf(CodeTransition, "promotion %s is %s, not stopped", id, p.State)
		}
		def := t.st.environments.get(p.Environment)
		if def == nil {
			return p, "", errcode.Errorf(CodeTransition, "Environment %s is not defined anymore", p.Environment)
		}
		for _, h := range t.st.promotions.under(p.Environment) {
			if h.key > id && h.rec.State != fleet.PromotionRejected && h.rec.State != fleet.PromotionReplaced {
				return p, "", errcode.Errorf(CodeTransition, "promotion %s of a newer change followed promotion %s", h.key, id)
			}
		}
		p.State, p.Reason, p.Needs, p.Approvals, p.RequestedBy = fleet.PromotionQueued, "", 0, nil, by.User
		if t.gatesOf(def.rec, p.Source).RequiresApproval() {
			p.State, p.Needs = fleet.PromotionAwaitingApproval, p.Source.ApprovalsNeeded()
		}
		return p, "retried by " + by.User + ", " + string(p.State), nil
	})
}

// repromote commits the change an operator makes to a promotion.
func (e *Engine) repromote(ctx context.Context, id string, by Operator, fn func(*Term, fleet.Promotion) (fleet.Promotion, string, error)) (fleet.Promotion, error) {
	var out fleet.Promotion
	err := e.act(ctx, func(ctx context.Context, t *Term) error {
		h, err := t.lookup(id)
		if err != nil {
			return err
		}
		next, what, err := fn(t, h.rec)
		if err != nil {
			return err
		}
		next.UpdatedAt = t.now
		c := t.changeBy(by.Who)
		c.put(fleet.BucketPromotions, h.key, next, h.index)
		c.audit(audit.ActionRolloutChanged, promotionSubject(next)+": "+what, next.Digest)
		out = next
		return c.commit(ctx)
	})
	return out, err
}

// enrolledNode returns an enrolled Node's record, or access.ErrNotFound;
// RZ-CP-008 for one that never connects again under its node.id.
func (t *Term) enrolledNode(id string) (fleet.Node, error) {
	h := t.st.nodes.get(id)
	if h == nil {
		return fleet.Node{}, fmt.Errorf("%w: Node %s", access.ErrNotFound, id)
	}
	switch {
	case !h.rec.RevokedAt.IsZero():
		return fleet.Node{}, errcode.Errorf(CodeTransition, "Node %s is revoked", id)
	case t.st.refused(&h.rec):
		return fleet.Node{}, errcode.Errorf(CodeTransition, "Node %s is of before the restore, which refuses its certificate", id)
	}
	return h.rec, nil
}

// RedeliverNode orders a Node's assignment sent again as a Snapshot, which
// ends its quarantine.
func (e *Engine) RedeliverNode(ctx context.Context, id string, by Operator) error {
	return e.act(ctx, func(ctx context.Context, t *Term) error {
		n, err := t.enrolledNode(id)
		if err != nil {
			return err
		}
		if err := t.held(); err != nil {
			return err
		}
		if d := t.st.delivery(n.Cluster); d == nil || d.Target == 0 {
			return errcode.Errorf(CodeTransition, "Cluster %s has no Revision to deliver", n.Cluster)
		}
		c := t.changeBy(by.Who)
		key := fleet.Key(n.Cluster, id)
		if q := t.st.quarantines.get(key); q != nil {
			c.remove(fleet.BucketQuarantine, key, q.index)
		}
		c.redeliver(fleet.Redelivery{NodeID: id, Cluster: n.Cluster, At: t.now, By: by.User})
		c.audit(audit.ActionNodeRedelivered, "Node "+id+" of Cluster "+n.Cluster+": re-delivery ordered by "+by.User)
		return c.commit(ctx)
	})
}

// redeliver writes a Node's re-delivery, over an earlier one: a stream acts
// on every record once. It counts as ordered after the last one the Node
// acknowledged and after the last failed re-hash, which replicas whose
// clocks are ahead of this one's timed.
func (c *change) redeliver(r fleet.Redelivery) {
	if s, known := c.t.e.live.Node(r.NodeID); known {
		r.At = later(r.At, s.RehashFailedAt)
		if !r.At.After(s.RedeliveredAt) {
			r.At = s.RedeliveredAt.Add(time.Nanosecond)
		}
	}
	key := fleet.Key(r.Cluster, r.NodeID)
	index := uint64(0)
	if old := c.t.st.redeliveries.get(key); old != nil {
		index = old.index
	}
	c.put(fleet.BucketRedeliveries, key, r, index)
}

// QuarantineNode holds a Node back from every assignment accepted so far:
// it keeps what it runs and counts toward no Rollout, until the Cluster's
// next assignment or a re-delivery. One quarantined already stays as it is.
func (e *Engine) QuarantineNode(ctx context.Context, id, reason string, by Operator) error {
	return e.act(ctx, func(ctx context.Context, t *Term) error {
		n, err := t.enrolledNode(id)
		if err != nil {
			return err
		}
		last := t.st.stream(n.Cluster).next - 1
		if t.st.epoch == 0 || last == 0 {
			return errcode.Errorf(CodeTransition, "Cluster %s has no assignment to hold Node %s back from", n.Cluster, id)
		}
		key := fleet.Key(n.Cluster, id)
		if q := t.st.quarantines.get(key); q != nil && q.rec.Holds(t.st.epoch, last) {
			return nil
		}
		c := t.changeBy(by.Who)
		if r := t.st.redeliveries.get(key); r != nil {
			c.remove(fleet.BucketRedeliveries, key, r.index)
		}
		detail := ""
		if reason != "" {
			detail = clip(reason)
		}
		t.quarantine(c, fleet.Quarantine{
			NodeID: id, Cluster: n.Cluster, Epoch: t.st.epoch, Seq: last, Reason: fleet.QuarantineOperator, Detail: detail, At: t.now, By: by.User,
		}, controlstore.Digest{})
		return c.commit(ctx)
	})
}
