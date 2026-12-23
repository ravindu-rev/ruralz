// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// RolloutState is a Rollout's state, foundation pack section 8.3's.
type RolloutState string

// Rollout states.
const (
	RolloutPending     RolloutState = "pending"
	RolloutCanary      RolloutState = "canary"
	RolloutProgressing RolloutState = "progressing"
	RolloutPaused      RolloutState = "paused"
	RolloutComplete    RolloutState = "complete"
	RolloutRolledBack  RolloutState = "rolled-back"
	RolloutFailed      RolloutState = "failed"
)

// Terminal reports whether no Rollout leaves the state.
func (s RolloutState) Terminal() bool {
	return s == RolloutComplete || s == RolloutRolledBack || s == RolloutFailed
}

// Rollout is the delivery of one Revision to one Cluster. The Rollout
// engine writes it; the other parts read which Revisions a Cluster
// completed.
type Rollout struct {
	ID          string              `json:"id"`
	Cluster     string              `json:"cluster"`
	Environment string              `json:"environment"`
	Digest      controlstore.Digest `json:"digest"`
	// Previous is the Revision a revert delivers again: the Cluster's last
	// complete one when the Rollout was recorded, zero for its first.
	Previous controlstore.Digest `json:"previous"`
	// Promotion is the promotion the Rollout belongs to; a Rollout without
	// one was started by an operator.
	Promotion string `json:"promotion,omitempty"`
	// Source is the change the Revision came from.
	Source Source       `json:"source"`
	State  RolloutState `json:"state"`
	// Strategy is that of the Cluster when the Rollout was recorded, and
	// all-at-once from its first batch on when the Cluster served nothing.
	Strategy v1alpha1.RolloutStrategy `json:"strategy"`
	// StartedBy is the operator who started it, empty for a promotion's.
	StartedBy string    `json:"startedBy,omitempty"`
	At        time.Time `json:"at"`
	UpdatedAt time.Time `json:"updatedAt"`
	// Seq is the last assignmentSeq the Rollout delivered, a revert's
	// included.
	Seq uint64 `json:"seq,omitempty"`

	// Spec is Cluster.spec.rollout when the Rollout was recorded, nil for
	// the defaults: a definition that changes later never changes the gates
	// of a Rollout under way.
	Spec *v1alpha1.ClusterRollout `json:"spec,omitempty"`
	// Baseline is what the 5xx gates compare with, stored at creation.
	Baseline Baseline `json:"baseline"`
	// Plan is the plan object, Members how many Nodes it holds, Batches how
	// many batches, and Dispatched how many of those receive the Revision.
	Plan       controlstore.Digest `json:"plan"`
	Members    int                 `json:"members,omitempty"`
	Batches    int                 `json:"batches,omitempty"`
	Dispatched int                 `json:"dispatched,omitempty"`
	// FirstSeq is the first assignmentSeq that delivered the Revision in
	// the current storeEpoch: an ACK of the Revision from it on is the
	// Rollout's.
	FirstSeq uint64 `json:"firstSeq,omitempty"`
	// StartedAt is when the first batch was dispatched, BatchAt when the
	// last one was, and WindowAt when that one's gate window opened, once
	// every Node of it that counts acknowledged; zero before. They are
	// committed, so a new leader continues with the timers intact.
	StartedAt time.Time `json:"startedAt,omitzero"`
	BatchAt   time.Time `json:"batchAt,omitzero"`
	WindowAt  time.Time `json:"windowAt,omitzero"`
	// PausedFrom is the state a paused Rollout returns to, and PausedBy the
	// operator who paused it, empty when a gate did.
	PausedFrom RolloutState `json:"pausedFrom,omitempty"`
	PausedBy   string       `json:"pausedBy,omitempty"`
	// Short reports a pause because too few of the Cluster's Nodes are
	// connected, which ends once enough returned.
	Short bool `json:"short,omitempty"`
	// Away reports that, with a batch dispatched, too few of the Cluster's
	// Nodes are connected, paused or not, and BackAt is when enough of them
	// last were again, zero before: from then on the reconnect grace runs
	// for those still gone, which left with the others.
	Away   bool      `json:"away,omitempty"`
	BackAt time.Time `json:"backAt,omitzero"`
	// Code is the RZ code and Reason the text of what paused, reverted or
	// failed the Rollout.
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Waived is how many batches, from the first, an operator resumed past
	// a gate or the lagging threshold, neither of which stops them again;
	// AnyMembers reports a Rollout resumed with fewer Nodes connected than
	// half the Cluster's count.
	Waived     int  `json:"waived,omitempty"`
	AnyMembers bool `json:"anyMembers,omitempty"`
	// Revert is the revert under way or done, nil without one: the state
	// stays until it ends rolled-back or failed.
	Revert *Revert `json:"revert,omitempty"`
	// Held is the approval a revert waits for as a pending Rollout, nil
	// when it needs none.
	Held *Held `json:"held,omitempty"`
	// Gates are what the gates of the batches decided, in batch order.
	Gates []GateResult `json:"gates,omitempty"`
	// NodeCount is the Cluster's Node count when the Rollout completed, the
	// one known before while it was withheld, zero without any: a later plan
	// holds until its members reach half of it.
	NodeCount uint32 `json:"nodeCount,omitempty"`
}

// Baseline is the request count and the 5xx count a Rollout's gates
// compare with, zero without any.
type Baseline struct {
	Requests     uint64 `json:"requests"`
	ServerErrors uint64 `json:"serverErrors"`
	// From says where they come from: the Nodes on the previous Revision,
	// or the Cluster's prior minutes.
	From BaselineSource `json:"from,omitempty"`
}

// BaselineSource says where a Baseline comes from.
type BaselineSource string

// Baseline sources.
const (
	// BaselinePrevious: the Nodes that ran the previous Revision.
	BaselinePrevious BaselineSource = "previous-revision"
	// BaselineRecent: every request of the Cluster in the 15 minutes
	// before (target).
	BaselineRecent BaselineSource = "recent"
)

// Revert is the re-delivery of a Rollout's previous Revision.
type Revert struct {
	// At is when it was decided, and By the operator who ran ruralz rollout
	// rollback, empty for a failure under autoRollback.
	At time.Time `json:"at"`
	By string    `json:"by,omitempty"`
	// Seq is the assignmentSeq that delivers the previous Revision to every
	// Node, zero until it was assigned, at DeliveredAt.
	Seq         uint64    `json:"seq,omitempty"`
	DeliveredAt time.Time `json:"deliveredAt,omitzero"`
}

// Held is the approval a revert waits for (RZ-CP-006).
type Held struct {
	// Reasons say why the revert is held.
	Reasons []HeldReason `json:"reasons"`
	// Needs is how many distinct approvers release it.
	Needs     int        `json:"needs"`
	Approvals []Approval `json:"approvals,omitempty"`
}

// Released reports whether the revert has every approval it needs; a nil
// Held needs none.
func (h *Held) Released() bool { return h == nil || len(h.Approvals) >= h.Needs }

// HeldReason says why a revert needs an approval.
type HeldReason string

// Reasons a revert is held.
const (
	// HeldOlderTarget is a target older than the Revision the Cluster's last
	// Rollout replaced.
	HeldOlderTarget HeldReason = "older-target"
	// HeldSecurityImpact is a diff with security impact, and
	// HeldCapabilityGrant one that grants a Plugin a Capability.
	HeldSecurityImpact  HeldReason = "security-impact"
	HeldCapabilityGrant HeldReason = "capability-grant"
	// HeldUnknownImpact is a diff nobody can tell, as one of the two
	// Revisions fails today's validation.
	HeldUnknownImpact HeldReason = "unknown-impact"
)

// GateOutcome is what the gate of a batch decided.
type GateOutcome string

// Gate outcomes.
const (
	// GatePassed: every signal held until the window ended.
	GatePassed GateOutcome = "passed"
	// GateThin: the batch served too few requests, or one of several Nodes
	// alone decided the ratio; it pauses a canary and passes a batch with a
	// warning.
	GateThin GateOutcome = "thin"
	// GateFailed: a signal did not hold.
	GateFailed GateOutcome = "failed"
	// GateNoValue: an external gate returned no value.
	GateNoValue GateOutcome = "no-value"
	// GateWaived: an operator resumed the Rollout past the gate.
	GateWaived GateOutcome = "waived"
)

// GateResult is what the gate of one batch, zero the first, decided from
// the counters its Nodes reported and the values of the external gates.
type GateResult struct {
	Batch   int         `json:"batch"`
	Outcome GateOutcome `json:"outcome"`
	// Reason says why the outcome is not GatePassed.
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
	Counters
	External []GateValue `json:"external,omitempty"`
}

// GateValue is the last value of one external gate.
type GateValue struct {
	Name string `json:"name"`
	// Value is the value as Prometheus writes it, empty without one, and
	// Holds whether it met the gate's threshold.
	Value string `json:"value,omitempty"`
	Holds bool   `json:"holds"`
	// Error says why the last query returned no value.
	Error string    `json:"error,omitempty"`
	At    time.Time `json:"at,omitzero"`
}

// TargetsKept is how many complete Revisions of a Cluster stay rollback
// targets (target) (docs/architecture/08-security-and-identity.md
// "Revocation").
const TargetsKept = 10

// Rollouts returns a Cluster's Rollouts, newest first.
func Rollouts(v controlstore.View, cluster string) ([]Rollout, error) {
	out, err := List[Rollout](v, BucketRollouts, Under(cluster))
	slices.Reverse(out)
	return out, err
}

// ActiveRollout returns a Cluster's Rollout that has not ended; a Cluster
// has at most one (RZ-CP-009).
func ActiveRollout(v controlstore.View, cluster string) (Rollout, bool, error) {
	all, err := Rollouts(v, cluster)
	if err != nil {
		return Rollout{}, false, err
	}
	i := slices.IndexFunc(all, func(r Rollout) bool { return !r.State.Terminal() })
	if i < 0 {
		return Rollout{}, false, nil
	}
	return all[i], true, nil
}

// LastComplete returns a Cluster's last complete Rollout, whose Revision
// is the promoted digest.
func LastComplete(v controlstore.View, cluster string) (Rollout, bool, error) {
	all, err := Rollouts(v, cluster)
	if err != nil {
		return Rollout{}, false, err
	}
	i := slices.IndexFunc(all, func(r Rollout) bool { return r.State == RolloutComplete })
	if i < 0 {
		return Rollout{}, false, nil
	}
	return all[i], true, nil
}

// RollbackTargets returns the last TargetsKept distinct Revisions complete
// in a Cluster, newest first, the promoted digest among them: what a
// revert may name, tombstoned ones included.
func RollbackTargets(v controlstore.View, cluster string) ([]controlstore.Digest, error) {
	all, err := Rollouts(v, cluster)
	if err != nil {
		return nil, err
	}
	var out []controlstore.Digest
	for _, r := range all {
		if r.State != RolloutComplete || slices.Contains(out, r.Digest) {
			continue
		}
		if out = append(out, r.Digest); len(out) == TargetsKept {
			break
		}
	}
	return out, nil
}
