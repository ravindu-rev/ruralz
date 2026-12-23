// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// PromotionKind is what a promotion record holds for approval.
type PromotionKind string

// Promotion kinds.
const (
	// PromotionRevision promotes a change's Revision to every Cluster of an
	// Environment.
	PromotionRevision PromotionKind = "revision"
	// PromotionDefinitions applies definition changes that relax a gate.
	PromotionDefinitions PromotionKind = "definitions"
)

// PromotionState is a promotion's state.
type PromotionState string

// Promotion states.
const (
	// PromotionAwaitingApproval waits for its approvers.
	PromotionAwaitingApproval PromotionState = "awaiting-approval"
	// PromotionQueued may start and waits for the Environment's current
	// promotion to finish or stop.
	PromotionQueued PromotionState = "queued"
	// PromotionRunning runs its Rollouts, one Cluster after the other in
	// lexical order.
	PromotionRunning PromotionState = "running"
	// PromotionComplete reached complete in every Cluster, or applied its
	// definitions.
	PromotionComplete PromotionState = "complete"
	// PromotionStopped had a Rollout end rolled-back or failed, leaving a
	// mixed Environment until an operator retries it or a newer change
	// promotes.
	PromotionStopped PromotionState = "stopped"
	// PromotionRejected was rejected by an approver.
	PromotionRejected PromotionState = "rejected"
	// PromotionReplaced gave way to a newer change before it started.
	PromotionReplaced PromotionState = "replaced"
)

// Terminal reports a state no promotion leaves, except a stopped one an
// operator retries.
func (s PromotionState) Terminal() bool {
	return slices.Contains([]PromotionState{PromotionComplete, PromotionStopped, PromotionRejected, PromotionReplaced}, s)
}

// Approval is one approver's approval.
type Approval struct {
	User string    `json:"user"`
	At   time.Time `json:"at"`
}

// Promotion is a promotion record: a change that moves to an Environment,
// or definition changes that relax a gate, with the approvals it needs.
type Promotion struct {
	ID   string        `json:"id"`
	Kind PromotionKind `json:"kind"`
	// Environment is the target of a revision promotion; a definitions
	// promotion names none.
	Environment string `json:"environment,omitempty"`
	Source      Source `json:"source"`
	// Digest is the Revision a revision promotion delivers.
	Digest controlstore.Digest `json:"digest"`
	// Changes are what a definitions promotion applies once approved; the
	// commit that made them promotes under the definitions in force before
	// it.
	Changes []DefinitionChange `json:"changes,omitempty"`
	State   PromotionState     `json:"state"`
	// Reason says why the promotion is not complete, such as the Rollout
	// that stopped it.
	Reason string `json:"reason,omitempty"`
	// Needs is how many distinct approvers it needs, zero for none.
	Needs     int        `json:"needs"`
	Approvals []Approval `json:"approvals,omitempty"`
	At        time.Time  `json:"at"`
	UpdatedAt time.Time  `json:"updatedAt"`
	// StartedAt is when the promotion last started running, again after a
	// retry: a Rollout recorded before it stops nothing.
	StartedAt time.Time `json:"startedAt,omitzero"`
	// RequestedBy is the operator who retried a stopped promotion last, who
	// may not approve it, empty for none.
	RequestedBy string `json:"requestedBy,omitempty"`
}

// Approved reports whether the promotion has every approval it needs.
func (p Promotion) Approved() bool { return len(p.Approvals) >= p.Needs }

// Promotions returns the promotion records matching keep, oldest first.
func Promotions(v controlstore.View, keep func(Promotion) bool) ([]Promotion, error) {
	all, err := List[Promotion](v, BucketPromotions, "")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(p Promotion) bool { return !keep(p) }), nil
}
